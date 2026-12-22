package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/relay/bailianstream"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBailianASRAdmission(t *testing.T) {
	for _, tc := range []struct{ query, model string }{
		{"?model=" + bailianstream.ModelFun, bailianstream.ModelFun},
		{"?model=" + bailianstream.ModelQwen, bailianstream.ModelQwen},
		{"?model=" + bailianstream.ModelQwenMessage, bailianstream.ModelQwenMessage},
		{"?model=" + bailianstream.ModelQwenMessage + "-alias", ""},
		{"", ""}, {"?model=whisper-1", ""},
		{"?model=" + bailianstream.ModelFun + "&model=" + bailianstream.ModelQwen, ""},
		{"?model=" + bailianstream.ModelFun + "&group=vip", ""},
	} {
		t.Run(tc.query, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/audio/transcriptions/stream"+tc.query, nil)
			req, selectChannel, err := getModelRequest(c)
			if tc.model == "" {
				require.Error(t, err)
				assert.False(t, selectChannel)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, req)
			assert.True(t, selectChannel)
			assert.Equal(t, tc.model, req.Model)
			assert.Empty(t, req.Group)
		})
	}
}
