package service

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/pkg/mimoasr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

const (
	gatewayContextKey      = "desirecore_gateway_v1"
	gatewayVersionHeader   = "X-DesireCore-Error-Version"
	gatewayRequestIDHeader = "X-New-Api-Request-Id"
)

type gatewayFailure struct {
	Version      int    `json:"version"`
	Reason       string `json:"reason"`
	Acceptance   string `json:"acceptance"`
	Fallback     string `json:"fallback"`
	Replay       string `json:"replay"`
	Outcome      string `json:"outcome"`
	RequestID    string `json:"request_id"`
	RetryAfterMS int64  `json:"retry_after_ms,omitempty"`
}

// A negotiated request starts before authentication. Only the gateway can
// promote an attempt from unknown to a confirmed refusal. A second attempt
// is possible only after the first has a confirmed refusal.
type gatewayRequest struct {
	c              *gin.Context
	routes         map[gatewayRouteKey]*gatewayRoute
	route          *gatewayRoute
	started        time.Time
	failure        gatewayFailure
	writer         *gatewayWriter
	outbound       int
	upstreamStatus int
	noConnection   bool
	taskSubmission bool
	plainText      bool
	asrMeter       *mimoasr.Meter
	cooling        bool
	nextID         int
}

func gateway(c *gin.Context) *gatewayRequest {
	if c == nil {
		return nil
	}
	value, _ := c.Get(gatewayContextKey)
	g, _ := value.(*gatewayRequest)
	return g
}

func GatewayNegotiated(c *gin.Context) bool { return gateway(c) != nil }

func isGatewayTextPath(path string) bool {
	switch path {
	case "/v1/messages", "/v1/chat/completions", "/v1/responses":
		return true
	}
	return false
}

// DesireCoreGateway deliberately wraps the relay before decompression, auth,
// rate limits and distribution. A plain error or a status-only rejection must
// pass through the same boundary as an adaptor's native SSE response.
func DesireCoreGateway() gin.HandlerFunc {
	enabled := common.GetEnvOrDefaultBool("DESIRECORE_GATEWAY_V1", false)
	routes := loadGatewayRoutes()
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodPost || !isGatewayTextPath(c.Request.URL.Path) {
			c.Next()
			return
		}
		versions := c.Request.Header.Values(gatewayVersionHeader)
		stripGatewayHeaders(c.Request.Header)
		if !enabled || len(versions) != 1 || versions[0] != "1" {
			c.Next()
			return
		}
		id := c.GetString(common.RequestIdKey)
		if id == "" {
			id = common.NewRequestId()
			c.Set(common.RequestIdKey, id)
		}
		g := &gatewayRequest{c: c, routes: routes, started: time.Now(), failure: gatewayFailure{
			Version: 1, RequestID: id, Acceptance: "not_accepted", Fallback: "not_attempted", Replay: "forbidden", Outcome: "failed",
		}}
		g.writer = &gatewayWriter{ResponseWriter: c.Writer, request: g}
		c.Writer = g.writer
		c.Set(gatewayContextKey, g)
		g.writer.bindHeaders()
		c.Next()
		g.writer.finish()
	}
}

func stripGatewayHeaders(h http.Header) {
	for key := range h {
		if reservedGatewayHeader(key) || strings.EqualFold(key, common.RequestIdKey) {
			delete(h, key)
		}
	}
}

// SetGatewayRejection takes a local predicate, never an upstream error code.
func SetGatewayRejection(c *gin.Context, reason string) {
	if g := gateway(c); g != nil && g.outbound == 0 {
		g.failure.Reason = reason
	}
}

// MarkGatewayTaskSubmission prevents the synchronous text contract from
// declaring an asynchronous task unaccepted without a task receipt.
func MarkGatewayTaskSubmission(c *gin.Context) {
	if g := gateway(c); g != nil {
		g.taskSubmission = true
		g.failure.Acceptance, g.failure.Outcome = "unknown", "unknown"
	}
}

