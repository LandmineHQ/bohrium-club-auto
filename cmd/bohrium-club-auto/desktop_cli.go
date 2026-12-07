package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/desktopcompat"
)

// runDesktopCLI implements `desktop list|diff|check`, the maintenance surface for
// the desktop client compatibility profiles. Nothing here mutates a profile: the
// registry is embedded data, so adding a release is a code change with review.
func runDesktopCLI(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Println("Usage: bohrium-club-auto desktop <list|diff|check> [flags]")
		fmt.Println("  list   Show every registered profile and which one is selectable")
		fmt.Println("  diff   Show the fields that differ between two profiles")
		fmt.Println("  check  Probe the upstream updater for a newer desktop client (read-only)")
		fmt.Println()
		fmt.Println("Flags for list:")
		fmt.Println("  --json              Emit JSON output")
		fmt.Println("Flags for diff:")
		fmt.Println("  --from <version>    Source profile (default: newest older verified profile)")
		fmt.Println("  --to <version>      Target profile (default: registry default)")
		fmt.Println("  --json              Emit JSON output")
		fmt.Println("Flags for check:")
		fmt.Println("  --version <version> Profile to report as active (default: registry default)")
		fmt.Println("  --proxy <url>       HTTP/HTTPS proxy")
		fmt.Println("  --no-proxy          Ignore proxy environment variables")
		fmt.Println("  --json              Emit JSON output")
		fmt.Println()
		fmt.Println("Exit codes for check: 0 current, 1 unverified update available or probe failed, 2 invalid usage.")
		return 0
	}

	sub := args[0]
	switch sub {
	case "list":
		return runDesktopList(args[1:])
	case "diff":
		return runDesktopDiff(args[1:])
	case "check":
		return runDesktopCheck(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "[desktop] unknown subcommand: %s (expected list, diff, or check)\n", sub)
		return 2
	}
}

