package service

import (
	"errors"
	"math"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/relay/bailianstream"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

// BailianASRBilling owns a single upstream task. Usage snapshots are cumulative,
// including the last snapshot on cancellation. Only Finish posts a consume log.
type BailianASRBilling struct {
	ctx              *gin.Context
	info             *relaycommon.RelayInfo
	price            types.PriceData
	unit             decimal.Decimal
	reservePerSecond decimal.Decimal
	seconds          *billingexpr.BillingSnapshot
	result           billingexpr.TieredResult
	facts            map[string]any
	mu               sync.Mutex
	usage            bailianstream.Usage
	quota            int
	finished         bool
	finishErr        error
}

// PrepareBailianASR runs after channel selection and helper.HandleGroupRatio.
// Both rates must be explicit: the gateway's self-use and completion defaults
// are not prices for a paid streaming ASR task.
func PrepareBailianASR(c *gin.Context, info *relaycommon.RelayInfo) (*BailianASRBilling, error) {
	if c == nil || info == nil || info.ChannelMeta == nil || info.Billing != nil ||
		info.IsPlayground || info.TokenId <= 0 || info.UserId <= 0 || info.ChannelId <= 0 ||
		!common.LogConsumeEnabled {
		return nil, errors.New("invalid ASR billing context or consume logging disabled")
	}
	name := info.OriginModelName
	group := info.PriceData.GroupRatioInfo
	priceError := func() error {
		return errors.New(i18n.T(c, i18n.MsgRelayModelPriceNotConfigured, map[string]any{"Model": name}))
	}
	rates, configured := model.GetBailianASRRates(name)
	if info.GetBillingModelName() != name || (info.UpstreamModelName != "" && info.UpstreamModelName != name) ||
		!configured || info.UsePrice || info.PriceData.UsePrice || info.TieredBillingSnapshot != nil ||
		info.PriceData.QuotaToPreConsume != 0 || info.FinalPreConsumedQuota != 0 ||
		!validASRRate(group.GroupRatio) || group.HasSpecialRatio && group.GroupSpecialRatio != group.GroupRatio {
		return nil, priceError()
	}

	// Freeze both the expression and its group conversion before opening the
	// upstream socket. Never interpret a legacy per-call price as a second.
	b := &BailianASRBilling{ctx: c, info: info}
	price := types.PriceData{GroupRatioInfo: group, ModelPrice: -1}
	switch {
	case name == bailianstream.ModelFun:
		expr := rates.SecondsExpr
		if !validASRRate(common.QuotaPerUnit) {
			return nil, priceError()
		}
		b.seconds = &billingexpr.BillingSnapshot{
			BillingMode: billing_setting.BillingModeTieredExpr, ModelName: name, TaskUsageBilling: true,
			ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), ExprVersion: billingexpr.ExprVersion(expr),
			QuotaPerUnit: common.QuotaPerUnit, GroupRatio: group.GroupRatio,
		}
		initial, facts, err := b.secondsCharge(1)
		if err != nil {
			return nil, err
		}
		b.seconds.UsageFacts = facts
		b.seconds.EstimatedQuotaBeforeGroup = initial.ActualQuotaBeforeGroup
		b.seconds.EstimatedQuotaAfterGroup = initial.ActualQuotaAfterGroup
		b.seconds.EstimatedTier = initial.MatchedTier
		price.QuotaToPreConsume = initial.ActualQuotaAfterGroup
	case bailianstream.IsQwenModel(name):
		price.ModelRatio = rates.ModelRatio
		price.CompletionRatio = rates.CompletionRatio
		// The configured base unit already is an audio input token.
		price.AudioRatio = 1
		b.unit = decimal.NewFromFloat(price.ModelRatio).Mul(decimal.NewFromFloat(group.GroupRatio))
		// The Qwen server-events example reports 80 input + 16 output tokens
		// in 6 s. Reserve with headroom but never bill these estimates.
		const inputTokens, outputTokens = 16, 8
		b.reservePerSecond = b.unit.Mul(decimal.NewFromInt(inputTokens).Add(
			decimal.NewFromInt(outputTokens).Mul(decimal.NewFromFloat(price.CompletionRatio))))
		initial, clamp := common.QuotaFromDecimalChecked(b.reservePerSecond)
		noteQuotaClamp(info, clamp)
		price.QuotaToPreConsume = max(1, initial)
	default:
		return nil, priceError()
	}
	b.price = price
	info.ForcePreConsume = true
	info.PriceData = price
	info.TieredBillingSnapshot = b.seconds
	if err := PreConsumeBilling(c, price.QuotaToPreConsume, info); err != nil {
		return nil, err
	}
	return b, nil
}

