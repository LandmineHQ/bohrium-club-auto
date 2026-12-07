package bohrium

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"bohrium-club-auto/internal/chromehttp"
	"bohrium-club-auto/internal/config"
	"bohrium-club-auto/internal/desktopcompat"
	"bohrium-club-auto/internal/store"
)

// desktopCompatClient builds a client bound to a throwaway data dir so the config
// manager can be mutated without touching the shared default.
func desktopCompatClient(t *testing.T) (*Client, *config.Manager) {
	t.Helper()
	t.Setenv("BOHRIUM_DATA_DIR", t.TempDir())
	cfgMgr, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cli := NewClient(nil, cfgMgr, &protocolAccountStore{})
	return cli, cfgMgr
}

// TestEndpointConstantsMatchDefaultProfile guards the compile-time mirrors of the
// desktop profile. Runtime request builders read the active profile, so these
// constants are only a convenience for callers and tests; if the registry default
// moves without them, a reader would silently see two different answers.
func TestEndpointConstantsMatchDefaultProfile(t *testing.T) {
	prof := desktopcompat.DefaultProfile()
	if prof.Version != desktopcompat.DefaultVersion() {
		t.Fatalf("DefaultProfile().Version = %q, DefaultVersion() = %q", prof.Version, desktopcompat.DefaultVersion())
	}
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"DesktopLoginChannel", DesktopLoginChannel, prof.Protocol.LoginChannel},
		{"SciXModelCatalogTag", SciXModelCatalogTag, prof.Protocol.ModelCatalogTag},
		{"SciXExecutionScenario", SciXExecutionScenario, prof.Protocol.ExecutionScenario},
		{"SciXClientVersion", SciXClientVersion, prof.Version},
		{"SciXExecutionHeader", SciXExecutionHeader, prof.Protocol.ExecutionHeader},
		{"SciXRuntimeHeader", SciXRuntimeHeader, prof.Protocol.RuntimeHeader},
		{"SciXRuntimeValue", SciXRuntimeValue, prof.Protocol.RuntimeValue},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s = %q, but desktopcompat.DefaultProfile() carries %q", tc.name, tc.got, tc.want)
		}
	}
	if SciXBillingMaxBatch != prof.Protocol.BillingMaxBatch {
		t.Errorf("SciXBillingMaxBatch = %d, but the default profile carries %d", SciXBillingMaxBatch, prof.Protocol.BillingMaxBatch)
	}
	if WebLoginChannel != "pc" {
		t.Errorf("WebLoginChannel = %q, want pc", WebLoginChannel)
	}
	// The compile-time LLM base mirrors the default profile's prefix on the default
	// host. Runtime requests build that prefix from the active profile instead, so
	// this constant is a reference, not the source of the request URL.
	if want := prof.SigmaLLMBaseURL(DefaultWWWBaseURL); DefaultSigmaLLMBaseURL != want {
		t.Errorf("DefaultSigmaLLMBaseURL = %q, but the default profile yields %q", DefaultSigmaLLMBaseURL, want)
	}
}

