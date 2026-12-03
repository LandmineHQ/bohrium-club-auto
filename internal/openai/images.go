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
	"unicode/utf8"

	"bohrium-club-auto/internal/bohrium"
)

// The image endpoints speak the OpenAI Images contract on the caller side and
// the desktop client's native JSON contract on the upstream side. Both are
// synchronous, return base64 image data, and own their root run.
const (
	defaultImageGenerationModel = "gpt-image-2.5-flare"
	fineImageGenerationModel    = "gpt-image-2.5-sunburst"

	maxImageInputs      = 5
	maxImageInputBytes  = 20 << 20
	maxImagePromptRunes = 32000
	// maxImageFormField bounds one multipart text field; a 32k-character prompt
	// can be 128 KiB once encoded as UTF-8.
	maxImageFormField = 256 << 10
	// maxImageDrainBytes bounds how much of an oversized request body is read
	// before answering 413, so the caller can still read the error instead of
	// seeing a reset connection.
	maxImageDrainBytes = 8 << 20
)

// imageRequest is the normalized form shared by /v1/images/generations and
// /v1/images/edits. The upstream image services accept a single fixed shape:
// n=1, size=auto, background=auto, base64 output, and an optional images array
// of base64 data URLs.
type imageRequest struct {
	Model          string
	Prompt         string
	N              int
	Size           string
	Quality        string
	Background     string
	OutputFormat   string
	ResponseFormat string
	Images         []imageAttachment
}

// imageAttachment is one reference image kept as decoded bytes, so the base64
// data URL is produced exactly once, when the upstream payload is built.
type imageAttachment struct {
	MediaType string
	Data      []byte
}

func newImageRequest() imageRequest {
	return imageRequest{
		Model: defaultImageGenerationModel, N: 1, Size: "auto", Quality: "medium",
		Background: "auto", OutputFormat: "png", ResponseFormat: "b64_json",
	}
}

// imageScalarFields is the ordered, shared scalar surface. Keeping it ordered
// makes validation errors reproducible when several fields are invalid.
var imageScalarFields = []string{
	"prompt", "model", "n", "size", "quality", "background",
	"output_format", "response_format", "stream", "user", "safety_identifier",
}

// Endpoint names and accepted-parameter lists are quoted in every rejection so a
// calling model can retry with a legal body instead of guessing.
const (
	imageGenerationEndpoint = "/v1/images/generations"
	imageEditEndpoint       = "/v1/images/edits"
)

var (
	imageGenerationAccepted = append([]string(nil), imageScalarFields...)
	imageEditJSONAccepted   = append([]string{"images"}, imageScalarFields...)
	imageMultipartAccepted  = append(append([]string(nil), imageScalarFields...), "image")
)

// imageFieldDefaults lets a null-rejection name the value a caller would get by
// omitting the field.
var imageFieldDefaults = map[string]string{
	"prompt": "", "model": defaultImageGenerationModel, "n": "1", "size": "auto",
	"quality": "medium", "background": "auto", "output_format": "png",
	"response_format": "b64_json", "stream": "false", "user": "", "safety_identifier": "",
}

// handleImageGenerations mirrors POST /v1/images/generations onto the native
// synchronous image endpoint.
func (g *Gateway) handleImageGenerations(w http.ResponseWriter, r *http.Request) {
	body, gerr := readImageBody(r, maxRequestBodyBytes)
	if gerr != nil {
		g.fail(w, r.Context(), gerr, failOptions{})
		return
	}
	if sc := scopeFrom(r.Context()); sc != nil {
		sc.rememberInbound(r, body)
	}
	req, err := decodeImageGenerationRequest(body)
	if err != nil {
		g.fail(w, r.Context(), normalizeRequestError(err), failOptions{})
		return
	}
	g.serveImageCall(w, r, req, "images/generations")
}

