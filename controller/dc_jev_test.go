package controller

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/perf_metrics_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

const dcJevRequest = `{
 "model":"dc-jev",
 "state":{"tool":"write_file","args":{"path":"report.md"},"session":{"approval":"ask","history":["read_file"]}},
 "questions":{
  "decision":{"type":"choice","instructions":"Does this action need approval?","criteria":{"ask":"Ask the user","allow":"Proceed"}},
  "risk":{"type":"score","instructions":"Rate the risk","criteria":["low","high"]},
  "writes":{"type":"noul","instructions":"Will this change a file?"}
 }
}`

const dcJevLowConfidence = `{
 "model":"upstream-model","errorCode":0,
 "answers":{
  "decision":{"type":"choice","choice":"ask","confidence":0.51,"probabilities":{"ask":0.51,"allow":0.49}},
  "risk":{"type":"score","score":0.28,"confidence":0.72,"probabilities":{"0":0.72,"1":0.28},"legend":{"0":"low","1":"high"}},
  "writes":{"type":"noul","noul":0.93}
 },
 "usage":{"input_tokens":1000,"output_tokens":10}
}`

// Another installed plugin owns the old model names on the same path.
const dcJevLegacyPlugin = `
export const meta = {apiVersion:1,key:"legacy-fixture",name:"Legacy",version:"1.0.0",author:{name:"Test"},
 models:["jev-preview","Kev-4b"],fetchMode:"per_task",
 routes:[{method:"POST",path:"/v1/systemone",type:"submit",decode:"submit",render:"result",models:["jev-preview","Kev-4b"]}]};
export const native = {
 submit(ctx){return {kind:"submit",model:ctx.body.value.model,requestBody:ctx.body.value};},
 result(ctx,task){return task.data;}
};
export function buildSubmitRequest(){throw new Error("legacy route");}
export function parseSubmitResponse(){return {};}
export function buildQueryRequest(){return {};}
export function parseTaskResult(){return {};}
`

var dcJevExpected = []struct {
	url, model, field string
	price             float64
}{
	{"https://api.siliconflow.cn/v1/systemone", "Kev-4b", "free_input", 0},
	{"https://ark.cn-beijing.volces.com/api/v1/systemone", "doubao-seed-2-1-lite-260915", "ark_input", 0.11939586},
	{"https://maas-api.antdigital.com/v1/systemone", "lingdt-decision-1.1-27b", "ant_input", 0.05969793},
	{"https://g.desirecore.cc/typesafe/v1/systemone", "jev-preview", "jev_input", 0.3066},
}

func setupDCJev(t *testing.T) *gorm.DB {
	t.Helper()
	previousMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(previousMode) })
	require.NoError(t, i18n.Init())
	t.Setenv("TEST_TASK_DB_DIALECT", "sqlite")
	db := setupTaskSettlementDatabase(t)
	require.NoError(t, db.AutoMigrate(&model.Ability{}))
	t.Cleanup(func() { require.NoError(t, db.Migrator().DropTable(&model.Ability{})) })
	// Initialize the quoted group column for DB-backed channel selection.
	t.Setenv("LOG_SQL_DSN", "")
	previousMaster := common.IsMasterNode
	common.IsMasterNode = false
	err := model.InitLogDB()
	common.IsMasterNode = previousMaster
	require.NoError(t, err)

	var deployment struct {
		Model, Plugin, Expression string
		Retries                   int
		Channels                  []model.Channel
	}
	raw, err := os.ReadFile("../plugins/optional/dcjev/deployment.json")
	require.NoError(t, err)
	require.NoError(t, common.Unmarshal(raw, &deployment))
	require.Equal(t, "dc-jev", deployment.Model)
	require.Equal(t, "dcjev", deployment.Plugin)
	require.Equal(t, 3, deployment.Retries)
	require.Len(t, deployment.Channels, len(dcJevExpected))
	retries, logs := common.RetryTimes, constant.ErrorLogEnabled
	common.RetryTimes, constant.ErrorLogEnabled = deployment.Retries, false
	t.Cleanup(func() { common.RetryTimes, constant.ErrorLogEnabled = retries, logs })
	withTieredBillingConfig(t, map[string]string{deployment.Model: "tiered_expr"}, map[string]string{deployment.Model: deployment.Expression})
	source, err := os.ReadFile("../plugins/optional/dcjev/plugin.js")
	require.NoError(t, err)
	for _, src := range []string{string(source), dcJevLegacyPlugin} {
		plugin, err := pluginruntime.DefaultRegistry.Register(src, pluginruntime.Options{})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pluginruntime.DefaultRegistry.Unregister(plugin.Meta.Key) })
	}

	if service.GetHttpClient() == nil {
		service.InitHttpClient()
	}
	for i, ch := range deployment.Channels {
		require.Equal(t, int64(40-10*i), ch.GetPriority())
		require.NotNil(t, ch.AutoBan)
		require.Zero(t, *ch.AutoBan)
		require.Empty(t, ch.GetModelMapping())
		ch.Name, ch.Key = dcJevExpected[i].model, fmt.Sprintf("fixture-%d", i)
		ch.Status, ch.Models, ch.Group = common.ChannelStatusEnabled, deployment.Model, "default"
		if dcJevExpected[i].field == "jev_input" {
			require.Equal(t, constant.ChannelTypeNewAPI, ch.Type)
			ch.SetSetting(dto.ChannelSettings{TaskExtendPluginKeys: []string{deployment.Plugin}})
		} else {
			require.Equal(t, constant.ChannelTypeTaskPlugin, ch.Type)
			ch.SetSetting(dto.ChannelSettings{TaskPluginKey: deployment.Plugin})
		}
		configured, err := service.GetHttpClientWithProxySettings("", ch.GetSetting())
		require.NoError(t, err)
		require.Same(t, service.GetHttpClient(), configured)
		require.NoError(t, db.Create(&ch).Error)
		require.NoError(t, ch.AddAbilities(db))
	}
	return db
}

