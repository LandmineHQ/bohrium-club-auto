// Package deviceprofile models the per-account device fingerprint the Web
// channel presents upstream: the User-Agent, the screen geometry sent in the
// login `device` blob, and the memory class reported by navigator.deviceMemory.
//
// A profile is chosen once when an account is created, persisted with the
// account, and left alone afterwards. It only changes when an operator saves an
// edit or explicitly asks for a new random profile, because a client whose
// reported hardware changes between requests is itself anomalous.
package deviceprofile

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

// Profile is the persisted device description for one account.
type Profile struct {
	// PresetID records which preset produced this profile, so an operator can see
	// at a glance where the values came from. A manually edited profile keeps the
	// preset it started from plus the "custom" marker.
	PresetID string `json:"presetId"`
	// ScreenWidth and ScreenHeight are the values reported as screenInfo.with and
	// screenInfo.height. The upstream field is spelled "with", not "width"; that
	// spelling is part of the contract and must be preserved on the wire.
	ScreenWidth  int `json:"screenWidth"`
	ScreenHeight int `json:"screenHeight"`
	// MemoryGB is the navigator.deviceMemory value, restricted to the set a
	// Chromium browser can actually report.
	MemoryGB float64 `json:"memoryGB"`
	// UserAgent is the Web-channel User-Agent. Its Chrome major version also
	// determines Sec-CH-UA.
	UserAgent string `json:"userAgent"`
}

// memoryChoices mirrors the values Chromium allows navigator.deviceMemory to
// take. Reporting an arbitrary physical install size would be a fingerprint of
// its own, so the set is deliberately small.
var memoryChoices = []float64{4, 8}

// screenChoices lists common desktop resolutions. Each entry is a pair of
// width/height, kept together so a profile can never describe a portrait monitor
// that no preset intends.
var screenChoices = [][2]int{
	{1920, 1080},
	{2560, 1440},
	{1680, 1050},
	{1600, 900},
	{1440, 900},
	{1366, 768},
	{2880, 1800},
	{3840, 2160},
}

// preset is one selectable device shape.
type preset struct {
	id        string
	userAgent string
	memory    float64
	screens   [][2]int
}

// presets are the reviewed desktop shapes a new account may receive. Only
// platforms whose UA is unambiguous are listed; a profile never claims a platform
// the TLS preset cannot plausibly accompany.
var presets = []preset{
	{
		id:        "win-chrome-136",
		userAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36",
		memory:    8,
		screens:   screenChoices,
	},
	{
		id:        "macos-chrome-136",
		userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36",
		memory:    8,
		screens:   [][2]int{{2560, 1440}, {2880, 1800}, {1920, 1080}, {1680, 1050}},
	},
}

// Default returns the profile used when nothing more specific is known: an
// existing account created before profiles existed, or a pre-authentication
// request that has no account yet.
func Default() Profile {
	return Profile{
		PresetID:     presets[0].id,
		ScreenWidth:  1920,
		ScreenHeight: 1080,
		MemoryGB:     8,
		UserAgent:    presets[0].userAgent,
	}
}

// LegacyDefault returns the profile assigned to accounts that already existed
// before this feature shipped. Those accounts were logging in with exactly these
// values, so keeping them stable avoids an unexplained fingerprint change on
// upgrade. It is deliberately pinned rather than derived from the preset table.
func LegacyDefault(userAgent string) Profile {
	ua := strings.TrimSpace(userAgent)
	if ua == "" {
		ua = presets[0].userAgent
	}
	return Profile{
		PresetID:     "legacy",
		ScreenWidth:  1920,
		ScreenHeight: 1080,
		MemoryGB:     8,
		UserAgent:    ua,
	}
}