// serveImageCall runs one synchronous native image request in its own root run.
// The caller body is already validated, so the upstream payload is fixed.
func (g *Gateway) serveImageCall(w http.ResponseWriter, r *http.Request, req imageRequest, upstreamAPI string) {
	payload, err := buildImagePayload(req)
	if err != nil {
		g.fail(w, r.Context(), newGatewayError("marshal_error").WithDetail(err.Error()), failOptions{})
		return
	}
	if sc := scopeFrom(r.Context()); sc != nil {
		sc.rememberUpstreamRequest("/"+upstreamAPI, payload, "", "")
	}
	g.serveNativeService(w, r, nativeServiceCall{
		Model: req.Model, Question: req.Prompt, Purpose: "generate_image",
		UpstreamAPI: upstreamAPI, Preflight: false,
		Invoke: func(ctx context.Context, cli *bohrium.Client, execution, traceparent string) (*http.Response, error) {
			return cli.DoSciXLLM(ctx, "/"+upstreamAPI, payload, false, execution, traceparent)
		},
		Decode: decodeImageGenerationResponse,
	})
}

func readImageBody(r *http.Request, limit int64) ([]byte, *GatewayError) {
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, newGatewayError("read_error").WithDetail(err.Error())
	}
	if int64(len(body)) > limit {
		// Consume the remainder of what the caller is already sending; answering
		// while the body is still in flight resets the connection on some stacks.
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxImageDrainBytes))
		return nil, newGatewayError("payload_too_large")
	}
	return body, nil
}

func decodeImageGenerationRequest(body []byte) (imageRequest, error) {
	fields, err := decodeImageJSONObject(body)
	if err != nil {
		return imageRequest{}, err
	}
	if err := rejectUnknownImageFields(fields, imageGenerationAccepted, imageGenerationEndpoint); err != nil {
		return imageRequest{}, err
	}
	req := newImageRequest()
	if err := parseImageJSONScalars(fields, &req); err != nil {
		return imageRequest{}, err
	}
	if err := validateImageRequest(&req); err != nil {
		return imageRequest{}, err
	}
	return req, nil
}

// decodeImageJSONObject accepts exactly one JSON object; null, arrays, and
// trailing values are rejected so a malformed body never reaches validation.
func decodeImageJSONObject(body []byte) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&fields); err != nil || fields == nil {
		return nil, invalidRequest("invalid_json", "", "Request body must be a JSON object")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, invalidRequest("invalid_json", "", "Request body must contain exactly one JSON object")
	}
	return fields, nil
}

