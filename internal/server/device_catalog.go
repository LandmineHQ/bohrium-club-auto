package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"bohrium-club-auto/internal/deviceprofile"
)

// Chrome for Testing version catalog served to the console.
//
// The catalog is a convenience for operators, not a protocol input: selecting an
// option only chooses which reviewed UA the account presents. Refresh failures
// therefore degrade to the last good catalog, and finally to the built-in presets,
// instead of blocking the device editor.

// chromeCatalogRefreshInterval is how long a successfully fetched catalog is
// reused. The official index changes several times a day at most.
const chromeCatalogRefreshInterval = time.Hour

// chromeCatalogTimeout bounds one refresh. The document is ~130 KiB; a much longer
// wait means the network is unreachable, and the console would rather show the
// previous option list than a spinner.
const chromeCatalogTimeout = 15 * time.Second

// chromeCatalogBodyLimit caps the catalog body. The real document is well under
// this; the limit exists so a misconfigured or hostile endpoint cannot stream
// without bound into memory.
const chromeCatalogBodyLimit = 2 << 20

// chromeCatalogCache holds the last successfully parsed catalog and the time it
// was fetched. A mutex rather than a singleflight keeps the refresh simple: one
// console request at a time, and a concurrent request that loses the race reads the
// previous value instead of waiting.
type chromeCatalogCache struct {
	mu        sync.Mutex
	catalog   deviceprofile.Catalog
	fetchedAt time.Time
}

// chromeCatalogView is the admin API shape. Warning is deliberately generic: it
// must not echo a URL, host, or network error to the browser.
type chromeCatalogView struct {
	OK        bool                          `json:"ok"`
	Timestamp string                        `json:"timestamp"`
	Source    string                        `json:"source"`
	Stale     bool                          `json:"stale"`
	Warning   string                        `json:"warning,omitempty"`
	Options   []deviceprofile.CatalogOption `json:"options"`
}

// handleChromeVersionCatalog returns the selectable desktop Chrome identities.
func (s *Server) handleChromeVersionCatalog(w http.ResponseWriter, r *http.Request) {
	catalog, stale, warning := s.chromeCatalog(r.Context())
	writeJSON(w, http.StatusOK, chromeCatalogView{
		OK:        true,
		Timestamp: catalog.Timestamp,
		Source:    catalog.Source,
		Stale:     stale,
		Warning:   warning,
		Options:   catalog.Options,
	})
}

// chromeCatalog returns the current catalog, refreshing it when the cache is
// empty or older than the refresh interval. A refresh failure never fails the
// request: the caller gets the last good catalog (stale) or the built-in fallback.
func (s *Server) chromeCatalog(ctx context.Context) (deviceprofile.Catalog, bool, string) {
	s.catalogCache.mu.Lock()
	defer s.catalogCache.mu.Unlock()

	if !s.catalogCache.catalog.IsEmpty() && time.Since(s.catalogCache.fetchedAt) < chromeCatalogRefreshInterval {
		return s.catalogCache.catalog.Copy(), false, ""
	}

	fetched, err := s.fetchChromeCatalog(ctx)
	if err == nil {
		s.catalogCache.catalog = fetched.Copy()
		s.catalogCache.fetchedAt = time.Now()
		return fetched, false, ""
	}
	if !s.catalogCache.catalog.IsEmpty() {
		return s.catalogCache.catalog.Copy(), true, "官方 Chrome 版本目录当前不可用，正在使用上次成功获取的目录。"
	}
	fallback := deviceprofile.FallbackCatalog()
	if fallback.IsEmpty() {
		// The built-in presets are compiled in and validated by tests, so this is
		// only reachable if the preset table itself is empty.
		return deviceprofile.Catalog{}, true, "无法获取 Chrome 版本目录，且内置预设不可用。"
	}
	return fallback, true, "官方 Chrome 版本目录当前不可用，正在使用内置的已核验预设。"
}

// fetchChromeCatalog downloads and parses the official index through the shared
// Chrome-emulating client, so the refresh is subject to the same transport rules
// as every other outbound request.
func (s *Server) fetchChromeCatalog(ctx context.Context) (deviceprofile.Catalog, error) {
	if s.httpCli == nil {
		return deviceprofile.Catalog{}, errors.New("chrome catalog: http client is unavailable")
	}
	url := strings.TrimSpace(s.chromeCatalogURL)
	if url == "" {
		url = deviceprofile.OfficialCatalogURL
	}
	fetchCtx, cancel := context.WithTimeout(ctx, chromeCatalogTimeout)
	defer cancel()

	resp, err := s.httpCli.DoJSON(fetchCtx, http.MethodGet, url, nil, map[string]string{
		"Accept": "application/json",
	})
	if err != nil {
		return deviceprofile.Catalog{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return deviceprofile.Catalog{}, errors.New("chrome catalog: unexpected status")
	}
	if len(resp.Body) > chromeCatalogBodyLimit {
		return deviceprofile.Catalog{}, errors.New("chrome catalog: response exceeds limit")
	}
	catalog, err := deviceprofile.ParseCatalog(resp.Body)
	if err != nil {
		return deviceprofile.Catalog{}, err
	}
	return catalog, nil
}

// currentChromeCatalog returns the catalog used to validate an operator save. It
// performs the same refresh-on-demand as the read endpoint, so a save right after
// the console loaded the list never re-fetches.
func (s *Server) currentChromeCatalog(ctx context.Context) (deviceprofile.Catalog, bool) {
	catalog, _, _ := s.chromeCatalog(ctx)
	return catalog, !catalog.IsEmpty()
}