// TestActiveDesktopProfileFollowsConfig proves a version switch changes the
// emitted identifiers of a live client without recreating it.
func TestActiveDesktopProfileFollowsConfig(t *testing.T) {
	cli, cfgMgr := desktopCompatClient(t)
	if got := cli.ActiveDesktopProfile().Version; got != desktopcompat.DefaultVersion() {
		t.Fatalf("default ActiveDesktopProfile().Version = %q", got)
	}
	if _, err := cfgMgr.Update(func(c *config.Config) error {
		c.DesktopVersion = "0.10.26"
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	prof := cli.ActiveDesktopProfile()
	if prof.Version != "0.10.26" {
		t.Fatalf("after switching, ActiveDesktopProfile().Version = %q, want 0.10.26", prof.Version)
	}
	if prof.Telemetry.ServiceVersion != "0.10.26" || prof.Telemetry.AppVersion != "0.10.26" || prof.Telemetry.AppBuild != "0.10.26" {
		t.Fatalf("switched profile reports %+v", prof.Telemetry)
	}
}

// TestActiveDesktopProfileIgnoresUnverifiedConfig proves the approval gate holds
// even when the stored value bypasses the settings API.
func TestActiveDesktopProfileIgnoresUnverifiedConfig(t *testing.T) {
	cli, cfgMgr := desktopCompatClient(t)
	if _, err := cfgMgr.Update(func(c *config.Config) error {
		c.DesktopVersion = "0.12.0"
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got := cli.ActiveDesktopProfile().Version; got != desktopcompat.DefaultVersion() {
		t.Fatalf("ActiveDesktopProfile().Version = %q for an unverified config value, want %q", got, desktopcompat.DefaultVersion())
	}
}

// TestSigmaLLMBaseURLComesFromActiveProfile is the regression guard for the LLM
// path prefix: with no explicit override the base must be assembled from the
// active profile on top of WWWBase, so sigmaLlmPathPrefix is a runtime input
// rather than the DefaultSigmaLLMBaseURL constant.
func TestSigmaLLMBaseURLComesFromActiveProfile(t *testing.T) {
	cli, _ := desktopCompatClient(t)
	cli.SetEndpoints(Endpoints{WWWBase: "https://www.example.test"})

	prof := cli.ActiveDesktopProfile()
	want := "https://www.example.test" + prof.Protocol.SigmaLLMPathPrefix
	if got := cli.sigmaLLMBaseURL(prof); got != want {
		t.Fatalf("sigmaLLMBaseURL = %q, want %q", got, want)
	}
	// The short sub-paths stay short, and the prefix is not duplicated.
	if got := prof.ModelsURL(cli.sigmaLLMBaseURL(prof)); got != want+"/models?tag="+prof.Protocol.ModelCatalogTag {
		t.Fatalf("ModelsURL = %q", got)
	}

	// A profile with a different prefix must move the request URL, which is what
	// makes a protocol-level upgrade possible without editing code.
	custom := prof
	custom.Protocol.SigmaLLMPathPrefix = "/bohrapi/v1/sigma-search/api/v2/scix/llm"
	if got := cli.sigmaLLMBaseURL(custom); got != "https://www.example.test/bohrapi/v1/sigma-search/api/v2/scix/llm" {
		t.Fatalf("sigmaLLMBaseURL for a custom prefix = %q", got)
	}

	// An explicit override still wins, which is how every httptest-backed test
	// keeps pointing at a bare server URL.
	cli.SetEndpoints(Endpoints{SigmaLLMBase: "http://127.0.0.1:9/"})
	if got := cli.sigmaLLMBaseURL(custom); got != "http://127.0.0.1:9" {
		t.Fatalf("sigmaLLMBaseURL with an explicit override = %q", got)
	}
}

// TestCatalogRequestUsesProfilePathPrefix proves the assembled prefix reaches the
// wire: with only WWWBase overridden, the catalog request must land on the active
// profile's full LLM path rather than on a hardcoded package constant.
func TestCatalogRequestUsesProfilePathPrefix(t *testing.T) {
	var gotPath, gotTag string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotTag = r.URL.Query().Get("tag")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"dspro-high","name":"DeepSeek Pro"}]}`))
	}))
	defer srv.Close()

	httpClient, err := chromehttp.New(chromehttp.Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("chromehttp.New: %v", err)
	}
	t.Setenv("BOHRIUM_DATA_DIR", t.TempDir())
	cfgMgr, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	acct := &protocolAccountStore{auth: store.AuthState{Token: "offline-token", UserID: 42}}
	cli := NewClient(httpClient, cfgMgr, acct)
	// Only the host is overridden: the path must still come from the profile.
	cli.SetEndpoints(Endpoints{WWWBase: srv.URL})

	prof := cli.ActiveDesktopProfile()
	if _, err := cli.GetSciXModelCatalog(context.Background(), true); err != nil {
		t.Fatalf("GetSciXModelCatalog: %v", err)
	}
	if want := prof.Protocol.SigmaLLMPathPrefix + "/models"; gotPath != want {
		t.Fatalf("catalog path = %q, want %q", gotPath, want)
	}
	if gotTag != prof.Protocol.ModelCatalogTag {
		t.Fatalf("catalog tag = %q, want %q", gotTag, prof.Protocol.ModelCatalogTag)
	}
}
