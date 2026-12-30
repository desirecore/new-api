package controller

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	hostdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/mimoasr"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/perf_metrics_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

func setupMiMoASRFailoverWallet(t *testing.T) *gorm.DB {
	t.Helper()
	require.NoError(t, i18n.Init())
	t.Setenv("TEST_TASK_DB_DIALECT", "sqlite")
	db := setupTaskSettlementDatabase(t)
	require.NoError(t, db.AutoMigrate(&model.Ability{}))
	t.Cleanup(func() { require.NoError(t, db.Migrator().DropTable(&model.Ability{})) })
	// Initialize quoted column names for DB-backed distribution.
	t.Setenv("LOG_SQL_DSN", "")
	oldMaster := common.IsMasterNode
	common.IsMasterNode = false
	err := model.InitLogDB()
	common.IsMasterNode = oldMaster
	require.NoError(t, err)

	oldOptions, oldUnit, oldRetries := common.OptionMap, common.QuotaPerUnit, common.RetryTimes
	oldTimeout, oldErrors := constant.StreamingTimeout, constant.ErrorLogEnabled
	oldCodes := operation_setting.AutomaticRetryStatusCodeRanges
	oldRatios := ratio_setting.ModelRatio2JSONString()
	oldGroups, err := common.Marshal(ratio_setting.GetGroupRatioCopy())
	require.NoError(t, err)
	metrics := config.GlobalConfig.Get("perf_metrics_setting").(*perf_metrics_setting.PerfMetricsSetting)
	oldMetrics := metrics.Enabled
	t.Cleanup(func() {
		common.OptionMap, common.QuotaPerUnit, common.RetryTimes = oldOptions, oldUnit, oldRetries
		constant.StreamingTimeout, constant.ErrorLogEnabled = oldTimeout, oldErrors
		operation_setting.AutomaticRetryStatusCodeRanges = oldCodes
		metrics.Enabled = oldMetrics
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(oldRatios))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(string(oldGroups)))
	})
	common.OptionMap = map[string]string{mimoasr.Option: `{"mode":"seconds","channel_ids":[70,82,83,93],"price_per_hour":0.5,"all_users":true}`}
	common.QuotaPerUnit, common.RetryTimes = 500000, 3
	constant.StreamingTimeout, constant.ErrorLogEnabled, metrics.Enabled = 30, false, false
	require.NoError(t, operation_setting.AutomaticRetryStatusCodesFromString("429"))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"mimo-v2.5-asr":2.5}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":0.9}`))

	for _, id := range []int{70, 82, 83, 93} {
		ch := model.Channel{
			Id: id, Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled,
			Name: fmt.Sprintf("speech-%d", id), Key: fmt.Sprintf("fixture-%d", id),
			BaseURL: common.GetPointer(fmt.Sprintf("https://asr-%d.example.com", id)),
			Group:   "default", Models: mimoasr.Model, AutoBan: common.GetPointer(0),
		}
		require.NoError(t, db.Create(&ch).Error)
		require.NoError(t, ch.AddAbilities(db))
	}
	if service.GetHttpClient() == nil {
		service.InitHttpClient()
	}
	return db
}

