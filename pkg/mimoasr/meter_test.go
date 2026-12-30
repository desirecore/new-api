package mimoasr

import (
	"context"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMiMoASRRollout(t *testing.T) {
	const cfg = `"channel_id":93,"price_per_hour":0.5`
	for _, raw := range []string{"", `{"mode":"off"}`} {
		p, err := ParsePolicy(raw)
		require.NoError(t, err)
		require.Empty(t, p.Mode)
		assert.False(t, p.ChargesUser(5))
	}
	for _, bad := range []string{`{"mode":"seconds",` + cfg + `}`, `{"mode":"seconds",` + cfg + `,"all_users":true,"pilot_user_id":2}`,
		`{"mode":"shadow","channel_id":93}`, `{"mode":"seconds",` + cfg + `,"pilot_user":1}`, `{"mode":"seconds","channel_id":1,"price_per_hour":-1,"all_users":true}`} {
		_, err := ParsePolicy(bad)
		require.Error(t, err)
	}
	pilot, err := ParsePolicy(`{"mode":"seconds",` + cfg + `,"pilot_user_id":5}`)
	require.NoError(t, err)
	assert.True(t, pilot.ChargesUser(5))
	assert.False(t, pilot.ChargesUser(6))
	assert.True(t, pilot.AllowsChannel(93))
	assert.False(t, pilot.AllowsChannel(83))
	req := &dto.GeneralOpenAIRequest{}
	// Before activation, an unfamiliar audio format must not break legacy billing.
	m, err := Prepare(context.Background(), req, pilot, 6, 500000, .9)
	require.NoError(t, err)
	require.False(t, m.Charge)
	require.Equal(t, "audio_duration_unavailable", m.Issue)
	_, err = Prepare(context.Background(), req, pilot, 5, 500000, .9)
	require.Error(t, err)
}

func TestMiMoASRChannelPolicy(t *testing.T) {
	const prefix = `{"mode":"seconds","price_per_hour":0.5,"all_users":true`
	for _, fields := range []string{
		"", `,"channel_id":0`, `,"channel_id":93,"channel_ids":[93]`, `,"channel_id":0,"channel_ids":[70]`,
		`,"channel_ids":null`, `,"channel_ids":[]`, `,"channel_ids":[70,82,70]`, `,"channel_ids":[0]`,
		`,"channel_ids":[93,-1]`, `,"channel_ids":[93,null]`, `,"channel_ids":["70"]`,
		`,"channel_ids":[70.1]`, `,"channel_ids":[18446744073709551615]`,
	} {
		_, err := ParsePolicy(prefix + fields + "}")
		assert.Error(t, err, "unexpected acceptance of %q", fields)
	}
	shadow, err := ParsePolicy(`{"mode":"shadow","price_per_hour":0.5,"channel_ids":[93]}`)
	require.NoError(t, err)
	assert.False(t, shadow.ChargesUser(5))
	assert.True(t, shadow.AllowsChannel(93))
}

func TestMiMoASRChannelFailover(t *testing.T) {
	p, err := ParsePolicy(`{"mode":"seconds","price_per_hour":0.5,"all_users":true,"channel_ids":[70,82,83,93]}`)
	require.NoError(t, err)
	// One millisecond of mono PCM at 8 kHz.
	const wav = "data:audio/wav;base64,UklGRjQAAABXQVZFZm10IBAAAAABAAEAQB8AAIA+AAACABAAZGF0YRAAAAAAAAAAAAAAAAAAAAAAAAAA"
	req := &dto.GeneralOpenAIRequest{Messages: []dto.Message{{Content: []any{
		map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": wav}},
	}}}}
	m, err := Prepare(t.Context(), req, p, 5, 500000, .9)
	require.NoError(t, err)
	require.True(t, m.Charge)
	p.Channels[3] = 94 // An in-flight reservation must retain its original routes.
	assert.False(t, m.AllowsChannel(0))
	assert.False(t, m.StartAttempt(94, Model, .9))
	assert.False(t, m.StartAttempt(70, "other", .9))
	assert.False(t, m.StartAttempt(82, Model, 1))
	for _, id := range []int{70, 82, 83} {
		require.True(t, m.StartAttempt(id, Model, .9))
		m.Observe([]byte(`{"model":"mimo-v2.5-asr","usage":{"seconds":2}}`))
	}
	require.True(t, m.StartAttempt(93, Model, .9))
	m.Observe([]byte(`{"model":"mimo-v2.5-asr","choices":[{"finish_reason":"stop"}],"usage":{"seconds":1}}`))
	q, issue := m.Result()
	require.Empty(t, issue)
	assert.Equal(t, 63, q)
	assert.True(t, m.ClaimSettlement())
	assert.False(t, m.ClaimSettlement())
}

func TestMiMoASRProbeEvidence(t *testing.T) {
	m := &Meter{MaxSeconds: 2}
	m.Observe([]byte(`{"model":"mimo-v2.5-asr"}`))
	assert.Equal(t, "unconfirmed_response", m.EvidenceIssue())
	m.Observe([]byte(`{"choices":[{"finish_reason":"stop"}]}`))
	assert.Equal(t, "missing_seconds", m.EvidenceIssue())
	m.Observe([]byte(`{"usage":{"seconds":1}}`))
	assert.Empty(t, m.EvidenceIssue())
	_, issue := m.Result()
	assert.Equal(t, "invalid_quota", issue)
	m.Observe([]byte(`{"usage":{"seconds":3}}`))
	assert.Equal(t, "invalid_seconds", m.EvidenceIssue())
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
