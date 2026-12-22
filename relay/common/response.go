package common

import (
	"bytes"
	"errors"
	"mime"
	"strings"

	"github.com/gin-gonic/gin"
)

const relayContentPolicy = "default-src 'none'; frame-ancestors 'none'; sandbox"

var errCommittedRelayHeaders = errors.New("cannot relay data after an untyped or document response was committed")

// PrepareRelayResponse isolates API data from browser document contexts.
// Gin defers WriteHeader until WriteHeaderNow, Flush or the first body write.
// Once committed, changing the header map cannot protect bytes on the wire.
func PrepareRelayResponse(w gin.ResponseWriter) error {
	h := w.Header()
	contentTypes := h.Values("Content-Type")
	dataType := len(contentTypes) == 1 && relayDataType(contentTypes[0])
	if w.Written() {
		// A previous writer may already have sent a typed SSE or JSON
		// response. Keep sending it even if that writer used a different CSP.
		if !dataType {
			return errCommittedRelayHeaders
		}
		return nil
	}

	if policies := h.Values("Content-Security-Policy"); len(policies) != 1 || policies[0] != relayContentPolicy {
		h.Set("Content-Security-Policy", relayContentPolicy)
	}
	if options := h.Values("X-Content-Type-Options"); len(options) != 1 || options[0] != "nosniff" {
		h.Set("X-Content-Type-Options", "nosniff")
	}
	mediaType, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	if !dataType || strings.EqualFold(strings.TrimSpace(mediaType), "application/octet-stream") {
		// Unclassified bytes must download, even when an upstream requested
		// inline display or attached a charset to a generic binary type.
		h.Set("Content-Type", "application/octet-stream")
		if disposition, _, err := mime.ParseMediaType(h.Get("Content-Disposition")); err != nil || disposition != "attachment" || len(h.Values("Content-Disposition")) != 1 {
			h.Set("Content-Disposition", "attachment")
		}
	}
	return nil
}

func relayDataType(value string) bool {
	// The usual stream and audio chunk types need no parameter parsing.
	switch value {
	case "text/event-stream", "text/event-stream; charset=utf-8", "application/json", "application/json; charset=utf-8", "audio/mpeg", "application/octet-stream":
		return true
	}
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
	if strings.HasSuffix(mediaType, "+xml") {
		return false
	}
	return strings.HasPrefix(mediaType, "audio/") || strings.HasPrefix(mediaType, "video/") ||
		(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"))
}

// WriteRelayBytes preserves the exact payload, byte count and write error.
// HTML escaping would corrupt binary audio, JSON strings and SSE framing.
func WriteRelayBytes(w gin.ResponseWriter, data []byte) (int, error) {
	if err := PrepareRelayResponse(w); err != nil {
		return 0, err
	}
	// Commit the checked MIME type before handing a body to net/http.
	// Reader.WriteTo reports io.ErrShortWrite if a downstream wrapper
	// accepted only a prefix, so capture and billing see the actual count.
	if !w.Written() {
		w.WriteHeaderNow()
	}
	n, err := bytes.NewReader(data).WriteTo(w)
	return int(n), err
}

// WriteRelayString uses Gin's string path without copying each stream chunk.
func WriteRelayString(w gin.ResponseWriter, data string) (int, error) {
	if err := PrepareRelayResponse(w); err != nil {
		return 0, err
	}
	if !w.Written() {
		w.WriteHeaderNow()
	}
	n, err := strings.NewReader(data).WriteTo(w)
	return int(n), err
}
