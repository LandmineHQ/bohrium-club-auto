package server

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/deviceprofile"
)

func sceneTestProfile(width int) deviceprofile.Profile {
	return deviceprofile.Profile{
		PresetID:     "win-chrome-136",
		ScreenWidth:  width,
		ScreenHeight: 1080,
		MemoryGB:     8,
		UserAgent:    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36",
	}
}

func TestWeChatScenesRoundTrip(t *testing.T) {
	var scenes weChatScenes
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	want := sceneTestProfile(2560)
	if err := scenes.remember("scene-1", want, now); err != nil {
		t.Fatalf("remember: %v", err)
	}
	got, ok := scenes.lookup("scene-1", now.Add(time.Minute))
	if !ok {
		t.Fatal("reserved profile was not found on a later poll")
	}
	if !got.Same(want) {
		t.Fatalf("scene profile = %+v, want %+v", got, want)
	}
}

func TestWeChatScenesExpireAndPurge(t *testing.T) {
	var scenes weChatScenes
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	if err := scenes.remember("scene-1", sceneTestProfile(1920), now); err != nil {
		t.Fatalf("remember: %v", err)
	}
	if _, ok := scenes.lookup("scene-1", now.Add(weChatSceneTTL)); ok {
		t.Fatal("scene survived its hard TTL")
	}
	// A lookup at the TTL boundary must both miss and remove the entry, so the
	// capacity counted below cannot include it.
	if len(scenes.entries) != 0 {
		t.Fatalf("expired entry was not purged: %d entries", len(scenes.entries))
	}
}

func TestWeChatScenesCapacityIsBoundedAndNotEvicted(t *testing.T) {
	var scenes weChatScenes
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	firstKey := ""
	for i := 0; i < maxWeChatScenes; i++ {
		sceneID := fmt.Sprintf("scene-%d", i)
		if i == 0 {
			firstKey = sceneID
		}
		if err := scenes.remember(sceneID, sceneTestProfile(1920+i), now); err != nil {
			t.Fatalf("remember %d: %v", i, err)
		}
	}
	if err := scenes.remember("overflow", sceneTestProfile(1600), now); err == nil {
		t.Fatal("scene table grew past its bound")
	}
	// Re-registering an existing scene is an update, not a new entry, and must
	// still succeed at capacity.
	if err := scenes.remember(firstKey, sceneTestProfile(1600), now); err != nil {
		t.Fatalf("re-registering a live scene failed at capacity: %v", err)
	}
	// Expired scenes are reclaimed before the bound is enforced.
	if _, ok := scenes.lookup(firstKey, now.Add(2*weChatSceneTTL)); ok {
		t.Fatal("scene did not expire")
	}
	if err := scenes.remember("after-expiry", sceneTestProfile(1680), now.Add(2*weChatSceneTTL)); err != nil {
		t.Fatalf("expired scenes were not reclaimed: %v", err)
	}
}

func TestWeChatScenesForgetRemovesEntry(t *testing.T) {
	var scenes weChatScenes
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	if err := scenes.remember("scene-1", sceneTestProfile(1920), now); err != nil {
		t.Fatalf("remember: %v", err)
	}
	scenes.forget("scene-1")
	if _, ok := scenes.lookup("scene-1", now); ok {
		t.Fatal("forgotten scene was still resolvable")
	}
	scenes.forget("never-registered")
	scenes.forget("")
}

func TestWeChatScenesEmptySceneIDIsRejected(t *testing.T) {
	var scenes weChatScenes
	now := time.Now().UTC()
	if err := scenes.remember("", sceneTestProfile(1920), now); err == nil {
		t.Fatal("empty sceneId was accepted")
	}
	if _, ok := scenes.lookup("", now); ok {
		t.Fatal("empty sceneId resolved a profile")
	}
}

func TestWeChatScenesConcurrentAccess(t *testing.T) {
	var scenes weChatScenes
	now := time.Now().UTC()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			sceneID := "scene-" + time.Duration(n).String()
			for k := 0; k < 32; k++ {
				_ = scenes.remember(sceneID, sceneTestProfile(1920), now)
				_, _ = scenes.lookup(sceneID, now)
				scenes.forget(sceneID)
			}
		}(i)
	}
	wg.Wait()
}

// TestWeChatBindingScenePinsDevice proves a binding reference resolves back to the
// scene it was created from, which is what keeps the phone-binding legs on one
// device.
func TestWeChatBindingScenePinsDevice(t *testing.T) {
	srv, _, _ := setupTestServer(t)
	now := time.Now().UTC()
	want := sceneTestProfile(2880)
	if err := srv.weChatScenes.remember("scene-pinned", want, now); err != nil {
		t.Fatalf("remember scene: %v", err)
	}
	bindingID, _, err := srv.weChatBindings.remember("scene-pinned", bohrium.WeChatBindingIdentity{OpenID: "open-pinned", UnionID: "union-pinned"}, now)
	if err != nil {
		t.Fatalf("remember binding: %v", err)
	}
	got, ok := srv.deviceProfileForBinding(bindingID, now)
	if !ok {
		t.Fatal("binding did not resolve to its scene profile")
	}
	if !got.Same(want) {
		t.Fatalf("binding device = %+v, want %+v", got, want)
	}
	// An unknown binding falls back rather than inventing a device.
	if _, ok := srv.deviceProfileForBinding("no-such-binding", now); ok {
		t.Fatal("unknown binding resolved a device profile")
	}
}
