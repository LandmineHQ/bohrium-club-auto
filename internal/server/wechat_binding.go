package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/deviceprofile"
)

const weChatBindingTTL = 10 * time.Minute
const maxWeChatBindings = 128

type weChatBindingEntry struct {
	sceneID   string
	identity  bohrium.WeChatBindingIdentity
	expiresAt time.Time
	busy      bool
}

// Binding identities never enter SQLite, browser storage, URLs, or API bodies.
// Each opaque reference is scoped to one observed QR scene and has a hard TTL.
type weChatBindingSessions struct {
	mu      sync.Mutex
	entries map[string]weChatBindingEntry
}

func (s *weChatBindingSessions) remember(sceneID string, identity bohrium.WeChatBindingIdentity, now time.Time) (string, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]weChatBindingEntry)
	}
	for id, entry := range s.entries {
		if !now.Before(entry.expiresAt) {
			delete(s.entries, id)
			continue
		}
		if entry.sceneID == sceneID {
			if entry.identity == identity {
				return id, entry.expiresAt, nil
			}
			delete(s.entries, id)
		}
	}
	if len(s.entries) >= maxWeChatBindings {
		return "", time.Time{}, fmt.Errorf("待完成的微信绑定过多，请稍后重新扫码")
	}
	var random [24]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", time.Time{}, fmt.Errorf("无法创建微信绑定会话，请重新扫码")
	}
	id := hex.EncodeToString(random[:])
	expiresAt := now.Add(weChatBindingTTL)
	s.entries[id] = weChatBindingEntry{sceneID: sceneID, identity: identity, expiresAt: expiresAt}
	return id, expiresAt, nil
}

func (s *weChatBindingSessions) lookup(id string, now time.Time, begin bool) (bohrium.WeChatBindingIdentity, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[id]
	if !ok || !now.Before(entry.expiresAt) {
		delete(s.entries, id)
		return bohrium.WeChatBindingIdentity{}, http.StatusGone
	}
	if entry.busy {
		return bohrium.WeChatBindingIdentity{}, http.StatusConflict
	}
	if begin {
		entry.busy = true
		s.entries[id] = entry
	}
	return entry.identity, http.StatusOK
}

func (s *weChatBindingSessions) finish(id string, success bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if success {
		delete(s.entries, id)
	} else if entry, ok := s.entries[id]; ok {
		entry.busy = false
		s.entries[id] = entry
	}
}

// sceneIDFor reports the QR scene a binding reference belongs to, so the binding
// legs can present the same device the QR code was issued from. It is read-only:
// it neither takes the busy slot nor extends the entry's TTL.
func (s *weChatBindingSessions) sceneIDFor(id string, now time.Time) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[id]
	if !ok || !now.Before(entry.expiresAt) {
		return "", false
	}
	return entry.sceneID, true
}

// deviceProfileForBinding resolves the device profile reserved for a binding
// reference's QR scene. ok is false when the binding, its scene, or the reserved
// entry has expired, and the caller must then fall back to the default device.
func (s *Server) deviceProfileForBinding(bindingID string, now time.Time) (deviceprofile.Profile, bool) {
	sceneID, ok := s.weChatBindings.sceneIDFor(bindingID, now)
	if !ok {
		return deviceprofile.Profile{}, false
	}
	return s.weChatScenes.lookup(sceneID, now)
}

type weChatBindingRequest struct {
	BindingID    string `json:"bindingId"`
	Target       string `json:"target"`
	CountryCode  string `json:"countryCode"`
	Code         string `json:"code"`
	Label        string `json:"label"`
	Ticket       string `json:"ticket"`
	RandStr      string `json:"randStr"`
	CaptchaAppID int64  `json:"captchaAppId"`
}

func decodeWeChatBindingRequest(w http.ResponseWriter, r *http.Request) (*weChatBindingRequest, bool) {
	var body weChatBindingRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效的微信绑定请求"})
		return nil, false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效的微信绑定请求"})
		return nil, false
	}
	body.BindingID = strings.TrimSpace(body.BindingID)
	body.Target = strings.TrimSpace(body.Target)
	if body.Target == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请输入需要绑定的手机号"})
		return nil, false
	}
	return &body, true
}

func writeWeChatBindingSessionError(w http.ResponseWriter, status int) {
	message := "微信绑定会话已过期或失效，请重新获取二维码并扫码"
	if status == http.StatusConflict {
		message = "微信绑定正在处理中，请勿重复提交"
	}
	writeJSON(w, status, map[string]any{"ok": false, "error": message})
}

func (s *Server) handleWeChatBindingCode(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeWeChatBindingRequest(w, r)
	if !ok {
		return
	}
	if _, status := s.weChatBindings.lookup(body.BindingID, time.Now().UTC(), false); status != http.StatusOK {
		writeWeChatBindingSessionError(w, status)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	proof := &bohrium.CaptchaProof{Ticket: body.Ticket, RandStr: body.RandStr, CaptchaAppID: body.CaptchaAppID}
	cli := s.mgr.Ephemeral()
	if candidate, ok := s.deviceProfileForBinding(body.BindingID, time.Now().UTC()); ok {
		cli = s.mgr.EphemeralWithProfile(candidate)
	}
	if err := cli.SendWeChatBindingCode(ctx, body.Target, body.CountryCode, proof); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "验证码已发送"})
}

func (s *Server) handleWeChatBindingComplete(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeWeChatBindingRequest(w, r)
	if !ok {
		return
	}
	identity, status := s.weChatBindings.lookup(body.BindingID, time.Now().UTC(), true)
	if status != http.StatusOK {
		writeWeChatBindingSessionError(w, status)
		return
	}
	success := false
	defer func() { s.weChatBindings.finish(body.BindingID, success) }()
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	cli, scope := s.mgr.ForLogin(body.Label)
	if candidate, ok := s.deviceProfileForBinding(body.BindingID, time.Now().UTC()); ok {
		cli, scope = s.mgr.ForLoginWithProfile(body.Label, candidate)
	}
	if _, err := cli.BindWeChatPhone(ctx, identity, body.Target, body.CountryCode, body.Code); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	success = true
	s.finalizeLoginResponse(ctx, w, scope)
}
