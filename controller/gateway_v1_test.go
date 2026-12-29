package controller

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/perf_metrics_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const gatewayText = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hello"}],"max_tokens":16}`
const gatewayMessage = `{"id":"msg_test","type":"message","role":"assistant","model":"gpt-4o-mini","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":30},"desirecore":{"reason":"SYNTHETIC_PRIVATE"}}`
const gatewayReject = `{"type":"error","error":{"type":"rate_limit_error","message":"SYNTHETIC_PRIVATE","hint":"SYNTHETIC_PRIVATE"},"desirecore":{"reason":"personal_quota_exhausted","request_id":"fake"}}`

func TestGatewayV1DatabaseMatrix(t *testing.T) {
	for _, dialect := range []struct{ name, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.name, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skip("set " + dialect.env)
			}
			db := modelManagementDB(t, dialect.name, os.Getenv(dialect.env))
			require.NoError(t, db.AutoMigrate(&model.Token{}, &model.Log{}, &model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{}, &model.QuotaData{}))
			require.NoError(t, i18n.Init())
			service.InitHttpClient()
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"gpt-4o-mini":0.075}`))
			// These simulated requests must not populate the process-wide model square.
			perf := config.GlobalConfig.Get("perf_metrics_setting")
			enabled := perf_metrics_setting.GetSetting().Enabled
			config.UpdateConfigFromMap(perf, map[string]string{"enabled": "false"})
			t.Cleanup(func() { config.UpdateConfigFromMap(perf, map[string]string{"enabled": strconv.FormatBool(enabled)}) })
			oldGroup := ratio_setting.GroupRatio2JSONString()
			require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))
			count := constant.CountToken
			constant.CountToken = true
			t.Cleanup(func() { constant.CountToken = count })
			retries, logs, errorsOn, batch, timeout := common.RetryTimes, common.LogConsumeEnabled, constant.ErrorLogEnabled, common.BatchUpdateEnabled, constant.StreamingTimeout
			common.RetryTimes, common.LogConsumeEnabled, constant.ErrorLogEnabled, common.BatchUpdateEnabled, constant.StreamingTimeout = 3, true, true, false, 30
			t.Cleanup(func() {
				common.RetryTimes, common.LogConsumeEnabled, constant.ErrorLogEnabled, common.BatchUpdateEnabled, constant.StreamingTimeout = retries, logs, errorsOn, batch, timeout
				require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(oldGroup))
			})
			user := model.User{Username: "v1", Quota: 10000000, Group: "default", Status: common.UserStatusEnabled, Setting: `{"billing_preference":"wallet_only"}`}
			require.NoError(t, db.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: "syntheticgateway", Group: "default", RemainQuota: 10000000, ExpiredTime: -1, Status: common.TokenStatusEnabled}
			require.NoError(t, db.Create(&token).Error)
			t.Setenv("DESIRECORE_GATEWAY_V1", "true")
			t.Run("delivery", func(t *testing.T) { testGatewayDeliveryMatrix(t, db, token) })
			var hitsA, hitsB atomic.Int32
			var mode atomic.Value
			mode.Store("reject")
			a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hitsA.Add(1)
				assert.Empty(t, r.Header.Get("X-DesireCore-Error-Version"))
				assert.Empty(t, r.Header.Get(common.RequestIdKey))
				assert.Equal(t, "/v1/messages", r.URL.Path)
				assert.Equal(t, "key-a", r.Header.Get("x-api-key"))
				w.Header().Set("Content-Type", "application/json")
				switch scenario := mode.Load().(string); scenario {
				case "internal", "provider_auth", "provider_size", "provider_context", "provider_quota":
					w.WriteHeader(map[string]int{"internal": 503, "provider_auth": 401, "provider_size": 413, "provider_context": 400, "provider_quota": 429}[scenario])
					switch scenario {
					case "provider_context":
						_, _ = io.WriteString(w, `{"type":"error","error":{"code":"context_length_exceeded","type":"invalid_request_error","message":"SYNTHETIC_PRIVATE"}}`)
					case "provider_quota":
						_, _ = io.WriteString(w, `{"error":{"code":"insufficient_quota","type":"insufficient_quota","message":"SYNTHETIC_PRIVATE"}}`)
					default:
						_, _ = io.WriteString(w, gatewayReject)
					}
					return
				case "malformed":
					_, _ = io.WriteString(w, `{"type":"error","error":{"message":"SYNTHETIC_PRIVATE"}}`)
					return
				case "sse_cancel":
					w.Header().Set("Content-Type", "text/event-stream")
					writeGatewaySSE(t, w, "sse_ping")
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
					case <-time.After(5 * time.Second):
						t.Error("gateway did not cancel upstream")
					}
					return
				case "sse_ok", "sse_cut", "sse_error", "sse_tool", "sse_ping", "sse_usage", "sse_thinking", "sse_document":
					w.Header().Set("Content-Type", "text/event-stream")
					writeGatewaySSE(t, w, scenario)
					return
				}
				w.Header().Set("X-Should-Retry", "true")
				w.WriteHeader(429)
				_, _ = io.WriteString(w, gatewayReject)
			}))
			defer a.Close()
			b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hitsB.Add(1)
				assert.Equal(t, "key-b", r.Header.Get("x-api-key"))
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-DesireCore-Error-Version", "2")
				w.Header().Set("X-New-Api-Request-Id", "fake")
				w.Header().Set(common.RequestIdKey, "fake")
				w.Header().Set("X-Internal", "SYNTHETIC_PRIVATE")
				if mode.Load() == "fallback_stream" {
					w.Header().Set("Content-Type", "text/event-stream")
					writeGatewaySSE(t, w, "sse_ok")
					return
				}
				if mode.Load() == "reject_both" {
					w.WriteHeader(429)
					_, _ = io.WriteString(w, gatewayReject)
					return
				}
				_, _ = io.WriteString(w, gatewayMessage)
			}))
			defer b.Close()
			for i, addr := range []string{a.URL, b.URL} {
				ch := &model.Channel{Id: i + 1, Name: "SYNTHETIC_PRIVATE", Type: constant.ChannelTypeAnthropic, Key: []string{"key-a", "key-b"}[i], Group: "default", Models: "gpt-4o-mini", BaseURL: &addr, Status: common.ChannelStatusEnabled, Priority: common.GetPointer(int64(10 - i)), AutoBan: common.GetPointer(0)}
				require.NoError(t, db.Create(ch).Error)
				require.NoError(t, ch.AddAbilities(db))
			}
			const config = `[{"group":"default","model":"gpt-4o-mini","path":"/v1/messages","channels":[{"id":1,"domain":"a","reject_429":true},{"id":2,"domain":"b","reject_429":true,"tools":true}]}]`
			t.Setenv("DESIRECORE_TEXT_FALLBACK_ROUTES", config)
			for _, cache := range []bool{false, true} {
				t.Run(fmt.Sprintf("cache=%t", cache), func(t *testing.T) {
					common.MemoryCacheEnabled = cache
					if cache {
						model.InitChannelCache()
					}
					hitsA.Store(0)
					hitsB.Store(0)
					engine := gatewayRelayEngine()
					beforeUser, err := model.GetUserQuota(user.Id, true)
					require.NoError(t, err)
					beforeToken, err := model.GetTokenByKey(token.Key, true)
					require.NoError(t, err)
					response := gatewayPost(t, engine, "/v1/messages", gatewayText)
					require.Equal(t, 200, response.Code, response.Body.String())
					require.Equal(t, int32(1), hitsA.Load())
					require.Equal(t, int32(1), hitsB.Load())
					assert.Equal(t, "ok", gjson.Get(response.Body.String(), "content.0.text").String())
					assert.False(t, gjson.Get(response.Body.String(), "desirecore").Exists())
					var logs []model.Log
					require.NoError(t, db.Where("request_id = ? AND type = ?", response.Header().Get(common.RequestIdKey), model.LogTypeConsume).Find(&logs).Error)
					require.Len(t, logs, 1)
					assert.Equal(t, 2, logs[0].ChannelId)
					assert.Positive(t, logs[0].Quota)
					afterUser, err := model.GetUserQuota(user.Id, true)
					require.NoError(t, err)
					afterToken, err := model.GetTokenByKey(token.Key, true)
					require.NoError(t, err)
					assert.Equal(t, logs[0].Quota, beforeUser-afterUser)
					assert.Equal(t, logs[0].Quota, beforeToken.RemainQuota-afterToken.RemainQuota)
					assert.Equal(t, "not_accepted", gjson.Get(logs[0].Other, "admin_info.request_policy.1.acceptance").String())
					assert.Equal(t, "completed", gjson.Get(logs[0].Other, "admin_info.request_policy.4.outcome").String())
					assert.NotContains(t, logs[0].Other, "SYNTHETIC_PRIVATE")
					assert.JSONEq(t, `["1","2"]`, gjson.Get(logs[0].Other, "admin_info.use_channel").Raw)
					response = gatewayPost(t, engine, "/v1/messages", gatewayText)
					assert.Equal(t, 200, response.Code)
					assert.Equal(t, int32(1), hitsA.Load(), "confirmed refusal is cooled on the next turn")
					assert.Equal(t, int32(2), hitsB.Load())
					response = gatewayPost(t, engine, "/v1/messages", strings.Replace(gatewayText, "gpt-4o-mini", "not-published", 1))
					assert.Equal(t, 404, response.Code)
					assert.Equal(t, "model_not_found", gjson.Get(response.Body.String(), "desirecore.reason").String())
				})
			}
			common.MemoryCacheEnabled = false
			// The Messages SDK turns a string user turn into an ephemeral text block.
			const sdkRequest = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":%s}]}],"max_tokens":128,"stream":true}`
			for _, tc := range []struct {
				name, hint string
				allowed    bool
			}{
				{"default", `{"type":"ephemeral"}`, true},
				{"short", `{"type":"ephemeral","ttl":"5m"}`, true},
				{"long", `{"type":"ephemeral","ttl":"1h"}`, true},
				{"unknown_key", `{"type":"ephemeral","state":{}}`, false},
				{"invalid_ttl", `{"type":"ephemeral","ttl":"24h"}`, false},
				{"invalid_type", `{"type":"persistent"}`, false},
				{"null", `null`, false},
				{"duplicate_key", `{"type":"ephemeral","type":"persistent"}`, false},
			} {
				t.Run("sdk_cache_"+tc.name, func(t *testing.T) {
					hitsA.Store(0)
					hitsB.Store(0)
					mode.Store("fallback_stream")
					response := gatewayPost(t, gatewayRelayEngine(), "/v1/messages?beta=true", fmt.Sprintf(sdkRequest, tc.hint))
					require.Equal(t, int32(1), hitsA.Load())
					if !tc.allowed {
						require.Equal(t, int32(0), hitsB.Load())
						require.Equal(t, 429, response.Code)
						assert.Equal(t, "upstream_rate_limited", gjson.Get(response.Body.String(), "desirecore.reason").String())
						assert.Equal(t, "not_attempted", gjson.Get(response.Body.String(), "desirecore.fallback").String())
						assert.Equal(t, "forbidden", gjson.Get(response.Body.String(), "desirecore.replay").String())
						return
					}
					require.Equal(t, int32(1), hitsB.Load())
					require.Equal(t, 200, response.Code)
					assert.Contains(t, response.Body.String(), "event: message_stop")
					assert.NotContains(t, response.Body.String(), "event: error")
					var logs []model.Log
					require.NoError(t, db.Where("request_id = ? AND type = ?", response.Header().Get(common.RequestIdKey), model.LogTypeConsume).Find(&logs).Error)
					require.Len(t, logs, 1)
					assert.Equal(t, 2, logs[0].ChannelId)
					assert.JSONEq(t, `["1","2"]`, gjson.Get(logs[0].Other, "admin_info.use_channel").Raw)
				})
			}
			stream := strings.Replace(gatewayText, `"max_tokens":16`, `"max_tokens":16,"stream":true`, 1)
			tools := strings.Replace(gatewayText, `"max_tokens":16`, `"max_tokens":16,"tools":[{"name":"local","input_schema":{"type":"object"}}]`, 1)
			for _, tc := range []struct {
				mode, routes, body, reason, acceptance, outcome, fallback string
				status                                                    int
				a, b                                                      int32
			}{
				{"same_domain", strings.Replace(config, `"domain":"b"`, `"domain":"a"`, 1), gatewayText, "upstream_rate_limited", "not_accepted", "failed", "exhausted", 429, 1, 0},
				{"untrusted", strings.Replace(config, `"reject_429":true`, `"reject_429":false`, 1), gatewayText, "upstream_rate_limited", "unknown", "unknown", "not_attempted", 429, 1, 0},
				{"provider_auth", config, gatewayText, "upstream_credential_error", "unknown", "unknown", "not_attempted", 401, 1, 0},
				{"provider_size", config, gatewayText, "request_too_large", "unknown", "unknown", "not_attempted", 413, 1, 0},
				{"provider_context", config, gatewayText, "context_length_exceeded", "unknown", "unknown", "not_attempted", 400, 1, 0},
				{"provider_quota", strings.Replace(config, `"domain":"b"`, `"domain":"a"`, 1), gatewayText, "upstream_quota_exhausted", "not_accepted", "failed", "exhausted", 429, 1, 0},
				{"internal", config, gatewayText, "execution_unknown", "unknown", "unknown", "not_attempted", 503, 1, 0},
				{"malformed", config, gatewayText, "execution_unknown", "unknown", "unknown", "not_attempted", 502, 1, 0},
				{"tools_incompatible", strings.Replace(config, `"tools":true`, `"tools":false`, 1), tools, "route_incompatible", "not_accepted", "failed", "not_attempted", 503, 0, 0},
				{"tools", strings.Replace(config, `"domain":"a"`, `"domain":"a","tools":true`, 1), tools, "upstream_rate_limited", "not_accepted", "failed", "not_attempted", 429, 1, 0},
				{"reject_both", config, gatewayText, "upstream_rate_limited", "not_accepted", "failed", "exhausted", 429, 1, 1},
				{"fallback_stream", config, stream, "", "", "", "", 200, 1, 1},
				{"forged_input", config, strings.Replace(gatewayText, `"max_tokens":16`, `"max_tokens":16,"desirecore":{"reason":"SYNTHETIC_PRIVATE"}`, 1), "invalid_input", "not_accepted", "failed", "not_attempted", 400, 0, 0},
				{"sse_ok", config, stream, "", "", "", "", 200, 1, 0},
				{"sse_cut", config, stream, "stream_interrupted", "accepted", "incomplete", "not_attempted", 200, 1, 0},
				{"sse_error", config, stream, "stream_interrupted", "accepted", "incomplete", "not_attempted", 200, 1, 0},
				{"sse_tool", config, stream, "execution_unknown", "accepted", "unknown", "not_attempted", 200, 1, 0},
				{"sse_usage", config, stream, "execution_unknown", "unknown", "unknown", "not_attempted", 200, 1, 0},
				{"sse_thinking", config, stream, "stream_interrupted", "accepted", "incomplete", "not_attempted", 200, 1, 0},
				{"sse_document", config, stream, "execution_unknown", "unknown", "unknown", "not_attempted", 200, 1, 0},
				{"sse_ping", config, stream, "execution_unknown", "unknown", "unknown", "not_attempted", 200, 1, 0},
			} {
				t.Run(tc.mode, func(t *testing.T) {
					t.Setenv("DESIRECORE_TEXT_FALLBACK_ROUTES", tc.routes)
					mode.Store(tc.mode)
					hitsA.Store(0)
					hitsB.Store(0)
					beforeUser, err := model.GetUserQuota(user.Id, true)
					require.NoError(t, err)
					beforeToken, err := model.GetTokenByKey(token.Key, true)
					require.NoError(t, err)
					response := gatewayPost(t, gatewayRelayEngine(), "/v1/messages", tc.body)
					if strings.HasPrefix(tc.mode, "sse_") {
						afterUser, err := model.GetUserQuota(user.Id, true)
						require.NoError(t, err)
						afterToken, err := model.GetTokenByKey(token.Key, true)
						require.NoError(t, err)
						var charges []model.Log
						require.NoError(t, db.Where("request_id = ? AND type = ?", response.Header().Get(common.RequestIdKey), model.LogTypeConsume).Find(&charges).Error)
						if tc.mode == "sse_ping" || tc.mode == "sse_error" {
							assert.Empty(t, charges)
							assert.Equal(t, beforeUser, afterUser)
							assert.Equal(t, beforeToken.RemainQuota, afterToken.RemainQuota)
						} else {
							require.Len(t, charges, 1)
							assert.Positive(t, charges[0].Quota)
							assert.Equal(t, charges[0].Quota, beforeUser-afterUser)
							assert.Equal(t, charges[0].Quota, beforeToken.RemainQuota-afterToken.RemainQuota)
						}
					}
					assert.Equal(t, tc.a, hitsA.Load())
					assert.Equal(t, tc.b, hitsB.Load())
					require.Equal(t, tc.status, response.Code, response.Body.String())
					data := response.Body.String()
					if tc.status == 200 {
						assert.Contains(t, response.Header().Get("Content-Type"), "text/event-stream")
						if tc.reason == "" {
							assert.Contains(t, data, "event: message_stop")
							assert.NotContains(t, data, "event: error")
							return
						}
						assert.Equal(t, 1, strings.Count(data, "event: error"))
						_, data, _ = strings.Cut(data, "event: error\ndata: ")
					}
					assert.Equal(t, response.Header().Get(common.RequestIdKey), gjson.Get(data, "desirecore.request_id").String())
					assert.Equal(t, tc.reason, gjson.Get(data, "desirecore.reason").String())
					assert.Equal(t, tc.acceptance, gjson.Get(data, "desirecore.acceptance").String())
					assert.Equal(t, tc.outcome, gjson.Get(data, "desirecore.outcome").String())
					assert.Equal(t, tc.fallback, gjson.Get(data, "desirecore.fallback").String())
					assert.Equal(t, "forbidden", gjson.Get(data, "desirecore.replay").String())
					if tc.mode == "reject_both" {
						afterUser, err := model.GetUserQuota(user.Id, true)
						require.NoError(t, err)
						assert.Equal(t, beforeUser, afterUser)
						assert.Equal(t, int32(1), hitsB.Load())
					}
					if tc.mode == "sse_cut" || tc.mode == "reject_both" {
						t.Logf("fixture %s %s body=%s", tc.mode, response.Result().Header, response.Body.String())
					}
				})
			}
			t.Run("cancel_after_ping", func(t *testing.T) {
				hitsA.Store(0)
				hitsB.Store(0)
				mode.Store("sse_cancel")
				beforeUser, err := model.GetUserQuota(user.Id, true)
				require.NoError(t, err)
				beforeToken, err := model.GetTokenByKey(token.Key, true)
				require.NoError(t, err)
				engine := gatewayRelayEngine()
				done := make(chan struct{})
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					defer close(done)
					engine.ServeHTTP(w, req)
				}))
				defer server.Close()
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/messages", strings.NewReader(stream))
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer syntheticgateway")
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-DesireCore-Error-Version", "1")
				res, err := server.Client().Do(req)
				require.NoError(t, err)
				defer res.Body.Close()
				require.Equal(t, 200, res.StatusCode)
				_, err = io.ReadFull(res.Body, make([]byte, 1))
				require.NoError(t, err)
				cancel()
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Fatal("gateway did not finish cancelled request")
				}
				require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, 2*time.Millisecond)
				assert.Equal(t, int32(1), hitsA.Load())
				assert.Zero(t, hitsB.Load())
				afterUser, err := model.GetUserQuota(user.Id, true)
				require.NoError(t, err)
				afterToken, err := model.GetTokenByKey(token.Key, true)
				require.NoError(t, err)
				assert.Equal(t, beforeUser, afterUser)
				assert.Equal(t, beforeToken.RemainQuota, afterToken.RemainQuota)
				var charges int64
				require.NoError(t, db.Model(&model.Log{}).Where("request_id = ? AND type = ?", res.Header.Get(common.RequestIdKey), model.LogTypeConsume).Count(&charges).Error)
				assert.Zero(t, charges)
			})
			t.Run("strict_affinity", func(t *testing.T) {
				hitsA.Store(0)
				hitsB.Store(0)
				mode.Store("reject")
				engine := gatewayRelayEngine(func(c *gin.Context) { service.RequestPolicy(c).SessionMode = "strict" })
				response := gatewayPost(t, engine, "/v1/messages", gatewayText)
				assert.Equal(t, 429, response.Code)
				assert.Equal(t, int32(1), hitsA.Load())
				assert.Equal(t, int32(0), hitsB.Load())
				assert.Equal(t, "not_attempted", gjson.Get(response.Body.String(), "desirecore.fallback").String())
			})
			for _, tc := range []struct {
				name        string
				status      int
				expired     int64
				ips, reason string
			}{
				{"exhausted", common.TokenStatusExhausted, -1, "", "token_quota_insufficient"},
				{"spent", common.TokenStatusEnabled, -1, "", "token_quota_insufficient"},
				{"disabled", common.TokenStatusDisabled, -1, "", "credential_invalid"},
				{"expired", common.TokenStatusExhausted, 1, "", "credential_invalid"},
				{"blocked_ip", common.TokenStatusExhausted, -1, "127.0.0.1/32", "credential_invalid"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					require.NoError(t, db.Model(&token).Updates(map[string]any{"remain_quota": 0, "status": tc.status, "expired_time": tc.expired, "allow_ips": tc.ips}).Error)
					response := gatewayPost(t, gatewayRelayEngine(), "/v1/messages", gatewayText)
					assert.Equal(t, tc.reason, gjson.Get(response.Body.String(), "desirecore.reason").String())
					assert.Equal(t, "not_accepted", gjson.Get(response.Body.String(), "desirecore.acceptance").String())
				})
			}
			require.NoError(t, db.Model(&token).Updates(map[string]any{"remain_quota": 1, "status": common.TokenStatusEnabled, "expired_time": -1, "allow_ips": ""}).Error)
			response := gatewayPost(t, gatewayRelayEngine(), "/v1/messages", strings.Replace(gatewayText, "hello", strings.Repeat("hello ", 80), 1))
			assert.Equal(t, "token_quota_insufficient", gjson.Get(response.Body.String(), "desirecore.reason").String())
			assert.Equal(t, "not_accepted", gjson.Get(response.Body.String(), "desirecore.acceptance").String())
			require.NoError(t, db.Model(&token).Update("remain_quota", 10000000).Error)
			require.NoError(t, db.Model(&user).Update("quota", 0).Error)
			response = gatewayPost(t, gatewayRelayEngine(), "/v1/messages", gatewayText)
			assert.Equal(t, "account_quota_insufficient", gjson.Get(response.Body.String(), "desirecore.reason").String())
			assert.Equal(t, "forbidden", gjson.Get(response.Body.String(), "desirecore.replay").String())
			require.NoError(t, db.Model(&user).Update("quota", 10000000).Error)
			require.NoError(t, db.Model(&model.Ability{}).Where("model = ?", "gpt-4o-mini").Update("enabled", false).Error)
			require.NoError(t, db.Model(&model.Channel{}).Where("models = ?", "gpt-4o-mini").Update("status", common.ChannelStatusManuallyDisabled).Error)
			response = gatewayPost(t, gatewayRelayEngine(), "/v1/messages", gatewayText)
			assert.Equal(t, 503, response.Code)
			assert.Equal(t, "route_unavailable", gjson.Get(response.Body.String(), "desirecore.reason").String())
			assert.Equal(t, "conditional", gjson.Get(response.Body.String(), "desirecore.replay").String())
			require.NoError(t, db.Migrator().DropTable(&model.Ability{}))
			response = gatewayPost(t, gatewayRelayEngine(), "/v1/messages", gatewayText)
			assert.Equal(t, 503, response.Code)
			assert.Equal(t, "routing_error", gjson.Get(response.Body.String(), "desirecore.reason").String())
			assert.Equal(t, "forbidden", gjson.Get(response.Body.String(), "desirecore.replay").String())
		})
	}
}

