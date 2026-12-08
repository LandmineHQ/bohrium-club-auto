package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"bohrium-club-auto/internal/deviceprofile"
	"bohrium-club-auto/internal/store"
)

// TestDeviceProfileBrowserHarness serves the real console on loopback so a browser
// can exercise the device-profile dialog end to end. It is opt-in: CI passes
// BOHRIUM_DEVICE_UI_TEST unset and the test skips, because it blocks for minutes
// waiting for a human-driven browser rather than asserting anything on its own.
//
// The fixture keeps three properties that matter for the check it supports:
//   - it serves the actual embedded SPA and the actual admin API, so the browser
//     exercises the shipped code rather than a mock page;
//   - every upstream base URL points at a loopback stub, so no synthetic token
//     ever reaches Bohrium;
//   - the first account is seeded with 4 GB of memory, which the randomizer can
//     never redraw (it only ever draws 8), so "re-randomize changed the profile"
//     is decidable.
func TestDeviceProfileBrowserHarness(t *testing.T) {
	if os.Getenv("BOHRIUM_DEVICE_UI_TEST") != "1" {
		t.Skip("set BOHRIUM_DEVICE_UI_TEST=1 to serve the console for a browser check")
	}

	srv, st, pw := setupTestServer(t)

	// The console's UA picker is served by the Chrome for Testing index; point it at
	// a loopback stub so this harness never reaches the public internet either.
	catalog := newCatalogStub(t)
	catalog.set(http.StatusOK, harnessCatalogJSON)
	srv.chromeCatalogURL = catalog.server.URL

	tokenA, tokenB := transferJWT(9901, 0, 4102444800), transferJWT(9902, 0, 4102444800)
	up := newTransferUpstream(t, map[string]stubProfile{
		tokenA: {UserID: 9901, Nickname: "设备验证甲"},
		tokenB: {UserID: 9902, Nickname: "设备验证乙"},
	})
	srv.mgr.SetEndpoints(transferEndpoints(up.srv.URL))

	pinnedA := deviceprofile.Profile{
		PresetID: "win-chrome-136", ScreenWidth: 1920, ScreenHeight: 1080, MemoryGB: 4,
		UserAgent: deviceTestUA,
	}
	macUA := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"
	pinnedB := deviceprofile.Profile{
		PresetID: "macos-chrome-136", ScreenWidth: 2560, ScreenHeight: 1440, MemoryGB: 8,
		UserAgent: macUA,
	}
	accA := seedHarnessAccount(t, st, 9901, tokenA, "设备验证甲", pinnedA)
	accB := seedHarnessAccount(t, st, 9902, tokenB, "设备验证乙", pinnedB)

	// A real admin session cookie, minted by the shipped login handler, so the
	// browser never has to be told the signing scheme.
	loginBody, _ := json.Marshal(map[string]string{"password": pw})
	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(loginBody))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", loginRec.Code, loginRec.Body)
	}
	cookies := loginRec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("admin login returned no session cookie")
	}

	front := httptest.NewServer(srv.Handler())
	t.Cleanup(front.Close)

	// Printed rather than only logged: the caller reads the port from the task log
	// to hand the browser the URL it must open.
	log.Printf("DEVICE_UI_URL=%s/", front.URL)
	fmt.Printf("DEVICE_UI_URL=%s/\n", front.URL)
	log.Printf("DEVICE_UI_ADMIN_PASSWORD=%s", pw)
	fmt.Printf("DEVICE_UI_ADMIN_PASSWORD=%s\n", pw)
	log.Printf("DEVICE_UI_COOKIE=%s=%s", cookies[0].Name, cookies[0].Value)
	fmt.Printf("DEVICE_UI_COOKIE=%s=%s\n", cookies[0].Name, cookies[0].Value)
	log.Printf("DEVICE_UI_ACCOUNT_A=%s profile=%s", accA.ID, describeProfile(pinnedA))
	fmt.Printf("DEVICE_UI_ACCOUNT_A=%s profile=%s\n", accA.ID, describeProfile(pinnedA))
	log.Printf("DEVICE_UI_ACCOUNT_B=%s profile=%s", accB.ID, describeProfile(pinnedB))
	fmt.Printf("DEVICE_UI_ACCOUNT_B=%s profile=%s\n", accB.ID, describeProfile(pinnedB))

	// Hold the listener open long enough for a browser pass, then exit so a
	// forgotten harness cannot linger.
	deadline := time.NewTimer(10 * time.Minute)
	defer deadline.Stop()
	<-deadline.C
	t.Log("browser harness deadline reached; shutting down")
}

// harnessCatalogJSON is the local Chrome version index the harness serves: 136 and
// 135 for both desktop platforms, so the browser can switch between majors.
const harnessCatalogJSON = `{
  "timestamp": "2026-12-07T21:11:45.610Z",
  "versions": [
    {"version": "136.0.7103.113", "revision": "1440670"},
    {"version": "135.0.7049.114", "revision": "1427262"}
  ]
}`

func seedHarnessAccount(t *testing.T, st *store.Store, uid int64, token, nickname string, profile deviceprofile.Profile) *store.Account {
	t.Helper()
	acc, _, err := st.UpsertAccountWithProfile(store.AuthState{
		Token:       token,
		UserID:      uid,
		Nickname:    nickname,
		LoginMethod: "manual_token",
		LastLoginAt: time.Now().UTC(),
	}, nickname, profile)
	if err != nil {
		t.Fatalf("seed account %d: %v", uid, err)
	}
	return acc
}

// describeProfile renders a profile without exposing anything credential-like.
func describeProfile(p deviceprofile.Profile) string {
	return strconv.Itoa(p.ScreenWidth) + "x" + strconv.Itoa(p.ScreenHeight) +
		"/" + strconv.FormatFloat(p.MemoryGB, 'g', -1, 64) + "GB"
}
