package bailianstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testTask = "3756efcf838841c8832a9a70bf046f55"

func TestEndpointStaysInBeijing(t *testing.T) {
	for _, host := range []string{"dashscope.aliyuncs.com", "llm-example.cn-beijing.maas.aliyuncs.com"} {
		target, err := endpoint("https://" + host + "/compatible-mode/v1/")
		require.NoError(t, err)
		assert.Equal(t, "wss://"+host+"/api-ws/v1/inference", target)
	}
	for _, base := range []string{
		"ws://dashscope.aliyuncs.com", "https://dashscope.aliyuncs.com@evil.example",
		"https://dashscope.aliyuncs.com.evil.example", "https://dashscope.aliyuncs.com:8443",
		"https://evil.example.cn-beijing.maas.aliyuncs.com", "https://x.ap-southeast-1.maas.aliyuncs.com",
		"https://dashscope.aliyuncs.com/?target=x", "https://dashscope.aliyuncs.com/%2f%2fevil",
		"https://dashscope.aliyuncs.com/other", "https://127.0.0.1", "https://trial.cn-beijing.maas.aliyuncs.com",
		"https://token-plan.cn-beijing.maas.aliyuncs.com", "wss://TOKEN-PLAN.cn-beijing.maas.aliyuncs.com/api-ws/v1/inference",
	} {
		_, err := endpoint(base)
		assert.Error(t, err, base)
	}
}

func TestChannelKeyExcludesTokenPlan(t *testing.T) {
	for _, key := range []string{"", " ", "sk-sp-example", " sk-sp-example", "sk-example\r\n"} {
		assert.False(t, validChannelKey(key))
	}
	assert.True(t, validChannelKey("sk-example"))
	assert.True(t, validChannelKey("sk-example.workspace.suffix"))
}

func TestTaskCommands(t *testing.T) {
	const run = `{"header":{"action":"run-task","task_id":"` + testTask + `","streaming":"duplex"},"payload":{"task_group":"audio","task":"asr","function":"recognition","model":"fun-asr-realtime","parameters":{"format":"pcm","sample_rate":16000,"language_hints":["zh"],"max_sentence_silence":200},"input":{}}}`
	const finish = `{"header":{"action":"finish-task","task_id":"` + testTask + `","streaming":"duplex"},"payload":{"input":{}}}`
	qwen := strings.NewReplacer(ModelFun, ModelQwen, `"language_hints":["zh"]`, `"keep_dialect":false,"vad_model":"near_meeting_16k"`).Replace(run)
	message := strings.NewReplacer(ModelQwen, ModelQwenMessage, `"keep_dialect":false`, `"keep_dialect":true,"intermediate_result_enabled":true`).Replace(qwen)
	for _, valid := range []struct{ data, model, id string }{
		{run, ModelFun, ""}, {qwen, ModelQwen, ""}, {message, ModelQwenMessage, ""}, {finish, ModelQwen, testTask},
	} {
		id, encoded, err := command([]byte(valid.data), valid.model, valid.id)
		require.NoError(t, err)
		assert.Equal(t, testTask, id)
		assert.JSONEq(t, valid.data, string(encoded))
	}
	for _, invalid := range []struct{ data, model string }{
		{strings.Replace(qwen, ModelQwen, ModelQwenMessage, 1), ModelQwenMessage},
		{strings.Replace(message, `"intermediate_result_enabled":true`, `"intermediate_result_enabled":false`, 1), ModelQwenMessage},
		{strings.Replace(message, `"intermediate_result_enabled":true`, `"intermediate_result_enabled":"true"`, 1), ModelQwenMessage},
		{strings.Replace(message, ModelQwenMessage, ModelQwen, 1), ModelQwen},
		{strings.Replace(run, `"language_hints":["zh"]`, `"intermediate_result_enabled":true`, 1), ModelFun},
		{message, ModelQwen},
	} {
		_, _, err := command([]byte(invalid.data), invalid.model, "")
		require.Error(t, err)
	}
	for _, invalid := range []struct{ old, new string }{
		{ModelFun, ModelQwen}, {"run-task", "finish-task"}, {"16000", "8000"}, {"pcm", "wav"},
		{"200", "199"}, {"200", "6001"}, {"200", "300.5"}, {"200", `200,"keep_dialect":true`},
		{`["zh"]`, `["zh","en"]`}, {`["zh"]`, `["xyz"]`}, {"{}", `{"context":[{}]}`},
		{`"task_group"`, `"url":"https://example.invalid","task_group"`},
		{`"action"`, `"extra":{},"action"`}, {testTask, "bad-id"},
	} {
		_, _, err := command([]byte(strings.Replace(run, invalid.old, invalid.new, 1)), ModelFun, "")
		assert.Error(t, err, invalid.new)
	}
	_, _, err := command([]byte(finish), ModelFun, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	assert.Error(t, err)
	_, _, err = command([]byte(run), ModelFun, testTask)
	assert.Error(t, err)
}

func TestRunRejectsUntrustedTargetBeforeDialing(t *testing.T) {
	down, client := socketPair(t)
	const frame = `{"header":{"action":"run-task","task_id":"` + testTask + `","streaming":"duplex"},"payload":{"task_group":"audio","task":"asr","function":"recognition","model":"fun-asr-realtime","parameters":{"format":"pcm","sample_rate":16000},"input":{}}}`
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(frame)))
	usage, err := Run(t.Context(), down, Options{
		Model: ModelFun, BaseURL: "https://untrusted.invalid", APIKey: "must-be-redacted",
		ReserveAudio: func(int) error { return nil }, Reserve: func(Usage) error { return nil }, Settle: func(Usage) error { return nil },
	})
	require.ErrorIs(t, err, errProvider)
	assert.Empty(t, usage)
	kind, body, err := client.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, websocket.TextMessage, kind)
	assert.Contains(t, string(body), testTask)
	assert.Contains(t, string(body), "task-failed")
	assert.NotContains(t, string(body), "untrusted")
	assert.NotContains(t, string(body), "must-be-redacted")
}

