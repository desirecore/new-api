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
		require.NoError(t, db.Create(channel).Error)
		require.NoError(t, channel.AddAbilities(db))
	}
	model.InitChannelCache()
	t.Setenv("DESIRECORE_TEXT_FALLBACK_ROUTES", `[{"group":"default","model":"gpt-4o-mini","path":"/v1/messages","channels":[{"id":101,"domain":"a","reject_429":true},{"id":102,"domain":"b"}]}]`)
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
	beforeUser, err := model.GetUserQuota(token.UserId, true)
	require.NoError(t, err)
	beforeToken, err := model.GetTokenByKey(token.Key, true)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, gateway.URL+"/v1/messages", strings.NewReader(gatewayText))
	require.NoError(t, err)
	req.Header.Set("X-DesireCore-Error-Version", "1")
	req.Header.Set("Authorization", "Bearer "+token.Key)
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
	afterUser, err := model.GetUserQuota(token.UserId, true)
	require.NoError(t, err)
	afterToken, err := model.GetTokenByKey(token.Key, true)
	require.NoError(t, err)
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
		assert.Equal(t, beforeUser, afterUser)
		assert.Equal(t, beforeToken.RemainQuota, afterToken.RemainQuota)
		assert.Equal(t, id, gjson.GetBytes(data, "desirecore.request_id").String())
		assert.Equal(t, "forbidden", gjson.GetBytes(data, "desirecore.replay").String())
		assert.Equal(t, "not_attempted", gjson.GetBytes(data, "desirecore.fallback").String())
		if scenario == "same_priority_strict" {
			assert.Equal(t, 429, resp.StatusCode)
			assert.Equal(t, "not_accepted", gjson.GetBytes(data, "desirecore.acceptance").String())
		} else {
			assert.GreaterOrEqual(t, resp.StatusCode, 500)
			assert.Equal(t, "execution_unknown", gjson.GetBytes(data, "desirecore.reason").String())
			assert.Equal(t, "unknown", gjson.GetBytes(data, "desirecore.acceptance").String())
			assert.Equal(t, "unknown", gjson.GetBytes(data, "desirecore.outcome").String())
		}
		return
	}
	require.Equal(t, 200, resp.StatusCode, string(data))
	assert.Equal(t, int32(1), receivedB.Load())
	assert.False(t, gjson.GetBytes(data, "error").Exists())
	assert.False(t, gjson.GetBytes(data, "desirecore").Exists())
	assert.Equal(t, "end_turn", gjson.GetBytes(data, "stop_reason").String())
	assert.Len(t, gjson.GetBytes(data, "content").Array(), 1)
	assert.Equal(t, "ok", gjson.GetBytes(data, "content.0.text").String())
	require.Len(t, charges, 1)
	assert.Equal(t, 102, charges[0].ChannelId)
	assert.Positive(t, charges[0].Quota)
	assert.Equal(t, charges[0].Quota, beforeUser-afterUser)
	assert.Equal(t, charges[0].Quota, beforeToken.RemainQuota-afterToken.RemainQuota)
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
