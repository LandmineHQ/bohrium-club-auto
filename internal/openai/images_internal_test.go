package openai

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// internalTestPNG is the same 1x1 PNG fixture the external tests use.
const internalTestPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a4i8AAAAASUVORK5CYII="

func TestReadImageBodyEnforcesLimit(t *testing.T) {
	const limit = 64
	over := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(strings.Repeat("x", limit+1)))
	if _, gerr := readImageBody(over, limit); gerr == nil || gerr.Code != "payload_too_large" {
		t.Fatalf("oversized body was not rejected as payload_too_large: %+v", gerr)
	}
	exact := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(strings.Repeat("x", limit)))
	body, gerr := readImageBody(exact, limit)
	if gerr != nil || len(body) != limit {
		t.Fatalf("exact-size body: err=%+v len=%d", gerr, len(body))
	}
}

func TestCanonicalImageDataURLNormalizesBase64AndType(t *testing.T) {
	wrapped := strings.Join(splitEvery(internalTestPNG, 16), "\n")
	attachment, err := canonicalImageDataURL("data:image/jpeg;base64," + wrapped)
	if err != nil {
		t.Fatalf("wrapped base64 was rejected: %v", err)
	}
	if attachment.MediaType != "image/png" {
		t.Fatalf("media type = %q, want the sniffed image/png", attachment.MediaType)
	}
	if got := base64.StdEncoding.EncodeToString(attachment.Data); got != internalTestPNG {
		t.Fatalf("decoded bytes differ from the fixture")
	}

	unpadded := strings.TrimRight(internalTestPNG, "=")
	if _, err := canonicalImageDataURL("data:image/png;base64," + unpadded); err != nil {
		t.Fatalf("unpadded base64 was rejected: %v", err)
	}

	for _, raw := range []string{
		"https://example.invalid/a.png",
		"data:image/png,abc",
		"data:text/plain;base64," + internalTestPNG,
		"data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("not an image")),
	} {
		if _, err := canonicalImageDataURL(raw); err == nil {
			t.Fatalf("accepted an invalid reference: %q", raw)
		}
	}
}

func splitEvery(s string, n int) []string {
	var parts []string
	for len(s) > n {
		parts = append(parts, s[:n])
		s = s[n:]
	}
	return append(parts, s)
}
