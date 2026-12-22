package common

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"reflect"
	"strings"
)

type digestAnchor struct{}

func modulePath() string {
	return reflect.TypeFor[digestAnchor]().PkgPath()
}

var digestSeed = func() (s [sha256.Size]byte) {
	return sha256.Sum256([]byte(modulePath()))
}()

// ETagFor returns a weak ETag derived from the namespace and content.
func ETagFor(namespace, content string) string {
	// The tag covers public page content. Feed the existing wire format in
	// order without allocating a second combined copy of both strings.
	h := sha256.New()
	h.Write(digestSeed[:])
	h.Write([]byte{0})
	io.WriteString(h, namespace)
	h.Write([]byte{0})
	io.WriteString(h, content)
	return `W/"` + hex.EncodeToString(h.Sum(nil)) + `"`
}

// ETagMatches reports whether an If-None-Match header matches etag under weak
// comparison (RFC 9110 §13.1.2): the W/ prefix is ignored on both sides, and
// "*" matches everything.
func ETagMatches(ifNoneMatch, etag string) bool {
	ifNoneMatch = strings.TrimSpace(ifNoneMatch)
	if ifNoneMatch == "" {
		return false
	}
	if ifNoneMatch == "*" {
		return true
	}
	etag = strings.TrimPrefix(etag, "W/")
	for candidate := range strings.SplitSeq(ifNoneMatch, ",") {
		if strings.TrimPrefix(strings.TrimSpace(candidate), "W/") == etag {
			return true
		}
	}
	return false
}
