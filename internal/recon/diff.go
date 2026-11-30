package recon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// LoadManifest reads a saved local baseline manifest.json.
func LoadManifest(manifestPath string) (*Manifest, error) {
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse baseline manifest %s: %w", manifestPath, err)
	}
	m.ManifestPath = manifestPath
	return &m, nil
}

// CompareManifests diffs a local baseline manifest against a freshly fetched live manifest.
func CompareManifests(baseline, current *Manifest) *DiffResult {
	baseMap := make(map[string]AssetRecord, len(baseline.Assets))
	for _, a := range baseline.Assets {
		baseMap[a.URL] = a
	}
	curMap := make(map[string]AssetRecord, len(current.Assets))
	for _, a := range current.Assets {
		curMap[a.URL] = a
	}

	added := make([]AssetRecord, 0)
	removed := make([]AssetRecord, 0)
	changed := make([]ChangedAsset, 0)

	for u, cur := range curMap {
		old, exists := baseMap[u]
		if !exists {
			added = append(added, cur)
		} else if old.SHA256 != cur.SHA256 || old.Status != cur.Status {
			changed = append(changed, ChangedAsset{AssetRecord: cur, Previous: old})
		}
	}
	for u, old := range baseMap {
		if _, exists := curMap[u]; !exists {
			removed = append(removed, old)
		}
	}

	sort.Slice(added, func(i, j int) bool { return added[i].URL < added[j].URL })
	sort.Slice(removed, func(i, j int) bool { return removed[i].URL < removed[j].URL })
	sort.Slice(changed, func(i, j int) bool { return changed[i].URL < changed[j].URL })

	targetsChanged := make([]string, 0)
	baseTargets := make(map[string]TargetSummary)
	for _, t := range baseline.Targets {
		baseTargets[t.EntryURL] = t
	}
	for _, t := range current.Targets {
		if old, ok := baseTargets[t.EntryURL]; !ok || old.HTMLSHA256 != t.HTMLSHA256 {
			targetsChanged = append(targetsChanged, t.EntryURL)
		}
	}

	markerChanges := compareMarkers(baseline.Markers, current.Markers)
	same := len(added) == 0 && len(removed) == 0 && len(changed) == 0 && len(targetsChanged) == 0 && len(markerChanges) == 0

	summary := "线上 Bohrium 前端源码与本地基线完全一致（无更新）"
	if !same {
		summary = fmt.Sprintf("检测到线上前端变化：新增 %d、变更 %d、移除 %d、契约标记变更 %d",
			len(added), len(changed), len(removed), len(markerChanges))
	}

	return &DiffResult{
		Same:              same,
		BaselineExists:    true,
		BaselineFetchedAt: baseline.FetchedAt,
		CurrentFetchedAt:  current.FetchedAt,
		TargetsChanged:    targetsChanged,
		MarkerChanges:     markerChanges,
		Added:             added,
		Removed:           removed,
		Changed:           changed,
		BaselineAssets:    len(baseline.Assets),
		CurrentAssets:     len(current.Assets),
		Summary:           summary,
		CurrentMarkers:    current.Markers,
	}
}

// CompareLive loads baseline manifest from disk and compares it against a live crawl (without modifying baseline).
func CompareLive(ctx context.Context, opts Options) (*DiffResult, error) {
	opts = NormalizeOptions(opts)
	baseline, err := LoadManifest(opts.ManifestPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &DiffResult{
				Same:           false,
				BaselineExists: false,
				Added:          []AssetRecord{},
				Removed:        []AssetRecord{},
				Changed:        []ChangedAsset{},
				Summary:        fmt.Sprintf("未找到本地基线 %s，请先执行 recon pull 拉取基线快照", opts.ManifestPath),
			}, nil
		}
		return nil, err
	}
	current, err := TakeSnapshot(ctx, opts, false)
	if err != nil {
		return nil, err
	}
	return CompareManifests(baseline, current), nil
}

func compareMarkers(a, b ContractMarkers) []string {
	var diffs []string
	checkBool := func(name string, x, y bool) {
		if x != y {
			diffs = append(diffs, fmt.Sprintf("%s: %v -> %v", name, x, y))
		}
	}
	checkBool("plazaTasksEndpoint", a.PlazaTasksEndpoint, b.PlazaTasksEndpoint)
	checkBool("plazaClaimEndpoint", a.PlazaClaimEndpoint, b.PlazaClaimEndpoint)
	checkBool("gatewayHeader", a.GatewayHeader, b.GatewayHeader)
	checkBool("wechatQrEndpoint", a.WeChatQREndpoint, b.WeChatQREndpoint)
	checkBool("sciSpaceTeamIdFound", a.SciSpaceTeamIDFound, b.SciSpaceTeamIDFound)
	checkBool("queryEventsEndpoint", a.QueryEventsEndpoint, b.QueryEventsEndpoint)
	if strings.Join(a.DailyTaskBundleURLs, ",") != strings.Join(b.DailyTaskBundleURLs, ",") {
		diffs = append(diffs, fmt.Sprintf("dailyTaskBundleUrls: %v -> %v", a.DailyTaskBundleURLs, b.DailyTaskBundleURLs))
	}
	return diffs
}

