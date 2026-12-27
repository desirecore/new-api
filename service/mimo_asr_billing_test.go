package service

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/mimoasr"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/require"
)

func testMiMoMeter(charge bool) *mimoasr.Meter {
	return &mimoasr.Meter{Policy: mimoasr.Policy{Channel: 3, Hourly: .5}, Charge: charge, GroupRatio: .9, QuotaPerUnit: 500000, InputMS: 6912, MaxSeconds: 8}
}

func TestMiMoASRSecondsSingleWalletLog(t *testing.T) {
	for name, stream := range map[string]bool{"json": false, "sse": true} {
		t.Run(name, func(t *testing.T) {
			c, info := asrBillingFixture(t, mimoasr.Model, 3000)
			info.IsStream = stream
			info.ForcePreConsume = true
			info.MiMoASR = testMiMoMeter(true)
			require.Nil(t, PreConsumeBilling(c, 500, info))
			require.Equal(t, 2500, getUserQuota(t, 1))
			info.MiMoASR.Observe([]byte(`{"model":"mimo-v2.5-asr","choices":[{"finish_reason":"stop"}],"usage":{"seconds":7}}`))
			usage := &dto.Usage{PromptTokens: 67, CompletionTokens: 21}
			SettleMiMoASR(c, info, usage)
			SettleMiMoASR(c, info, usage)
			require.Equal(t, 2562, getUserQuota(t, 1))
			require.Equal(t, 2562, getTokenRemainQuota(t, 2))
			require.Equal(t, int64(438), getChannelUsedQuota(t, 3))
			require.Equal(t, int64(1), countLogs(t))
			log := getLastLog(t)
			require.Equal(t, stream, log.IsStream)
			require.Equal(t, 438, log.Quota)
			require.Contains(t, log.Other, `"wallet_quota_deducted":438`)
			require.Contains(t, log.Other, `"asr_duration_seconds":7`)
			require.Equal(t, 67, log.PromptTokens)
		})
	}
}

func TestMiMoASRNoSecondsRefund(t *testing.T) {
	c, info := asrBillingFixture(t, mimoasr.Model, 3000)
	info.MiMoASR = testMiMoMeter(true)
	info.ForcePreConsume = true
	require.Nil(t, PreConsumeBilling(c, 500, info))
	info.MiMoASR.Observe([]byte(`{"model":"mimo-v2.5-asr","choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":82}}`))
	SettleMiMoASR(c, info, nil)
	SettleMiMoASR(c, info, nil)
	require.Eventually(t, func() bool { return getUserQuota(t, 1) == 3000 && getTokenRemainQuota(t, 2) == 3000 }, 3*time.Second, 10*time.Millisecond)
	require.Zero(t, countLogs(t))
}

func TestMiMoASRShadowUnchanged(t *testing.T) {
	_, info := asrBillingFixture(t, mimoasr.Model, 3000)
	info.MiMoASR = testMiMoMeter(false)
	info.MiMoASR.Observe([]byte(`{"model":"mimo-v2.5-asr","choices":[{"finish_reason":"stop"}],"usage":{"seconds":8}}`))
	other := model.NewLogOther()
	annotateMiMoASRShadow(info, other, 270)
	require.Equal(t, 3000, getUserQuota(t, 1))
	require.Zero(t, countLogs(t))
	require.Contains(t, other.JSONString(), `"delta_quota":230`)
}
