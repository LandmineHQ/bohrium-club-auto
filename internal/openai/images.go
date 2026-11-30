package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"bohrium-club-auto/internal/bohrium"
)

const (
	defaultImageGenerationModel = "gpt-image-2.5-flare"
	fineImageGenerationModel    = "gpt-image-2.5-sunburst"
)

// imageGenerationRequest exposes the synchronous JSON image generation contract
// supported by the Bohrium SciX desktop client (n=1, size=auto, background=auto,
// response_format=b64_json). Arbitrary dimensions, URL storage, edits, and
// streaming are intentionally rejected.
type imageGenerationRequest struct {
	Model          string `json:"model"`
	Prompt         string `json:"prompt"`
	N              int    `json:"n"`
	Size           string `json:"size"`
	Quality        string `json:"quality"`
	Background     string `json:"background"`
	OutputFormat   string `json:"output_format"`
	ResponseFormat string `json:"response_format"`
}

func decodeImageGenerationRequest(body []byte) (imageGenerationRequest, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return imageGenerationRequest{}, fmt.Errorf("Request body must be a JSON object")
	}
	allowed := map[string]bool{
		"model": true, "prompt": true, "n": true, "size": true,
		"quality": true, "background": true, "output_format": true,
		"response_format": true,
	}
	var unknown []string
	for name := range fields {
		if !allowed[name] {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return imageGenerationRequest{}, fmt.Errorf("Unsupported image generation parameter: %s", unknown[0])
	}
	for name, value := range fields {
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return imageGenerationRequest{}, fmt.Errorf("Image generation parameter %s must not be null", name)
		}
	}
	req := imageGenerationRequest{
		Model: defaultImageGenerationModel, N: 1, Size: "auto", Quality: "medium",
		Background: "auto", OutputFormat: "png", ResponseFormat: "b64_json",
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return imageGenerationRequest{}, fmt.Errorf("Image generation parameters have invalid types")
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return imageGenerationRequest{}, fmt.Errorf("prompt must be a non-empty string")
	}
	switch req.Model {
	case "standard":
		req.Model = defaultImageGenerationModel
	case "fine":
		req.Model = fineImageGenerationModel
	case defaultImageGenerationModel, fineImageGenerationModel:
	default:
		return imageGenerationRequest{}, fmt.Errorf("model must be standard, fine, %s, or %s", defaultImageGenerationModel, fineImageGenerationModel)
	}
	if req.N != 1 {
		return imageGenerationRequest{}, fmt.Errorf("Only n=1 is supported for image generation")
	}
	if req.Size != "auto" {
		return imageGenerationRequest{}, fmt.Errorf("Only size=auto is supported; describe the aspect ratio in prompt")
	}
	switch req.Quality {
	case "low", "medium", "high", "auto":
	default:
		return imageGenerationRequest{}, fmt.Errorf("quality must be low, medium, high, or auto")
	}
	if req.Background != "auto" {
		return imageGenerationRequest{}, fmt.Errorf("Only background=auto is supported")
	}
	if req.OutputFormat != "png" && req.OutputFormat != "jpeg" {
		return imageGenerationRequest{}, fmt.Errorf("output_format must be png or jpeg")
	}
	if req.ResponseFormat != "b64_json" {
		return imageGenerationRequest{}, fmt.Errorf("Only response_format=b64_json is supported")
	}
	return req, nil
}

func (g *Gateway) handleImageGenerations(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		g.fail(w, r.Context(), newGatewayError("read_error").WithDetail(err.Error()), failOptions{})
		return
	}
	if len(body) > maxRequestBodyBytes {
		g.fail(w, r.Context(), newGatewayError("payload_too_large"), failOptions{})
		return
	}
	if sc := scopeFrom(r.Context()); sc != nil {
		sc.rememberInbound(r, body)
	}
	req, err := decodeImageGenerationRequest(body)
	if err != nil {
		g.fail(w, r.Context(), newGatewayError("invalid_image_request").WithMessage(err.Error()).WithDetail(err.Error()), failOptions{})
		return
	}
	// response_format is a local compatibility option. The native desktop client
	// always expects data[].b64_json without sending response_format upstream.
	payload, err := json.Marshal(map[string]any{
		"model": req.Model, "prompt": req.Prompt, "n": req.N, "size": req.Size,
		"quality": req.Quality, "background": req.Background, "output_format": req.OutputFormat,
	})
	if err != nil {
		g.fail(w, r.Context(), newGatewayError("marshal_error").WithDetail(err.Error()), failOptions{})
		return
	}
	if sc := scopeFrom(r.Context()); sc != nil {
		sc.rememberUpstreamRequest("/images/generations", payload, "", "")
	}
	g.serveNativeService(w, r, nativeServiceCall{
		Model: req.Model, Question: req.Prompt, Purpose: "generate_image",
		UpstreamAPI: "images/generations", Preflight: false,
		Invoke: func(ctx context.Context, cli *bohrium.Client, execution, traceparent string) (*http.Response, error) {
			return cli.DoSciXLLM(ctx, "/images/generations", payload, false, execution, traceparent)
		},
		Decode: decodeImageGenerationResponse,
	})
}

func decodeImageGenerationResponse(body []byte) ([]byte, UsageMetrics, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil || envelope == nil {
		return nil, UsageMetrics{}, fmt.Errorf("Image response must be a JSON object")
	}
	if raw, ok := envelope["error"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, UsageMetrics{}, fmt.Errorf("Image response contains an error")
	}
	var data []map[string]json.RawMessage
	if err := json.Unmarshal(envelope["data"], &data); err != nil || len(data) == 0 {
		return nil, UsageMetrics{}, fmt.Errorf("Image response contains no image data")
	}
	for _, image := range data {
		var encoded string
		if err := json.Unmarshal(image["b64_json"], &encoded); err != nil || encoded == "" {
			return nil, UsageMetrics{}, fmt.Errorf("Image response is missing b64_json")
		}
		decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil || len(decoded) == 0 {
			return nil, UsageMetrics{}, fmt.Errorf("Image response contains invalid base64 image data")
		}
	}
	if raw, ok := envelope["created"]; ok {
		var created int64
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &created) != nil || created < 0 {
			return nil, UsageMetrics{}, fmt.Errorf("Image response has an invalid created timestamp")
		}
	} else {
		envelope["created"], _ = json.Marshal(time.Now().Unix())
	}

	// Image APIs can return token usage, but no token counts or photon price are
	// inferred when usage is absent. Photon settlement is handled by the run layer.
	var metrics UsageMetrics
	if raw, ok := envelope["usage"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		var usage struct {
			InputTokens        int64 `json:"input_tokens"`
			OutputTokens       int64 `json:"output_tokens"`
			TotalTokens        int64 `json:"total_tokens"`
			InputTokensDetails struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		}
		if err := json.Unmarshal(raw, &usage); err != nil || usage.InputTokens < 0 || usage.OutputTokens < 0 || usage.TotalTokens < 0 || usage.InputTokensDetails.CachedTokens < 0 {
			return nil, UsageMetrics{}, fmt.Errorf("Image response has invalid token usage")
		}
		metrics = UsageMetrics{
			PromptTokens: usage.InputTokens, CompletionTokens: usage.OutputTokens,
			TotalTokens: usage.TotalTokens, CachedTokens: usage.InputTokensDetails.CachedTokens,
		}
	}
	// Raw JSON fields preserve native usage details, revised_prompt, size, quality,
	// and other valid image response metadata without converting them into text.
	out, err := json.Marshal(envelope)
	if err != nil {
		return nil, UsageMetrics{}, err
	}
	return out, metrics, nil
}
