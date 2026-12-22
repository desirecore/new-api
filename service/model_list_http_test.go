package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestModelListRequestUsesConfiguredOrigin(t *testing.T) {
	const origin = "https://catalog.example/v2"
	const route = origin + "/some%2Fmodel?scope=models%2Fread"
	req, err := modelListRequest(context.Background(), origin, route, false)
	require.NoError(t, err)
	require.Equal(t, route, req.URL.String())
	require.Equal(t, http.MethodGet, req.Method)
	for _, other := range []string{
		"https://another.example/v2", "http://catalog.example/v2", "https://catalog.example:8443/v2",
	} {
		req, err := modelListRequest(context.Background(), origin, other, false)
		require.Error(t, err)
		require.Nil(t, req)
	}
}
