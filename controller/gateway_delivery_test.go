package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

func testGatewayDeliveryMatrix(t *testing.T, db *gorm.DB, token model.Token) {
	for _, cache := range []bool{false, true} {
		scenarios := []string{"connection_refused", "dial_timeout", "response_lost", "same_priority_prefer", "same_priority_strict"}
		if cache {
			// The memory selector honors exact zero weights. Swap both weights
			// to prove that the first choice follows weight, not channel ID.
			scenarios = append(scenarios, "same_priority_weight_a", "same_priority_weight_b")
		}
		for _, scenario := range scenarios {
			t.Run(fmt.Sprintf("cache=%t/%s", cache, scenario), func(t *testing.T) {
				testGatewayDelivery(t, db, token, cache, scenario)
			})
		}
		for _, tc := range []gatewayAdmissionCase{
			{"strict_unavailable", 503, "session_route_unavailable", "forbidden"},
			{"tools_only_b", 200, "", ""},
			{"positive_wallet", 403, "account_quota_insufficient", "forbidden"},
			{"team_without_routes", 503, "route_unavailable", "conditional"},
		} {
			t.Run(fmt.Sprintf("cache=%t/%s", cache, tc.name), func(t *testing.T) {
				testGatewayAdmission(t, db, token, cache, tc)
			})
		}
	}
}

func gatewayDeliveryChannels(t *testing.T, db *gorm.DB, cache bool, scenario string, urls [2]string) {
	t.Helper()
	previousCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = cache
	t.Cleanup(func() {
		assert.NoError(t, db.Where("channel_id IN ?", []int{101, 102}).Delete(&model.Ability{}).Error)
		assert.NoError(t, db.Delete(&model.Channel{}, []int{101, 102}).Error)
		model.InitChannelCache()
		common.MemoryCacheEnabled = previousCache
	})
	weights := [2]uint{100, 0}
	if scenario == "same_priority_weight_b" {
		weights = [2]uint{0, 100}
	}
	for i, url := range urls {
		priority := int64(10)
		if !strings.HasPrefix(scenario, "same_priority_") && i == 1 {
			priority--
		}
		channel := &model.Channel{Id: 101 + i, Name: "delivery", Type: constant.ChannelTypeAnthropic,
			Key: []string{"key-a", "key-b"}[i], BaseURL: &url, Models: "gpt-4o-mini", Group: "default",
			Priority: &priority, Weight: &weights[i], Status: common.ChannelStatusEnabled, AutoBan: common.GetPointer(0)}
		if scenario == "team_without_routes" && i == 0 {
			channel.Group = "team"
		}
		require.NoError(t, db.Create(channel).Error)
		require.NoError(t, channel.AddAbilities(db))
	}
	model.InitChannelCache()
	// Group membership remains authoritative even if a route also lists
	// another group's live channel.
	t.Setenv("DESIRECORE_TEXT_FALLBACK_ROUTES", `[
		{"group":"default","model":"gpt-4o-mini","path":"/v1/messages","channels":[{"id":101,"domain":"a","reject_429":true},{"id":102,"domain":"b","tools":true}]},
		{"group":"team","model":"gpt-4o-mini","path":"/v1/messages","channels":[{"id":101,"domain":"a"},{"id":102,"domain":"b","tools":true}]}
	]`)
}

// SQL selection smooths zero weights. A real session preference fixes the
// first draw independent of weight for both database and memory routing.
func gatewayDeliverySession(t *testing.T, mode string) *gin.Context {
	t.Helper()
	affinity := operation_setting.GetChannelAffinitySetting()
	previous := *affinity
	t.Cleanup(func() { *affinity = previous })
	snapshot, err := model.BuildRequestPolicy(map[string]string{
		"channel_affinity_setting.enabled":      "true",
		"channel_affinity_setting.session_mode": mode,
		"channel_affinity_setting.rules":        `[{"name":"delivery","model_regex":[".*"],"key_sources":[{"type":"request_header","key":"X-Session"}],"session_mode":"inherit"}]`,
	})
	require.NoError(t, err)
	*affinity = snapshot.Affinity
	seed, _ := gin.CreateTestContext(httptest.NewRecorder())
	seed.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	seed.Request.Header.Set("X-Session", t.Name())
	_, found := service.GetPreferredChannelByAffinity(seed, "gpt-4o-mini", "default")
	require.False(t, found)
	service.RecordChannelAffinity(seed, 101)
	t.Cleanup(func() { service.ClearCurrentChannelAffinityCache(seed) })
	bound, found := service.GetPreferredChannelByAffinity(seed, "gpt-4o-mini", "default")
	require.True(t, found)
	require.Equal(t, 101, bound)
	return seed
}