func runDesktopList(args []string) int {
	fs := flag.NewFlagSet("desktop list", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	all := desktopcompat.AllProfiles()
	if *asJSON {
		payload := struct {
			DefaultVersion string                         `json:"defaultVersion"`
			Profiles       []desktopcompat.ProfileSummary `json:"profiles"`
		}{DefaultVersion: desktopcompat.DefaultVersion()}
		for _, p := range all {
			payload.Profiles = append(payload.Profiles, p.Summary())
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(payload); err != nil {
			fmt.Fprintf(os.Stderr, "[desktop] encode failed: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Printf("default verified version: %s\n", desktopcompat.DefaultVersion())
	fmt.Printf("%-10s %-10s %-10s %-8s %-8s %s\n", "VERSION", "STATUS", "SELECT", "DEFAULT", "TAG", "LABEL")
	for _, p := range all {
		selectable := "no"
		if p.Selectable() {
			selectable = "yes"
		}
		isDefault := ""
		if p.IsDefault() {
			isDefault = "yes"
		}
		fmt.Printf("%-10s %-10s %-10s %-8s %-8s %s\n",
			p.Version, p.Status, selectable, isDefault, p.Protocol.ModelCatalogTag, p.Label)
	}
	return 0
}

func runDesktopDiff(args []string) int {
	fs := flag.NewFlagSet("desktop diff", flag.ContinueOnError)
	fromVersion := fs.String("from", "", "source version")
	toVersion := fs.String("to", "", "target version")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	from := strings.TrimSpace(*fromVersion)
	to := strings.TrimSpace(*toVersion)
	if to == "" {
		to = desktopcompat.DefaultVersion()
	}
	toProfile, ok := desktopcompat.Lookup(to)
	if !ok {
		fmt.Fprintf(os.Stderr, "[desktop] unknown target version %q\n", to)
		return 2
	}
	if from == "" {
		prev, ok := desktopcompat.PreviousSelectable(toProfile.Version)
		if !ok {
			fmt.Fprintf(os.Stderr, "[desktop] %s is the oldest registered profile, so --from is required\n", toProfile.Version)
			return 2
		}
		from = prev.Version
	}
	fromProfile, ok := desktopcompat.Lookup(from)
	if !ok {
		fmt.Fprintf(os.Stderr, "[desktop] unknown source version %q\n", from)
		return 2
	}

	diffs := desktopcompat.DiffProfiles(fromProfile, toProfile)
	if *asJSON {
		payload := struct {
			From string                    `json:"from"`
			To   string                    `json:"to"`
			Diff []desktopcompat.FieldDiff `json:"diff"`
		}{From: fromProfile.Version, To: toProfile.Version, Diff: diffs}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(payload); err != nil {
			fmt.Fprintf(os.Stderr, "[desktop] encode failed: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Printf("%s -> %s: %d differing field(s)\n", fromProfile.Version, toProfile.Version, len(diffs))
	if len(diffs) == 0 {
		fmt.Println("  (identical protocol surface)")
		return 0
	}
	fmt.Printf("  %-36s %-24s %s\n", "FIELD", "FROM", "TO")
	for _, d := range diffs {
		fmt.Printf("  %s\n", strings.TrimSpace(desktopcompat.FormatDiff(d)))
	}
	return 0
}

func runDesktopCheck(args []string) int {
	fs := flag.NewFlagSet("desktop check", flag.ContinueOnError)
	version := fs.String("version", "", "profile to report as active")
	proxy := fs.String("proxy", "", "HTTP/HTTPS proxy")
	noProxy := fs.Bool("no-proxy", false, "ignore proxy environment variables")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	active := desktopcompat.DefaultProfile()
	if v := strings.TrimSpace(*version); v != "" {
		prof, ok := desktopcompat.Lookup(v)
		if !ok {
			fmt.Fprintf(os.Stderr, "[desktop] unknown version %q\n", v)
			return 2
		}
		active = prof
	}

	proxyURL := strings.TrimSpace(*proxy)
	if !*noProxy && proxyURL == "" {
		for _, k := range []string{"BOHRIUM_PROXY", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
			if v := strings.TrimSpace(os.Getenv(k)); v != "" {
				proxyURL = v
				break
			}
		}
	}

	httpCli, err := chromehttp.New(chromehttp.Options{
		UserAgent: strings.TrimSpace(os.Getenv("BOHRIUM_USER_AGENT")),
		ProxyURL:  proxyURL,
		Timeout:   20 * time.Second,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "[desktop] HTTP client init failed: %v\n", err)
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The CLI is deliberately anonymous: it reports what a fresh install would see
	// and never needs an account token.
	status, probeErr := bohrium.ProbeDesktopUpdate(ctx, httpCli, bohrium.Endpoints{
		WWWBase: bohrium.DefaultWWWBaseURL,
		CDNBase: bohrium.DefaultCDNBaseURL,
	}, active, "")

	if *asJSON {
		payload := struct {
			OK     bool                         `json:"ok"`
			Error  string                       `json:"error,omitempty"`
			Result *bohrium.DesktopUpdateStatus `json:"result"`
		}{OK: probeErr == nil, Result: status}
		if probeErr != nil {
			payload.Error = probeErr.Error()
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(payload); err != nil {
			fmt.Fprintf(os.Stderr, "[desktop] encode failed: %v\n", err)
			return 1
		}
	} else if status != nil {
		fmt.Printf("active profile:   %s\n", status.ActiveVersion)
		fmt.Printf("verified default: %s\n", status.DefaultVerifiedVersion)
		fmt.Printf("upstream latest:  %s (source: %s)\n", status.LatestVersion, status.Source)
		fmt.Printf("status:           %s\n", status.Status)
		if status.LatestVersion != "" {
			fmt.Printf("selectable:       %t\n", status.Selectable)
			fmt.Printf("update available: %t\n", status.UpdateAvailable)
		}
		if status.ActiveDeprecated {
			fmt.Printf("deprecated:       true (minimum supported %s)\n", status.MinimumSupportedVersion)
		}
		if status.Error != "" {
			fmt.Printf("error:            %s\n", status.Error)
		}
	}

	if probeErr != nil {
		return 1
	}
	if status != nil && (status.UpdateAvailable || status.ActiveDeprecated) {
		return 1
	}
	return 0
}
