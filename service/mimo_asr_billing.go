package service

import (
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
)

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
