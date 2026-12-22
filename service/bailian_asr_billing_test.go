package service

import (
	"encoding/base64"
	"math"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/bailianstream"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Use the service suite's isolated SQLite ledger and the real BillingSession.
func asrBillingFixture(t *testing.T, name string, balance int) (*gin.Context, *relaycommon.RelayInfo) {
	t.Helper()
	truncate(t)
	price, ratio, completion := ratio_setting.ModelPrice2JSONString(), ratio_setting.ModelRatio2JSONString(), ratio_setting.CompletionRatio2JSONString()
	quotaUnit, selfUse, logging := common.QuotaPerUnit, operation_setting.SelfUseModeEnabled, common.LogConsumeEnabled
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	original := *settings
	*settings = billing_setting.BillingSetting{
		BillingMode: map[string]string{bailianstream.ModelFun: billing_setting.BillingModeTieredExpr},
		BillingExpr: map[string]string{bailianstream.ModelFun: `tier("base", u("seconds") * 0.00001)`},
	}
	t.Cleanup(func() {
		*settings = original
		common.QuotaPerUnit, operation_setting.SelfUseModeEnabled, common.LogConsumeEnabled = quotaUnit, selfUse, logging
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(price))
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(ratio))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(completion))
	})
	common.QuotaPerUnit = 500000
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString("{}"))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(common.GetJsonString(map[string]float64{bailianstream.ModelQwen: 0.4})))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(common.GetJsonString(map[string]float64{bailianstream.ModelQwen: 0.75})))
	seedUser(t, 1, balance)
	seedToken(t, 2, 1, "asr-sensitive-test-key", balance)
	seedChannel(t, 3)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/v1/asr?model="+name, nil)
	c.Set(common.RequestIdKey, "asr-billing-test")
	c.Set("token_name", "speech")
	info := &relaycommon.RelayInfo{
		UserId: 1, TokenId: 2, TokenKey: "asr-sensitive-test-key",
		ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 3, UpstreamModelName: name},
		UsingGroup:  "speech", IsStream: true, OriginModelName: name, RequestId: "asr-billing-test",
		StartTime: time.Now(), FirstResponseTime: time.Now(),
		PriceData: types.PriceData{GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1.5, GroupSpecialRatio: 1.5, HasSpecialRatio: true}},
	}
	info.UserSetting.BillingPreference = "wallet_only"
	info.UserSetting.QuotaWarningEnabled = new(false)
	return c, info
}

func TestBailianASRSecondsCancelSettlesConfirmedUsageOnce(t *testing.T) {
	c, info := asrBillingFixture(t, bailianstream.ModelFun, 1000)
	info.FirstResponseTime = info.StartTime.Add(-time.Second)
	b, err := PrepareBailianASR(c, info)
	require.NoError(t, err)
	assert.Equal(t, 992, getUserQuota(t, 1))
	// An administrator editing the seconds rate must not reprice this task.
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	originalExpr := settings.BillingExpr[bailianstream.ModelFun]
	settings.BillingExpr[bailianstream.ModelFun] = `tier("base", u("seconds") * 0.99)`
	require.NoError(t, b.ReserveAudio(4))
	assert.Equal(t, 970, getTokenRemainQuota(t, 2))
	u := bailianstream.Usage{Duration: 3}
	require.NoError(t, b.Reserve(u))
	require.NoError(t, b.Reserve(u))
	require.Error(t, b.Reserve(bailianstream.Usage{Duration: 2}))
	require.NoError(t, b.Finish(bailianstream.Usage{}))
	require.NoError(t, b.Finish(u))
	require.Error(t, b.ReserveAudio(5))
	require.Error(t, b.Reserve(u))

	// 3 × 0.00001 × 500000 × 1.5 = 22.5; round once at task scope.
	assert.Equal(t, 977, getUserQuota(t, 1))
	assert.Equal(t, 977, getTokenRemainQuota(t, 2))
	assert.Equal(t, 23, getTokenUsedQuota(t, 2))
	used, requests := getUserUsageAccounting(t, 1)
	assert.Equal(t, 23, used)
	assert.Equal(t, 1, requests)
	assert.Equal(t, int64(23), getChannelUsedQuota(t, 3))
	require.Equal(t, int64(1), countLogs(t))
	log := getLastLog(t)
	require.NotNil(t, log)
	assert.Equal(t, model.LogTypeConsume, log.Type)
	assert.Equal(t, 23, log.Quota)
	assert.Equal(t, info.RequestId, log.RequestId)
	assert.Equal(t, info.TokenId, log.TokenId)
	assert.Equal(t, info.UsingGroup, log.Group)
	assert.True(t, log.IsStream)
	assert.Zero(t, log.PromptTokens)
	assert.NotContains(t, log.Other, info.TokenKey)
	var other map[string]any
	require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
	assert.Nil(t, other["frt"])
	assert.Equal(t, "wallet", other["billing_source"])
	assert.Equal(t, 23.0, other["wallet_quota_deducted"])
	assert.Equal(t, "second", other["asr_billing_unit"])
	assert.Equal(t, billing_setting.BillingModeTieredExpr, other["billing_mode"])
	assert.Equal(t, "base", other["matched_tier"])
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte(originalExpr)), other["expr_b64"])
	assert.Equal(t, true, other["is_task"])
	assert.Equal(t, true, other["task_sync"])
	assert.Equal(t, map[string]any{"seconds": 3.0}, other["usage_facts"])
	assert.Equal(t, -1.0, other["model_price"])
	assert.NotContains(t, other, "billing_unit")
	assert.NotContains(t, other, "fixed_price")
	assert.Equal(t, 3.0, other["asr_duration_seconds"])
	assert.Equal(t, 1.5, other["user_group_ratio"])
}

