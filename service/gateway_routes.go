package service

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type gatewayRouteKey struct {
	Group string `json:"group"`
	Model string `json:"model"`
	Path  string `json:"path"`
}

type gatewayChannel struct {
	ID        int    `json:"id"`
	Domain    string `json:"domain"`
	Reject429 bool   `json:"reject_429"`
	Tools     *bool  `json:"tools"`
}

// The operator attests that these routes offer the same model version,
// protocol, context window and features for plain text. Domain is shared
// by all channels backed by the same credential, quota pool or failure source.
type gatewayRoute struct {
	gatewayRouteKey
	Channels []gatewayChannel `json:"channels"`
	mu       sync.Mutex
	until    map[string]time.Time
}

func loadGatewayRoutes() map[gatewayRouteKey]*gatewayRoute {
	raw := os.Getenv("DESIRECORE_TEXT_FALLBACK_ROUTES")
	if raw == "" {
		return nil
	}
	var routes []*gatewayRoute
	index := make(map[gatewayRouteKey]*gatewayRoute)
	if common.UnmarshalJsonStr(raw, &routes) != nil {
		common.SysError(common.LogText("Invalid DESIRECORE_TEXT_FALLBACK_ROUTES JSON, fallback disabled"))
		return nil
	}
	for _, route := range routes {
		if route == nil || route.Group == "" || route.Group == "auto" || route.Model == "" ||
			!isGatewayTextPath(route.Path) || index[route.gatewayRouteKey] != nil || len(route.Channels) == 0 {
			common.SysError(common.LogText("Invalid or duplicate text route, fallback disabled"))
			return nil
		}
		seen := map[int]bool{}
		for _, ch := range route.Channels {
			if ch.ID <= 0 || strings.TrimSpace(ch.Domain) == "" || ch.Domain != strings.TrimSpace(ch.Domain) || seen[ch.ID] {
				common.SysError(common.LogText("Invalid or duplicate text route channel, fallback disabled"))
				return nil
			}
			seen[ch.ID] = true
		}
		route.until = make(map[string]time.Time)
		index[route.gatewayRouteKey] = route
	}
	return index
}

func (r *gatewayRoute) channel(id int) gatewayChannel {
	if r != nil {
		for _, ch := range r.Channels {
			if ch.ID == id {
				return ch
			}
		}
	}
	return gatewayChannel{}
}

func (r *gatewayRoute) available(now time.Time, tools bool) (ids []int, cooling int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ch := range r.Channels {
		if tools && (ch.Tools == nil || !*ch.Tools) {
			continue
		}
		if now.Before(r.until[ch.Domain]) {
			cooling++
			continue
		}
		ids = append(ids, ch.ID)
	}
	return
}

// Replay only an ordinary text turn. A new request field is not implicitly
// safe: tool definitions, media, thinking history and stored Responses state
// all need their own acceptance and accounting contract.
func gatewayTextRequest(c *gin.Context, modelName string) (plain, tools bool) {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return false, false
	}
	if storage.Size() > 1<<20 {
		fields, err := common.ReadBodyJSONFields(storage, "tools", "functions", "tool_choice", "function_call")
		if err == nil {
			for _, field := range fields {
				if field.Exists() {
					return false, true
				}
			}
		}
		return false, false
	}
	data, err := storage.Bytes()
	if err != nil || !gjson.ValidBytes(data) {
		return false, true
	}
	body := gatewayObject(gjson.ParseBytes(data))
	if body["model"].String() != modelName {
		return false, true
	}
	messagesAPI := c.Request.URL.Path == "/v1/messages"
	plain = c.Request.URL.Path != "/v1/responses" || body["store"].Type == gjson.False
	for k, v := range body {
		switch k {
		case "model", "stream", "max_tokens", "max_completion_tokens", "max_output_tokens", "temperature", "top_p", "top_k", "stop", "stop_sequences", "stream_options":
		case "instructions", "system":
			if !textOnly(v, messagesAPI && k == "system") {
				plain = false
			}
		case "messages", "input":
			if k == "input" && v.Type == gjson.String {
				continue
			}
			if !v.IsArray() || len(v.Array()) == 0 {
				plain = false
			}
			for _, msg := range v.Array() {
				role := msg.Get("role").String()
				if role == "tool" || msg.Get("tool_calls").Exists() || msg.Get("function_call").Exists() {
					tools = true
				}
				if (role != "user" && role != "assistant" && role != "system" && role != "developer") ||
					len(gatewayObject(msg)) != 2 || !textOnly(msg.Get("content"), messagesAPI && k == "messages") {
					plain = false
				}
				for _, block := range msg.Get("content").Array() {
					if strings.Contains(block.Get("type").String(), "tool") {
						tools = true
					}
				}
			}
		case "tools", "functions", "tool_choice", "function_call", "parallel_tool_calls":
			tools, plain = true, false
		case "store":
			if v.Type != gjson.False {
				plain = false
			}
		default:
			plain = false
		}
	}
	return plain && !tools && (body["messages"].Exists() || body["input"].Exists()), tools
}