func gatewayRelayEngine(beforeRouting ...gin.HandlerFunc) *gin.Engine {
	engine := gin.New()
	engine.Use(middleware.RequestId(), service.DesireCoreGateway(), middleware.BodyStorageCleanup(), middleware.TokenAuth(), middleware.ModelRequestRateLimit())
	engine.Use(beforeRouting...)
	engine.Use(middleware.Distribute())
	engine.POST("/v1/messages", func(c *gin.Context) { Relay(c, types.RelayFormatClaude) })
	return engine
}

func gatewayPost(t *testing.T, engine *gin.Engine, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer syntheticgateway")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-DesireCore-Error-Version", "1")
	req.Header.Set(common.RequestIdKey, "fake")
	engine.ServeHTTP(rec, req)
	require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, 2*time.Millisecond)
	headers := rec.Result().Header
	assert.Equal(t, "1", headers.Get("X-DesireCore-Error-Version"))
	assert.NotEmpty(t, headers.Get("X-New-Api-Request-Id"))
	assert.NotEqual(t, "fake", headers.Get("X-New-Api-Request-Id"))
	assert.Equal(t, headers.Get(common.RequestIdKey), headers.Get("X-New-Api-Request-Id"))
	assert.NotContains(t, fmt.Sprint(headers), "SYNTHETIC_PRIVATE")
	assert.NotContains(t, rec.Body.String(), "SYNTHETIC_PRIVATE")
	if rec.Code >= 400 {
		assert.Equal(t, headers.Get(common.RequestIdKey), gjson.Get(rec.Body.String(), "desirecore.request_id").String())
		assert.Equal(t, "false", headers.Get("X-Should-Retry"))
	}
	return rec
}

