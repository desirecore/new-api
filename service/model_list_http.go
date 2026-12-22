package service

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/dto"
)

// modelListRequest permits only the origin declared for the chosen channel
// route. A generated path or query (including route authentication) must
// never select another destination. Preview URLs also need fetch approval.
func modelListRequest(ctx context.Context, origin, requestURL string, preview bool) (*http.Request, error) {
	base, err := serviceEndpoint(origin)
	if err != nil {
		return nil, errors.New("invalid model list origin")
	}
	target, err := url.Parse(requestURL)
	if err != nil || target.User != nil || target.Scheme != base.Scheme || target.Host != base.Host {
		return nil, errors.New("model list URL must match the configured origin")
	}
	if preview {
		if err := ValidateSSRFProtectedFetchURL(target.String()); err != nil {
			return nil, errors.New("model list URL blocked by fetch policy")
		}
	}
	// Construct the request using only the approved authority. Preserve
	// escaped paths and the exact query produced by the route adaptor.
	endpoint := url.URL{Scheme: base.Scheme, Host: base.Host, Path: target.Path,
		RawPath: target.RawPath, RawQuery: target.RawQuery, ForceQuery: target.ForceQuery}
	return http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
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
