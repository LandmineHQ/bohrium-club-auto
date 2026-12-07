package bohrium

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/desktopcompat"
)

// DesktopUpdateMetaKey is the meta row holding the last update probe result. It is
// a cache, never a source of truth: the selectable set comes only from the
// embedded profile registry.
const DesktopUpdateMetaKey = "desktop_update_status"

// Desktop update probe statuses.
const (
	DesktopUpdateUpToDate               = "up_to_date"
	DesktopUpdateAvailable              = "update_available"
	DesktopUpdateVerifiedNewerAvailable = "verified_newer_available"
	DesktopUpdateFailed                 = "error"

	DesktopUpdateSourceUpdater  = "updater_api"
	DesktopUpdateSourceReleases = "releases_cdn"
)

// DesktopUpdateStatus is the read-only view of what upstream currently offers.
// A newer version is reported but never selectable: activation requires the
// maintainer to verify the new contract and add a profile entry locally.
type DesktopUpdateStatus struct {
	CheckedAt               time.Time `json:"checkedAt"`
	ProbeVersion            string    `json:"probeVersion"`
	ActiveVersion           string    `json:"activeVersion"`
	DefaultVerifiedVersion  string    `json:"defaultVerifiedVersion"`
	Source                  string    `json:"source"`
	Status                  string    `json:"status"`
	LatestVersion           string    `json:"latestVersion"`
	UpdateAvailable         bool      `json:"updateAvailable"`
	Selectable              bool      `json:"selectable"`
	MinimumSupportedVersion string    `json:"minimumSupportedVersion"`
	DropList                []string  `json:"dropList"`
	ActiveDeprecated        bool      `json:"activeDeprecated"`
	PubDate                 string    `json:"pubDate"`
	Notes                   string    `json:"notes"`
	Error                   string    `json:"error"`
}

// desktopUpdaterManifest mirrors the updater document. The client reads this to
// decide whether to download a build; club-auto reads it only to learn the version.
type desktopUpdaterManifest struct {
	Version                 string          `json:"version"`
	Notes                   string          `json:"notes"`
	PubDate                 string          `json:"pub_date"`
	MinimumSupportedVersion string          `json:"minimum_supported_version"`
	DropList                []string        `json:"drop_list"`
	Platforms               json.RawMessage `json:"platforms"`
}

// probeTimeout bounds one probe when the caller passes an unbounded context.
const probeTimeout = 20 * time.Second

// probeBodyLimit caps the manifest read: the document is a few KiB, and an
// unbounded read would let a hostile or misconfigured host stream indefinitely.
const probeBodyLimit = 1 << 20

