package service

import (
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	hostdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/mimoasr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// MiMoASRPolicy pins the same option for distribution, reservation and retries
// even if the administrator changes the allowlist during the request.
func MiMoASRPolicy(c *gin.Context) (mimoasr.Policy, error) {
	const key = "mimo_asr_request_policy"
	if v, ok := c.Get(key); ok {
		return v.(mimoasr.Policy), nil
	}
	common.OptionMapRWMutex.RLock()
	raw := common.OptionMap[mimoasr.Option]
	common.OptionMapRWMutex.RUnlock()
	p, err := mimoasr.ParsePolicy(raw)
	if err == nil {
		c.Set(key, p)
	}
	return p, err
}

// RestrictMiMoASRChannels applies the seconds policy before affinity, pins
// and weighted selection. Off, shadow and non-pilot users retain token routing.
func RestrictMiMoASRChannels(c *gin.Context) error {
	p, err := MiMoASRPolicy(c)
	if err != nil || !p.ChargesUser(common.GetContextKeyInt(c, constant.ContextKeyUserId)) {
		return err
	}
	remaining := make(map[int]bool, len(p.Channels))
	if p.Channel > 0 {
		remaining[p.Channel] = true
	}
	for _, id := range p.Channels {
		remaining[id] = true
	}
	GetChannelConstraints(c).AddFilter(hostdto.ChannelFilter{Kind: hostdto.FilterMiMoASR, RemainingASRChannels: remaining})
	return nil
}

// PrepareMiMoASRAttempt runs only after StartAttempt validated the native
// Chat route against the reserved seconds policy. Never opt into this path by
// model name, a caller-supplied header or an audio block alone.
func PrepareMiMoASRAttempt(c *gin.Context, info *relaycommon.RelayInfo) {
	g, m := gateway(c), info.MiMoASR
	if m == nil || !m.Charge || info.Billing == nil || info.UserId <= 0 || info.ChannelSetting.PassThroughBodyEnabled {
		return
	}
	for _, f := range GetChannelConstraints(c).Filters {
		if f.Kind != hostdto.FilterMiMoASR || !f.RemainingASRChannels[info.ChannelId] {
			continue
		}
		if info.RetryIndex == 0 {
			language, dedicated := gatewaySingleAudio(c)
			m.Language = language
			if dedicated && g != nil && g.outbound == 0 {
				g.asrMeter = m
			}
		} else if g != nil && g.asrMeter == m && info.RetryIndex == g.outbound && g.failure.Acceptance == "not_accepted" {
			g.nextID = info.ChannelId
		}
		return
	}
}

// The meter already verified the WAV/MP3 duration. Check the original JSON
// too, since an ASR request may also contain tools, text or ignored fields.
func gatewaySingleAudio(c *gin.Context) (language string, valid bool) {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return "", false
	}
	raw, err := storage.Bytes()
	if err != nil || !gjson.ValidBytes(raw) {
		return "", false
	}
	body := gatewayObject(gjson.ParseBytes(raw))
	if body["model"].String() != mimoasr.Model || !body["messages"].IsArray() {
		return "", false
	}
	for key, value := range body {
		switch key {
		case "model", "messages":
		case "stream":
			if value.Type != gjson.True && value.Type != gjson.False {
				return "", false
			}
		case "asr_options":
			options := gatewayObject(value)
			language = options["language"].String()
			if len(options) != 1 || options["language"].Type != gjson.String ||
				(language != "auto" && language != "zh" && language != "en") {
				return "", false
			}
		case "stream_options":
			options := gatewayObject(value)
			if len(options) != 1 || options["include_usage"].Type != gjson.True {
				return "", false
			}
		default:
			return "", false
		}
	}
	messages := body["messages"].Array()
	if len(messages) != 1 {
		return "", false
	}
	msg := gatewayObject(messages[0])
	if len(msg) != 2 || msg["role"].String() != "user" || !msg["content"].IsArray() {
		return "", false
	}
	parts := msg["content"].Array()
	if len(parts) != 1 {
		return "", false
	}
	part := gatewayObject(parts[0])
	audio := gatewayObject(part["input_audio"])
	if len(part) != 2 || part["type"].String() != "input_audio" || audio["data"].Type != gjson.String {
		return "", false
	}
	if len(audio) != 1 && (len(audio) != 2 || (audio["format"].String() != "wav" && audio["format"].String() != "mp3")) {
		return "", false
	}
	return language, true
}

