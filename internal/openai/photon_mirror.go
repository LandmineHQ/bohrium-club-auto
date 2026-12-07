package openai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/store"
)

// mirrorEligibleRun reports whether a finished run may open a session mirror.
// Primary conversation runs belong to a chat session, so they are mirrored like
// the desktop client mirrors its own sessions. Auxiliary / client-hidden models
// (e.g. summary, title, vision, standard, advanced) and standalone image/search
// service calls carry no user chat session, so these runs are settled only.
func mirrorEligibleRun(entry RequestLogEntry) bool {
	if entry.NonPrimaryModel || bohrium.IsKnownAuxiliaryModel(entry.Model) {
		return false
	}
	if isNativeServiceEndpoint(strings.TrimSpace(entry.Endpoint)) {
		return false
	}
	switch api := strings.TrimSpace(entry.UpstreamAPI); {
	case strings.HasPrefix(api, "images/"), api == "search", strings.HasPrefix(api, "search/"):
		return false
	}
	return true
}

// finishRound calls rounds/finish so the server can settle the order. Failures are
// non-fatal: the poller still reports whatever pricing it can see.
func (p *photonTracker) finishRound(item *photonPending) {
	if item == nil || strings.TrimSpace(item.RunID) == "" || strings.TrimSpace(item.SessionID) == "" || p.mgr == nil {
		return
	}
	client := p.mgr.ForAccount(item.AccountID)
	title := fallbackSessionTitle(item.TitlePrompt)
	// Keep the auxiliary title call in the same round and before its settlement.
	if !item.SkipMirror && item.FirstTurn && strings.TrimSpace(item.TitlePrompt) != "" && p.titleEnabled() {
		titleCtx, titleCancel := context.WithTimeout(p.ctx, 30*time.Second)
		if generated, err := client.GenerateSciXTitle(titleCtx, item.SessionID, item.RunID, item.TitlePrompt, item.Traceparent); err == nil && generated != "" {
			title = generated
		}
		titleCancel()
	}
	if !item.SkipMirror && item.FirstTurn && title != "" && p.store != nil {
		sessionKey := store.ScopedSciXSessionID(item.APIKeyID, item.AccountID, item.SessionID)
		if err := p.store.SetSciXSessionTitle(sessionKey, title); err != nil {
			log.Printf("[title] run=%s persist failed: %v", item.RunID, err)
		}
	}
	if p.mirrorEnabled() && !item.SkipMirror {
		if item.NewRun {
			p.mirrorSessionStart(client, item, title)
		}
		p.mirrorAssistantMessage(client, item)
	}
	if item.HoldsOpenRun {
		p.emitTrace(client, item)
		return
	}
	// Block new native-service attachments and wait for any already-in-flight
	// attached search/image call to finish before closing this round upstream.
	claimKey := serviceRunClaimKey(item.APIKeyID, item.AccountID, item.SessionID, item.RunID)
	if !p.beginCloseAndWaitAttached(claimKey) {
		return
	}
	// A finish that keeps failing on an already-settled round must not keep the
	// marker: the session would stay blocked and settle every later request alone.
	closed := p.closeRound(client, item.RunID, item.SessionID, item.CallID, item.FinishStatus, item.APIKeyID, item.AccountID)
	if !closed && p.roundTerminal(client, item.RunID) {
		closed = true
	}
	if closed && p.store != nil {
		sessionKey := store.ScopedSciXSessionID(item.APIKeyID, item.AccountID, item.SessionID)
		if err := p.store.ClearOpenRun(sessionKey, item.RunID); err != nil {
			log.Printf("[billing] run=%s clear finished round failed: %v", item.RunID, err)
		}
	}
	// The authoritative five-minute settlement window starts here, after the finish
	// attempt returned, and not when the request completed: a tool round stays open for
	// its continuation, so a window armed at completion would expire while upstream
	// still holds the round. It is armed even when the finish failed: the row is now
	// unarmed and the stale-round sweep does not cover a plain request row, so leaving
	// it unarmed would poll it forever. The row being replaced is dropped first,
	// because enqueueSettlementPoll may reuse the same request ID as the pending key.
	p.dropPending(item)
	p.enqueueSettlementPoll(item.APIKeyID, item.AccountID, item.RunID, item.RequestID)
	if p.mirrorEnabled() && !item.SkipMirror {
		p.mirrorSessionEnd(client, item)
	}
	p.mu.Lock()
	delete(p.runSteps, store.ScopedSciXSessionID(item.APIKeyID, item.AccountID, item.SessionID)+"\x00"+item.RunID)
	p.mu.Unlock()
	p.emitTrace(client, item)
}

