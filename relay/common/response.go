package common

import (
	"mime"
	"strings"

	"github.com/gin-gonic/gin"
)

// PrepareRelayResponse keeps the wire format of API data while preventing
// browsers from interpreting untyped or document responses as a web page.
// Gin can commit the headers on Flush or WriteHeaderNow before the first byte.
func PrepareRelayResponse(w gin.ResponseWriter) {
	if w.Written() {
		return
	}
	h := w.Header()
	if h.Get("X-Content-Type-Options") != "nosniff" {
		h.Set("X-Content-Type-Options", "nosniff")
	}
	if types := h.Values("Content-Type"); len(types) != 1 || !relayDataType(types[0]) {
		h.Set("Content-Type", "application/octet-stream")
	}
}

func relayDataType(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return false
	}
	switch mediaType {
	case "text/event-stream", "text/plain", "text/vtt",
		"application/json", "application/jsonl", "application/x-ndjson", "application/ndjson",
		"application/octet-stream", "application/x-subrip", "application/ogg",
		"image/png", "image/jpeg", "image/gif", "image/webp", "image/avif", "image/bmp":
		return true
	}
	return strings.HasPrefix(mediaType, "audio/") || strings.HasPrefix(mediaType, "video/") ||
		(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"))
}

// WriteRelayBytes preserves the exact payload, byte count and write error.
// HTML escaping would corrupt binary audio, JSON strings and SSE framing.
func WriteRelayBytes(w gin.ResponseWriter, data []byte) (int, error) {
	PrepareRelayResponse(w)
	return w.Write(data)
}

// WriteRelayString uses Gin's string path without copying each stream chunk.
func WriteRelayString(w gin.ResponseWriter, data string) (int, error) {
	PrepareRelayResponse(w)
	return w.WriteString(data)
}