func mimoResult(info *relaycommon.RelayInfo) (int, string) {
	if info.IsStream && (!info.StreamStatus.IsNormalEnd() || info.StreamStatus.HasErrors()) {
		return 0, "incomplete_stream"
	}
	return info.MiMoASR.Result()
}

// Shadow mode only annotates the existing consumption. It must not create a
// second log, settle a second time, or change the user's displayed charge.
func annotateMiMoASRShadow(info *relaycommon.RelayInfo, other *model.LogOther, actual int) {
	m := info.MiMoASR
	if m == nil || m.Charge {
		return
	}
	data := map[string]any{"mode": "shadow", "input_ms": m.InputMS, "seconds": m.Seconds,
		"price_per_hour": m.Hourly, "token_quota": actual}
	if q, issue := mimoResult(info); issue != "" {
		data["issue"] = issue
	} else {
		data["quota"] = q
		data["delta_quota"] = q - actual
	}
	other.SetAdmin("mimo_asr", data)
}

// SettleMiMoASR is the exclusive terminal billing path for native MiMo Chat.
// A response may be on the wire already. Never retry a completed generation
// or fall back to token billing on missing or conflicting duration evidence.
func SettleMiMoASR(c *gin.Context, info *relaycommon.RelayInfo, usage *dto.Usage) {
	m := info.MiMoASR
	if m == nil || info.Billing == nil || !m.ClaimSettlement() {
		return
	}
	quota, issue := mimoResult(info)
	if issue != "" {
		info.Billing.Refund(c)
		logger.LogError(c, common.LogText("MiMo ASR reservation refunded: %s", issue))
		return
	}
	if err := SettleBilling(c, info, quota); err != nil {
		logger.LogError(c, common.LogText("error settling MiMo ASR billing: %s", err.Error()))
		if info.Billing.NeedsRefund() {
			info.Billing.Refund(c)
			return
		}
		// Funding committed. A failed token adjustment still needs a wallet log.
	}
	if usage == nil {
		usage = &dto.Usage{}
	}
	model.UpdateUserUsedQuotaAndRequestCount(info.UserId, quota)
	model.UpdateChannelUsedQuota(info.ChannelId, quota)
	other := GenerateTextOtherInfo(c, info, 0, m.GroupRatio, 0, 0, 0, -1, info.PriceData.GroupRatioInfo.GroupSpecialRatio)
	other.SetPublic("asr_duration_seconds", m.Seconds)
	other.SetPublic("asr_billing_unit", "second")
	other.SetPublic("asr_price_per_hour", m.Hourly)
	other.SetPublic("asr_input_ms", m.InputMS)
	other.SetPublic("usage_facts", map[string]int{"seconds": m.Seconds})
	other.SetAdmin("usage_billing_path", usageBillingPathUpstream)
	if info.BillingSource == BillingSourceWallet {
		other.SetPublic("wallet_quota_deducted", quota)
	}
	model.RecordConsumeLog(c, info.UserId, model.RecordConsumeLogParams{
		ChannelId: info.ChannelId, TokenId: info.TokenId, TokenName: c.GetString("token_name"),
		ModelName: info.OriginModelName, Group: info.UsingGroup, IsStream: info.IsStream,
		PromptTokens: usage.PromptTokens, CompletionTokens: usage.CompletionTokens,
		UseTimeSeconds: int(time.Since(info.StartTime) / time.Second), Quota: quota, Other: other,
	})
	info.PerformanceOutputTokens = int64(usage.CompletionTokens)
}