// A duplicate field can be interpreted differently by the SDK and relay.
// Do not allow ambiguous objects into the replayable subset.
func gatewayObject(obj gjson.Result) map[string]gjson.Result {
	if !obj.IsObject() {
		return nil
	}
	fields := make(map[string]gjson.Result)
	obj.ForEach(func(key, value gjson.Result) bool {
		if _, seen := fields[key.String()]; seen {
			fields = nil
			return false
		}
		fields[key.String()] = value
		return true
	})
	return fields
}

// IsGatewayMessagesPing recognizes only a native bare heartbeat. Unknown
// events or extra fields can contain billable output, tools or usage.
func IsGatewayMessagesPing(data string) bool {
	event := gatewayObject(gjson.Parse(data))
	return len(event) == 1 && event["type"].String() == "ping"
}

func textOnly(content gjson.Result, allowCacheHint bool) bool {
	if content.Type == gjson.String {
		return true
	}
	if !content.IsArray() {
		return false
	}
	for _, block := range content.Array() {
		fields := gatewayObject(block)
		kind := fields["type"].String()
		if (kind != "text" && kind != "input_text" && kind != "output_text") || fields["text"].Type != gjson.String {
			return false
		}
		if len(fields) == 2 {
			continue
		}
		// Messages clients attach a temporary prompt cache hint to text.
		// No stored conversation, tool, or extra block fields are permitted.
		if !allowCacheHint || kind != "text" || len(fields) != 3 {
			return false
		}
		hint := gatewayObject(fields["cache_control"])
		if hint["type"].String() != "ephemeral" {
			return false
		}
		if len(hint) != 1 && (len(hint) != 2 || (hint["ttl"].String() != "5m" && hint["ttl"].String() != "1h")) {
			return false
		}
	}
	return true
}

func prepareGatewayRoute(c *gin.Context, group, name string) {
	g := gateway(c)
	if g == nil {
		return
	}
	g.route = g.routes[gatewayRouteKey{Group: group, Model: name, Path: c.Request.URL.Path}]
	if g.route == nil {
		return
	}
	var tools bool
	g.plainText, tools = gatewayTextRequest(c, name)
	if !g.plainText && !tools {
		g.route = nil
		return
	}
	ids, cooling := g.route.available(time.Now(), tools)
	g.cooling = cooling > 0
	GetChannelConstraints(c).AddFilter(dto.ChannelFilter{Kind: dto.FilterGatewayRoute, ChannelIDs: ids})
	logger.LogInfo(c, common.LogText("gateway v1 route configured=%d eligible=%d cooling=%d incompatible=%d", len(g.route.Channels), len(ids), cooling, len(g.route.Channels)-len(ids)-cooling))
}

func GatewayRouteError(c *gin.Context, issue *ChannelSelectError) {
	g := gateway(c)
	if g == nil {
		return
	}
	_, pinned, _ := GetChannelConstraints(c).ResolvedPin()
	switch {
	case pinned, issue.Message == "strict_session_binding_unavailable":
		g.failure.Reason = "session_route_unavailable"
	case issue.MessageID == i18n.MsgDistributorGetChannelFailed:
		g.failure.Reason = "routing_error"
	case issue.StatusCode == http.StatusNotFound:
		g.failure.Reason = "model_not_found"
	case issue.FilterKind != "":
		g.failure.Reason = "route_incompatible"
	case g.failure.Reason == "":
		g.failure.Reason = "route_unavailable"
	}
	logger.LogWarn(c, common.LogText("gateway v1 no channel reason=%s filter=%s", g.failure.Reason, string(issue.FilterKind)))
}