func TestUsageSnapshots(t *testing.T) {
	var seen []Usage
	s := stream{options: Options{Model: ModelQwen, Reserve: func(u Usage) error {
		seen = append(seen, u)
		return nil
	}}}
	// Published Qwen 3.1 task-finished example. The compatibility copy is
	// deliberately different to verify only the authoritative amount wins.
	const final = `{"duration":6,"input_tokens":80,"output_tokens":16,"total_tokens":96}`
	for _, payload := range []string{
		`{"usage":null}`, `{"usage":{"duration":2}}`,
		`{"output":{"usage":{"input_tokens":30,"output_tokens":5,"total_tokens":35}}}`,
		`{"usage":` + final + `,"output":{"usage":{"total_tokens":9}}}`, `{"usage":` + final + `}`,
	} {
		var ev event
		require.NoError(t, common.Unmarshal([]byte(`{"payload":`+payload+`}`), &ev))
		require.NoError(t, s.meter(&ev, true))
	}
	expected := Usage{Duration: 6, InputTokens: 80, OutputTokens: 16, TotalTokens: 96}
	assert.Equal(t, []Usage{{InputTokens: 30, OutputTokens: 5, TotalTokens: 35}, expected}, seen)
	for _, malformed := range []string{
		`{"duration":34}`, `{"duration":-1}`, `{"input_tokens":20,"total_tokens":20}`,
		`{"input_tokens":100,"output_tokens":50,"total_tokens":100}`,
		`{"input_tokens":100,"output_tokens":-2,"total_tokens":98}`,
		`{"input_tokens":65536,"output_tokens":1,"total_tokens":65537}`,
		`{"input_tokens":9223372036854775808}`, `{"input_tokens":3.5}`,
	} {
		var ev event
		ev.Payload.Usage = []byte(malformed)
		assert.Error(t, s.meter(&ev, true), malformed)
		assert.Equal(t, expected, s.usage)
	}
	var fun event
	fun.Payload.Usage = []byte(`{"duration":3}`)
	u, err := fun.snapshot(ModelFun, Usage{})
	require.NoError(t, err)
	assert.Equal(t, Usage{Duration: 3}, u)
	fun.Payload.Usage = []byte("null")
	after, err := fun.snapshot(ModelFun, u)
	require.NoError(t, err)
	assert.Equal(t, u, after)
}