func TestBailianASRTokensUseUpstreamCumulativeSnapshot(t *testing.T) {
	c, info := asrBillingFixture(t, bailianstream.ModelQwen, 1000)
	b, err := PrepareBailianASR(c, info)
	require.NoError(t, err)
	assert.Less(t, getUserQuota(t, 1), 1000)
	// Changes to live rates must affect future tasks only.
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString("{}"))
	u := bailianstream.Usage{InputTokens: 32, OutputTokens: 8, TotalTokens: 40}
	require.NoError(t, b.Reserve(u))
	require.NoError(t, b.Reserve(u))
	assert.Equal(t, 977, getTokenRemainQuota(t, 2))
	require.Error(t, b.Reserve(bailianstream.Usage{InputTokens: 33, OutputTokens: 7, TotalTokens: 40}))
	// The final snapshot can be the first to include the full task duration.
	require.NoError(t, b.Finish(bailianstream.Usage{Duration: 6, InputTokens: 80, OutputTokens: 16, TotalTokens: 96}))
	// (80 + 16 × 0.75) × 0.4 × 1.5 = 55.2
	assert.Equal(t, 945, getUserQuota(t, 1))
	assert.Equal(t, 945, getTokenRemainQuota(t, 2))
	log := getLastLog(t)
	require.NotNil(t, log)
	assert.Equal(t, 55, log.Quota)
	assert.Equal(t, 80, log.PromptTokens)
	assert.Equal(t, 16, log.CompletionTokens)
	var other map[string]any
	require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
	assert.Equal(t, "token", other["asr_billing_unit"])
	assert.NotContains(t, other, "is_task")
	assert.NotContains(t, other, "usage_facts")
	assert.NotContains(t, other, "expr_b64")
	assert.Equal(t, 80.0, other["audio_input"])
	assert.Equal(t, 16.0, other["text_output"])
	assert.Equal(t, 0.75, other["completion_ratio"])
}

func TestBailianASRMessageUsesIndependentTokenRates(t *testing.T) {
	const name = bailianstream.ModelQwenMessage
	c, info := asrBillingFixture(t, name, 1000)
	// The fixture prices the streaming model. Neither rate may be inherited.
	_, err := PrepareBailianASR(c, info)
	require.Error(t, err)
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(common.GetJsonString(map[string]float64{name: 1})))
	_, err = PrepareBailianASR(c, info)
	require.Error(t, err)
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(common.GetJsonString(map[string]float64{name: 0.5})))
	b, err := PrepareBailianASR(c, info)
	require.NoError(t, err)
	// Published Message task-finished usage. The final cumulative amount wins.
	u := bailianstream.Usage{Duration: 6, InputTokens: 80, OutputTokens: 16, TotalTokens: 96}
	require.NoError(t, b.Reserve(u))
	require.NoError(t, b.Finish(u))
	require.Equal(t, int64(1), countLogs(t))
	log := getLastLog(t)
	require.NotNil(t, log)
	assert.Equal(t, name, log.ModelName)
	assert.Equal(t, 132, log.Quota) // (80 + 16 × 0.5) × 1 × 1.5
	assert.Equal(t, 868, getUserQuota(t, 1))
	assert.Equal(t, 868, getTokenRemainQuota(t, 2))
}