const gatewayStartBudget = 8 * time.Second
const gatewayCooldown = 15 * time.Second

// GatewayHTTP observes the transport that actually sent the request. A
// dial failure alone is insufficient if a reused connection had already
// carried a request before the transport tried dialing a new connection.
func GatewayHTTP(c *gin.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	g := gateway(c)
	if g == nil {
		if c != nil && c.Request != nil && isGatewayTextPath(c.Request.URL.Path) {
			stripGatewayHeaders(req.Header)
		}
		return client.Do(req)
	}
	stripGatewayHeaders(req.Header)
	if err := c.Request.Context().Err(); err != nil {
		return nil, err
	}
	// Every extra send consumes one channel-specific decision. The separate
	// metered speech policy controls its own channel pool and attempt budget.
	textBudgetExceeded := g.asrMeter == nil && (g.outbound != 1 || time.Since(g.started) >= gatewayStartBudget)
	if g.outbound > 0 && (textBudgetExceeded || g.nextID == 0 || g.nextID != c.GetInt("channel_id") ||
		c.Writer.Written() || g.writer.failed) {
		return nil, errors.New("gateway attempt budget exhausted")
	}
	g.nextID = 0
	// Keep idempotency metadata but don't offer the transport a way to
	// reconstruct a POST after the payload may already have been sent.
	req.GetBody = nil
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
	req = req.WithContext(httptrace.WithClientTrace(c.Request.Context(), trace))
	g.outbound++
	g.upstreamStatus, g.noConnection = 0, false
	g.failure.Reason, g.failure.Acceptance, g.failure.Outcome = "", "unknown", "unknown"
	g.failure.RetryAfterMS = 0
	if g.outbound > 1 {
		g.failure.Fallback = "attempted"
	}
	resp, err := client.Do(req)
	if err != nil {
		var op *net.OpError
		g.noConnection = !connected.Load() && errors.As(err, &op) && op.Op == "dial" && !op.Timeout()
	} else if resp != nil {
		g.upstreamStatus = resp.StatusCode
	}
	return resp, err
}

func (g *gatewayRequest) retryDecision(err *types.NewAPIError, base PolicyDecision, left int) PolicyDecision {
	g.classify(err)
	stop := PolicyDecision{Action: "stop", Reason: "unsafe_replay", Source: "desirecore"}
	if g.outbound >= 2 {
		g.failure.Fallback = "exhausted"
	}
	if g.outbound == 0 || g.failure.Acceptance != "not_accepted" ||
		g.c.Request.Context().Err() != nil || g.c.Writer.Written() || g.writer.failed ||
		RequestPolicy(g.c).SessionMode == "strict" || model_setting.GetGlobalSettings().PassThroughRequestEnabled {
		return stop
	}
	if _, pinned, _ := GetChannelConstraints(g.c).ResolvedPin(); pinned {
		return stop
	}
	if g.asrMeter != nil {
		if left > 0 && base.Action == "retry" {
			return base
		}
		return stop
	}
	if g.route == nil || !g.plainText {
		return stop
	}
	first := g.route.channel(g.c.GetInt("channel_id"))
	if first.ID == 0 || (!g.noConnection && g.upstreamStatus != http.StatusTooManyRequests) {
		return stop
	}
	now := time.Now()
	g.route.mu.Lock()
	g.route.until[first.Domain] = now.Add(gatewayCooldown)
	g.route.mu.Unlock()
	g.failure.Fallback = "exhausted"
	if base.Action != "retry" || left <= 0 || g.outbound != 1 || now.Sub(g.started) >= gatewayStartBudget {
		return stop
	}
	next, lookupErr := g.selectBackup(first, now)
	if lookupErr != nil {
		stop.Reason = "backup_lookup_failed"
		return stop
	}
	if next == nil {
		stop.Reason = "no_independent_backup"
		return stop
	}
	g.nextID = next.Id
	return PolicyDecision{Action: "retry", Reason: "confirmed_not_accepted", Source: "desirecore"}
}