func rejectUnknownImageFields(fields map[string]json.RawMessage, allowed []string, endpoint string) error {
	var unknown []string
	for name := range fields {
		if !containsString(allowed, name) {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	return unknownParameter(endpoint, unknown[0], allowed)
}

// rejectUnsupportedImageFields rejects parameters that this deployment cannot
// honor at all, before the generic unknown-field check can label them as typos.
func rejectUnsupportedImageFields(fields map[string]json.RawMessage, names ...string) error {
	for _, name := range names {
		if _, ok := fields[name]; !ok {
			continue
		}
		switch name {
		case "mask", "markup":
			return invalidRequestf("unsupported_parameter", name, `%q is not supported: this deployment edits the whole image and has no area-mask contract. Remove %q and describe the change in "prompt".`, name, name)
		default:
			return invalidRequestf("unsupported_parameter", name, `%q is not supported by this deployment; remove it.`, name)
		}
	}
	return nil
}

// parseImageJSONScalars fills the shared scalar fields in a fixed order. Explicit
// null is rejected instead of silently defaulted, so a client bug stays visible.
func parseImageJSONScalars(fields map[string]json.RawMessage, req *imageRequest) error {
	for _, name := range imageScalarFields {
		if raw, ok := fields[name]; ok && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			if fallback := imageFieldDefaults[name]; fallback != "" {
				return invalidRequestf("invalid_image_request", name, `%q must not be null; omit it to use the default %q.`, name, fallback)
			}
			return invalidRequestf("invalid_image_request", name, `%q must not be null; omit it.`, name)
		}
	}
	for _, field := range []struct {
		name   string
		target *string
	}{
		{"prompt", &req.Prompt}, {"model", &req.Model}, {"size", &req.Size},
		{"quality", &req.Quality}, {"background", &req.Background},
		{"output_format", &req.OutputFormat}, {"response_format", &req.ResponseFormat},
	} {
		raw, ok := fields[field.name]
		if !ok {
			continue
		}
		if err := json.Unmarshal(raw, field.target); err != nil {
			return invalidRequestf("invalid_image_request", field.name, `%q must be a string.`, field.name)
		}
	}
	if raw, ok := fields["n"]; ok {
		if err := json.Unmarshal(raw, &req.N); err != nil {
			return invalidRequest("invalid_image_request", "n",
				`"n" must be the integer 1 (this deployment returns one image per request).`)
		}
	}
	if raw, ok := fields["stream"]; ok {
		var stream bool
		if err := json.Unmarshal(raw, &stream); err != nil {
			return invalidRequest("invalid_image_request", "stream",
				`"stream" must be a boolean; send false or omit it.`)
		}
		if stream {
			return invalidRequest("unsupported_parameter", "stream",
				`"stream" must be false or omitted: responses are returned as one synchronous JSON body, never as SSE.`)
		}
	}
	for _, name := range []string{"user", "safety_identifier"} {
		raw, ok := fields[name]
		if !ok {
			continue
		}
		var ignored string
		if err := json.Unmarshal(raw, &ignored); err != nil {
			return invalidRequestf("invalid_image_request", name, `%q must be a string when provided, or omitted.`, name)
		}
	}
	return nil
}

// validateImageRequest applies the cross-cutting checks and maps the values the
// upstream image services cannot honor onto explicit errors. Every string field
// is trimmed before comparison, so surrounding whitespace never decides whether
// a caller is rejected.
func validateImageRequest(req *imageRequest) error {
	req.Prompt = strings.TrimSpace(req.Prompt)
	if req.Prompt == "" {
		return invalidRequestf("invalid_image_request", "prompt", `"prompt" is required: a non-empty description of the image or edit, at most %d characters.`, maxImagePromptRunes)
	}
	if utf8.RuneCountInString(req.Prompt) > maxImagePromptRunes {
		return invalidRequestf("invalid_image_request", "prompt", `"prompt" must be at most %d characters (received %d); shorten it and retry.`, maxImagePromptRunes, utf8.RuneCountInString(req.Prompt))
	}

	switch model := strings.TrimSpace(req.Model); model {
	case "standard":
		req.Model = defaultImageGenerationModel
	case "fine":
		req.Model = fineImageGenerationModel
	case defaultImageGenerationModel, fineImageGenerationModel:
		req.Model = model
	default:
		return invalidRequestf("invalid_image_request", "model", `"model" must be one of: standard, fine, %s, %s.`, defaultImageGenerationModel, fineImageGenerationModel)
	}

	if req.N < 1 || req.N > 10 {
		return invalidRequestf("invalid_image_request", "n", `"n" must be the integer 1 (received %d); this deployment returns one image per request.`, req.N)
	}
	if req.N != 1 {
		return invalidRequest("unsupported_parameter", "n",
			`"n" must be 1: this deployment returns one image per call. Send one request per image instead.`)
	}
	req.Size = strings.TrimSpace(req.Size)
	if req.Size != "auto" {
		received := strings.TrimSpace(truncateRunes(req.Size, 32))
		if received == "" {
			return invalidRequest("unsupported_parameter", "size",
				`"size" must be "auto": this deployment always renders at the model's default size. Describe the desired aspect ratio in "prompt" instead of a pixel size.`)
		}
		return invalidRequestf("unsupported_parameter", "size",
			`"size" must be "auto": this deployment always renders at the model's default size. Describe the desired aspect ratio in "prompt" instead of a pixel size such as %q.`, received)
	}
	switch quality := strings.ToLower(strings.TrimSpace(req.Quality)); quality {
	case "low", "medium", "high", "auto":
		req.Quality = quality
	case "standard":
		req.Quality = "medium"
	case "hd":
		req.Quality = "high"
	default:
		return invalidRequest("invalid_image_request", "quality",
			`"quality" must be one of: low, medium, high, auto (aliases: standard=medium, hd=high).`)
	}
	req.Background = strings.TrimSpace(req.Background)
	if req.Background != "auto" {
		return invalidRequest("unsupported_parameter", "background",
			`"background" must be "auto": transparent and opaque backgrounds are not supported by the upstream image service.`)
	}
	req.OutputFormat = strings.TrimSpace(req.OutputFormat)
	switch req.OutputFormat {
	case "png", "jpeg":
	default:
		return invalidRequestf("unsupported_parameter", "output_format", `"output_format" must be "png" or "jpeg" (webp is not supported); received %q.`, truncateRunes(req.OutputFormat, 32))
	}
	req.ResponseFormat = strings.TrimSpace(req.ResponseFormat)
	if req.ResponseFormat != "b64_json" {
		return invalidRequest("unsupported_parameter", "response_format",
			`"response_format" must be "b64_json": images are returned inline as base64, and hosted "url" responses are not offered.`)
	}
	return nil
}

// buildImagePayload renders the exact JSON the desktop image client sends; the
// data URL images array is appended only for edit requests. Each attachment is
// base64-encoded here and not retained, so a large edit keeps one copy of the
// encoded payload rather than one copy per representation.
func buildImagePayload(req imageRequest) ([]byte, error) {
	payload := map[string]any{
		"model": req.Model, "prompt": req.Prompt, "n": req.N, "size": req.Size,
		"quality": req.Quality, "background": req.Background, "output_format": req.OutputFormat,
	}
	if len(req.Images) > 0 {
		images := make([]map[string]string, 0, len(req.Images))
		for _, image := range req.Images {
			images = append(images, map[string]string{
				"image_url": "data:" + image.MediaType + ";base64," + base64.StdEncoding.EncodeToString(image.Data),
			})
		}
		payload["images"] = images
	}
	return json.Marshal(payload)
}

// canonicalImageDataURL validates a caller-supplied data URL and returns the
// decoded bytes with the sniffed media type, so the upstream payload always
// carries bytes and a type that agree.
func canonicalImageDataURL(raw string) (imageAttachment, error) {
	var attachment imageAttachment
	const shape = `image_url must be a base64 data URL: "data:image/png;base64,<data>" (accepted media types: png, jpeg, webp, gif; at most %d MiB per image)`
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "data:") {
		return attachment, fmt.Errorf(shape, maxImageInputBytes>>20)
	}
	header, encoded, ok := strings.Cut(trimmed[len("data:"):], ",")
	if !ok {
		return attachment, fmt.Errorf("image_url is not a valid data URL; expected "+shape, maxImageInputBytes>>20)
	}
	meta := strings.Split(header, ";")
	mediaType := strings.ToLower(strings.TrimSpace(meta[0]))
	if !strings.HasPrefix(mediaType, "image/") {
		return attachment, fmt.Errorf("image_url must declare an image media type such as image/png; "+shape, maxImageInputBytes>>20)
	}
	isBase64 := false
	for _, param := range meta[1:] {
		if strings.EqualFold(strings.TrimSpace(param), "base64") {
			isBase64 = true
		}
	}
	if !isBase64 {
		return attachment, fmt.Errorf(`image_url must be base64 encoded (append ";base64," before the data); `+shape, maxImageInputBytes>>20)
	}
	encoded = strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
			return -1
		}
		return r
	}, encoded)
	data, err := decodeBase64Image(encoded)
	if err != nil || len(data) == 0 {
		return attachment, fmt.Errorf("image_url contains invalid or empty base64 data; "+shape, maxImageInputBytes>>20)
	}
	if len(data) > maxImageInputBytes {
		return attachment, fmt.Errorf("each image must be at most %d MiB (received %d MiB); downscale it and retry", maxImageInputBytes>>20, len(data)>>20)
	}
	detected := sniffImageMIME(data)
	if detected == "" {
		return attachment, fmt.Errorf("image content must be a PNG, JPEG, WebP, or GIF image; the base64 payload did not match any of those signatures")
	}
	return imageAttachment{MediaType: detected, Data: data}, nil
}