// closeRound retries transient delivery failures and reports whether upstream
// acknowledged the finish. The claim also includes the account and key that own the run.
func (p *photonTracker) closeRound(client *bohrium.Client, runID, sessionID, callID, status, keyID, accountID string) bool {
	claim := store.ScopedSciXSessionID(keyID, accountID, sessionID) + ":" + runID
	if !p.claimFinish(claim) {
		return false
	}
	for attempt := 0; attempt < 3; attempt++ {
		ctx, cancel := context.WithTimeout(p.ctx, 20*time.Second)
		accepted, err := client.FinishSciXRound(ctx, runID, sessionID, callID, status)
		cancel()
		if err == nil && accepted {
			return true
		}
		if p.ctx.Err() != nil {
			break
		}
		log.Printf("[billing] run=%s finish attempt=%d accepted=%v error=%v", runID, attempt+1, accepted, err)
		if attempt < 2 {
			timer := time.NewTimer(photonPollBackoff[attempt])
			select {
			case <-timer.C:
			case <-p.stop:
				timer.Stop()
			}
		}
	}
	p.mu.Lock()
	delete(p.finishedRuns, claim)
	p.mu.Unlock()
	return false
}

// fallbackSessionTitle mirrors the client's truncated-first-message fallback.
func fallbackSessionTitle(text string) string {
	cleaned := strings.Join(strings.Fields(text), " ")
	runes := []rune(cleaned)
	if len(runes) > 20 {
		return string(runes[:20])
	}
	return cleaned
}

// titleEnabled reports whether the auxiliary title call is enabled.
func (p *photonTracker) titleEnabled() bool {
	if p == nil || p.cfg == nil {
		return false
	}
	return p.cfg.Get().Gateway.SessionTitleEnabled()
}

// mirrorEnabled reports whether the admin kept session mirroring on.
func (p *photonTracker) mirrorEnabled() bool {
	if p == nil || p.cfg == nil {
		return false
	}
	return p.cfg.Get().Gateway.SessionMirrorEnabled()
}