// secondsCharge evaluates the same dollar-denominated usage expression for
// both the PCM reservation and actual upstream usage. Only observe records it.
func (b *BailianASRBilling) secondsCharge(seconds int) (billingexpr.TieredResult, map[string]any, error) {
	result, facts, err := EvaluateTaskCompletionUsage(b.seconds, map[string]any{"seconds": float64(seconds)})
	if result.Clamp != nil {
		noteQuotaClamp(b.info, result.Clamp)
		return result, nil, result.Clamp
	}
	if err == nil && result.ActualQuotaAfterGroup <= 0 {
		err = errors.New("ASR seconds price must cover a positive quota in this group")
	}
	return result, facts, err
}

func validASRRate(rate float64) bool {
	return rate > 0 && !math.IsInf(rate, 1)
}

// observe retains the last confirmed usage even if finishing the stream or
// increasing its reservation fails. Never sum cumulative events or round per frame.
func (b *BailianASRBilling) observe(u bailianstream.Usage) error {
	if u == b.usage {
		return nil
	}
	if u.Duration < b.usage.Duration || u.Duration > bailianstream.MaxDuration ||
		u.InputTokens < b.usage.InputTokens || u.InputTokens > bailianstream.MaxTokens ||
		u.OutputTokens < b.usage.OutputTokens || u.OutputTokens > bailianstream.MaxTokens ||
		u.TotalTokens != u.InputTokens+u.OutputTokens || u.TotalTokens > bailianstream.MaxTokens {
		return errors.New("invalid cumulative ASR usage")
	}
	if b.seconds != nil {
		if u.Duration == 0 || u.TotalTokens != 0 {
			return errors.New("invalid ASR duration usage")
		}
		result, facts, err := b.secondsCharge(u.Duration)
		if err != nil {
			return err
		}
		b.result, b.facts, b.quota = result, facts, result.ActualQuotaAfterGroup
	} else {
		if u.TotalTokens == 0 {
			return errors.New("missing ASR token usage")
		}
		quantity := decimal.NewFromInt(int64(u.InputTokens)).Add(
			decimal.NewFromInt(int64(u.OutputTokens)).Mul(decimal.NewFromFloat(b.price.CompletionRatio)))
		quota, clamp := common.QuotaFromDecimalChecked(b.unit.Mul(quantity))
		if clamp != nil {
			noteQuotaClamp(b.info, clamp)
			return clamp
		}
		b.quota = max(1, quota)
	}
	b.usage = u
	return nil
}

// ReserveAudio takes the cumulative PCM length rounded up to whole seconds.
// An estimate never replaces the actual confirmed usage on cancellation.
func (b *BailianASRBilling) ReserveAudio(seconds int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished || seconds < 1 || seconds > bailianstream.MaxDuration {
		return errors.New("invalid ASR audio reservation")
	}
	if b.seconds != nil {
		result, _, err := b.secondsCharge(seconds)
		if err != nil {
			return err
		}
		return b.info.Billing.ReserveBeforeSubmit(result.ActualQuotaAfterGroup)
	}
	target, clamp := common.QuotaFromDecimalChecked(b.reservePerSecond.Mul(decimal.NewFromInt(int64(seconds))))
	if clamp != nil {
		noteQuotaClamp(b.info, clamp)
		return clamp
	}
	return b.info.Billing.ReserveBeforeSubmit(max(1, target))
}

// Reserve checks available funds before allowing more audio to be sent.
func (b *BailianASRBilling) Reserve(usage bailianstream.Usage) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished {
		return errors.New("ASR billing already finished")
	}
	if err := b.observe(usage); err != nil {
		return err
	}
	return b.info.Billing.ReserveBeforeSubmit(b.quota)
}