func (g *gatewayRequest) classify(err *types.NewAPIError) {
	if g.writer.failed {
		return
	}
	f := &g.failure
	if g.outbound == 0 && RequestPolicy(g.c).Attempts == 0 {
		switch {
		case errors.Is(err, errTokenQuotaInsufficient):
			f.Reason = "token_quota_insufficient"
		case err.GetErrorType() == types.ErrorTypeNewAPIError && err.GetErrorCode() == types.ErrorCodeInsufficientUserQuota:
			f.Reason = "account_quota_insufficient"
		case err.GetErrorCode() == types.ErrorCodePreConsumeTokenQuotaFailed, err.GetErrorCode() == types.ErrorCodeModelPriceError:
			f.Reason = "unknown"
		case err.GetErrorCode() == types.ErrorCodeInvalidRequest:
			f.Reason = "invalid_input"
		}
		return
	}
	if g.outbound == 0 && RelayErrorSource(err) == "local" {
		if err.GetErrorCode() == types.ErrorCodeConvertRequestFailed {
			f.Reason = "protocol_conversion_error"
		}
		return
	}
	f.Reason, f.Acceptance, f.Outcome = "execution_unknown", "unknown", "unknown"
	if g.noConnection {
		f.Reason, f.Acceptance, f.Outcome = "route_unavailable", "not_accepted", "failed"
		return
	}
	// Inspect the original transport status independently of channel status
	// mappings. Error strings, upstream headers and DesireCore fields are not
	// evidence of non-acceptance.
	upstream, _ := err.RelayError.(types.OpenAIError)
	code, _ := upstream.Code.(string)
	switch g.upstreamStatus {
	case http.StatusUnauthorized, http.StatusForbidden:
		f.Reason = "upstream_credential_error"
	case http.StatusRequestEntityTooLarge:
		f.Reason = "request_too_large"
	case http.StatusBadRequest:
		if code == "context_length_exceeded" || upstream.Type == "context_length_exceeded" {
			f.Reason = "context_length_exceeded"
		} else {
			f.Reason = "unknown"
		}
	case http.StatusTooManyRequests:
		f.Reason = "upstream_rate_limited"
		quota := code == "insufficient_quota" || upstream.Type == "insufficient_quota"
		if quota {
			f.Reason = "upstream_quota_exhausted"
		}
		channel := g.route.channel(g.c.GetInt("channel_id"))
		if (channel.Reject429 || g.asrMeter != nil) && err.StatusCode == http.StatusTooManyRequests && (quota || code == "rate_limit_exceeded" || upstream.Type == "rate_limit_error") {
			f.Acceptance, f.Outcome = "not_accepted", "failed"
		}
	}
}

func (g *gatewayRequest) rejection(status int) gatewayFailure {
	f := g.failure
	if f.Reason == "" && (g.outbound > 0 || g.taskSubmission) {
		f.Reason, f.Acceptance, f.Outcome = "execution_unknown", "unknown", "unknown"
	}
	if f.Reason == "" {
		switch status {
		case http.StatusBadRequest:
			f.Reason = "invalid_input"
		case http.StatusUnauthorized:
			f.Reason = "credential_invalid"
		case http.StatusForbidden:
			f.Reason = "access_denied"
		case http.StatusRequestEntityTooLarge:
			f.Reason = "request_too_large"
		case http.StatusTooManyRequests:
			f.Reason = "gateway_rate_limited"
		default:
			f.Reason = "unknown"
		}
	}
	switch {
	case g.c.Request.Context().Err() != nil:
		f.Reason, f.Outcome = "unknown", "cancelled"
		if g.writer.output || g.writer.tool {
			f.Acceptance = "accepted"
		}
	case g.writer.tool:
		f.Reason, f.Outcome, f.Acceptance = "execution_unknown", "unknown", "accepted"
	case g.writer.output:
		f.Reason, f.Outcome, f.Acceptance = "stream_interrupted", "incomplete", "accepted"
	case g.outbound == 0 && RequestPolicy(g.c).Attempts == 0 && f.Fallback == "not_attempted" &&
		f.Acceptance == "not_accepted" && f.Outcome == "failed" && !g.writer.Written():
		switch f.Reason {
		case "credential_invalid", "request_too_large", "context_length_exceeded", "route_unavailable":
			f.Replay = "conditional"
		}
	}
	if f.Reason == "gateway_rate_limited" || f.Reason == "user_rate_limited" {
		seconds, err := strconv.ParseInt(g.writer.Header().Get("Retry-After"), 10, 64)
		if err == nil && seconds > 0 && seconds <= 9007199254740 {
			f.RetryAfterMS = seconds * 1000
		}
	}
	return f
}

