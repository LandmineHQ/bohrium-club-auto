package deviceprofile

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// OfficialCatalogURL is the Chrome for Testing version index published by the
// Chrome team. It lists every build for which browser assets were produced; it is
// not the history of Stable channel releases, and it never contains a desktop UA
// string. This service derives the UA itself, because Chrome reduces the UA to
// <major>.0.0.0 regardless of the build number.
const OfficialCatalogURL = "https://googlechromelabs.github.io/chrome-for-testing/known-good-versions.json"

// Catalog sources.
const (
	CatalogSourceOfficial = "official"
	CatalogSourceFallback = "fallback"
)

// CatalogOption is one selectable desktop browser identity. Version and Revision
// identify the Chrome for Testing build the identity is pinned to; UserAgent is
// the reduced UA that build actually reports, not the build number.
type CatalogOption struct {
	Version   string `json:"version"`
	Revision  string `json:"revision"`
	Platform  string `json:"platform"`
	Major     int    `json:"major"`
	UserAgent string `json:"userAgent"`
}

// Catalog is a parsed and filtered version index. Timestamp is the upstream
// document's own timestamp, left empty for the built-in fallback.
type Catalog struct {
	Source    string          `json:"source"`
	Timestamp string          `json:"timestamp"`
	Options   []CatalogOption `json:"options"`
}

// catalogDocument mirrors the official JSON. Only the two fields this service
// consumes are decoded, so an upstream addition cannot break parsing.
type catalogDocument struct {
	Timestamp string `json:"timestamp"`
	Versions  []struct {
		Version  string `json:"version"`
		Revision string `json:"revision"`
	} `json:"versions"`
}

// ParseCatalog decodes the official version index and reduces it to one option per
// (major, platform): the newest build for that major. A UA can only express the
// major version, so exposing every patch as a separate choice would offer
// identities that produce byte-identical requests.
func ParseCatalog(raw []byte) (Catalog, error) {
	var doc catalogDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Catalog{}, fmt.Errorf("parse Chrome version catalog: %w", err)
	}
	if len(doc.Versions) == 0 {
		return Catalog{}, fmt.Errorf("Chrome version catalog is empty")
	}

	type key struct {
		major    int
		platform string
	}
	newest := make(map[key]ChromeVersion)
	for _, entry := range doc.Versions {
		version, ok := ParseChromeVersion(entry.Version)
		if !ok || !IsSupportedChromeMajor(version.Major) {
			continue
		}
		for _, platform := range []string{PlatformWindows, PlatformMacOS} {
			k := key{major: version.Major, platform: platform}
			if current, exists := newest[k]; !exists || version.Compare(current) > 0 {
				newest[k] = version
			}
		}
	}
	if len(newest) == 0 {
		return Catalog{}, fmt.Errorf("Chrome version catalog carries no version in the supported %s range", supportedMajorList())
	}

	// Revision belongs to the build, so read it back from the winning row. Two
	// rows may share a revision; the map above keeps only the newest version.
	revisions := make(map[string]string, len(doc.Versions))
	for _, entry := range doc.Versions {
		version, ok := ParseChromeVersion(entry.Version)
		if !ok {
			continue
		}
		revisions[version.String()] = strings.TrimSpace(entry.Revision)
	}

	keys := make([]key, 0, len(newest))
	for k := range newest {
		keys = append(keys, k)
	}
	// Newest major first, Windows before macOS within a major: the console lists
	// options in this order and the default profile is a Windows one.
	platformRank := map[string]int{PlatformWindows: 0, PlatformMacOS: 1}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].major != keys[j].major {
			return keys[i].major > keys[j].major
		}
		return platformRank[keys[i].platform] < platformRank[keys[j].platform]
	})

	options := make([]CatalogOption, 0, len(keys))
	for _, k := range keys {
		version := newest[k]
		ua, err := CanonicalUserAgent(version.Major, k.platform)
		if err != nil {
			// Unreachable for a validated key; skipping keeps a partial catalog
			// usable rather than failing the whole refresh.
			continue
		}
		options = append(options, CatalogOption{
			Version:   version.String(),
			Revision:  revisions[version.String()],
			Platform:  k.platform,
			Major:     version.Major,
			UserAgent: ua,
		})
	}
	if len(options) == 0 {
		return Catalog{}, fmt.Errorf("Chrome version catalog produced no selectable option")
	}
	return Catalog{
		Source:    CatalogSourceOfficial,
		Timestamp: strings.TrimSpace(doc.Timestamp),
		Options:   options,
	}, nil
}

// FallbackCatalog is the offline catalog: the reviewed built-in presets, one per
// platform, with no claimed build number. Revision stays empty so the console can
// distinguish it from an official row instead of presenting an invented build.
func FallbackCatalog() Catalog {
	options := make([]CatalogOption, 0, len(presets))
	for _, p := range presets {
		major, ok := ChromeMajorInt(p.userAgent)
		if !ok {
			continue
		}
		options = append(options, CatalogOption{
			Version:   fmt.Sprintf("%d.0.0.0", major),
			Platform:  Platform(p.userAgent),
			Major:     major,
			UserAgent: p.userAgent,
		})
	}
	// presets is ordered Windows first, which is the display order the console
	// expects; keep it instead of re-sorting.
	return Catalog{Source: CatalogSourceFallback, Options: options}
}

// ChromeMajorInt parses the Chrome major version from a UA.
func ChromeMajorInt(ua string) (int, bool) {
	token := ChromeMajor(ua)
	if token == "" {
		return 0, false
	}
	var major int
	for i := 0; i < len(token); i++ {
		major = major*10 + int(token[i]-'0')
	}
	return major, true
}

// Copy returns a deep copy so a caller cannot mutate a cached catalog.
func (c Catalog) Copy() Catalog {
	out := c
	out.Options = append([]CatalogOption(nil), c.Options...)
	return out
}

// IsEmpty reports whether the catalog carries no selectable option.
func (c Catalog) IsEmpty() bool {
	return len(c.Options) == 0
}

// ContainsUserAgent reports whether ua is one of the catalog's canonical
// identities. An operator may keep an existing UA that is absent from the current
// catalog, but may not introduce a new one.
func (c Catalog) ContainsUserAgent(ua string) bool {
	target := strings.TrimSpace(ua)
	if target == "" {
		return false
	}
	for _, option := range c.Options {
		if option.UserAgent == target {
			return true
		}
	}
	return false
}

// UserAgents lists the catalog's UA strings, for tests and for a caller that only
// needs the accepted set.
func (c Catalog) UserAgents() []string {
	out := make([]string, 0, len(c.Options))
	for _, option := range c.Options {
		out = append(out, option.UserAgent)
	}
	return out
}
