package common

import "testing"

func TestPublicContentETagCompatibility(t *testing.T) {
	// The same public page must revalidate across an upgrade or a mixed pool.
	const previous = `W/"1c021fad1efc1ca4230539e6961a45c1fcde83363c01153ba0d9f77b797268fe"`
	tag := ETagFor("public-content:v1", "公告\n")
	if tag != previous || !ETagMatches(previous, tag) {
		t.Fatalf("page ETag changed: %s", tag)
	}
	if ETagMatches(previous, ETagFor("public-content:v2", "公告\n")) {
		t.Fatal("a different response schema must trigger a reload")
	}
}