func TestMiMoASRFailoverWallet(t *testing.T) {
	db := setupMiMoASRFailoverWallet(t)
	t.Cleanup(func() {
		require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, 2*time.Millisecond)
	})
	t.Setenv("DESIRECORE_GATEWAY_V1", "true")
	t.Setenv("DESIRECORE_TEXT_FALLBACK_ROUTES", "")
	client := service.GetHttpClient()
	originalTransport := client.Transport
	t.Cleanup(func() { client.Transport = originalTransport })
	for i, tc := range []struct {
		name                     string
		stream, negotiate        bool
		attempts, status, charge int
	}{
		{"json", false, false, 2, 200, 63},
		{"stream", true, false, 4, 200, 63},
		{"exhausted", false, false, 4, 429, 0},
		{"negotiated_stream", true, true, 4, 200, 63},
		{"negotiated_exhausted", false, true, 4, 429, 0},
		{"client_json", false, false, 2, 200, 63},
		{"client_stream", true, true, 4, 200, 63},
		{"client_english", false, true, 2, 200, 63},
		{"client_override", false, true, 2, 200, 63},
		{"client_nested", false, true, 1, 429, 0},
		{"client_wrong_type", false, true, 1, 429, 0},
		{"client_unknown", false, true, 1, 429, 0},
		{"mixed_text", false, true, 1, 429, 0},
		{"tools", false, true, 1, 429, 0},
		{"outside_pilot", false, true, 1, 429, 0},
		{"unknown_429", false, true, 1, 429, 0},
		{"cancel", false, true, 1, 429, 0},
		{"pinned", false, true, 1, 429, 0},
		{"strict", false, true, 1, 429, 0},
		{"partial_stream", true, true, 1, 200, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := 1000
			if tc.name == "outside_pilot" {
				old := common.OptionMap[mimoasr.Option]
				t.Cleanup(func() { common.OptionMap[mimoasr.Option] = old })
				common.OptionMap[mimoasr.Option] = `{"mode":"seconds","channel_ids":[70,82,83,93],"price_per_hour":0.5,"pilot_user_id":999999}`
				initial = 10000000 // Ordinary token pricing, without a seconds reservation.
			}
			user := model.User{Username: fmt.Sprintf("speech%d", i), AffCode: fmt.Sprintf("s%d", i), Quota: initial, Group: "default"}
			require.NoError(t, db.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: fmt.Sprintf("speech-test-%d", i), RemainQuota: initial, Status: common.TokenStatusEnabled}
			require.NoError(t, db.Create(&token).Error)
			input := miMoASRTestRequest(tc.stream)
			if tc.name == "mixed_text" {
				parts := input.Messages[0].Content.([]any)
				input.Messages[0].Content = append(parts, map[string]any{"type": "text", "text": "extra"})
			}
			raw, err := common.Marshal(input)
			require.NoError(t, err)
			if tc.name == "tools" {
				raw = append(raw[:len(raw)-1], `,"tools":[{"type":"function","function":{"name":"lookup"}}]}`...)
			}
			const audioPath = "messages.0.content.0.input_audio.data"
			audio := gjson.GetBytes(raw, audioPath).String()
			require.NotEmpty(t, audio)
			var wantLanguage string
			if strings.HasPrefix(tc.name, "client_") {
				options := `{"language":"auto"}`
				switch tc.name {
				case "client_json":
					wantLanguage = "auto"
				case "client_stream":
					options, wantLanguage = `{"language":"zh"}`, "zh"
				case "client_english":
					options, wantLanguage = `{"language":"en"}`, "en"
				case "client_override":
					wantLanguage = "zh"
					allowed := db.Model(&model.Channel{}).Where("id IN ?", []int{70, 82, 83, 93})
					require.NoError(t, allowed.Update("param_override", `{"asr_options":{"language":"zh"}}`).Error)
					t.Cleanup(func() {
						require.NoError(t, db.Model(&model.Channel{}).Where("id IN ?", []int{70, 82, 83, 93}).Update("param_override", nil).Error)
					})
				case "client_nested":
					options = `{"language":"auto","state":{"extra":true}}`
				case "client_wrong_type":
					options = `{"language":["auto"]}`
				case "client_unknown":
					options = `{"language":"unknown-value"}`
				}
				raw = fmt.Appendf(nil, `{"model":"mimo-v2.5-asr","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"%s"}}]}],"asr_options":%s,"stream":%t}`, audio, options, tc.stream)
			}
			recorder := httptest.NewRecorder()
			ctx, engine := gin.CreateTestContext(recorder)
			t.Cleanup(func() { common.CleanupBodyStorage(ctx) })
			requestCtx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			attempted := make(map[string]bool)
			client.Transport = dcJevTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				assert.Empty(t, r.Header.Get("X-DesireCore-Error-Version"))
				id := common.GetContextKeyInt(ctx, constant.ContextKeyChannelId)
				assert.Contains(t, []int{70, 82, 83, 93}, id)
				assert.Equal(t, fmt.Sprintf("asr-%d.example.com", id), r.URL.Host)
				assert.Equal(t, fmt.Sprintf("Bearer fixture-%d", id), r.Header.Get("Authorization"))
				payload, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.True(t, audio == gjson.GetBytes(payload, audioPath).String(), "every attempt must relay the original clip")
				if wantLanguage != "" {
					assert.JSONEq(t, fmt.Sprintf(`{"language":%q}`, wantLanguage), gjson.GetBytes(payload, "asr_options").Raw)
				} else {
					assert.False(t, gjson.GetBytes(payload, "asr_options").Exists())
				}
				assert.False(t, attempted[r.Host], "a failed channel must not be retried")
				attempted[r.Host] = true
				// The one-second clip reserves two seconds once, even on the fourth attempt.
				var reserved model.User
				assert.NoError(t, db.First(&reserved, user.Id).Error)
				if tc.name != "outside_pilot" {
					assert.Equal(t, initial-125, reserved.Quota)
				}
				status, media, body := 429, "application/json", `{"error":{"message":"quota exhausted","type":"rate_limit_error"}}`
				switch tc.name {
				case "unknown_429":
					body = `{"error":{"message":"unconfirmed","type":"server_error"}}`
				case "cancel":
					cancel()
				}
				if tc.name == "json" && len(attempted) == 1 {
					media = "text/event-stream"
				}
				if len(attempted) == tc.attempts && tc.status == http.StatusOK {
					status = http.StatusOK
					body = `{"model":"mimo-v2.5-asr","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"seconds":1,"prompt_tokens":50,"completion_tokens":2,"total_tokens":52}}`
					if tc.stream {
						media = "text/event-stream"
						body = "data: " + strings.Replace(body, `"message"`, `"delta"`, 1) + "\n\ndata: [DONE]\n\n"
						if tc.name == "partial_stream" {
							body = "data: " + `{"model":"mimo-v2.5-asr","choices":[{"delta":{"content":"partial"}}]}` + "\n\n"
						}
					}
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})
			ctx.Request = httptest.NewRequestWithContext(requestCtx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
			ctx.Request.Header.Set("Content-Type", "application/json")
			if tc.negotiate {
				ctx.Request.Header.Set("X-DesireCore-Error-Version", "1")
			}
			if tc.name == "outside_pilot" {
				ctx.Request.Header.Set("X-MiMo-ASR-Charge", "true")
				ctx.Request.Header.Set("X-DesireCore-ASR", "1")
			}
			engine.POST(ctx.Request.URL.Path, service.DesireCoreGateway(), func(ctx *gin.Context) {
				common.SetContextKey(ctx, constant.ContextKeyUserId, user.Id)
				common.SetContextKey(ctx, constant.ContextKeyUserGroup, user.Group)
				common.SetContextKey(ctx, constant.ContextKeyUsingGroup, user.Group)
				common.SetContextKey(ctx, constant.ContextKeyTokenGroup, user.Group)
				common.SetContextKey(ctx, constant.ContextKeyUserQuota, user.Quota)
				common.SetContextKey(ctx, constant.ContextKeyUserSetting, dto.UserSetting{BillingPreference: "wallet_only", QuotaWarningEnabled: new(false)})
				common.SetContextKey(ctx, constant.ContextKeyTokenId, token.Id)
				common.SetContextKey(ctx, constant.ContextKeyTokenKey, token.Key)
				switch tc.name {
				case "pinned":
					service.GetChannelConstraints(ctx).AddPin(hostdto.ChannelPin{ChannelId: 70, Source: hostdto.PinSourceToken, RetryMode: hostdto.PinRetrySingleAttempt})
				case "strict":
					service.RequestPolicy(ctx).SessionMode = "strict"
				}
			}, middleware.Distribute(), func(ctx *gin.Context) { Relay(ctx, types.RelayFormatOpenAI) })
			engine.HandleContext(ctx)
			require.False(t, ctx.IsAborted(), recorder.Body.String())
			require.Equal(t, tc.status, recorder.Code, recorder.Body.String())
			assert.Len(t, attempted, tc.attempts)
			if tc.negotiate {
				assert.Equal(t, "1", recorder.Header().Get("X-DesireCore-Error-Version"))
				assert.NotContains(t, recorder.Body.String(), "quota exhausted")
				if tc.status == 429 {
					assert.Equal(t, "forbidden", gjson.GetBytes(recorder.Body.Bytes(), "desirecore.replay").String())
				}
			}
			switch tc.name {
			case "negotiated_exhausted":
				assert.Equal(t, "exhausted", gjson.GetBytes(recorder.Body.Bytes(), "desirecore.fallback").String())
			case "client_nested", "client_wrong_type", "client_unknown", "mixed_text", "tools", "outside_pilot", "unknown_429":
				assert.Equal(t, "unknown", gjson.GetBytes(recorder.Body.Bytes(), "desirecore.acceptance").String())
			case "partial_stream":
				assert.Contains(t, recorder.Body.String(), "partial")
				assert.Contains(t, recorder.Body.String(), "stream_interrupted")
			}
			require.EventuallyWithT(t, func(check *assert.CollectT) {
				var wallet model.User
				var updated model.Token
				assert.NoError(check, db.First(&wallet, user.Id).Error)
				assert.NoError(check, db.First(&updated, token.Id).Error)
				assert.Equal(check, initial-tc.charge, wallet.Quota)
				assert.Equal(check, tc.charge, wallet.UsedQuota)
				assert.Equal(check, initial-tc.charge, updated.RemainQuota)
				assert.Equal(check, tc.charge, updated.UsedQuota)
			}, 2*time.Second, 10*time.Millisecond)
			var logs []model.Log
			require.NoError(t, db.Where("user_id = ? AND type = ?", user.Id, model.LogTypeConsume).Find(&logs).Error)
			if tc.charge == 0 {
				assert.Empty(t, logs)
				return
			}
			require.Len(t, logs, 1)
			assert.Equal(t, common.GetContextKeyInt(ctx, constant.ContextKeyChannelId), logs[0].ChannelId)
			assert.Equal(t, tc.charge, logs[0].Quota)
			assert.Equal(t, tc.stream, logs[0].IsStream)
			assert.Contains(t, logs[0].Other, `"asr_duration_seconds":1`)
			assert.Contains(t, logs[0].Other, `"wallet_quota_deducted":63`)
		})
	}
}