func (g *gatewayRequest) publicError(status int, stream bool) []byte {
	f := g.rejection(status)
	message := i18n.MsgGatewayFailed
	switch f.Reason {
	case "stream_interrupted":
		message = i18n.MsgGatewayInterrupted
	case "context_length_exceeded":
		message = i18n.MsgGatewayContext
	case "request_too_large":
		message = i18n.MsgGatewayTooLarge
	case "route_unavailable", "route_incompatible", "session_route_unavailable", "routing_error":
		message = i18n.MsgGatewayUnavailable
	case "gateway_rate_limited", "upstream_rate_limited", "user_rate_limited":
		message = i18n.MsgGatewayLimited
	}
	text := i18n.T(g.c, message)
	body := gin.H{"desirecore": f}
	kind := "server_error"
	if status >= 400 && status < 500 {
		kind = "invalid_request_error"
	}
	switch g.c.Request.URL.Path {
	case "/v1/messages":
		if kind == "server_error" {
			kind = "api_error"
		}
		if status == http.StatusTooManyRequests {
			kind = "rate_limit_error"
		}
		body["type"] = "error"
	case "/v1/responses":
		if stream {
			body["type"], body["code"], body["message"] = "error", f.Reason, text
		}
	}
	body["error"] = gin.H{"type": kind, "code": f.Reason, "message": text}
	out, _ := common.Marshal(body)
	logger.LogWarn(g.c, common.LogText("gateway v1 reason=%s acceptance=%s outcome=%s fallback=%s attempts=%d elapsed_ms=%d", f.Reason, f.Acceptance, f.Outcome, f.Fallback, g.outbound, time.Since(g.started).Milliseconds()))
	return out
}

// WriteGatewayRelayError uses the local error and original attempt facts.
// The response never reserializes the provider error, even after a heartbeat.
func WriteGatewayRelayError(c *gin.Context, err *types.NewAPIError) bool {
	g := gateway(c)
	if g == nil {
		return false
	}
	g.classify(err)
	g.writer.reject(err.StatusCode)
	return true
}

func gatewayStreamSucceeded(c *gin.Context, stream *relaycommon.StreamStatus) bool {
	g := gateway(c)
	if g == nil {
		return true
	}
	if g.writer.failed || g.taskSubmission || c.Request.Context().Err() != nil {
		return false
	}
	if stream == nil {
		return g.writer.jsonComplete
	}
	if !stream.IsNormalEnd() || stream.HasErrors() || stream.OutcomeSnapshot().Response != relaycommon.ResponseOutcomeCompleted || !g.writer.terminal || len(g.writer.pending) != 0 {
		gatewayStreamFailed(c)
		return false
	}
	return true
}

func gatewayStreamFailed(c *gin.Context) {
	status, _ := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
	if status == nil {
		status = relaycommon.NewStreamStatus()
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, status)
	}
	status.MarkFailed("stream_interrupted", "server_error", http.StatusBadGateway)
}

func reservedGatewayHeader(name string) bool {
	return strings.EqualFold(name, gatewayVersionHeader) || strings.EqualFold(name, gatewayRequestIDHeader)
}
