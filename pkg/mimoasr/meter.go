// Package mimoasr meters MiMo's batch audio Chat endpoint. Only the upstream
// usage snapshot is authoritative. Container length is a reservation bound.
package mimoasr

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"math"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/shopspring/decimal"
)

const (
	Model    = "mimo-v2.5-asr"
	Option   = "MiMoASRBilling"
	maxBytes = 32 << 20
)

type Policy struct {
	Mode     string  `json:"mode"`
	Channel  int     `json:"channel_id,omitempty"` // Legacy single-channel option.
	Channels []int   `json:"channel_ids,omitempty"`
	Hourly   float64 `json:"price_per_hour"`
	Pilot    int     `json:"pilot_user_id"`
	All      bool    `json:"all_users"`
}

func ParsePolicy(raw string) (Policy, error) {
	if raw == "" {
		return Policy{}, nil
	}
	var p Policy
	if err := common.UnmarshalJsonStr(raw, &p); err != nil {
		return Policy{}, errors.New("invalid MiMo ASR billing option")
	}
	if p.Mode == "off" {
		return Policy{}, nil
	}
	var fields map[string]any
	if common.UnmarshalJsonStr(raw, &fields) != nil {
		return Policy{}, errors.New("invalid MiMo ASR billing object")
	}
	for name, v := range fields {
		switch name {
		case "mode", "channel_id", "channel_ids", "price_per_hour", "pilot_user_id", "all_users":
			if v == nil {
				return Policy{}, errors.New("null MiMo ASR billing field")
			}
		default:
			return Policy{}, errors.New("unknown MiMo ASR billing field")
		}
	}
	_, single := fields["channel_id"]
	_, multiple := fields["channel_ids"]
	if single == multiple || (single && p.Channel <= 0) || (multiple && len(p.Channels) == 0) {
		return Policy{}, errors.New("MiMo ASR requires either channel_id or nonempty channel_ids")
	}
	seen := make(map[int]bool, len(p.Channels))
	for _, id := range p.Channels {
		if id <= 0 || seen[id] {
			return Policy{}, errors.New("MiMo ASR channel IDs must be distinct positive integers")
		}
		seen[id] = true
	}
	if (p.Mode == "seconds" && (p.All == (p.Pilot > 0))) || (p.Mode == "shadow" && (p.All || p.Pilot != 0)) {
		return Policy{}, errors.New("MiMo ASR seconds require either one pilot or explicit all_users")
	}
	if (p.Mode != "shadow" && p.Mode != "seconds") || p.Pilot < 0 || !(p.Hourly > 0) || math.IsInf(p.Hourly, 0) {
		return Policy{}, errors.New("invalid MiMo ASR mode, pilot or hourly price")
	}
	return p, nil
}

func (p Policy) AllowsChannel(id int) bool {
	return id > 0 && (p.Channel == id || slices.Contains(p.Channels, id))
}

func (p Policy) ChargesUser(userID int) bool {
	return p.Mode == "seconds" && (p.All || (p.Pilot > 0 && p.Pilot == userID))
}

type Meter struct {
	Policy
	Language     string // Validated native Chat language hint, preserved across attempts.
	Charge       bool
	InputMS      int
	MaxSeconds   int
	QuotaPerUnit float64
	GroupRatio   float64
	Seconds      int
	Issue        string
	completed    bool
	upstream     bool
	settled      atomic.Bool
}

// ClaimSettlement prevents duplicate side effects when closing a stream.
func (m *Meter) ClaimSettlement() bool { return m.Charge && m.settled.CompareAndSwap(false, true) }

func Prepare(ctx context.Context, req *dto.GeneralOpenAIRequest, policy Policy, userID int, unit, group float64) (*Meter, error) {
	policy.Channels = slices.Clone(policy.Channels)
	meter := &Meter{Policy: policy, Charge: policy.ChargesUser(userID), QuotaPerUnit: unit, GroupRatio: group}
	duration, err := inputDuration(ctx, req)
	if err != nil {
		if meter.Charge {
			return nil, err
		}
		meter.Issue = "audio_duration_unavailable"
		return meter, nil
	}
	meter.InputMS = int(math.Round(duration * 1000))
	// MiMo may count one additional second at the MP3 frame boundary.
	meter.MaxSeconds = int(math.Ceil(duration)) + 1
	return meter, nil
}