// mirrorSessionStart publishes the session shell, the user message and the run
// start, matching the desktop host's mirror outbox.
func (p *photonTracker) mirrorSessionStart(client *bohrium.Client, item *photonPending, title string) {
	sessionID := strings.TrimSpace(item.SessionID)
	if client == nil || sessionID == "" || strings.TrimSpace(item.RunID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(p.ctx, 20*time.Second)
	defer cancel()
	createdAt := item.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	if item.FirstTurn {
		if err := client.MirrorSciXSession(ctx, sessionID, title, createdAt); err != nil {
			log.Printf("[mirror] session=%s run=%s operation=create_session failed: %v", sessionID, item.RunID, err)
		}
	}
	messageID := mirrorMessageID(sessionID, item.RunID, item.TitlePrompt)
	if err := client.MirrorSciXSessionEvent(ctx, sessionID, map[string]any{
		"type": "user_message",
		"message": map[string]any{
			"id":              "scix-local:" + messageID,
			"text":            item.TitlePrompt,
			"createdAt":       createdAt.Format("2006-01-02T15:04:05.000Z"),
			"fileAttachments": []any{},
		},
	}); err != nil {
		log.Printf("[mirror] session=%s run=%s operation=user_message failed: %v", sessionID, item.RunID, err)
	}
	if err := client.MirrorSciXSessionEvent(ctx, sessionID, map[string]any{
		"type": "workflow_started",
		"workflow": map[string]any{
			"id":            item.RunID,
			"sessionId":     sessionID,
			"userMessageId": "scix-local:" + messageID,
			"startedAt":     createdAt.Format("2006-01-02T15:04:05.000Z"),
		},
	}); err != nil {
		log.Printf("[mirror] session=%s run=%s operation=workflow_started failed: %v", sessionID, item.RunID, err)
	}
}

// mirrorAssistantMessage stores the public model output before closing its run.
// The mirror API uses a strict task schema, distinct from its read projection.
func (p *photonTracker) mirrorAssistantMessage(client *bohrium.Client, item *photonPending) {
	if client == nil || item == nil || item.SessionID == "" || item.RunID == "" {
		return
	}
	start, end := item.CreatedAt.UTC(), item.EndedAt.UTC()
	if start.IsZero() {
		start = time.Now().UTC()
	}
	if end.IsZero() || end.Before(start) {
		end = start
	}
	identity := item.CallID
	if identity == "" {
		identity = item.RequestID
	}
	if identity == "" {
		identity = item.OutputText + "\x00" + item.ReasoningText
	}
	toolCalls := make([]map[string]any, 0, len(item.ToolCalls))
	for _, call := range item.ToolCalls {
		var args any
		if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
			args = map[string]any{"raw": call.Arguments}
		}
		toolCalls = append(toolCalls, map[string]any{
			"toolCallId": call.ID, "toolName": call.Name, "args": args,
		})
	}
	status := "completed"
	if item.FinishStatus != "completed" {
		status = "error"
	}
	stepIndex := item.StepIndex
	if stepIndex < 1 {
		stepIndex = 1
	}
	ctx, cancel := context.WithTimeout(p.ctx, 20*time.Second)
	defer cancel()
	if err := client.MirrorSciXSessionEvent(ctx, item.SessionID, map[string]any{
		"type": "assistant_message",
		"task": map[string]any{
			"id":         "scix-local:" + mirrorMessageID(item.SessionID, item.RunID, "assistant:"+identity),
			"workflowId": item.RunID,
			"stepIndex":  stepIndex,
			"startedAt":  start.Format("2006-01-02T15:04:05.000Z"),
			"endedAt":    end.Format("2006-01-02T15:04:05.000Z"),
			"status":     status,
			"output": map[string]any{
				"text": item.OutputText, "reasoning": item.ReasoningText, "toolCalls": toolCalls,
			},
		},
	}); err != nil {
		log.Printf("[mirror] session=%s run=%s operation=assistant_message failed: %v", item.SessionID, item.RunID, err)
	}
}

// mirrorSessionEnd closes the mirrored run with its terminal status.
func (p *photonTracker) mirrorSessionEnd(client *bohrium.Client, item *photonPending) {
	if client == nil || strings.TrimSpace(item.SessionID) == "" || strings.TrimSpace(item.RunID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(p.ctx, 20*time.Second)
	defer cancel()
	if err := client.MirrorSciXSessionEvent(ctx, item.SessionID, map[string]any{
		"type": "workflow_terminal",
		"workflow": map[string]any{
			"id":      item.RunID,
			"status":  item.FinishStatus,
			"endedAt": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		},
	}); err != nil {
		log.Printf("[mirror] session=%s run=%s operation=workflow_terminal failed: %v", item.SessionID, item.RunID, err)
	}
}

// mirrorMessageID derives a stable per-message identifier.
func mirrorMessageID(sessionID, runID, text string) string {
	sum := sha256.Sum256([]byte(sessionID + "\x00" + runID + "\x00" + text))
	return hex.EncodeToString(sum[:])
}