// Random picks a preset and a screen from it using crypto/rand.
func Random() (Profile, error) {
	presetIndex, err := randInt(len(presets))
	if err != nil {
		return Profile{}, err
	}
	chosen := presets[presetIndex]
	screenIndex, err := randInt(len(chosen.screens))
	if err != nil {
		return Profile{}, err
	}
	screen := chosen.screens[screenIndex]
	return Profile{
		PresetID:     chosen.id,
		ScreenWidth:  screen[0],
		ScreenHeight: screen[1],
		MemoryGB:     chosen.memory,
		UserAgent:    chosen.userAgent,
	}, nil
}

func randInt(n int) (int, error) {
	if n <= 0 {
		return 0, fmt.Errorf("no choices available")
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0, err
	}
	return int(v.Int64()), nil
}

// Validate reports whether p describes a device this service is willing to
// present. It never rewrites p: an invalid profile must surface as an error so a
// typo cannot silently become a different fingerprint.
func (p Profile) Validate() error {
	if strings.TrimSpace(p.UserAgent) == "" {
		return fmt.Errorf("User-Agent 不能为空")
	}
	if err := validateUserAgent(p.UserAgent); err != nil {
		return err
	}
	if p.ScreenWidth < 1024 || p.ScreenWidth > 7680 {
		return fmt.Errorf("屏幕宽度 %d 超出允许范围 1024–7680", p.ScreenWidth)
	}
	if p.ScreenHeight < 600 || p.ScreenHeight > 4320 {
		return fmt.Errorf("屏幕高度 %d 超出允许范围 600–4320", p.ScreenHeight)
	}
	if p.ScreenWidth <= p.ScreenHeight {
		return fmt.Errorf("屏幕宽度必须大于高度")
	}
	if !validMemory(p.MemoryGB) {
		return fmt.Errorf("内存 %g GB 不是浏览器可报告的值（允许 4 或 8）", p.MemoryGB)
	}
	return nil
}

// validateUserAgent accepts only the canonical desktop Chrome shape this service
// actually reproduces. Since Chrome 101 the UA string is reduced: the
// MINOR.BUILD.PATCH components are always 0.0.0, and since Chrome 107 the
// platform tokens are frozen as well. A UA carrying a full build number, a
// different AppleWebKit/Safari skeleton, or a platform the Web channel cannot
// accompany would be a fingerprint inconsistency, so it is refused instead of
// stored.
func validateUserAgent(ua string) error {
	if strings.TrimSpace(ua) != ua {
		return fmt.Errorf("User-Agent 首尾不能包含空白字符")
	}
	if strings.ContainsAny(ua, "\r\n") {
		return fmt.Errorf("User-Agent 不能包含换行")
	}
	if !strings.HasPrefix(ua, "Mozilla/5.0 (") {
		return fmt.Errorf("User-Agent 必须是以 \"Mozilla/5.0 (\" 开头的桌面浏览器标识")
	}
	platform := Platform(ua)
	if platform == "" {
		return fmt.Errorf("User-Agent 必须声明受支持的桌面平台（Windows NT 或 Macintosh）")
	}
	majorToken := ChromeMajor(ua)
	if majorToken == "" {
		return fmt.Errorf("User-Agent 必须包含 Chrome/<主版本> 标记")
	}
	major, err := strconv.Atoi(majorToken)
	if err != nil || !IsSupportedChromeMajor(major) {
		return fmt.Errorf("User-Agent 的 Chrome 主版本为 %s，仅支持 %s（与所用的 TLS 指纹保持一致）", majorToken, supportedMajorList())
	}
	expected, err := CanonicalUserAgent(major, platform)
	if err != nil {
		return err
	}
	if ua != expected {
		return fmt.Errorf("User-Agent 必须是桌面 Chrome 的规范简化形式 %q：Chrome 101 起 MINOR.BUILD.PATCH 固定为 0.0.0，不能写入完整构建号", expected)
	}
	return nil
}

// minSupportedChromeMajor and maxSupportedChromeMajor bound the desktop Chrome
// majors this service is willing to advertise. Every selectable UA therefore sits
// inside the range whose TLS hello has been reviewed; widening the range means
// re-reviewing the transport preset, not just editing these numbers.
const (
	minSupportedChromeMajor = 133
	maxSupportedChromeMajor = 136
)