func (g *gatewayRequest) selectBackup(first gatewayChannel, now time.Time) (*model.Channel, error) {
	origin, err := model.CacheGetChannel(first.ID)
	if err != nil {
		return nil, err
	}
	if !g.compatible(origin) || origin.Key != common.GetContextKeyString(g.c, constant.ContextKeyChannelKey) ||
		origin.Type != g.c.GetInt("channel_type") || origin.GetBaseURL() != common.GetContextKeyString(g.c, constant.ContextKeyChannelBaseUrl) ||
		origin.GetModelMapping() != common.GetContextKeyString(g.c, constant.ContextKeyChannelModelMapping) {
		return nil, nil
	}
	ids, _ := g.route.available(now, false)
	var allowed []int
	for _, id := range ids {
		if id == first.ID || g.route.channel(id).Domain == first.Domain {
			continue
		}
		candidate, err := model.CacheGetChannel(id)
		if err != nil {
			return nil, err
		}
		if !g.independent(candidate) {
			continue
		}
		allowed = append(allowed, id)
	}
	if len(allowed) == 0 {
		return nil, nil
	}
	filters := slices.Clone(GetChannelConstraints(g.c).Filters)
	filters = append(filters, dto.ChannelFilter{Kind: dto.FilterGatewayRoute, ChannelIDs: allowed})
	ch, err := model.GetRandomSatisfiedChannel(g.route.Group, g.route.Model, 0, filters)
	if err != nil || ch == nil {
		return nil, err
	}
	if !slices.Contains(allowed, ch.Id) || !g.independent(ch) {
		return nil, nil
	}
	return ch, nil
}

func (g *gatewayRequest) independent(ch *model.Channel) bool {
	if !g.compatible(ch) || ch.Key == common.GetContextKeyString(g.c, constant.ContextKeyChannelKey) ||
		ch.GetBaseURL() == common.GetContextKeyString(g.c, constant.ContextKeyChannelBaseUrl) ||
		ch.Type != g.c.GetInt("channel_type") {
		return false
	}
	source := g.route.channel(g.c.GetInt("channel_id"))
	backup := g.route.channel(ch.Id)
	if source.ID == 0 || backup.ID == 0 || source.Domain == backup.Domain {
		return false
	}
	a := ResolveModelTopologyMapping(g.route.Model, common.GetContextKeyString(g.c, constant.ContextKeyChannelModelMapping))
	b := ResolveModelTopologyMapping(g.route.Model, ch.GetModelMapping())
	return (a.Status == "unchanged" || a.Status == "mapped") && b.Status == a.Status && slices.Equal(a.Names, b.Names)
}

func (g *gatewayRequest) compatible(ch *model.Channel) bool {
	if ch == nil || ch.Status != common.ChannelStatusEnabled || ch.ChannelInfo.IsMultiKey || ch.Key == "" ||
		!slices.Contains(ch.GetGroups(), g.route.Group) || !slices.Contains(ch.GetModels(), g.route.Model) {
		return false
	}
	switch ch.Type {
	case constant.ChannelTypeAnthropic, constant.ChannelTypeOpenAI, constant.ChannelTypeAli:
	default:
		return false
	}
	// Selection is read-only. The ordinary GetSetting repair path writes
	// malformed settings back to storage and is inappropriate for a probe.
	var settings kitdto.ChannelSettings
	if ch.Setting != nil && *ch.Setting != "" && common.UnmarshalJsonStr(*ch.Setting, &settings) != nil {
		return false
	}
	for _, raw := range []*string{ch.ParamOverride, ch.HeaderOverride} {
		if raw != nil && *raw != "" {
			var overrides map[string]any
			if common.UnmarshalJsonStr(*raw, &overrides) != nil || len(overrides) != 0 {
				return false
			}
		}
	}
	return settings.Proxy == "" && !settings.TLSInsecureSkipVerify && !settings.PassThroughBodyEnabled && len(settings.RequestPlugins) == 0 &&
		!settings.ThinkingToContent && !settings.SystemPromptOverride && settings.SystemPrompt == "" && settings.TaskPluginKey == "" &&
		(ch.OpenAIOrganization == nil || *ch.OpenAIOrganization == "")
}