// Finish must also run on an upstream error or client disconnect. A missing
// final event cannot erase a previously acknowledged partial transcription.
func (b *BailianASRBilling) Finish(usage bailianstream.Usage) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished {
		return b.finishErr
	}
	b.finished = true
	if usage != (bailianstream.Usage{}) {
		b.finishErr = b.observe(usage)
	}
	info := b.info
	if b.quota == 0 {
		info.Billing.Refund(b.ctx)
		return b.finishErr
	}
	var unpaid int
	if err := SettleBilling(b.ctx, info, b.quota); err != nil {
		b.finishErr = errors.Join(b.finishErr, err)
		if info.Billing.NeedsRefund() {
			reserved := info.Billing.GetPreConsumedQuota()
			if info.BillingSource != BillingSourceSubscription || reserved <= 0 || reserved >= b.quota {
				info.Billing.Refund(b.ctx)
				return b.finishErr
			}
			// A subscription can run out after audio has already been accepted.
			// Commit only the funded portion. Fail the stream and retain the
			// shortfall for reconciliation without switching to the wallet.
			if commitErr := info.Billing.Settle(reserved); commitErr != nil {
				b.finishErr = errors.Join(b.finishErr, commitErr)
				return b.finishErr
			}
			unpaid, b.quota = b.quota-reserved, reserved
		}
		// If only the token adjustment failed, funding is already committed.
		// The account still needs a matching consume log.
	}
	model.UpdateUserUsedQuotaAndRequestCount(info.UserId, b.quota)
	model.UpdateChannelUsedQuota(info.ChannelId, b.quota)
	realtime := &dto.RealtimeUsage{
		TotalTokens:        b.usage.TotalTokens,
		InputTokens:        b.usage.InputTokens,
		OutputTokens:       b.usage.OutputTokens,
		InputTokenDetails:  dto.InputTokenDetails{AudioTokens: b.usage.InputTokens},
		OutputTokenDetails: dto.OutputTokenDetails{TextTokens: b.usage.OutputTokens},
	}
	p := b.price
	other := GenerateWssOtherInfo(b.ctx, info, realtime, p.ModelRatio, p.GroupRatioInfo.GroupRatio,
		p.CompletionRatio, p.AudioRatio, p.AudioCompletionRatio, p.ModelPrice, p.GroupRatioInfo.GroupSpecialRatio)
	if !info.HasSendResponse() {
		// RelayInfo initializes the first-response clock before StartTime.
		// A canceled stream may still be billed without a delivered event.
		other.SetPublic("frt", nil)
	}
	other.SetAdmin("usage_billing_path", usageBillingPathUpstream)
	if unpaid > 0 {
		other.SetAdmin("asr_unpaid_quota", unpaid)
	}
	if b.usage.Duration > 0 {
		other.SetPublic("asr_duration_seconds", b.usage.Duration)
	}
	if b.seconds != nil {
		// Match task usage logs. The expression engine's default token unit
		// does not describe u("seconds"); the public usage schema does.
		result := b.result
		result.BillingUnit = ""
		InjectTieredBillingInfo(other, info, &result)
		other.SetPublic("is_task", true)
		other.SetPublic("task_sync", true)
		other.SetPublic("usage_facts", b.facts)
		other.SetPublic("asr_billing_unit", "second")
	} else {
		other.SetPublic("asr_billing_unit", "token")
	}
	if info.BillingSource == BillingSourceWallet {
		other.SetPublic("wallet_quota_deducted", b.quota)
	}
	attachQuotaSaturation(b.ctx, info, other)
	model.RecordConsumeLog(b.ctx, info.UserId, model.RecordConsumeLogParams{
		ChannelId: info.ChannelId, TokenId: info.TokenId, TokenName: b.ctx.GetString("token_name"),
		ModelName: info.OriginModelName, Group: info.UsingGroup, IsStream: true,
		PromptTokens: b.usage.InputTokens, CompletionTokens: b.usage.OutputTokens,
		UseTimeSeconds: int(time.Since(info.StartTime) / time.Second), Quota: b.quota, Other: other,
	})
	return b.finishErr
}