// PlatformWindows and PlatformMacOS are the browser platform tokens used by
// Sec-CH-UA-Platform. Only desktop platforms are modelled: the device profile
// also carries a desktop screen resolution, so a mobile platform would be
// internally inconsistent.
const (
	PlatformWindows = "Windows"
	PlatformMacOS   = "macOS"
)

// IsSupportedChromeMajor reports whether a Chrome major is inside the reviewed
// range.
func IsSupportedChromeMajor(major int) bool {
	return major >= minSupportedChromeMajor && major <= maxSupportedChromeMajor
}

// SupportedChromeMajors lists the accepted majors from newest to oldest.
func SupportedChromeMajors() []int {
	out := make([]int, 0, maxSupportedChromeMajor-minSupportedChromeMajor+1)
	for major := maxSupportedChromeMajor; major >= minSupportedChromeMajor; major-- {
		out = append(out, major)
	}
	return out
}

func supportedMajorList() string {
	return fmt.Sprintf("%d–%d", minSupportedChromeMajor, maxSupportedChromeMajor)
}

// ChromeVersion is a parsed four-part Chrome version such as 136.0.7103.113.
// The full build number identifies a Chrome for Testing release; the browser's
// UA string still reports only the major component.
type ChromeVersion struct {
	Major int
	Minor int
	Build int
	Patch int
}

func (v ChromeVersion) String() string {
	return fmt.Sprintf("%d.%d.%d.%d", v.Major, v.Minor, v.Build, v.Patch)
}

// Compare orders two versions numerically.
func (v ChromeVersion) Compare(other ChromeVersion) int {
	for _, pair := range [][2]int{
		{v.Major, other.Major},
		{v.Minor, other.Minor},
		{v.Build, other.Build},
		{v.Patch, other.Patch},
	} {
		if pair[0] < pair[1] {
			return -1
		}
		if pair[0] > pair[1] {
			return 1
		}
	}
	return 0
}