// Exercise both sides of the real HTTP relay. A refused TCP connection has
// no HTTP handler hit, so count dials independently of received requests.
func testGatewayDelivery(t *testing.T, db *gorm.DB, token model.Token, cache bool, scenario string) {
	t.Helper()
	var dials, receivedA, receivedB atomic.Int32
	var refused, timedOut atomic.Bool
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedA.Add(1)
		assert.Equal(t, "key-a", r.Header.Get("X-Api-Key"))
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, "gpt-4o-mini", gjson.GetBytes(body, "model").String())
		if scenario == "response_lost" {
			// A received the whole POST. Close before any response headers.
			conn, _, err := http.NewResponseController(w).Hijack()
			if assert.NoError(t, err) {
				_ = conn.Close()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, gatewayReject)
	}))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedB.Add(1)
		assert.Equal(t, "key-b", r.Header.Get("X-Api-Key"))
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, "gpt-4o-mini", gjson.GetBytes(body, "model").String())
		assert.Equal(t, "/v1/messages", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, gatewayMessage)
	}))
	defer b.Close()

	gatewayDeliveryChannels(t, db, cache, scenario, [2]string{a.URL, b.URL})
	var seed *gin.Context
	if scenario == "same_priority_prefer" || scenario == "same_priority_strict" {
		seed = gatewayDeliverySession(t, strings.TrimPrefix(scenario, "same_priority_"))
	}

	client := service.GetHttpClient()
	previous := client.Transport
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		dialer := net.Dialer{}
		if address != a.Listener.Addr().String() {
			return dialer.DialContext(ctx, network, address)
		}
		dials.Add(1)
		if scenario == "dial_timeout" {
			// Exercise net.Dialer timeout without relying on an unroutable host.
			dialer.Deadline = time.Unix(1, 0)
		}
		conn, err := dialer.DialContext(ctx, network, address)
		refused.Store(errors.Is(err, syscall.ECONNREFUSED))
		var op *net.OpError
		timedOut.Store(errors.As(err, &op) && op.Op == "dial" && op.Timeout())
		return conn, err
	}
	client.Transport = transport
	t.Cleanup(func() {
		client.Transport = previous
		transport.CloseIdleConnections()
	})
	gateway := httptest.NewServer(gatewayRelayEngine())
	defer gateway.Close()
	if scenario == "connection_refused" {
		a.Close()
	}
	before := gatewayBalances(t, token)
	status, id, data := postGatewayDelivery(t, gateway, token.Key, gatewayText)
	if scenario == "same_priority_weight_b" {
		assert.Zero(t, dials.Load())
	} else {
		assert.Equal(t, int32(1), dials.Load())
	}
	assert.Equal(t, scenario == "connection_refused", refused.Load())
	assert.Equal(t, scenario == "dial_timeout", timedOut.Load())
	if scenario == "connection_refused" || scenario == "dial_timeout" || scenario == "same_priority_weight_b" {
		assert.Zero(t, receivedA.Load())
	} else {
		assert.Equal(t, int32(1), receivedA.Load())
	}
	after := gatewayBalances(t, token)
	var charges []model.Log
	require.NoError(t, db.Where("request_id = ? AND type = ?", id, model.LogTypeConsume).Find(&charges).Error)
	if seed != nil {
		bound, found := service.GetPreferredChannelByAffinity(seed, "gpt-4o-mini", "default")
		require.True(t, found)
		if scenario == "same_priority_strict" {
			assert.Equal(t, 101, bound)
		} else {
			assert.Equal(t, 102, bound)
		}
	}
	if scenario == "dial_timeout" || scenario == "response_lost" || scenario == "same_priority_strict" {
		assert.Zero(t, receivedB.Load())
		assert.Empty(t, charges)
		assert.Equal(t, before, after)
		assert.Equal(t, id, gjson.GetBytes(data, "desirecore.request_id").String())
		assert.Equal(t, "forbidden", gjson.GetBytes(data, "desirecore.replay").String())
		assert.Equal(t, "not_attempted", gjson.GetBytes(data, "desirecore.fallback").String())
		if scenario == "same_priority_strict" {
			assert.Equal(t, 429, status)
			assert.Equal(t, "not_accepted", gjson.GetBytes(data, "desirecore.acceptance").String())
		} else {
			assert.GreaterOrEqual(t, status, 500)
			assert.Equal(t, "execution_unknown", gjson.GetBytes(data, "desirecore.reason").String())
			assert.Equal(t, "unknown", gjson.GetBytes(data, "desirecore.acceptance").String())
			assert.Equal(t, "unknown", gjson.GetBytes(data, "desirecore.outcome").String())
		}
		return
	}
	require.Equal(t, 200, status, string(data))
	assert.Equal(t, int32(1), receivedB.Load())
	requireGatewayDelivery(t, data, charges, before, after)
	used := gjson.Get(charges[0].Other, "admin_info.use_channel").Raw
	if scenario == "same_priority_weight_b" {
		assert.JSONEq(t, `["102"]`, used)
		return
	}
	assert.JSONEq(t, `["101","102"]`, used)
	policy := gjson.Get(charges[0].Other, "admin_info.request_policy")
	if scenario == "connection_refused" {
		assert.Equal(t, "route_unavailable", policy.Get(`#(decision.action=="failure").error_code`).String())
	} else {
		assert.Equal(t, "upstream_rate_limited", policy.Get(`#(decision.action=="failure").error_code`).String())
	}
	assert.Equal(t, "not_accepted", policy.Get(`#(decision.action=="failure").acceptance`).String())
	assert.Equal(t, "confirmed_not_accepted", policy.Get(`#(decision.action=="retry").decision.reason`).String())
	assert.Equal(t, "completed", policy.Get(`#(decision.action=="success").outcome`).String())
}

