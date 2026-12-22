package bailianstream

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/gorilla/websocket"
)

const (
	startupTimeout = 6 * time.Second
	audioTimeout   = 45 * time.Second
	finishTimeout  = 5 * time.Second
	maxPCMBytes    = MaxDuration * pcmRate * 2
	maxFrameBytes  = 64 << 10
	maxFrames      = 4096
)

type frame struct {
	kind int
	data []byte
}

// A bounded mailbox gives each socket exactly one reader. The event loop owns
// all data writes and all changes to the metering state.
func frames(conn *websocket.Conn, done <-chan struct{}) <-chan frame {
	out := make(chan frame, 1)
	go func() {
		defer close(out)
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			select {
			case out <- frame{kind, data}:
			case <-done:
				return
			}
		}
	}()
	return out
}

func send(conn *websocket.Conn, kind int, data []byte) error {
	if err := conn.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	return conn.WriteMessage(kind, data)
}

func sendEvent(conn *websocket.Conn, msg any) error {
	data, err := common.Marshal(msg)
	if err != nil || send(conn, websocket.TextMessage, data) != nil {
		return errDisconnected
	}
	return nil
}

// Run takes ownership of downstream. On all error paths the caller still gets
// the last verified quantities for settlement. Never return channel secrets,
// handshake bodies, provider errors, or the client's audio/text in a failure.
func Run(ctx context.Context, downstream *websocket.Conn, options Options) (usage Usage, err error) {
	defer downstream.Close()
	var taskID string
	defer func() {
		if err != nil {
			_ = sendEvent(downstream, map[string]any{
				"header": map[string]string{
					"task_id": taskID, "event": "task-failed",
					"error_code": "AsrStreamFailed", "error_message": err.Error(),
				},
				"payload": struct{}{},
			})
		}
	}()

	downstream.SetReadLimit(4096)
	if downstream.SetReadDeadline(time.Now().Add(startupTimeout)) != nil {
		return usage, errDisconnected
	}
	kind, data, readErr := downstream.ReadMessage()
	if readErr != nil || kind != websocket.TextMessage {
		return usage, errInvalid
	}
	taskID, data, err = command(data, options.Model, "")
	if err != nil {
		return usage, err
	}
	if options.ReserveAudio == nil || options.Reserve == nil || options.Settle == nil {
		return usage, errReserve
	}
	target, targetErr := endpoint(options.BaseURL)
	if targetErr != nil || strings.TrimSpace(options.APIKey) == "" || strings.ContainsAny(options.APIKey, "\r\n") {
		return usage, errProvider
	}

	// No proxy, redirect, URL provided by the client, or insecure TLS override.
	dialer := websocket.Dialer{HandshakeTimeout: startupTimeout}
	header := http.Header{"Authorization": {"Bearer " + options.APIKey}}
	upstream, response, dialErr := dialer.DialContext(ctx, target, header)
	if dialErr != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return usage, errProvider
	}
	defer upstream.Close()
	upstream.SetReadLimit(512 << 10)
	downstream.SetReadLimit(maxFrameBytes)
	if downstream.SetReadDeadline(time.Time{}) != nil {
		return usage, errDisconnected
	}
	if send(upstream, websocket.TextMessage, data) != nil {
		return usage, errProvider
	}
	s := stream{up: upstream, down: downstream, options: options, taskID: taskID}
	err = s.exchange(ctx)
	return s.usage, err
}

type stream struct {
	up, down     *websocket.Conn
	options      Options
	taskID       string
	usage        Usage
	bytes, count int
}