// ProbeDesktopUpdate asks upstream which desktop client version it currently
// publishes. It is strictly read-only: no download, no install, no claim.
//
// The authenticated updater manifest is tried first. If it is unavailable — the
// endpoint does not accept this caller, or the account token has expired — the
// probe falls back to the anonymous CDN release feed, which must never receive
// credentials.
func ProbeDesktopUpdate(ctx context.Context, httpCli *chromehttp.Client, endpoints Endpoints, active desktopcompat.Profile, bearerToken string) (*DesktopUpdateStatus, error) {
	if httpCli == nil {
		return nil, errors.New("desktop update probe: http client is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, probeTimeout)
		defer cancel()
	}

	status := &DesktopUpdateStatus{
		CheckedAt:              time.Now().UTC(),
		ProbeVersion:           active.Version,
		ActiveVersion:          active.Version,
		DefaultVerifiedVersion: desktopcompat.DefaultVersion(),
	}

	manifest, apiErr := probeUpdaterManifest(ctx, httpCli, endpoints, active, bearerToken)
	if apiErr == nil {
		status.Source = DesktopUpdateSourceUpdater
		status.LatestVersion = manifest.Version
		status.Notes = manifest.Notes
		status.PubDate = manifest.PubDate
		status.MinimumSupportedVersion = manifest.MinimumSupportedVersion
		status.DropList = manifest.DropList
		return ReconcileDesktopUpdateStatus(status, active), nil
	}

	latest, cdnErr := probeReleaseFeed(ctx, httpCli, endpoints, active)
	if cdnErr == nil {
		status.Source = DesktopUpdateSourceReleases
		status.LatestVersion = latest
		return ReconcileDesktopUpdateStatus(status, active), nil
	}

	status.Status = DesktopUpdateFailed
	status.Error = fmt.Sprintf("updater manifest: %v; release feed: %v", apiErr, cdnErr)
	return ReconcileDesktopUpdateStatus(status, active), errors.New(status.Error)
}

// probeUpdaterManifest performs the authenticated probe. A 204 answer means the
// caller is already current, so the active version is the latest one.
func probeUpdaterManifest(ctx context.Context, httpCli *chromehttp.Client, endpoints Endpoints, active desktopcompat.Profile, bearerToken string) (desktopUpdaterManifest, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, active.UpdaterURL(endpoints.WWWBase), nil)
	if err != nil {
		return desktopUpdaterManifest{}, err
	}
	req.Header.Set("Accept", "application/json")
	if token := strings.TrimSpace(bearerToken); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpCli.DoNativeStreamNoRedirect(req)
	if err != nil {
		return desktopUpdaterManifest{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNoContent {
		return desktopUpdaterManifest{Version: active.Version}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return desktopUpdaterManifest{}, fmt.Errorf("updater manifest returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, probeBodyLimit))
	if err != nil {
		return desktopUpdaterManifest{}, err
	}
	var manifest desktopUpdaterManifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return desktopUpdaterManifest{}, err
	}
	manifest.Version = strings.TrimSpace(manifest.Version)
	if manifest.Version == "" {
		return desktopUpdaterManifest{}, errors.New("updater manifest is missing version")
	}
	return manifest, nil
}

// probeReleaseFeed reads the anonymous release feed. It accepts the shapes the
// feed has used: a bare latest string, an object carrying a version, or a list of
// releases whose first entry is the newest.
func probeReleaseFeed(ctx context.Context, httpCli *chromehttp.Client, endpoints Endpoints, active desktopcompat.Profile) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, active.ReleasesURL(endpoints.CDNBase), nil)
	if err != nil {
		return "", err
	}
	// The feed is a public object store: it must never receive credentials.
	req.Header.Set("Accept", "application/json")
	resp, err := httpCli.DoNativeStreamNoRedirect(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("release feed returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, probeBodyLimit))
	if err != nil {
		return "", err
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", err
	}
	if v := releaseFeedVersion(doc["latest"]); v != "" {
		return v, nil
	}
	if v := releaseFeedVersion(doc["version"]); v != "" {
		return v, nil
	}
	for _, key := range []string{"releases", "entries"} {
		list, ok := doc[key].([]any)
		if !ok {
			continue
		}
		for _, entry := range list {
			if v := releaseFeedVersion(entry); v != "" {
				return v, nil
			}
		}
	}
	return "", errors.New("release feed carries no version")
}

// releaseFeedVersion extracts a version string from any of the feed's encodings.
func releaseFeedVersion(raw any) string {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		return strings.TrimSpace(asString(v["version"]))
	}
	return ""
}

// ReconcileDesktopUpdateStatus recomputes every derived field from the registry.
// It is applied on read as well as on write, so a status cached before a profile
// was added locally stops claiming that version is unavailable.
func ReconcileDesktopUpdateStatus(st *DesktopUpdateStatus, active desktopcompat.Profile) *DesktopUpdateStatus {
	if st == nil {
		return nil
	}
	out := *st
	out.ActiveVersion = active.Version
	out.DefaultVerifiedVersion = desktopcompat.DefaultVersion()

	latest := desktopcompat.NormalizeVersion(out.LatestVersion)
	if latest == "" {
		out.Selectable = false
		out.UpdateAvailable = false
		out.ActiveDeprecated = false
		if strings.TrimSpace(out.Error) != "" {
			out.Status = DesktopUpdateFailed
		} else {
			out.Status = ""
		}
		return &out
	}

	// An unparseable version cannot be ordered against the registry. Comparing it
	// with CompareVersions would sort it below every release, which reports
	// "up to date" for a malformed manifest and can mark a supported build as
	// deprecated — so surface it as a probe error instead of guessing.
	if _, _, ok := desktopcompat.ParseSemVer(latest); !ok {
		out.LatestVersion = latest
		out.Selectable = false
		out.UpdateAvailable = false
		out.ActiveDeprecated = false
		out.Status = DesktopUpdateFailed
		if strings.TrimSpace(out.Error) == "" {
			out.Error = fmt.Sprintf("upstream reported an unparseable desktop version %q", latest)
		}
		return &out
	}
	minimum := desktopcompat.NormalizeVersion(out.MinimumSupportedVersion)
	out.MinimumSupportedVersion = minimum
	minimumOK := true
	if minimum != "" {
		if _, _, minimumOK = desktopcompat.ParseSemVer(minimum); !minimumOK && strings.TrimSpace(out.Error) == "" {
			out.Error = fmt.Sprintf("upstream reported an unparseable minimum supported version %q", minimum)
		}
	}

	out.LatestVersion = latest
	out.Selectable = desktopcompat.IsSelectable(latest)
	// "Available" means upstream publishes something newer than the newest
	// locally verified build, and it cannot be activated yet. A version that is
	// already verified is an upgrade the operator may take, not a pending review.
	out.UpdateAvailable = desktopcompat.CompareVersions(latest, out.DefaultVerifiedVersion) > 0 && !out.Selectable

	out.ActiveDeprecated = isDesktopVersionDropped(active.Version, out.DropList) ||
		(minimumOK && minimum != "" && desktopcompat.CompareVersions(active.Version, minimum) < 0)

	switch {
	case strings.TrimSpace(out.Error) != "":
		// A manifest field we cannot parse dominates the verdict: reporting an
		// upgrade or "up to date" from a document we do not fully understand would
		// hide the very drift the check exists to surface.
		out.Status = DesktopUpdateFailed
	case out.UpdateAvailable:
		out.Status = DesktopUpdateAvailable
	case out.Selectable && desktopcompat.CompareVersions(latest, active.Version) > 0:
		out.Status = DesktopUpdateVerifiedNewerAvailable
	default:
		out.Status = DesktopUpdateUpToDate
	}
	return &out
}

// isDesktopVersionDropped reports whether upstream has withdrawn version.
func isDesktopVersionDropped(version string, dropList []string) bool {
	target := strings.TrimSpace(version)
	if target == "" {
		return false
	}
	for _, raw := range dropList {
		if strings.TrimSpace(raw) == target {
			return true
		}
	}
	return false
}

// GetCachedDesktopUpdateStatus returns the last persisted probe result, or nil
// when the probe has never run. It never performs network I/O, so the dashboard
// can read it on every poll.
func (m *Manager) GetCachedDesktopUpdateStatus() *DesktopUpdateStatus {
	if m == nil || m.store == nil {
		return nil
	}
	raw, ok, err := m.store.GetMeta(DesktopUpdateMetaKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return nil
	}
	var st DesktopUpdateStatus
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return nil
	}
	return ReconcileDesktopUpdateStatus(&st, m.ActiveDesktopProfile())
}

// CheckDesktopUpdate probes upstream and persists the outcome, including a
// failure, so the console can show when the last check ran and why it failed.
func (m *Manager) CheckDesktopUpdate(ctx context.Context) (*DesktopUpdateStatus, error) {
	if m == nil {
		return nil, errors.New("desktop update check: manager is nil")
	}
	status, probeErr := ProbeDesktopUpdate(ctx, m.http, m.Endpoints(), m.ActiveDesktopProfile(), m.desktopProbeToken())
	if status != nil && m.store != nil {
		if encoded, err := json.Marshal(status); err == nil {
			_ = m.store.SetMeta(DesktopUpdateMetaKey, string(encoded))
		}
	}
	return status, probeErr
}

// desktopProbeToken picks the credential for the authenticated probe: the first
// account with a token that has not expired. The probe also works anonymously, so
// a missing account degrades to the CDN feed instead of failing the check.
func (m *Manager) desktopProbeToken() string {
	if m == nil || m.store == nil {
		return ""
	}
	accounts, err := m.store.ListAccounts()
	if err != nil {
		return ""
	}
	now := time.Now().UTC()
	for _, acc := range accounts {
		token := strings.TrimSpace(acc.Token)
		if token == "" {
			continue
		}
		if !acc.ExpiresAt.IsZero() && !acc.ExpiresAt.After(now) {
			continue
		}
		return token
	}
	return ""
}
