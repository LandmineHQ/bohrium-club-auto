package bohrium

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// The desktop host mirrors every local run into the account's cloud history so the
// web console can list it. These endpoints are the cloud side of that outbox.

// MirrorSciXSession creates the session shell (title and creation time).
func (c *Client) MirrorSciXSession(ctx context.Context, sessionID, title string, createdAt time.Time) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return fmt.Errorf("sessionId is required")
	}
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	payload := map[string]any{
		"id":         sessionID,
		"createdAt":  createdAt.UTC().Format("2006-01-02T15:04:05.000Z"),
		"createOnly": true,
	}
	if title = strings.TrimSpace(title); title != "" {
		payload["title"] = title
	}
	return c.putSciXMirror(ctx, "/sessions/"+url.PathEscape(sessionID), payload)
}

// MirrorSciXSessionEvent appends one conversation event to the mirrored session.
func (c *Client) MirrorSciXSessionEvent(ctx context.Context, sessionID string, event map[string]any) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return fmt.Errorf("sessionId is required")
	}
	if len(event) == 0 {
		return fmt.Errorf("event is required")
	}
	return c.putSciXMirror(ctx, "/sessions/"+url.PathEscape(sessionID)+"/events", event)
}

func (c *Client) putSciXMirror(ctx context.Context, path string, payload map[string]any) error {
	if c == nil || c.http == nil {
		return fmt.Errorf("bohrium client is not initialized")
	}
	auth := c.store.GetAuth()
	token := strings.TrimSpace(auth.Token)
	if token == "" {
		return ErrBohriumNotLoggedIn
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	prof := c.ActiveDesktopProfile()
	target := prof.MirrorURL(c.endpoints.AgentBase, path)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	prof.ApplyMirrorHeaders(req, token, NewTraceparent(), newUUIDv4())
	resp, err := c.http.DoNative(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	ack, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read mirror response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("mirror %s returned HTTP %d: %s", path, resp.StatusCode, truncateText(string(ack), 1024))
	}
	_, err = sciXResponseData(ack, "mirror")
	return err
}