// Socket pairs exercise protocol ordering only. They never dial a provider.
func socketPair(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var upgrader websocket.Upgrader
		conn, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			accepted <- conn
		}
	}))
	t.Cleanup(server.Close)
	var dialer websocket.Dialer
	peer, _, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	local := <-accepted
	t.Cleanup(func() { local.Close(); peer.Close() })
	for _, conn := range []*websocket.Conn{local, peer} {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	}
	return local, peer
}

func TestAudioReservationBeforeSending(t *testing.T) {
	up, peer := socketPair(t)
	var seconds []int
	s := stream{up: up, options: Options{ReserveAudio: func(n int) error {
		seconds = append(seconds, n)
		if n > 1 {
			return errors.New("private account error")
		}
		return nil
	}}}
	require.NoError(t, s.forwardPCM([]byte{0, 0}))
	require.NoError(t, s.forwardPCM(make([]byte, 31998)))
	assert.ErrorIs(t, s.forwardPCM([]byte{0, 0}), errReserve)
	assert.Equal(t, []int{1, 2}, seconds)
	s.bytes = maxPCMBytes
	assert.ErrorIs(t, s.forwardPCM([]byte{0, 0}), errInvalid)
	require.NoError(t, up.Close())
	for _, size := range []int{2, 31998} {
		kind, data, err := peer.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, websocket.BinaryMessage, kind)
		assert.Len(t, data, size)
	}
	_, _, err := peer.ReadMessage()
	assert.Error(t, err, "unreserved audio must not reach the provider")
}

func TestEndTaskAndDrainUsage(t *testing.T) {
	for _, mode := range []string{"success", "disconnect", "cancel", "settle-error", "malformed-audio"} {
		t.Run(mode, func(t *testing.T) {
			down, client := socketPair(t)
			up, provider := socketPair(t)
			settled := make(chan Usage, 1)
			firstResults := 0
			s := stream{up: up, down: down, taskID: testTask, options: Options{Model: ModelFun, FirstResult: func() { firstResults++ }, Settle: func(u Usage) error {
				settled <- u
				if mode == "settle-error" {
					return errors.New("private billing reason")
				}
				return nil
			}}}
			done := make(chan error, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() { done <- s.exchange(ctx) }()
			const started = `{"header":{"event":"task-started","task_id":"` + testTask + `"},"payload":{}}`
			require.NoError(t, provider.WriteMessage(websocket.TextMessage, []byte(started)))
			_, b, err := client.ReadMessage()
			require.NoError(t, err)
			assert.JSONEq(t, started, string(b))
			require.NoError(t, client.WriteMessage(websocket.BinaryMessage, []byte{0, 0}))
			kind, _, err := provider.ReadMessage()
			require.NoError(t, err)
			assert.Equal(t, websocket.BinaryMessage, kind)
			const finish = `{"header":{"action":"finish-task","task_id":"` + testTask + `","streaming":"duplex"},"payload":{"input":{}}}`
			switch mode {
			case "cancel":
				cancel()
			case "disconnect":
				require.NoError(t, client.Close())
			case "malformed-audio":
				require.NoError(t, client.WriteMessage(websocket.BinaryMessage, []byte{0}))
			default:
				require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(finish)))
			}
			_, b, err = provider.ReadMessage()
			require.NoError(t, err)
			assert.JSONEq(t, finish, string(b))
			const result = `{"header":{"event":"result-generated","task_id":"` + testTask + `"},"payload":{"output":{"sentence":{"sentence_end":true,"text":"测"}},"usage":{"duration":1}}}`
			const end = `{"header":{"event":"task-finished","task_id":"` + testTask + `"},"payload":{"usage":null}}`
			require.NoError(t, provider.WriteMessage(websocket.TextMessage, []byte(result)))
			require.NoError(t, provider.WriteMessage(websocket.TextMessage, []byte(end)))
			err = <-done
			assert.Equal(t, Usage{Duration: 1}, s.usage)
			switch mode {
			case "success":
				require.NoError(t, err)
				assert.Equal(t, Usage{Duration: 1}, <-settled)
				assert.Equal(t, 1, firstResults)
				for _, want := range []string{result, end} {
					_, b, err = client.ReadMessage()
					require.NoError(t, err)
					assert.JSONEq(t, want, string(b))
				}
			case "settle-error":
				assert.ErrorIs(t, err, errSettle)
			default:
				assert.Error(t, err)
				assert.Empty(t, settled)
			}
		})
	}
}