func TestBailianASRInvalidOrMissingUsageRefundsAllReservations(t *testing.T) {
	c, info := asrBillingFixture(t, bailianstream.ModelQwen, 50)
	b, err := PrepareBailianASR(c, info)
	require.NoError(t, err)
	require.NoError(t, b.ReserveAudio(2))
	require.Error(t, b.ReserveAudio(5))
	require.Error(t, b.ReserveAudio(math.MaxInt))
	for _, u := range []bailianstream.Usage{
		{InputTokens: -1, OutputTokens: 2, TotalTokens: 1},
		{InputTokens: math.MaxInt, OutputTokens: 1, TotalTokens: math.MinInt},
		{InputTokens: 2, OutputTokens: 1, TotalTokens: 1},
		{Duration: bailianstream.MaxDuration + 1, InputTokens: 1, TotalTokens: 1},
		{InputTokens: bailianstream.MaxTokens, OutputTokens: 1, TotalTokens: bailianstream.MaxTokens + 1},
	} {
		require.Error(t, b.Reserve(u))
	}
	require.NoError(t, b.Finish(bailianstream.Usage{}))
	require.NoError(t, b.Finish(bailianstream.Usage{}))
	require.EventuallyWithT(t, func(t *assert.CollectT) {
		var user model.User
		var token model.Token
		assert.NoError(t, model.DB.First(&user, 1).Error)
		assert.NoError(t, model.DB.First(&token, 2).Error)
		assert.Equal(t, 50, user.Quota)
		assert.Equal(t, 50, token.RemainQuota)
		assert.Zero(t, token.UsedQuota)
	}, time.Second, time.Millisecond)
	assert.Zero(t, countLogs(t))
}

func TestBailianASRRejectsImplicitPricesAndUnsafePreconsume(t *testing.T) {
	c, info := asrBillingFixture(t, bailianstream.ModelQwen, 1000)
	common.LogConsumeEnabled = false
	_, err := PrepareBailianASR(c, info)
	require.Error(t, err)
	common.LogConsumeEnabled = true
	operation_setting.SelfUseModeEnabled = true
	info.UserSetting.AcceptUnsetRatioModel = true
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString("{}"))
	_, err = PrepareBailianASR(c, info)
	require.Error(t, err)
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(common.GetJsonString(map[string]float64{bailianstream.ModelQwen: 1})))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString("{}"))
	_, err = PrepareBailianASR(c, info)
	require.Error(t, err)
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(common.GetJsonString(map[string]float64{bailianstream.ModelQwen: 1})))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(common.GetJsonString(map[string]float64{bailianstream.ModelQwen: 1})))
	_, err = PrepareBailianASR(c, info)
	require.Error(t, err)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString("{}"))
	for _, rate := range []float64{0, -1, math.Inf(1), math.NaN(), 1e20} {
		info.PriceData.GroupRatioInfo.GroupRatio = rate
		info.PriceData.GroupRatioInfo.GroupSpecialRatio = rate
		_, err = PrepareBailianASR(c, info)
		require.Error(t, err)
	}
	require.NotNil(t, info.QuotaClamp)
	assert.Nil(t, info.Billing)
	assert.Equal(t, 1000, getUserQuota(t, 1))
	assert.Equal(t, 1000, getTokenRemainQuota(t, 2))
	assert.Zero(t, countLogs(t))
}

func TestBailianASRFailedReservationRetainsConfirmedUsage(t *testing.T) {
	c, info := asrBillingFixture(t, bailianstream.ModelFun, 10)
	b, err := PrepareBailianASR(c, info)
	require.NoError(t, err)
	require.NoError(t, b.Reserve(bailianstream.Usage{Duration: 1}))
	require.Error(t, b.ReserveAudio(2))
	assert.Equal(t, 2, getUserQuota(t, 1))
	require.NoError(t, b.Finish(bailianstream.Usage{}))
	assert.Equal(t, 2, getUserQuota(t, 1))
	assert.Equal(t, 2, getTokenRemainQuota(t, 2))
	log := getLastLog(t)
	require.NotNil(t, log)
	assert.Equal(t, 8, log.Quota)
}