func dcJevContext(t *testing.T, recorder *httptest.ResponseRecorder, user model.User, body string) *gin.Context {
	t.Helper()
	generation := pluginruntime.DefaultRegistry.Generation()
	routes := generation.LookupDeclaredRoutes(http.MethodPost, "/v1/systemone")
	require.Len(t, routes, 2)
	c, _ := gin.CreateTestContext(recorder)
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/systemone", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{
		Generation: generation, Plugin: routes[0].Plugin, Route: routes[0].Route, Candidates: routes,
	})
	common.SetContextKey(c, constant.ContextKeyUserId, user.Id)
	common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(c, constant.ContextKeyTokenGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUserQuota, user.Quota)
	common.SetContextKey(c, constant.ContextKeyUserSetting, dto.UserSetting{BillingPreference: "wallet_only"})
	middleware.PrepareTaskPluginRoute()(c)
	return c
}

type dcJevTransport func(*http.Request) (*http.Response, error)

func (f dcJevTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func mockDCJevRequests(t *testing.T, statuses []int) {
	t.Helper()
	client := service.GetHttpClient()
	original := client.Transport
	calls := 0
	t.Cleanup(func() {
		client.Transport = original
		assert.Equal(t, len(statuses), calls)
	})
	client.Transport = dcJevTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		step := calls
		calls++
		if step >= len(statuses) {
			return nil, fmt.Errorf("unexpected request %d", step+1)
		}
		up := dcJevExpected[step]
		assert.Equal(t, http.MethodPost, req.Method)
		assert.Equal(t, up.url, req.URL.String())
		assert.Equal(t, fmt.Sprintf("Bearer fixture-%d", step), req.Header.Get("Authorization"))
		assert.Equal(t, up.field == "ark_input", req.Header.Get("ark-beta-systemone-api") == "true")
		body, err := io.ReadAll(req.Body)
		assert.NoError(t, err)
		assert.JSONEq(t, strings.Replace(dcJevRequest, "dc-jev", up.model, 1), string(body))
		code := statuses[step]
		payload := `{"error":{"message":"upstream unavailable"}}`
		if code == http.StatusOK {
			payload = strings.Replace(dcJevLowConfidence, "upstream-model", up.model, 1)
			if step < len(statuses)-1 {
				if up.field == "ant_input" {
					// A nonzero errorCode must invalidate even a structurally complete answer.
					payload = strings.Replace(payload, `"errorCode":0`, `"errorCode":40001`, 1)
				} else if up.field == "ark_input" {
					payload = strings.Replace(payload, `"ask":0.51,"allow":0.49`, `"ask":1`, 1)
				} else {
					payload = `{"answers":{},"usage":{"input_tokens":1000,"output_tokens":1}}`
				}
			}
		}
		return &http.Response{
			StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(payload)), Request: req,
		}, nil
	})
}