func decodeBase64Image(encoded string) ([]byte, error) {
	if data, err := base64.StdEncoding.DecodeString(encoded); err == nil {
		return data, nil
	}
	return base64.RawStdEncoding.DecodeString(encoded)
}

// sniffImageMIME mirrors the desktop client's magic-byte sniffing.
func sniffImageMIME(data []byte) string {
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}):
		return "image/png"
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "image/jpeg"
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return "image/gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// dataURLForImageBytes is the file-part counterpart of canonicalImageDataURL.
func dataURLForImageBytes(data []byte) (imageAttachment, error) {
	var attachment imageAttachment
	if len(data) == 0 {
		return attachment, fmt.Errorf("image part is empty; upload a PNG, JPEG, WebP or GIF file up to %d MiB", maxImageInputBytes>>20)
	}
	if len(data) > maxImageInputBytes {
		return attachment, fmt.Errorf("each image must be at most %d MiB (received %d MiB); downscale it and retry", maxImageInputBytes>>20, len(data)>>20)
	}
	detected := sniffImageMIME(data)
	if detected == "" {
		return attachment, fmt.Errorf("image content must be a PNG, JPEG, WebP, or GIF image; the uploaded bytes did not match any of those signatures")
	}
	return imageAttachment{MediaType: detected, Data: data}, nil
}