func TestBailianASROversizedReservationAuditedWithoutCredit(t *testing.T) {
	c, info := asrBillingFixture(t, bailianstream.ModelFun, 100000000)
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	settings.BillingExpr[bailianstream.ModelFun] = `tier("base", u("seconds") * 100)`
	b, err := PrepareBailianASR(c, info)
	require.NoError(t, err)
	require.NoError(t, b.Reserve(bailianstream.Usage{Duration: 1}))
	require.Error(t, b.ReserveAudio(bailianstream.MaxDuration))
	require.NoError(t, b.Finish(bailianstream.Usage{}))
	assert.Equal(t, 25000000, getUserQuota(t, 1))
	assert.Equal(t, 25000000, getTokenRemainQuota(t, 2))
	log := getLastLog(t)
	require.NotNil(t, log)
	assert.Equal(t, 75000000, log.Quota)
	var other map[string]any
	require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
	assert.NotContains(t, other, "quota_saturation")
	assert.Contains(t, other["admin_info"], "quota_saturation")
}

func TestBailianASRRequiresUnambiguousSecondsPricing(t *testing.T) {
	c, info := asrBillingFixture(t, bailianstream.ModelFun, 1000)
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	name := bailianstream.ModelFun
	valid := settings.BillingExpr[name]
	settings.BillingMode[name] = billing_setting.BillingModeRatio
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(common.GetJsonString(map[string]float64{name: 0.00001})))
	_, err := PrepareBailianASR(c, info)
	require.Error(t, err)
	settings.BillingMode[name] = billing_setting.BillingModeTieredExpr
	_, err = PrepareBailianASR(c, info)
	require.Error(t, err)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString("{}"))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(common.GetJsonString(map[string]float64{name: 1})))
	_, err = PrepareBailianASR(c, info)
	require.Error(t, err)
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString("{}"))
	for _, expr := range []string{
		"", `tier("base", fixed(0.001))`, `tier("base", u("seconds") * 0)`,
		`tier("base", u("seconds") * 0.0000000001)`, // reserve rounds to zero
		`tier("base", u("seconds") * u("seconds") * 0.001)`,
		`tier("base", u("seconds") * 0.001) * 2`,
	} {
		settings.BillingExpr[name] = expr
		_, err = PrepareBailianASR(c, info)
		require.Error(t, err, expr)
	}
	settings.BillingExpr[name] = valid
	info.PriceData.QuotaToPreConsume = 1
	_, err = PrepareBailianASR(c, info)
	require.Error(t, err)
	info.PriceData.QuotaToPreConsume = 0
	info.PriceData.GroupRatioInfo.GroupRatio = 2
	_, err = PrepareBailianASR(c, info)
	require.Error(t, err)
	assert.Equal(t, 1000, getUserQuota(t, 1))
	assert.Equal(t, 1000, getTokenRemainQuota(t, 2))
	assert.Zero(t, countLogs(t))
}

func TestBailianASRSubscriptionOverrunKeepsFundedUsage(t *testing.T) {
	c, info := asrBillingFixture(t, bailianstream.ModelQwen, 1000)
	info.UserSetting.BillingPreference = "subscription_only"
	require.NoError(t, model.DB.AutoMigrate(&model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}))
	plan := &model.SubscriptionPlan{Title: "ASR test", Enabled: true}
	require.NoError(t, model.DB.Create(plan).Error)
	t.Cleanup(func() {
		model.DB.Where("request_id = ?", info.RequestId).Delete(&model.SubscriptionPreConsumeRecord{})
		model.DB.Delete(plan)
	})
	seedSubscription(t, 71, 1, 13, 0)
	require.NoError(t, model.DB.Model(&model.UserSubscription{}).Where("id = ?", 71).Update("plan_id", plan.Id).Error)
	b, err := PrepareBailianASR(c, info)
	require.NoError(t, err)
	require.Equal(t, 13, info.Billing.GetPreConsumedQuota())
	u := bailianstream.Usage{InputTokens: 80, OutputTokens: 16, TotalTokens: 96}
	require.Error(t, b.Reserve(u))
	require.Error(t, b.Finish(u))
	require.Error(t, b.Finish(u))
	assert.False(t, info.Billing.NeedsRefund())
	var sub model.UserSubscription
	require.NoError(t, model.DB.First(&sub, 71).Error)
	assert.EqualValues(t, 13, sub.AmountUsed)
	assert.Equal(t, 1000, getUserQuota(t, 1))
	assert.Equal(t, 987, getTokenRemainQuota(t, 2))
	assert.EqualValues(t, 1, countLogs(t))
	log := getLastLog(t)
	require.NotNil(t, log)
	assert.Equal(t, 13, log.Quota)
	var other map[string]any
	require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
	assert.Equal(t, "subscription", other["billing_source"])
	assert.Equal(t, 0.0, other["wallet_quota_deducted"])
	assert.Equal(t, 42.0, other["admin_info"].(map[string]any)["asr_unpaid_quota"])
}
