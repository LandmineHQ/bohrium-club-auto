package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bohrium-club-auto/internal/deviceprofile"
)

// catalogStub serves a minimal Chrome for Testing index on loopback. Every test in
// this file points Server.chromeCatalogURL at such a stub, so no unit test reaches
// the public index.
type catalogStub struct {
	server *httptest.Server
	hits   atomic.Int64
	status atomic.Int64
	body   atomic.Value // string
}

func newCatalogStub(t *testing.T) *catalogStub {
	t.Helper()
	stub := &catalogStub{}
	stub.status.Store(int64(http.StatusOK))
	stub.body.Store(catalogFixtureJSON)
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(stub.status.Load()))
		_, _ = w.Write([]byte(stub.body.Load().(string)))
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

func (c *catalogStub) set(status int, body string) {
	c.status.Store(int64(status))
	c.body.Store(body)
}

// catalogFixtureJSON lists 133 and 136 for both desktop platforms. 132 and 137 are
// present to prove the server-side parser, not the fixture, enforces the reviewed
// range.
const catalogFixtureJSON = `{
  "timestamp": "2026-12-07T21:11:45.610Z",
  "versions": [
    {"version": "136.0.7103.113", "revision": "1440670"},
    {"version": "136.0.7103.9",   "revision": "1440600"},
    {"version": "133.0.6835.0",   "revision": "1382105"},
    {"version": "132.0.6834.0",   "revision": "1380000"},
    {"version": "137.0.7151.0",   "revision": "1450000"}
  ]
}`

func decodeCatalogView(t *testing.T, body []byte) chromeCatalogView {
	t.Helper()
	var view chromeCatalogView
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatalf("decode catalog view: %v (%s)", err, body)
	}
	return view
}

func TestChromeVersionCatalogRequiresAdmin(t *testing.T) {
	srv, _, _ := setupTestServer(t)
	srv.chromeCatalogURL = newCatalogStub(t).server.URL
	rec := weChatAdminRequest(srv, "", http.MethodGet, "/api/device-profile/chrome-versions", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (%s)", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "Chrome/") {
		t.Fatal("unauthenticated response leaked catalog options")
	}
}

func TestChromeVersionCatalogServesOfficialOptionsAndCaches(t *testing.T) {
	srv, _, pw := setupTestServer(t)
	stub := newCatalogStub(t)
	srv.chromeCatalogURL = stub.server.URL

	rec := weChatAdminRequest(srv, pw, http.MethodGet, "/api/device-profile/chrome-versions", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body)
	}
	view := decodeCatalogView(t, rec.Body.Bytes())
	if !view.OK || view.Source != deviceprofile.CatalogSourceOfficial || view.Stale {
		t.Fatalf("view = %+v, want a fresh official catalog", view)
	}
	if len(view.Options) != 4 {
		t.Fatalf("options = %d, want 4 (%+v)", len(view.Options), view.Options)
	}
	if view.Options[0].Major != 136 || view.Options[0].Platform != deviceprofile.PlatformWindows {
		t.Fatalf("first option = %+v, want Chrome 136 Windows", view.Options[0])
	}
	if view.Options[0].Version != "136.0.7103.113" {
		t.Fatalf("first option version = %q, want the newest 136 build", view.Options[0].Version)
	}
	if !strings.Contains(view.Options[0].UserAgent, "Chrome/136.0.0.0") {
		t.Fatalf("first option UA = %q, want the reduced build string", view.Options[0].UserAgent)
	}

	// A second request inside the refresh window must be served from the cache.
	before := stub.hits.Load()
	if rec := weChatAdminRequest(srv, pw, http.MethodGet, "/api/device-profile/chrome-versions", nil); rec.Code != http.StatusOK {
		t.Fatalf("cached status = %d (%s)", rec.Code, rec.Body)
	}
	if hits := stub.hits.Load(); hits != before {
		t.Fatalf("catalog was re-fetched inside the cache window: hits=%d want %d", hits, before)
	}
}

