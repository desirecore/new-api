// Package bailianstream relays one authenticated DashScope ASR task per connection.
package bailianstream

import (
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
)

const (
	ModelFun         = "fun-asr-realtime"
	ModelQwen        = "qwen-audio-3.1-asr-flash-streaming"
	ModelQwenMessage = "qwen-audio-3.1-asr-flash-message"
	MaxDuration      = 33    // seconds of 16 kHz mono PCM16
	MaxTokens        = 65536 // defensive upper bound for one task, not a price or estimate
	pcmRate          = 16000
	inferencePath    = "/api-ws/v1/inference"
)

func IsQwenModel(name string) bool {
	return name == ModelQwen || name == ModelQwenMessage
}

func SupportsModel(name string) bool {
	return name == ModelFun || IsQwenModel(name)
}

var (
	errInvalid      = errors.New("invalid ASR request")
	errProvider     = errors.New("ASR provider unavailable")
	errUsage        = errors.New("invalid ASR usage")
	errDisconnected = errors.New("ASR client disconnected")
	errTimeout      = errors.New("ASR task timed out")
	errReserve      = errors.New("ASR quota reservation failed")
	errSettle       = errors.New("ASR settlement failed")

	taskIDPattern = regexp.MustCompile("(?i)^(?:[a-f0-9]{32}|[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12})$")
	workspaceHost = regexp.MustCompile("^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?[.]cn-beijing[.]maas[.]aliyuncs[.]com$")
	languages     = strings.Fields("zh en ja ko vi th id ms tl hi ar fr de es pt ru it nl sv da fi no el pl cs hu ro bg hr sk")
)

// Options must come from the selected channel and the model authorized by new-api.
type Options struct {
	Model        string
	BaseURL      string
	APIKey       string
	ReserveAudio func(seconds int) error // ceiling of PCM seconds, before crossing a second
	Reserve      func(Usage) error       // cumulative snapshots, never deltas
	FirstResult  func()                  // first nonempty, non-heartbeat transcription
	Settle       func(Usage) error       // must succeed before task-finished
}

// Usage is the last verified upstream snapshot, including on interrupted tasks.
type Usage struct {
	Duration     int `json:"duration,omitempty"`
	InputTokens  int `json:"input_tokens,omitempty"`
	OutputTokens int `json:"output_tokens,omitempty"`
	TotalTokens  int `json:"total_tokens,omitempty"`
}

// Token Plan credentials cannot be billed as pay-as-you-go ASR usage.
// Ordinary workspace keys may include dots, so do not parse their suffix.
func validChannelKey(key string) bool {
	return key != "" && !strings.ContainsAny(key, " \r\n\t") && !strings.HasPrefix(key, "sk-sp-")
}

// Never carry the channel's arbitrary URL, parameters, or credentials into a dial.
func endpoint(base string) (string, error) {
	if base == "" {
		base = "https://dashscope.aliyuncs.com"
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "wss") || u.User != nil ||
		strings.ContainsAny(base, "?#%") || (u.Port() != "" && u.Port() != "443") {
		return "", errInvalid
	}
	host := strings.ToLower(u.Hostname())
	if host != "dashscope.aliyuncs.com" && (!workspaceHost.MatchString(host) ||
		host == "trial.cn-beijing.maas.aliyuncs.com" || host == "token-plan.cn-beijing.maas.aliyuncs.com") {
		return "", errInvalid
	}
	switch strings.TrimSuffix(u.Path, "/") {
	case "", "/api/v1", "/compatible-mode/v1", inferencePath:
		return "wss://" + host + inferencePath, nil
	default:
		return "", errInvalid
	}
}

