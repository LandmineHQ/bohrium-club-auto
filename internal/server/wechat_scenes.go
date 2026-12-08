package server

import (
	"fmt"
	"sync"
	"time"

	"bohrium-club-auto/internal/deviceprofile"
)

// weChatSceneTTL is deliberately longer than weChatBindingTTL: a scene is
// consulted by the phone-binding legs that run after the binding entry is
// created, so it must outlive it.
const weChatSceneTTL = 15 * time.Minute

// maxWeChatScenes bounds the reserved-device table so a stuck browser cannot
// grow it without limit. It matches maxWeChatBindings.
const maxWeChatScenes = 128

type weChatSceneEntry struct {
	profile   deviceprofile.Profile
	expiresAt time.Time
}

// weChatScenes pins the device profile a QR code was issued with, keyed by the
// upstream sceneId. Without it every poll tick and the phone-binding legs would
// draw an independent profile, so one scan would present several devices.
type weChatScenes struct {
	mu      sync.Mutex
	entries map[string]weChatSceneEntry
}

// remember reserves the profile for a scene. Expired entries are purged first; a
// full table is reported as an error rather than evicting a live scene, because
// the caller's QR code would otherwise silently change device mid-flow.
func (s *weChatScenes) remember(sceneID string, profile deviceprofile.Profile, now time.Time) error {
	if sceneID == "" {
		return fmt.Errorf("sceneId 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]weChatSceneEntry)
	}
	for id, entry := range s.entries {
		if !now.Before(entry.expiresAt) {
			delete(s.entries, id)
		}
	}
	if _, exists := s.entries[sceneID]; !exists && len(s.entries) >= maxWeChatScenes {
		return fmt.Errorf("待完成的微信扫码过多，请稍后重新获取二维码")
	}
	s.entries[sceneID] = weChatSceneEntry{profile: profile, expiresAt: now.Add(weChatSceneTTL)}
	return nil
}

// lookup returns the reserved profile for a scene. ok is false when the scene was
// never registered or has expired, which lets the caller fall back to the
// documented default instead of failing the request.
func (s *weChatScenes) lookup(sceneID string, now time.Time) (deviceprofile.Profile, bool) {
	if sceneID == "" {
		return deviceprofile.Profile{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[sceneID]
	if !ok {
		return deviceprofile.Profile{}, false
	}
	if !now.Before(entry.expiresAt) {
		delete(s.entries, sceneID)
		return deviceprofile.Profile{}, false
	}
	return entry.profile, true
}

// forget drops a scene once its login completed, so a replayed sceneId cannot
// reuse the reserved device.
func (s *weChatScenes) forget(sceneID string) {
	if sceneID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, sceneID)
}