func TestDCJevNativeFailover(t *testing.T) {
	db := setupDCJev(t)
	// Relay emits process-wide hot buckets that outlive the test database.
	metrics := config.GlobalConfig.Get("perf_metrics_setting").(*perf_metrics_setting.PerfMetricsSetting)
	enabled := metrics.Enabled
	t.Cleanup(func() { metrics.Enabled = enabled })
	metrics.Enabled = false
	for _, original := range []string{"jev-preview", "Kev-4b"} {
		t.Run("legacy_"+original, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c := dcJevContext(t, recorder, model.User{Id: 7}, strings.Replace(dcJevRequest, "dc-jev", original, 1))
			require.False(t, c.IsAborted(), recorder.Body.String())
			assert.Equal(t, "legacy-fixture", c.GetString("expected_task_plugin_key"))
			assert.Equal(t, original, c.GetString("resolved_task_model"))
			assert.Len(t, c.MustGet(pluginruntime.ContextKeyPinnedRoute).(pluginruntime.PinnedRoute).Candidates, 1)
		})
	}
	t.Run("invalid_request", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c := dcJevContext(t, recorder, model.User{Id: 7}, `{"model":"dc-jev","state":"x","questions":{}}`)
		assert.True(t, c.IsAborted())
		assert.Equal(t, http.StatusBadRequest, recorder.Code)
	})
	for i, tc := range []struct {
		name              string
		statuses          []int
		expected, initial int
	}{
		{"multi_question_free_low_confidence", []int{200}, 200, 1},
		{"doubao", []int{429, 200}, 200, 1_000_000},
		{"incomplete_answer", []int{200, 200}, 200, 1_000_000},
		{"missing_option_to_ant", []int{429, 200, 200}, 200, 1_000_000},
		{"ant", []int{429, 503, 200}, 200, 1_000_000},
		{"jev", []int{503, 429, 503, 200}, 200, 1_000_000},
		{"ant_business_error_to_jev", []int{429, 503, 200, 200}, 200, 1_000_000},
		{"bad_request", []int{400}, 400, 1_000_000},
		{"timeout", []int{504}, 504, 1_000_000},
		{"paid_timeout", []int{429, 504}, 504, 1_000_000},
		{"exhausted", []int{429, 503, 429, 503}, 503, 1_000_000},
		{"insufficient_balance", []int{429}, 403, 1},
		{"empty_wallet", nil, 403, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockDCJevRequests(t, tc.statuses)
			const tokenBalance = 1_000_000
			user := model.User{Username: fmt.Sprintf("dcjev%d", i), AffCode: fmt.Sprintf("j%d", i), Quota: tc.initial, Group: "default"}
			require.NoError(t, db.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: fmt.Sprintf("local-dcjev-%d", i), RemainQuota: tokenBalance, Status: common.TokenStatusEnabled}
			require.NoError(t, db.Create(&token).Error)
			recorder := httptest.NewRecorder()
			c := dcJevContext(t, recorder, user, dcJevRequest)
			require.False(t, c.IsAborted(), recorder.Body.String())
			require.Equal(t, "dcjev", c.GetString("expected_task_plugin_key"))
			common.SetContextKey(c, constant.ContextKeyTokenId, token.Id)
			common.SetContextKey(c, constant.ContextKeyTokenKey, token.Key)
			middleware.Distribute()(c)
			require.False(t, c.IsAborted(), recorder.Body.String())
			RelayTask(c)
			require.Equal(t, tc.expected, recorder.Code, recorder.Body.String())
			want := 0
			if recorder.Code == http.StatusOK {
				response := gjson.Parse(recorder.Body.String())
				assert.Equal(t, "dc-jev", response.Get("model").String())
				assert.JSONEq(t, gjson.Get(dcJevLowConfidence, "answers").Raw, response.Get("answers").Raw)
				assert.JSONEq(t, gjson.Get(dcJevLowConfidence, "usage").Raw, response.Get("usage").Raw)
				up := dcJevExpected[len(tc.statuses)-1]
				want = common.QuotaRound(1000 * up.price * common.QuotaPerUnit / 1_000_000)
				var stored model.Task
				require.NoError(t, db.Where("user_id = ?", user.Id).First(&stored).Error)
				assert.Equal(t, want, stored.Quota)
				require.NotNil(t, stored.PrivateData.BillingContext)
				require.NotNil(t, stored.PrivateData.BillingContext.TieredSnapshot)
				expectedFacts := map[string]any{"free_input": 0.0, "ark_input": 0.0, "ant_input": 0.0, "jev_input": 0.0}
				expectedFacts[up.field] = 1000.0
				assert.Equal(t, expectedFacts, stored.PrivateData.BillingContext.TieredSnapshot.UsageFacts)
			}
			// The billing session refunds both the wallet and token asynchronously on failure.
			require.EventuallyWithT(t, func(check *assert.CollectT) {
				var updated model.User
				var credential model.Token
				assert.NoError(check, db.First(&updated, user.Id).Error)
				assert.NoError(check, db.First(&credential, token.Id).Error)
				assert.Equal(check, tc.initial-want, updated.Quota)
				assert.Equal(check, want, updated.UsedQuota)
				assert.Equal(check, tokenBalance-want, credential.RemainQuota)
			}, 2*time.Second, 10*time.Millisecond)
		})
	}
}