func validParameters(params map[string]any, model string) bool {
	if params["format"] != "pcm" || params["sample_rate"] != float64(pcmRate) {
		return false
	}
	// Message defaults to final-only output. This route promises live previews.
	if model == ModelQwenMessage && params["intermediate_result_enabled"] != true {
		return false
	}
	for name, value := range params {
		switch name {
		case "format", "sample_rate":
		case "max_sentence_silence":
			ms, ok := value.(float64)
			if !ok || ms < 200 || ms > 6000 || ms != float64(int(ms)) {
				return false
			}
		case "language_hints":
			hints, ok := value.([]any)
			if !ok || len(hints) != 1 {
				return false
			}
			code, _ := hints[0].(string)
			if !slices.Contains(languages, code) {
				return false
			}
		case "keep_dialect":
			if _, ok := value.(bool); !IsQwenModel(model) || !ok {
				return false
			}
		case "vad_model":
			if !IsQwenModel(model) || value != "near_meeting_16k" {
				return false
			}
		case "intermediate_result_enabled":
			if model != ModelQwenMessage {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Decode and re-encode every accepted command. Never forward an untrusted frame
// verbatim: this also eliminates duplicate JSON keys and parser ambiguities.
func command(data []byte, model, taskID string) (string, []byte, error) {
	var msg map[string]any
	if len(data) > 4096 || common.Unmarshal(data, &msg) != nil || len(msg) != 2 {
		return "", nil, errInvalid
	}
	header, _ := msg["header"].(map[string]any)
	id, _ := header["task_id"].(string)
	if len(header) != 3 || header["streaming"] != "duplex" || !taskIDPattern.MatchString(id) {
		return "", nil, errInvalid
	}
	payload, _ := msg["payload"].(map[string]any)
	input, ok := payload["input"].(map[string]any)
	if !ok || len(input) != 0 {
		return id, nil, errInvalid
	}
	if taskID != "" {
		if len(payload) != 1 || header["action"] != "finish-task" || id != taskID {
			return taskID, nil, errInvalid
		}
	} else {
		params, _ := payload["parameters"].(map[string]any)
		if header["action"] != "run-task" || len(payload) != 6 || payload["task_group"] != "audio" ||
			payload["task"] != "asr" || payload["function"] != "recognition" ||
			!SupportsModel(model) || payload["model"] != model || !validParameters(params, model) {
			return id, nil, errInvalid
		}
	}
	encoded, err := common.Marshal(msg)
	if err != nil {
		return id, nil, errInvalid
	}
	return id, encoded, nil
}

type event struct {
	Header struct {
		ID    string `json:"task_id"`
		Event string `json:"event"`
	} `json:"header"`
	Payload struct {
		Output *struct {
			Sentence common.RawMessage `json:"sentence"`
			Usage    common.RawMessage `json:"usage,omitempty"`
		} `json:"output,omitempty"`
		Usage common.RawMessage `json:"usage,omitempty"`
	} `json:"payload"`
}

// Both providers report cumulative quantities. Prefer payload.usage over its
// compatibility copy. Fun-ASR normally has null usage on task-finished.
func (ev *event) snapshot(model string, prior Usage) (Usage, error) {
	raw := ev.Payload.Usage
	if (len(raw) == 0 || string(raw) == "null") && ev.Payload.Output != nil {
		raw = ev.Payload.Output.Usage
	}
	if len(raw) == 0 || string(raw) == "null" {
		return prior, nil
	}
	var next Usage
	if common.Unmarshal(raw, &next) != nil || next.Duration < 0 || next.Duration > MaxDuration ||
		next.InputTokens < 0 || next.InputTokens > MaxTokens || next.OutputTokens < 0 ||
		next.OutputTokens > MaxTokens || next.TotalTokens > MaxTokens || next.TotalTokens != next.InputTokens+next.OutputTokens {
		return prior, errUsage
	}
	if model == ModelFun {
		next = Usage{Duration: next.Duration}
	} else if next.TotalTokens == 0 {
		// Qwen heartbeats can contain duration alone, which is not billable.
		return prior, nil
	} else if next.Duration == 0 {
		next.Duration = prior.Duration
	}
	if next.Duration < prior.Duration || next.InputTokens < prior.InputTokens || next.OutputTokens < prior.OutputTokens {
		return prior, errUsage
	}
	return next, nil
}