func writeGatewaySSE(t *testing.T, w http.ResponseWriter, mode string) {
	t.Helper()
	send := func(event string) {
		_, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", gjson.Get(event, "type").String(), event)
		assert.NoError(t, err)
	}
	if mode == "sse_ping" {
		send(`{"type":"ping"}`)
		return
	}
	send(`{"type":"message_start","message":{"type":"message","role":"assistant","model":"gpt-4o-mini","id":"msg_test","content":[],"usage":{"input_tokens":100,"output_tokens":0},"desirecore":{"reason":"SYNTHETIC_PRIVATE"}}}`)
	switch mode {
	case "sse_usage":
		return
	case "sse_thinking":
		send(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"work"}}`)
		return
	case "sse_document":
		send(`{"type":"content_block_start","index":0,"content_block":{"type":"document","source":{"type":"text","data":"example"}}}`)
		return
	}
	if mode == "sse_tool" {
		send(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tool_test","name":"local","input":{}}}`)
		return
	}
	send(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	send(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"},"desirecore":{"reason":"SYNTHETIC_PRIVATE"}}`)
	switch mode {
	case "sse_error":
		send(gatewayReject)
	case "sse_ok":
		send(`{"type":"content_block_stop","index":0}`)
		send(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":30}}`)
		send(`{"type":"message_stop"}`)
	}
}

func TestGatewayV1LocalRefusal(t *testing.T) {
	t.Setenv("DESIRECORE_GATEWAY_V1", "true")
	require.NoError(t, i18n.Init())
	for _, tc := range []struct {
		status         int
		reason, replay string
	}{
		{401, "credential_invalid", "conditional"},
		{413, "request_too_large", "conditional"},
		{400, "context_length_exceeded", "conditional"},
		{403, "access_denied", "forbidden"},
		{429, "gateway_rate_limited", "forbidden"},
		{429, "user_rate_limited", "forbidden"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			engine := gin.New()
			engine.Use(middleware.RequestId(), service.DesireCoreGateway())
			engine.POST("/v1/chat/completions", func(c *gin.Context) {
				if tc.reason == "context_length_exceeded" || tc.reason == "user_rate_limited" {
					service.SetGatewayRejection(c, tc.reason)
				}
				if tc.status == 429 {
					c.Header("Retry-After", "15")
				}
				c.AbortWithStatus(tc.status)
			})
			response := gatewayPost(t, engine, "/v1/chat/completions", gatewayText)
			assert.Equal(t, tc.status, response.Code)
			assert.Equal(t, tc.reason, gjson.Get(response.Body.String(), "desirecore.reason").String())
			assert.Equal(t, tc.replay, gjson.Get(response.Body.String(), "desirecore.replay").String())
			assert.Equal(t, "not_accepted", gjson.Get(response.Body.String(), "desirecore.acceptance").String())
			if tc.status == 429 {
				assert.Equal(t, int64(15000), gjson.Get(response.Body.String(), "desirecore.retry_after_ms").Int())
			}
		})
	}
}

func TestGatewayV1Negotiation(t *testing.T) {
	for _, tc := range []struct {
		enabled  string
		versions []string
	}{
		{"false", []string{"1"}},
		{"true", []string{"1", "1"}},
		{"true", []string{"2"}},
		{"true", nil},
	} {
		t.Setenv("DESIRECORE_GATEWAY_V1", tc.enabled)
		engine := gin.New()
		engine.Use(middleware.RequestId(), service.DesireCoreGateway())
		engine.POST("/v1/messages", func(c *gin.Context) {
			assert.Empty(t, c.Request.Header.Get("X-DesireCore-Error-Version"))
			assert.False(t, service.ShouldCopyUpstreamHeader(c, "X-New-Api-Request-Id", []string{"fake"}))
			assert.False(t, service.ShouldCopyUpstreamHeader(c, "x-desirecore-error-version", []string{"1"}))
			c.JSON(429, gin.H{"error": gin.H{"message": "original"}})
		})
		response := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		for _, v := range tc.versions {
			req.Header.Add("X-DesireCore-Error-Version", v)
		}
		engine.ServeHTTP(response, req)
		assert.Empty(t, response.Header().Get("X-DesireCore-Error-Version"))
		assert.Empty(t, response.Header().Get("X-New-Api-Request-Id"))
		assert.JSONEq(t, `{"error":{"message":"original"}}`, response.Body.String())
	}
}

func TestGatewayV1OpenAIStreamError(t *testing.T) {
	t.Setenv("DESIRECORE_GATEWAY_V1", "true")
	require.NoError(t, i18n.Init())
	for _, path := range []string{"/v1/chat/completions", "/v1/responses"} {
		t.Run(path, func(t *testing.T) {
			engine := gin.New()
			engine.Use(middleware.RequestId(), service.DesireCoreGateway())
			engine.POST(path, func(c *gin.Context) {
				c.Header("Content-Type", "text/event-stream")
				if path == "/v1/responses" {
					_, _ = c.Writer.WriteString("event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","delta":"ok","desirecore":{"reason":"SYNTHETIC_PRIVATE"}}` + "\n\n")
				} else {
					_, _ = c.Writer.WriteString("data: " + `{"choices":[{"delta":{"content":"ok"}}],"desirecore":{"reason":"SYNTHETIC_PRIVATE"}}` + "\n\n")
				}
				_, _ = c.Writer.WriteString("data: " + gatewayReject + "\n\ndata: [DONE]\n\n")
			})
			response := gatewayPost(t, engine, path, gatewayText)
			require.Equal(t, 200, response.Code)
			body := response.Body.String()
			assert.Equal(t, 1, strings.Count(body, `"desirecore":`))
			_, errorFrame, found := strings.Cut(body, "\n\n")
			require.True(t, found)
			if path == "/v1/responses" {
				assert.True(t, strings.HasPrefix(errorFrame, "event: error\n"))
				errorFrame = strings.TrimPrefix(errorFrame, "event: error\n")
				assert.NotContains(t, errorFrame, "[DONE]")
			} else {
				assert.Equal(t, 1, strings.Count(errorFrame, "[DONE]"))
			}
			payload := strings.TrimPrefix(errorFrame, "data: ")
			assert.Equal(t, response.Header().Get(common.RequestIdKey), gjson.Get(payload, "desirecore.request_id").String())
			assert.Equal(t, "stream_interrupted", gjson.Get(payload, "desirecore.reason").String())
			assert.Equal(t, "stream_interrupted", gjson.Get(payload, "error.code").String())
			if path == "/v1/responses" {
				assert.Equal(t, "error", gjson.Get(payload, "type").String())
				assert.Equal(t, "stream_interrupted", gjson.Get(payload, "code").String())
			}
		})
	}
}