func inputDuration(ctx context.Context, req *dto.GeneralOpenAIRequest) (float64, error) {
	var data string
	invalid := errors.New("MiMo ASR requires a single valid inline WAV or MP3")
	// ParseContent requires a separate format field. MiMo's documented
	// data URLs carry the media type inline, so inspect just these blocks.
	for _, msg := range req.Messages {
		blocks, _ := msg.Content.([]any)
		for _, v := range blocks {
			part, _ := v.(map[string]any)
			if part["type"] != "input_audio" {
				continue
			}
			a, _ := part["input_audio"].(map[string]any)
			src, _ := a["data"].(string)
			if src == "" || data != "" {
				return 0, invalid
			}
			data = src
		}
	}
	head, b64, ok := strings.Cut(data, ",")
	if !ok || len(b64) > base64.StdEncoding.EncodedLen(maxBytes) {
		return 0, invalid
	}
	var ext string
	switch strings.ToLower(head) {
	case "data:audio/wav;base64", "data:audio/x-wav;base64":
		ext = ".wav"
	case "data:audio/mpeg;base64", "data:audio/mp3;base64":
		ext = ".mp3"
	default:
		return 0, invalid
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) == 0 || len(raw) > maxBytes {
		return 0, invalid
	}
	d, err := common.GetAudioDuration(ctx, bytes.NewReader(raw), ext)
	if err != nil || !(d > 0) || d > 24*3600 {
		return 0, invalid
	}
	return d, nil
}

// StartAttempt resets response facts, not the price frozen before reservation.
func (m *Meter) StartAttempt(channel int, upstream string, group float64) bool {
	m.Seconds, m.completed, m.upstream = 0, false, false
	if m.InputMS > 0 {
		m.Issue = ""
	}
	if !m.AllowsChannel(channel) || upstream != Model || m.GroupRatio != group {
		m.Issue = "route_changed"
		return false
	}
	return true
}

// Observe runs on each unmodified provider frame, including usage-only tails.
// The same cumulative number may appear more than once. Never add frames.
func (m *Meter) Observe(raw []byte) {
	if m == nil || m.Issue != "" {
		return
	}
	var frame struct {
		Model string `json:"model"`
		Usage *struct {
			Seconds *int `json:"seconds"`
		} `json:"usage"`
		Choices []struct {
			Finish string `json:"finish_reason"`
		} `json:"choices"`
	}
	if common.Unmarshal(raw, &frame) != nil || (frame.Model != "" && frame.Model != Model) {
		m.Issue = "invalid_response"
		return
	}
	m.upstream = m.upstream || frame.Model == Model
	for _, c := range frame.Choices {
		if c.Finish == "" {
			continue
		}
		if c.Finish != "stop" {
			m.Issue = "incomplete_response"
			return
		}
		m.completed = true
	}
	if frame.Usage == nil || frame.Usage.Seconds == nil {
		return
	}
	n := *frame.Usage.Seconds
	if n <= 0 || n > m.MaxSeconds || (m.Seconds != 0 && m.Seconds != n) {
		m.Issue = "invalid_seconds"
		return
	}
	m.Seconds = n
}

func (m *Meter) Quota(seconds int) (int, error) {
	if seconds <= 0 || seconds > m.MaxSeconds || !(m.QuotaPerUnit > 0) || !(m.GroupRatio > 0) || math.IsInf(m.GroupRatio, 0) || math.IsInf(m.QuotaPerUnit, 0) {
		return 0, errors.New("invalid MiMo ASR billing units")
	}
	amount := decimal.NewFromInt(int64(seconds)).Mul(decimal.NewFromFloat(m.Hourly)).
		Mul(decimal.NewFromFloat(m.GroupRatio)).Mul(decimal.NewFromFloat(m.QuotaPerUnit)).
		DivRound(decimal.NewFromInt(3600), 0)
	quota, clamp := common.QuotaFromDecimalChecked(amount)
	if clamp != nil || quota <= 0 {
		return 0, errors.New("MiMo ASR quota out of range")
	}
	return quota, nil
}

// EvidenceIssue checks the provider's completion and duration independently
// of wallet pricing so channel probes can verify the same evidence.
func (m *Meter) EvidenceIssue() string {
	if m.Issue != "" {
		return m.Issue
	}
	if !m.upstream || !m.completed {
		return "unconfirmed_response"
	}
	if m.Seconds <= 0 {
		return "missing_seconds"
	}
	return ""
}

func (m *Meter) Result() (int, string) {
	if issue := m.EvidenceIssue(); issue != "" {
		return 0, issue
	}
	q, err := m.Quota(m.Seconds)
	if err != nil {
		return 0, "invalid_quota"
	}
	return q, ""
}