func normalizeURL(raw, baseStr string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(raw, "data:") || strings.HasPrefix(raw, "javascript:") || strings.HasPrefix(raw, "mailto:") || strings.HasPrefix(raw, "#") {
		return ""
	}
	base, err := url.Parse(baseStr)
	if err != nil {
		return ""
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	resolved := base.ResolveReference(ref)
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return ""
	}
	resolved.Fragment = ""
	return resolved.String()
}

func isRelevantAsset(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	p := strings.ToLower(u.Path)
	// Focus recon on HTML, JS, CSS, JSON/manifest bundles (skip bulky fonts/images/videos).
	for _, skipExt := range []string{".png", ".jpg", ".jpeg", ".webp", ".gif", ".ico", ".svg", ".woff", ".woff2", ".ttf", ".eot", ".mp4", ".webm", ".pdf"} {
		if strings.HasSuffix(p, skipExt) {
			return false
		}
	}
	return true
}

func safeRelativePath(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "unknown.bin"
	}
	p := u.Path
	if p == "" || strings.HasSuffix(p, "/") {
		p += "index.html"
	}
	parts := strings.Split(strings.TrimLeft(p, "/"), "/")
	clean := make([]string, 0, len(parts)+1)
	clean = append(clean, reSafeSeg.ReplaceAllString(u.Hostname(), "_"))
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		clean = append(clean, reSafeSeg.ReplaceAllString(seg, "_"))
	}
	rel := filepath.Join(clean...)
	if u.RawQuery != "" {
		h := sha256Hex([]byte(u.RawQuery))[:8]
		ext := filepath.Ext(rel)
		rel = strings.TrimSuffix(rel, ext) + "." + h + ext
	}
	return rel
}

func extractHTMLRefs(html string) []string {
	var out []string
	for _, m := range reHTMLTagRef.FindAllStringSubmatch(html, -1) {
		if len(m) >= 2 {
			out = append(out, m[1])
		}
	}
	for _, m := range reHTMLAssetRef.FindAllStringSubmatch(html, -1) {
		if len(m) >= 2 {
			out = append(out, m[1])
		}
	}
	return out
}

func extractScriptRefs(js string) []string {
	var out []string
	for _, re := range []*regexp.Regexp{reScriptImport, reDynImport} {
		for _, m := range re.FindAllStringSubmatch(js, -1) {
			if len(m) >= 2 {
				ref := m[1]
				if strings.HasPrefix(ref, ".") || strings.HasPrefix(ref, "/") || strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
					out = append(out, ref)
				}
			}
		}
	}
	return out
}

func extractCSSRefs(css string) []string {
	var out []string
	for _, m := range reCSSURL.FindAllStringSubmatch(css, -1) {
		if len(m) >= 2 {
			out = append(out, m[1])
		}
	}
	return out
}

func crawlableKind(contentType, rawURL string) string {
	ct := strings.ToLower(contentType)
	lu := strings.ToLower(rawURL)
	if strings.Contains(ct, "javascript") || strings.Contains(ct, "ecmascript") || strings.HasSuffix(lu, ".js") || strings.HasSuffix(lu, ".mjs") {
		return "js"
	}
	if strings.Contains(ct, "text/css") || strings.HasSuffix(lu, ".css") {
		return "css"
	}
	if strings.Contains(ct, "text/html") {
		return "html"
	}
	return ""
}

func extractVersion(html string) string {
	m := reVersionAttr.FindStringSubmatch(html)
	for i := 1; i < len(m); i++ {
		if m[i] != "" {
			return m[i]
		}
	}
	return ""
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// normalizeHTMLForHash strips ephemeral per-request edge CDN attributes (such as Aliyun clientSignal
// and CSP nonces) so recon diff only alerts on genuine frontend code/bundle updates.
func normalizeHTMLForHash(b []byte) []byte {
	s := reClientSignal.ReplaceAllString(string(b), `clientSignal=""`)
	s = reHTMLNonce.ReplaceAllString(s, "")
	return []byte(s)
}
