package common

import (
	"bytes"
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

// ContentVersion returns a byte-stable identifier for public response
// data, model rates and billing expressions. These references are shared
// across replicas and persisted in usage snapshots. Callers provide the
// serialized public representation, never a credential or a password.
func ContentVersion(parts ...io.Reader) (string, error) {
	h := sha256.New()
	// Let each in-memory reader write directly without allocating an
	// intermediate concatenation or an io.MultiReader transfer buffer.
	for _, part := range parts {
		if _, err := io.Copy(h, part); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ETagFor returns a weak ETag derived from the namespace and public content.
func ETagFor(namespace, content string) string {
	// The delimiters and seed are part of the deployed cache format.
	// In-memory string and byte readers cannot produce a read error.
	digest, _ := ContentVersion(bytes.NewReader(digestSeed[:]), strings.NewReader("\x00"),
		strings.NewReader(namespace), strings.NewReader("\x00"), strings.NewReader(content))
	return `W/"` + digest + `"`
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
