package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/system_setting"
)

// WorkerRequest Worker请求的数据结构
type WorkerRequest struct {
	URL     string            `json:"url"`
	Key     string            `json:"key"`
	Method  string            `json:"method,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    json.RawMessage   `json:"body,omitempty"`
}

// DoWorkerRequest sends the validated destination in the JSON body only.
// The HTTP recipient always comes from the operator's Worker configuration.
func DoWorkerRequest(req *WorkerRequest) (*http.Response, error) {
	if !system_setting.EnableWorker() {
		return nil, fmt.Errorf("worker not enabled")
	}
	if req == nil {
		return nil, fmt.Errorf("missing worker request")
	}
	target, err := serviceEndpoint(req.URL)
	if err != nil {
		return nil, fmt.Errorf("request reject: %w", err)
	}
	if !system_setting.WorkerAllowHttpImageRequestEnabled && target.Scheme != "https" {
		return nil, fmt.Errorf("only support https url")
	}
	if err := ValidateSSRFProtectedFetchURL(target.String()); err != nil {
		return nil, fmt.Errorf("request reject: %w", err)
	}

	origin := system_setting.WorkerUrl
	worker, err := serviceEndpoint(origin)
	if err != nil {
		return nil, fmt.Errorf("invalid worker URL: %w", err)
	}
	if !strings.HasSuffix(worker.EscapedPath(), "/") {
		worker.Path += "/"
		if worker.RawPath != "" {
			worker.RawPath += "/"
		}
	}

	payload := *req
	payload.URL = target.String()
	workerPayload, err := common.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal worker payload: %w", err)
	}
	post, err := NewServiceRequest(context.Background(), http.MethodPost, origin, worker.String(), bytes.NewReader(workerPayload))
	if err != nil {
		return nil, fmt.Errorf("failed to create worker request")
	}
	post.Header.Set("Content-Type", "application/json")
	return endpointClient(GetHttpClient(), worker).Do(post)
}

func DoDownloadRequest(originUrl string, reason ...string) (resp *http.Response, err error) {
	if system_setting.EnableWorker() {
		common.SysLog(common.LogText("downloading file from worker: %s, reason: %s", originUrl, strings.Join(reason, ", ")))
		req := &WorkerRequest{
			URL: originUrl,
			Key: system_setting.WorkerValidKey,
		}
		return DoWorkerRequest(req)
	} else {
		// SSRF防护：验证请求URL（非Worker模式）
		if err := ValidateSSRFProtectedFetchURL(originUrl); err != nil {
			return nil, fmt.Errorf("request reject: %v", err)
		}

		common.SysLog(common.LogText("downloading from origin: %s, reason: %s", common.MaskSensitiveInfo(originUrl), strings.Join(reason, ", ")))
		return GetSSRFProtectedHTTPClient().Get(originUrl)
	}
}
