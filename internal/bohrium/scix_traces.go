package bohrium

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// OTLP/HTTP JSON envelope used by the desktop host's trace outbox. The gateway
// reuses the same shape and attribute names so spans land in the same views.

// OTLPValue is the typed attribute value wrapper.
type OTLPValue struct {
	StringValue *string `json:"stringValue,omitempty"`
	IntValue    *string `json:"intValue,omitempty"`
}

// OTLPAttribute is one span/resource attribute.
type OTLPAttribute struct {
	Key   string    `json:"key"`
	Value OTLPValue `json:"value"`
}

// OTLPSpanStatus mirrors the OTLP status object.
type OTLPSpanStatus struct {
	Code int `json:"code"`
}

// OTLPSpan is a single span.
type OTLPSpan struct {
	TraceID           string          `json:"traceId"`
	SpanID            string          `json:"spanId"`
	ParentSpanID      string          `json:"parentSpanId,omitempty"`
	Name              string          `json:"name"`
	Kind              int             `json:"kind"`
	StartTimeUnixNano string          `json:"startTimeUnixNano"`
	EndTimeUnixNano   string          `json:"endTimeUnixNano"`
	Attributes        []OTLPAttribute `json:"attributes,omitempty"`
	Status            OTLPSpanStatus  `json:"status"`
}

// OTLPScopeSpans groups spans by instrumentation scope.
type OTLPScopeSpans struct {
	Scope OTLPScope  `json:"scope"`
	Spans []OTLPSpan `json:"spans"`
}

// OTLPScope identifies the instrumentation scope.
type OTLPScope struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// OTLPResource wraps resource attributes.
type OTLPResource struct {
	Attributes []OTLPAttribute `json:"attributes"`
}

// OTLPResourceSpans is the top-level resourceSpans entry.
type OTLPResourceSpans struct {
	Resource   OTLPResource     `json:"resource"`
	ScopeSpans []OTLPScopeSpans `json:"scopeSpans"`
}

// OTLPPacket is the OTLP/HTTP JSON body.
type OTLPPacket struct {
	ResourceSpans []OTLPResourceSpans `json:"resourceSpans"`
}

// StringAttr builds a string attribute.
func StringAttr(key, value string) OTLPAttribute {
	v := value
	return OTLPAttribute{Key: key, Value: OTLPValue{StringValue: &v}}
}

// IntAttr builds an int attribute rendered as a string, as OTLP JSON expects.
func IntAttr(key, value string) OTLPAttribute {
	v := value
	return OTLPAttribute{Key: key, Value: OTLPValue{IntValue: &v}}
}

// UploadSciXTracePayload posts an OTLP telemetry document to the account's trace
// collector and validates both the business envelope and OTLP partial success.
func (c *Client) UploadSciXTracePayload(ctx context.Context, payload any, traceparent string) error {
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoints.AgentBase+"/api/v1/scix-local-traces", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if !IsValidTraceparent(traceparent) {
		traceparent = NewTraceparent()
	}
	req.Header.Set("traceparent", traceparent)
	resp, err := c.http.DoNative(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("scix-local-traces returned HTTP %d", resp.StatusCode)
	}
	ack, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read scix-local-traces response: %w", err)
	}
	ack, err = sciXResponseData(ack, "scix-local-traces")
	if err != nil || len(bytes.TrimSpace(ack)) == 0 {
		return err
	}
	var result struct {
		PartialSuccess *struct {
			RejectedSpans json.Number `json:"rejectedSpans"`
			ErrorMessage  string      `json:"errorMessage"`
		} `json:"partialSuccess"`
	}
	if err := json.Unmarshal(ack, &result); err != nil {
		return fmt.Errorf("decode scix-local-traces acknowledgement: %w", err)
	}
	if result.PartialSuccess != nil {
		rejected, err := sciXBillingInteger(result.PartialSuccess.RejectedSpans)
		if err != nil || rejected < 0 {
			return fmt.Errorf("invalid scix-local-traces rejectedSpans")
		}
		if rejected > 0 {
			return fmt.Errorf("scix-local-traces rejected %d spans: %s", rejected, result.PartialSuccess.ErrorMessage)
		}
	}
	return nil
}

// UploadSciXTraceSpans posts one OTLP packet to the account's trace collector.
func (c *Client) UploadSciXTraceSpans(ctx context.Context, packet OTLPPacket, traceparent string) error {
	return c.UploadSciXTracePayload(ctx, packet, traceparent)
}
