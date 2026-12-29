package service

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// The native adaptors write whole JSON documents, but split an SSE event
// across several writes. Only a complete frame can cross this boundary.
type gatewayWriter struct {
	gin.ResponseWriter
	request                                      *gatewayRequest
	pending                                      []byte
	jsonComplete, terminal, output, tool, failed bool
}

func (w *gatewayWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *gatewayWriter) bindHeaders() {
	if w.ResponseWriter.Written() {
		return
	}
	h := w.Header()
	h.Del("Content-Length")
	h.Set(gatewayVersionHeader, "1")
	h.Set(gatewayRequestIDHeader, w.request.failure.RequestID)
	h.Set(common.RequestIdKey, w.request.failure.RequestID)
	h.Del("X-Should-Retry")
}

func (w *gatewayWriter) sse() bool {
	return strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream")
}

func (w *gatewayWriter) WriteHeaderNow() {
	// The first write or flush commits headers after the body is classified.
	if w.sse() && w.Status() < 400 {
		w.bindHeaders()
		w.ResponseWriter.WriteHeaderNow()
	}
}

func (w *gatewayWriter) Flush() {
	if w.Written() {
		w.ResponseWriter.Flush()
	}
}

func (w *gatewayWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *gatewayWriter) Write(data []byte) (int, error) {
	if w.failed || w.jsonComplete {
		return len(data), nil
	}
	if w.Status() >= 400 {
		w.reject(w.Status())
		return len(data), nil
	}
	if !w.sse() {
		payload, valid := w.inspect(data, false)
		if !valid {
			w.reject(http.StatusBadGateway)
			return len(data), nil
		}
		w.bindHeaders()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if err := w.send(payload); err != nil {
			return 0, err
		}
		w.jsonComplete = true
		return len(data), nil
	}
	w.pending = append(w.pending, data...)
	for len(w.pending) > 0 {
		end := bytes.Index(w.pending, []byte("\n\n"))
		if end < 0 {
			if len(w.pending) > max(1, constant.StreamScannerMaxBufferMB)<<20 {
				w.reject(http.StatusBadGateway)
			}
			break
		}
		block := w.pending[:end]
		w.pending = w.pending[end+2:]
		if err := w.event(block); err != nil {
			return 0, err
		}
		if w.failed {
			break
		}
	}
	return len(data), nil
}

func (w *gatewayWriter) send(data []byte) error {
	if !w.Written() && w.sse() {
		w.bindHeaders()
	}
	n, err := w.ResponseWriter.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.failed = true
	}
	return err
}

func (w *gatewayWriter) event(block []byte) error {
	var payload []byte
	for line := range bytes.SplitSeq(block, []byte("\n")) {
		if bytes.HasPrefix(line, []byte(":")) {
			continue
		}
		if value, found := bytes.CutPrefix(line, []byte("event:")); found {
			switch string(bytes.TrimSpace(value)) {
			case "error", "response.failed", "response.cancelled", "response.incomplete":
				w.reject(http.StatusBadGateway)
				return nil
			}
		}
		if value, found := bytes.CutPrefix(line, []byte("data:")); found {
			if payload != nil {
				w.reject(http.StatusBadGateway)
				return nil
			}
			payload = bytes.TrimSpace(value)
		}
	}
	if payload == nil {
		return w.send([]byte(": PING\n\n"))
	}
	if bytes.Equal(payload, []byte("[DONE]")) {
		// Adaptors also synthesize [DONE] after an EOF. Emit it only after
		// checking the protocol outcome in finish.
		return nil
	}
	clean, valid := w.inspect(payload, true)
	if !valid {
		w.reject(http.StatusBadGateway)
		return nil
	}
	path := w.request.c.Request.URL.Path
	var frame []byte
	if path != "/v1/chat/completions" {
		kind := gjson.GetBytes(clean, "type").String()
		if kind == "" || strings.ContainsAny(kind, "\r\n") {
			w.reject(http.StatusBadGateway)
			return nil
		}
		frame = append(frame, "event: "+kind+"\n"...)
	}
	frame = append(frame, "data: "...)
	frame = append(frame, clean...)
	return w.send(append(frame, '\n', '\n'))
}

