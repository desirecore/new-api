package service

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/dto"
)

// modelListRequest permits only the origin declared for the chosen channel
// route. A generated path or query (including route authentication) must
// never select another destination. Preview URLs also need fetch approval.
func modelListRequest(ctx context.Context, origin, requestURL string, preview bool) (*http.Request, error) {
	request, err := NewServiceRequest(ctx, http.MethodGet, origin, requestURL, nil)
	if err != nil {
		return nil, err
	}
	if preview {
		if err := ValidateSSRFProtectedFetchURL(request.URL.String()); err != nil {
			return nil, errors.New("model list URL blocked by fetch policy")
		}
	}
	return request, nil
}

// SendModelListRequest sends a model list request through the channel's
// proxy and TLS setting. The caller closes the response body.
func SendModelListRequest(ctx context.Context, origin, requestURL string, setting dto.ChannelSettings, headers http.Header, preview bool) (*http.Response, error) {
	request, err := modelListRequest(ctx, origin, requestURL, preview)
	if err != nil {
		return nil, err
	}
	for name, values := range headers {
		for _, value := range values {
			request.Header.Add(name, value)
		}
		if strings.EqualFold(name, "Host") {
			request.Host = headers.Get(name)
		}
	}
	var client *http.Client
	if preview && strings.TrimSpace(setting.Proxy) == "" {
		client = GetSSRFProtectedHTTPClient()
		if client == nil {
			return nil, errors.New("model list HTTP client is not initialized")
		}
	} else {
		client, err = GetHttpClientWithProxySettings(setting.Proxy, setting)
		if err != nil {
			return nil, err
		}
	}
	return endpointClient(client, request.URL).Do(request)
}
