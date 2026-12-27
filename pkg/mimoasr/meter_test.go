package mimoasr

import (
	"context"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/require"
)

func TestMiMoASRRollout(t *testing.T) {
	const cfg = `"channel_id":93,"price_per_hour":0.5`
	for _, raw := range []string{"", `{"mode":"off"}`} {
		p, err := ParsePolicy(raw)
		require.NoError(t, err)
		require.Empty(t, p.Mode)
	}
	for _, bad := range []string{`{"mode":"seconds",` + cfg + `}`, `{"mode":"seconds",` + cfg + `,"all_users":true,"pilot_user_id":2}`,
		`{"mode":"shadow","channel_id":93}`, `{"mode":"seconds",` + cfg + `,"pilot_user":1}`, `{"mode":"seconds","channel_id":1,"price_per_hour":-1,"all_users":true}`} {
		_, err := ParsePolicy(bad)
		require.Error(t, err)
	}
	pilot, err := ParsePolicy(`{"mode":"seconds",` + cfg + `,"pilot_user_id":5}`)
	require.NoError(t, err)
	req := &dto.GeneralOpenAIRequest{}
	// Before activation, an unfamiliar audio format must not break legacy billing.
	m, err := Prepare(context.Background(), req, pilot, 6, 500000, .9)
	require.NoError(t, err)
	require.False(t, m.Charge)
	require.Equal(t, "audio_duration_unavailable", m.Issue)
	_, err = Prepare(context.Background(), req, pilot, 5, 500000, .9)
	require.Error(t, err)
}

func TestMiMoASRSnapshots(t *testing.T) {
	m := &Meter{Policy: Policy{Mode: "seconds", Channel: 93, Hourly: .5, All: true}, Charge: true, QuotaPerUnit: 500000, GroupRatio: .9, MaxSeconds: 22, InputMS: 20520}
	require.False(t, m.StartAttempt(94, Model, .9))
	require.False(t, m.StartAttempt(93, "other", .9))
	require.False(t, m.StartAttempt(93, Model, 1))
	require.True(t, m.StartAttempt(93, Model, .9))
	m.Observe([]byte(`{"model":"mimo-v2.5-asr","choices":[{"finish_reason":null}],"usage":null}`))
	m.Observe([]byte(`{"choices":[{"finish_reason":"stop"}]}`))
	for range 2 {
		m.Observe([]byte(`{"usage":{"seconds":21}}`))
	}
	q, issue := m.Result()
	require.Empty(t, issue)
	require.Equal(t, 1313, q)
	for _, bad := range []string{`{"usage":{"seconds":22}}`, `{"usage":{"seconds":0}}`, `{"usage":{"seconds":23}}`,
		`{"usage":{"seconds":1.1}}`, `{"model":"other"}`, `{"choices":[{"finish_reason":"length"}]}`, "malformed"} {
		require.True(t, m.StartAttempt(93, Model, .9))
		require.Zero(t, m.Seconds)
		m.Observe([]byte(`{"model":"mimo-v2.5-asr","choices":[{"finish_reason":"stop"}],"usage":{"seconds":21}}`))
		m.Observe([]byte(bad))
		q, issue = m.Result()
		require.Zero(t, q)
		require.NotEmpty(t, issue)
	}
	require.True(t, m.ClaimSettlement())
	require.False(t, m.ClaimSettlement())
}