// Strip reserved envelope fields even on successful upstream messages. Do not
// edit text, tool arguments or user data inside the answer.
func (w *gatewayWriter) inspect(data []byte, stream bool) ([]byte, bool) {
	var body map[string]common.RawMessage
	if common.Unmarshal(data, &body) != nil || body == nil {
		return nil, false
	}
	kind := gjson.GetBytes(data, "type").String()
	status := gjson.GetBytes(data, "status").String()
	nestedStatus := gjson.GetBytes(data, "response.status").String()
	if kind == "error" || kind == "response.failed" || kind == "response.incomplete" || kind == "response.cancelled" ||
		status == "failed" || nestedStatus == "failed" || gjson.GetBytes(data, "error").Type != gjson.Null ||
		gjson.GetBytes(data, "response.error").Type != gjson.Null || gjson.GetBytes(data, "message.error").Type != gjson.Null {
		if gjson.GetBytes(data, "error.code").String() == "context_length_exceeded" {
			w.request.failure.Reason = "context_length_exceeded"
		}
		return nil, false
	}
	changed := false
	for _, name := range []string{"desirecore", "request_id", "hint"} {
		if _, ok := body[name]; ok {
			delete(body, name)
			changed = true
		}
	}
	for _, name := range []string{"response", "message"} {
		if nested, ok := body[name]; ok && (gjson.GetBytes(nested, "desirecore").Exists() ||
			gjson.GetBytes(nested, "hint").Exists() || gjson.GetBytes(nested, "request_id").Exists()) {
			var object map[string]common.RawMessage
			if common.Unmarshal(nested, &object) != nil {
				return nil, false
			}
			delete(object, "desirecore")
			delete(object, "hint")
			delete(object, "request_id")
			body[name], _ = common.Marshal(object)
			changed = true
		}
	}
	if stream {
		switch w.request.c.Request.URL.Path {
		case "/v1/messages":
			switch kind {
			case "ping", "message_start", "message_delta", "message_stop", "content_block_start", "content_block_delta", "content_block_stop":
			default:
				return nil, false
			}
		case "/v1/responses":
			if !strings.HasPrefix(kind, "response.") || strings.ContainsAny(kind, "\r\n") {
				return nil, false
			}
		case "/v1/chat/completions":
			if !gjson.GetBytes(data, "choices").IsArray() && !gjson.GetBytes(data, "usage").IsObject() {
				return nil, false
			}
		}
		switch kind {
		case "message_stop", "response.completed", "response.done":
			w.terminal = true
		case "content_block_start":
			w.output = w.output || gjson.GetBytes(data, "content_block.text").String() != ""
			if strings.Contains(gjson.GetBytes(data, "content_block.type").String(), "tool") {
				w.tool = true
			}
		case "content_block_delta":
			w.tool = w.tool || gjson.GetBytes(data, "delta.type").String() == "input_json_delta"
			w.output = true
		case "response.output_text.delta", "response.reasoning_summary_text.delta":
			w.output = true
		case "response.function_call_arguments.delta":
			w.tool = true
		case "response.output_item.added", "response.output_item.done":
			w.tool = w.tool || strings.Contains(gjson.GetBytes(data, "item.type").String(), "_call")
		}
		for _, choice := range gjson.GetBytes(data, "choices").Array() {
			if choice.Get("finish_reason").String() != "" {
				w.terminal = true
			}
			if choice.Get("delta.content").String() != "" || choice.Get("delta.reasoning_content").String() != "" {
				w.output = true
			}
			if len(choice.Get("delta.tool_calls").Array()) > 0 || choice.Get("delta.function_call").IsObject() {
				w.tool = true
			}
		}
	} else {
		switch w.request.c.Request.URL.Path {
		case "/v1/messages":
			if kind != "message" || !gjson.GetBytes(data, "content").IsArray() {
				return nil, false
			}
		case "/v1/responses":
			if status != "completed" && !(w.request.taskSubmission && (status == "queued" || status == "in_progress") && gjson.GetBytes(data, "id").String() != "") {
				return nil, false
			}
		case "/v1/chat/completions":
			if len(gjson.GetBytes(data, "choices").Array()) == 0 {
				return nil, false
			}
		}
	}
	if !changed {
		return data, true
	}
	clean, err := common.Marshal(body)
	return clean, err == nil
}

func (w *gatewayWriter) reject(status int) {
	if w.failed || w.jsonComplete {
		return
	}
	w.failed = true
	w.pending = nil
	g := w.request
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}
	stream := w.Written() && w.sse()
	payload := g.publicError(status, stream)
	if stream {
		gatewayStreamFailed(g.c)
		if g.c.Request.URL.Path != "/v1/chat/completions" {
			_ = w.send([]byte("event: error\n"))
		}
		_ = w.send(append(append([]byte("data: "), payload...), '\n', '\n'))
		if g.c.Request.URL.Path == "/v1/chat/completions" {
			_ = w.send([]byte("data: [DONE]\n\n"))
		}
		w.ResponseWriter.Flush()
		return
	}
	w.bindHeaders()
	w.Header().Del("Transfer-Encoding")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Should-Retry", "false")
	if g.failure.RetryAfterMS > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt((g.failure.RetryAfterMS+999)/1000, 10))
	}
	w.ResponseWriter.WriteHeader(status)
	_ = w.send(payload)
}

func (w *gatewayWriter) finish() {
	g := w.request
	if w.failed || g.c.Request.Context().Err() != nil {
		return
	}
	if w.Status() >= 400 {
		w.reject(w.Status())
		return
	}
	if !w.jsonComplete && (!(w.terminal && RequestPolicy(g.c).Successful) || len(w.pending) > 0) {
		w.reject(http.StatusBadGateway)
		return
	}
	if !w.jsonComplete && g.c.Request.URL.Path == "/v1/chat/completions" {
		if err := w.send([]byte("data: [DONE]\n\n")); err != nil {
			return
		}
		w.ResponseWriter.Flush()
	}
	if RequestPolicy(g.c).Successful {
		RecordChannelAffinity(g.c, g.c.GetInt("channel_id"))
	}
}