func postGatewayDelivery(t *testing.T, gateway *httptest.Server, key, body string) (int, string, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, gateway.URL+"/v1/messages", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("X-DesireCore-Error-Version", "1")
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session", t.Name())
	resp, err := gateway.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, 2*time.Millisecond)
	id := resp.Header.Get("X-New-Api-Request-Id")
	require.NotEmpty(t, id)
	assert.Equal(t, id, resp.Header.Get(common.RequestIdKey))
	assert.Equal(t, "1", resp.Header.Get("X-DesireCore-Error-Version"))
	require.True(t, gjson.ValidBytes(data), "one complete JSON response")
	assert.NotContains(t, string(data), "SYNTHETIC_PRIVATE")
	return resp.StatusCode, id, data
}

type gatewayAdmissionCase struct {
	name           string
	status         int
	reason, replay string
}

func gatewayTeamToken(t *testing.T, db *gorm.DB) model.Token {
	t.Helper()
	previous := ratio_setting.GroupRatio2JSONString()
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"team":1}`))
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(previous)) })
	user := model.User{Username: "team", Group: "team", AffCode: "testteam", Status: common.UserStatusEnabled, Quota: 10000000, Setting: `{"billing_preference":"wallet_only"}`}
	require.NoError(t, db.Create(&user).Error)
	t.Cleanup(func() { assert.NoError(t, db.Unscoped().Delete(&user).Error) })
	token := model.Token{UserId: user.Id, Key: "syntheticteam", Group: "team", Status: common.TokenStatusEnabled, RemainQuota: 10000000, ExpiredTime: -1, CrossGroupRetry: false}
	require.NoError(t, db.Create(&token).Error)
	t.Cleanup(func() { assert.NoError(t, db.Unscoped().Delete(&token).Error) })
	return token
}

type gatewayFunds struct {
	wallet, token int
}

func requireGatewayDelivery(t *testing.T, data []byte, charges []model.Log, before, after gatewayFunds) {
	t.Helper()
	assert.False(t, gjson.GetBytes(data, "error").Exists())
	assert.False(t, gjson.GetBytes(data, "desirecore").Exists())
	assert.Equal(t, "end_turn", gjson.GetBytes(data, "stop_reason").String())
	assert.Len(t, gjson.GetBytes(data, "content").Array(), 1)
	assert.Equal(t, "ok", gjson.GetBytes(data, "content.0.text").String())
	require.Len(t, charges, 1)
	assert.Equal(t, 102, charges[0].ChannelId)
	assert.Positive(t, charges[0].Quota)
	assert.Equal(t, charges[0].Quota, before.wallet-after.wallet)
	assert.Equal(t, charges[0].Quota, before.token-after.token)
}

func gatewayBalances(t *testing.T, token model.Token) gatewayFunds {
	t.Helper()
	wallet, err := model.GetUserQuota(token.UserId, true)
	require.NoError(t, err)
	current, err := model.GetTokenByKey(token.Key, true)
	require.NoError(t, err)
	return gatewayFunds{wallet: wallet, token: current.RemainQuota}
}

func testGatewayAdmission(t *testing.T, db *gorm.DB, personal model.Token, cache bool, tc gatewayAdmissionCase) {
	t.Helper()
	var hitsA, hitsB atomic.Int32
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		assert.Equal(t, "key-b", r.Header.Get("X-Api-Key"))
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, "gpt-4o-mini", gjson.GetBytes(body, "model").String())
		if tc.name == "tools_only_b" {
			assert.Equal(t, "lookup", gjson.GetBytes(body, "tools.0.name").String())
			assert.Equal(t, "object", gjson.GetBytes(body, "tools.0.input_schema.type").String())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, gatewayMessage)
	}))
	defer b.Close()
	gatewayDeliveryChannels(t, db, cache, tc.name, [2]string{a.URL, b.URL})
	token, body := personal, gatewayText
	var seed *gin.Context
	switch tc.name {
	case "strict_unavailable":
		require.True(t, model.IsChannelEnabledForGroupModel("default", "gpt-4o-mini", 101))
		seed = gatewayDeliverySession(t, "strict")
	case "tools_only_b":
		require.True(t, model.IsChannelEnabledForGroupModel("default", "gpt-4o-mini", 101))
		body = strings.Replace(gatewayText, `"max_tokens":16`, `"max_tokens":16,"tools":[{"name":"lookup","description":"Read a value","input_schema":{"type":"object","properties":{}}}]`, 1)
	case "positive_wallet":
		before := gatewayBalances(t, personal)
		require.NoError(t, db.Model(&model.User{}).Where("id = ?", personal.UserId).Update("quota", 1).Error)
		t.Cleanup(func() {
			assert.NoError(t, db.Model(&model.User{}).Where("id = ?", personal.UserId).Update("quota", before.wallet).Error)
		})
		body = strings.Replace(gatewayText, "hello", strings.Repeat("hello ", 80), 1)
	case "team_without_routes":
		token = gatewayTeamToken(t, db)
		require.NotEqual(t, personal.UserId, token.UserId)
		require.True(t, model.IsChannelEnabledForGroupModel("team", "gpt-4o-mini", 101))
		require.False(t, model.IsChannelEnabledForGroupModel("team", "gpt-4o-mini", 102))
	}
	if seed != nil || token.Group == "team" {
		require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 101).Update("status", common.ChannelStatusManuallyDisabled).Error)
		require.NoError(t, model.UpdateAbilityStatus(101, false))
		model.InitChannelCache()
		require.False(t, model.IsChannelEnabledForGroupModel(token.Group, "gpt-4o-mini", 101))
	}
	require.True(t, model.IsChannelEnabledForGroupModel("default", "gpt-4o-mini", 102))
	gateway := httptest.NewServer(gatewayRelayEngine())
	defer gateway.Close()
	if token.Group == "team" {
		// Prove B is live on this gateway with the independent personal
		// credential before measuring the team request in isolation.
		code, id, _ := postGatewayDelivery(t, gateway, personal.Key, gatewayText)
		require.Equal(t, 200, code)
		require.Equal(t, int32(1), hitsB.Swap(0))
		var charge model.Log
		require.NoError(t, db.Where("request_id = ? AND type = ?", id, model.LogTypeConsume).First(&charge).Error)
		require.Equal(t, personal.UserId, charge.UserId)
		require.Equal(t, personal.Id, charge.TokenId)
		require.Equal(t, 102, charge.ChannelId)
		require.Positive(t, charge.Quota)
	}
	personalBefore, before := gatewayBalances(t, personal), gatewayBalances(t, token)
	if tc.name == "positive_wallet" {
		require.Equal(t, 1, before.wallet)
		require.Greater(t, before.token, 1000)
	}
	status, id, data := postGatewayDelivery(t, gateway, token.Key, body)
	assert.Zero(t, hitsA.Load())
	require.Equal(t, tc.status, status, string(data))
	after := gatewayBalances(t, token)
	var charges []model.Log
	require.NoError(t, db.Where("request_id = ? AND type = ?", id, model.LogTypeConsume).Find(&charges).Error)
	if tc.status == 200 {
		assert.Equal(t, int32(1), hitsB.Load())
		requireGatewayDelivery(t, data, charges, before, after)
		assert.JSONEq(t, `["102"]`, gjson.Get(charges[0].Other, "admin_info.use_channel").Raw)
		return
	}
	assert.Zero(t, hitsB.Load())
	assert.Empty(t, charges)
	assert.Equal(t, before, after)
	assert.Equal(t, personalBefore, gatewayBalances(t, personal))
	if seed != nil {
		bound, found := service.GetPreferredChannelByAffinity(seed, "gpt-4o-mini", "default")
		require.True(t, found)
		assert.Equal(t, 101, bound)
	}
	failure := gjson.GetBytes(data, "desirecore")
	assert.Equal(t, id, failure.Get("request_id").String())
	assert.Equal(t, tc.reason, failure.Get("reason").String())
	assert.Equal(t, "not_accepted", failure.Get("acceptance").String())
	assert.Equal(t, "failed", failure.Get("outcome").String())
	assert.Equal(t, "not_attempted", failure.Get("fallback").String())
	assert.Equal(t, tc.replay, failure.Get("replay").String())
}