// ParseChromeVersion parses exactly four dot-separated numeric components. It is
// strict on purpose: "136", "136.0" and "136.0.7103" are not versions a Chrome
// for Testing entry may carry, and accepting them would let a malformed catalog
// row become a selectable UA. Surrounding whitespace is rejected rather than
// trimmed, so a damaged index surfaces instead of being silently repaired.
func ParseChromeVersion(raw string) (ChromeVersion, bool) {
	parts := strings.Split(raw, ".")
	if len(parts) != 4 {
		return ChromeVersion{}, false
	}
	nums := make([]int, 0, 4)
	for _, part := range parts {
		if part == "" || len(part) > 9 {
			return ChromeVersion{}, false
		}
		for i := 0; i < len(part); i++ {
			if part[i] < '0' || part[i] > '9' {
				return ChromeVersion{}, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return ChromeVersion{}, false
		}
		nums = append(nums, n)
	}
	return ChromeVersion{Major: nums[0], Minor: nums[1], Build: nums[2], Patch: nums[3]}, true
}

// ValidateChromeVersion reports whether raw is a well-formed version inside the
// reviewed major range.
func ValidateChromeVersion(raw string) error {
	version, ok := ParseChromeVersion(raw)
	if !ok {
		return fmt.Errorf("Chrome 版本 %q 不是四段数字版本", raw)
	}
	if !IsSupportedChromeMajor(version.Major) {
		return fmt.Errorf("Chrome 主版本 %d 超出允许范围 %s", version.Major, supportedMajorList())
	}
	return nil
}

// CanonicalUserAgent renders the reduced desktop UA a real Chrome build sends for
// the given major and platform. It is the only UA shape this service accepts.
func CanonicalUserAgent(major int, platform string) (string, error) {
	if !IsSupportedChromeMajor(major) {
		return "", fmt.Errorf("Chrome 主版本 %d 超出允许范围 %s", major, supportedMajorList())
	}
	switch platform {
	case PlatformWindows:
		return fmt.Sprintf("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%d.0.0.0 Safari/537.36", major), nil
	case PlatformMacOS:
		return fmt.Sprintf("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%d.0.0.0 Safari/537.36", major), nil
	default:
		return "", fmt.Errorf("不支持的桌面平台 %q（允许 Windows 或 macOS）", platform)
	}
}

func validMemory(gb float64) bool {
	for _, allowed := range memoryChoices {
		if gb == allowed {
			return true
		}
	}
	return false
}

// ChromeMajor extracts the Chrome major version from a User-Agent, or "" when the
// UA carries no such marker.
func ChromeMajor(ua string) string {
	const marker = "Chrome/"
	idx := strings.Index(ua, marker)
	if idx < 0 {
		return ""
	}
	rest := ua[idx+len(marker):]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	return rest[:end]
}

// Platform reports the browser platform token for the UA's Client Hints, or ""
// when the UA names a platform this service does not present.
func Platform(ua string) string {
	switch {
	case strings.Contains(ua, "Windows NT"):
		return "Windows"
	case strings.Contains(ua, "Macintosh"):
		return "macOS"
	default:
		return ""
	}
}

// SecCHUA derives the Sec-CH-UA header from the UA's Chrome major version. It is
// derived rather than stored so the two can never disagree.
func (p Profile) SecCHUA() string {
	major := ChromeMajor(p.UserAgent)
	if major == "" {
		major = strconv.Itoa(maxSupportedChromeMajor)
	}
	return fmt.Sprintf(`"Chromium";v="%s", "Google Chrome";v="%s", "Not.A/Brand";v="99"`, major, major)
}

// SecCHUAPlatform reports the quoted Sec-CH-UA-Platform value for the UA, so a
// macOS profile cannot keep announcing "Windows" in Client Hints.
func (p Profile) SecCHUAPlatform() string {
	platform := Platform(p.UserAgent)
	if platform == "" {
		platform = PlatformWindows
	}
	return `"` + platform + `"`
}

// Normalize returns a comparable copy with surrounding whitespace removed from
// the UA. Two profiles that normalize equal can share a client; nothing else is
// adjusted, so a genuine difference is never hidden.
func (p Profile) Normalize() Profile {
	p.UserAgent = strings.TrimSpace(p.UserAgent)
	p.PresetID = strings.TrimSpace(p.PresetID)
	return p
}

// Same reports whether two profiles would produce the same requests.
func (p Profile) Same(other Profile) bool {
	a, b := p.Normalize(), other.Normalize()
	return a.UserAgent == b.UserAgent &&
		a.ScreenWidth == b.ScreenWidth &&
		a.ScreenHeight == b.ScreenHeight &&
		a.MemoryGB == b.MemoryGB
}

// IsZero reports whether p carries no information at all, which is how a missing
// database column reads back.
func (p Profile) IsZero() bool {
	return strings.TrimSpace(p.UserAgent) == "" && p.ScreenWidth == 0 && p.ScreenHeight == 0 && p.MemoryGB == 0
}

// MarshalJSON keeps the field set stable for the admin API and SQLite column.
func (p Profile) MarshalJSON() ([]byte, error) {
	type alias Profile
	return json.Marshal(alias(p))
}

// WithCustomPresetID marks an edited profile, preserving which preset it began
// from so the console can explain the history.
func (p Profile) WithCustomPresetID() Profile {
	base := strings.TrimSpace(p.PresetID)
	if base == "" {
		base = "custom"
	} else if !strings.HasSuffix(base, "+custom") {
		base += "+custom"
	}
	p.PresetID = base
	return p
}

// Presets returns the selectable preset identifiers, for the console to show.
func Presets() []string {
	out := make([]string, 0, len(presets))
	for _, p := range presets {
		out = append(out, p.id)
	}
	return out
}