func (s *stream) forwardPCM(data []byte) error {
	if len(data) == 0 || len(data)%2 != 0 || len(data) > maxFrameBytes || len(data) > maxPCMBytes-s.bytes || s.count >= maxFrames {
		return errInvalid
	}
	const bytesPerSecond = pcmRate * 2
	seconds := (s.bytes + len(data) + bytesPerSecond - 1) / bytesPerSecond
	previous := (s.bytes + bytesPerSecond - 1) / bytesPerSecond
	if seconds > previous && s.options.ReserveAudio != nil && s.options.ReserveAudio(seconds) != nil {
		return errReserve
	}
	if send(s.up, websocket.BinaryMessage, data) != nil {
		return errProvider
	}
	s.bytes += len(data)
	s.count++
	return nil
}

func (s *stream) meter(ev *event, reserve bool) error {
	next, err := ev.snapshot(s.options.Model, s.usage)
	if err != nil {
		return err
	}
	if next == s.usage {
		return nil
	}
	s.usage = next
	if reserve && s.options.Reserve != nil && s.options.Reserve(next) != nil {
		return errReserve
	}
	return nil
}

func (s *stream) exchange(ctx context.Context) error {
	done := make(chan struct{})
	defer close(done)
	provider := frames(s.up, done)
	var client <-chan frame
	timer := time.NewTimer(startupTimeout)
	defer timer.Stop()
	canceled := ctx.Done()
	var failure error
	started, finishing := false, false
	for {
		select {
		case <-canceled:
			canceled = nil
			failure = errDisconnected
		case <-timer.C:
			if finishing {
				return errTimeout
			}
			failure = errTimeout
		case f, ok := <-client:
			if !ok {
				failure = errDisconnected
			} else if f.kind == websocket.BinaryMessage {
				failure = s.forwardPCM(f.data)
				if failure == nil {
					continue
				}
			} else {
				_, _, failure = command(f.data, s.options.Model, s.taskID)
			}
		case f, ok := <-provider:
			var ev event
			if !ok || f.kind != websocket.TextMessage || common.Unmarshal(f.data, &ev) != nil || ev.Header.ID != s.taskID {
				return errProvider
			}
			switch ev.Header.Event {
			case "task-started":
				if started {
					return errProvider
				}
				started = true
				client = frames(s.down, done)
				timer.Reset(audioTimeout)
			case "result-generated", "task-finished", "task-failed":
				if !started || s.bytes == 0 {
					return errProvider
				}
				if err := s.meter(&ev, failure == nil); err != nil && failure == nil {
					failure = err
				}
				if ev.Header.Event == "task-failed" {
					return errProvider
				}
				if ev.Header.Event == "task-finished" {
					if failure != nil {
						return failure
					}
					if !finishing {
						return errProvider
					}
					if s.usage == (Usage{}) {
						return errUsage
					}
					if s.options.Settle == nil || s.options.Settle(s.usage) != nil {
						return errSettle
					}
					return sendEvent(s.down, ev)
				}
				var sentence struct {
					Text      string `json:"text"`
					Heartbeat bool   `json:"heartbeat"`
				}
				if ev.Payload.Output == nil || common.GetJsonType(ev.Payload.Output.Sentence) != "object" ||
					common.Unmarshal(ev.Payload.Output.Sentence, &sentence) != nil {
					failure = errProvider
				} else if failure == nil && s.options.FirstResult != nil && !sentence.Heartbeat && strings.TrimSpace(sentence.Text) != "" {
					s.options.FirstResult()
					s.options.FirstResult = nil
				}
			default:
				return errProvider
			}
			if failure == nil {
				failure = sendEvent(s.down, ev)
				if failure == nil {
					continue
				}
			}
		}

		// Stop admitting audio on any downstream failure. Even if the caller
		// canceled, finish the upstream task once and drain its final usage.
		if !started || s.bytes == 0 {
			if failure == nil {
				return errInvalid
			}
			return failure
		}
		if !finishing {
			client = nil
			finishing = true
			if sendEvent(s.up, map[string]any{
				"header":  map[string]string{"action": "finish-task", "task_id": s.taskID, "streaming": "duplex"},
				"payload": map[string]any{"input": struct{}{}},
			}) != nil {
				return errProvider
			}
			timer.Reset(finishTimeout)
		}
	}
}