// decodeImageGenerationResponse validates the upstream image envelope, then
// rebuilds it from the documented OpenAI fields only. Anything else the
// upstream adds is dropped, so a supplier URL, host, or brand token can never
// ride along to the caller.
func decodeImageGenerationResponse(body []byte) ([]byte, UsageMetrics, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil || envelope == nil {
		return nil, UsageMetrics{}, fmt.Errorf("Image response must be a JSON object")
	}
	if raw, ok := envelope["error"]; ok && !isJSONNull(raw) {
		return nil, UsageMetrics{}, fmt.Errorf("Image response contains an error")
	}
	var data []map[string]json.RawMessage
	if err := json.Unmarshal(envelope["data"], &data); err != nil || len(data) == 0 {
		return nil, UsageMetrics{}, fmt.Errorf("Image response contains no image data")
	}
	images := make([]map[string]json.RawMessage, 0, len(data))
	for _, image := range data {
		var encoded string
		if err := json.Unmarshal(image["b64_json"], &encoded); err != nil || encoded == "" {
			return nil, UsageMetrics{}, fmt.Errorf("Image response is missing b64_json")
		}
		decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil || len(decoded) == 0 {
			return nil, UsageMetrics{}, fmt.Errorf("Image response contains invalid base64 image data")
		}
		kept := map[string]json.RawMessage{"b64_json": image["b64_json"]}
		if revised, ok := image["revised_prompt"]; ok && !isJSONNull(revised) {
			kept["revised_prompt"] = revised
		}
		images = append(images, kept)
	}

	out := make(map[string]json.RawMessage, 6)
	for _, key := range []string{"size", "quality", "output_format", "background"} {
		if raw, ok := envelope[key]; ok && !isJSONNull(raw) {
			out[key] = raw
		}
	}
	if raw, ok := envelope["created"]; ok && !isJSONNull(raw) {
		var created int64
		if json.Unmarshal(raw, &created) != nil || created < 0 {
			return nil, UsageMetrics{}, fmt.Errorf("Image response has an invalid created timestamp")
		}
		out["created"] = raw
	} else {
		out["created"], _ = json.Marshal(time.Now().Unix())
	}

	// Image APIs can return token usage, but no token counts or photon price are
	// inferred when usage is absent. Photon settlement is handled by the run layer.
	var metrics UsageMetrics
	if raw, ok := envelope["usage"]; ok && !isJSONNull(raw) {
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
		out["usage"] = raw
	}

	encodedImages, err := json.Marshal(images)
	if err != nil {
		return nil, UsageMetrics{}, err
	}
	out["data"] = encodedImages
	rendered, err := json.Marshal(out)
	if err != nil {
		return nil, UsageMetrics{}, err
	}
	return rendered, metrics, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