func TestChromeVersionCatalogFallsBackToStaleCache(t *testing.T) {
	srv, _, pw := setupTestServer(t)
	stub := newCatalogStub(t)
	srv.chromeCatalogURL = stub.server.URL

	first := weChatAdminRequest(srv, pw, http.MethodGet, "/api/device-profile/chrome-versions", nil)
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d (%s)", first.Code, first.Body)
	}
	official := decodeCatalogView(t, first.Body.Bytes())

	// Expire the cache, then break the endpoint: the previous official options must
	// still be served, flagged stale, instead of degrading to the fallback.
	srv.catalogCache.mu.Lock()
	srv.catalogCache.fetchedAt = time.Now().Add(-2 * chromeCatalogRefreshInterval)
	srv.catalogCache.mu.Unlock()
	stub.set(http.StatusInternalServerError, `{}`)

	rec := weChatAdminRequest(srv, pw, http.MethodGet, "/api/device-profile/chrome-versions", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("stale status = %d (%s)", rec.Code, rec.Body)
	}
	view := decodeCatalogView(t, rec.Body.Bytes())
	if !view.Stale {
		t.Fatal("stale catalog was reported as fresh")
	}
	if view.Source != deviceprofile.CatalogSourceOfficial {
		t.Fatalf("source = %q, want the cached official catalog", view.Source)
	}
	if len(view.Options) != len(official.Options) {
		t.Fatalf("stale options = %d, want %d", len(view.Options), len(official.Options))
	}
	if view.Warning == "" {
		t.Fatal("stale catalog carried no warning")
	}
	// No internal detail may leak into the warning.
	if strings.Contains(view.Warning, stub.server.URL) || strings.Contains(strings.ToLower(view.Warning), "http") {
		t.Fatalf("warning leaked transport detail: %q", view.Warning)
	}
}

func TestChromeVersionCatalogFallsBackToBuiltInPresets(t *testing.T) {
	srv, _, pw := setupTestServer(t)
	stub := newCatalogStub(t)
	stub.set(http.StatusBadGateway, `not json`)
	srv.chromeCatalogURL = stub.server.URL

	rec := weChatAdminRequest(srv, pw, http.MethodGet, "/api/device-profile/chrome-versions", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body)
	}
	view := decodeCatalogView(t, rec.Body.Bytes())
	if !view.Stale || view.Source != deviceprofile.CatalogSourceFallback {
		t.Fatalf("view = %+v, want a stale fallback catalog", view)
	}
	if len(view.Options) != 2 {
		t.Fatalf("fallback options = %d, want the two built-in presets", len(view.Options))
	}
	for _, option := range view.Options {
		if option.Revision != "" {
			t.Fatalf("fallback option invented a revision: %+v", option)
		}
	}
}

func TestChromeVersionCatalogRejectsOversizedOrMalformedDocuments(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"malformed json", `{"versions":[`},
		{"oversized", `{"timestamp":"t","versions":[{"version":"136.0.7103.113","revision":"` + strings.Repeat("0", chromeCatalogBodyLimit) + `"}]}`},
		{"no supported version", `{"timestamp":"t","versions":[{"version":"120.0.1.2","revision":"1"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, pw := setupTestServer(t)
			stub := newCatalogStub(t)
			stub.set(http.StatusOK, tc.body)
			srv.chromeCatalogURL = stub.server.URL

			rec := weChatAdminRequest(srv, pw, http.MethodGet, "/api/device-profile/chrome-versions", nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d (%s)", rec.Code, rec.Body)
			}
			view := decodeCatalogView(t, rec.Body.Bytes())
			if !view.Stale || view.Source != deviceprofile.CatalogSourceFallback {
				t.Fatalf("view = %+v, want the built-in fallback", view)
			}
			// A failed document must not be cached: the next healthy response is
			// still able to become the official catalog.
			stub.set(http.StatusOK, catalogFixtureJSON)
			next := weChatAdminRequest(srv, pw, http.MethodGet, "/api/device-profile/chrome-versions", nil)
			nextView := decodeCatalogView(t, next.Body.Bytes())
			if nextView.Source != deviceprofile.CatalogSourceOfficial || nextView.Stale {
				t.Fatalf("recovered view = %+v, want a fresh official catalog", nextView)
			}
		})
	}
}
