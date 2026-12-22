package common

import (
	"io"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type partialRelayWriter struct {
	gin.ResponseWriter
	committed bool
}

func (w *partialRelayWriter) Write(p []byte) (int, error) {
	w.committed = w.Written()
	return w.ResponseWriter.Write(p[:2])
}

func (w *partialRelayWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func TestRelayCommitsDataTypeBeforeTransferringBody(t *testing.T) {
	for _, write := range []func(gin.ResponseWriter) (int, error){
		func(w gin.ResponseWriter) (int, error) { return WriteRelayBytes(w, []byte("data")) },
		func(w gin.ResponseWriter) (int, error) { return WriteRelayString(w, "data") },
	} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		w := &partialRelayWriter{ResponseWriter: c.Writer}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "inline")
		n, err := write(w)
		require.ErrorIs(t, err, io.ErrShortWrite)
		require.Equal(t, 2, n)
		require.True(t, w.committed)
		require.Equal(t, "attachment", recorder.Result().Header.Get("Content-Disposition"))
		require.Equal(t, "da", recorder.Body.String())
	}
}
