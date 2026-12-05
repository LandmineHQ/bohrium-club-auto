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
	// Identifier limits mirror the OpenAI Images contract; both fields are kept
	// for compatibility and never forwarded upstream.
	maxImageUserRunes             = 256
	maxImageSafetyIdentifierRunes = 64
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
// of base64 data URLs. Every other caller field is either validated and echoed
// (responseFormat, outputFormat), folded into the prompt (size framing, quality,
// inputFidelity, mask), or accepted without an upstream effect (moderation,
// outputCompression, user, safetyIdentifier).
type imageRequest struct {
	Model             string
	Prompt            string
	N                 int
	Size              string
	SizeSpec          imageSizeSpec
	Quality           string
	Background        string
	OutputFormat      string
	ResponseFormat    string
	InputFidelity     string
	Moderation        string
	Complexity        string
	OutputCompression int
	PartialImages     int
	User              string
	SafetyIdentifier  string
	Images            []imageAttachment
	Mask              *imageAttachment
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
		InputFidelity: "low", Moderation: "auto", Complexity: "medium",
	}
}

// imageScalarFields is the ordered, shared scalar surface. Keeping it ordered
// makes validation errors reproducible when several fields are invalid.
var imageScalarFields = []string{
	"prompt", "model", "n", "size", "quality", "complexity", "background",
	"output_format", "output_compression", "moderation", "partial_images",
	"input_fidelity", "response_format", "stream", "user", "safety_identifier",
}

// imageGenerationOnlyFields are declared by the OpenAI generation contract but
// cannot be honored by the fixed upstream shape. They are named in the accepted
// list so the rejection explains why instead of calling them typos.
var imageGenerationOnlyFields = []string{
	"style", "reference", "mask", "markup", "frame_count", "frame_duration_ms", "svg",
}

// imageEditOnlyFields exist only on the edit endpoint.
var imageEditOnlyFields = []string{"image", "images", "mask", "markup", "file_id"}

// Endpoint names and accepted-parameter lists are quoted in every rejection so a
// calling model can retry with a legal body instead of guessing.
const (
	imageGenerationEndpoint = "/v1/images/generations"
	imageEditEndpoint       = "/v1/images/edits"
)

var (
	imageGenerationAccepted = append(append([]string(nil), imageScalarFields...), imageGenerationOnlyFields...)
	imageEditJSONAccepted   = append(append([]string(nil), imageScalarFields...), imageEditOnlyFields...)
	imageMultipartAccepted  = append(append([]string(nil), imageScalarFields...),
		"image", "image[]", "image[N]", "images", "images[]", "images[N]", "mask", "markup", "file_id")
)

// imageFieldDefaults lets a null-rejection name the value a caller would get by
// omitting the field.
var imageFieldDefaults = map[string]string{
	"prompt": "", "model": defaultImageGenerationModel, "n": "1", "size": "auto",
	"quality": "medium", "complexity": "medium", "background": "auto", "output_format": "png",
	"output_compression": "0", "moderation": "auto", "partial_images": "0",
	"input_fidelity": "low", "response_format": "b64_json", "stream": "false",
	"user": "", "safety_identifier": "",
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
	// Question stays the caller's own prompt: the run identity records what was
	// asked, while the upstream body carries the composed instructions.
	requestedQuality := req.Quality
	responseFormat := req.ResponseFormat
	g.serveNativeService(w, r, nativeServiceCall{
		Model: req.Model, Question: req.Prompt, Purpose: "generate_image",
		UpstreamAPI: upstreamAPI, Preflight: false,
		Invoke: func(ctx context.Context, cli *bohrium.Client, execution, traceparent string) (*http.Response, error) {
			return cli.DoSciXLLM(ctx, "/"+upstreamAPI, payload, false, execution, traceparent)
		},
		Decode: func(body []byte) ([]byte, UsageMetrics, error) {
			return decodeImageGenerationResponse(body, imageResponseEcho{
				ResponseFormat: responseFormat,
				Quality:        requestedQuality,
			})
		},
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
	if err := rejectUnsupportedImageFields(fields, imageGenerationOnlyFields...); err != nil {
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
// A repeated object key is rejected as well: Go keeps the last value, so
// `{"n":2,"n":1}` would otherwise validate as a legal `n` and silently
// discard a value the caller wrote.
func decodeImageJSONObject(body []byte) (map[string]json.RawMessage, error) {
	if err := rejectDuplicateJSONKeys(body); err != nil {
		return nil, err
	}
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

// rejectDuplicateJSONKeys walks every object in the document, including nested
// ones such as {"image_url":{"url":...}}, because the decoder that builds the
// request struct silently collapses a repeated key to its last value.
func rejectDuplicateJSONKeys(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var walk func() error
	walk = func() error {
		token, err := dec.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := make(map[string]struct{})
			for dec.More() {
				keyToken, err := dec.Token()
				if err != nil {
					return err
				}
				key, ok := keyToken.(string)
				if !ok {
					return invalidRequest("invalid_json", "", "Request body must be a JSON object")
				}
				if _, duplicate := seen[key]; duplicate {
					return invalidRequestf("invalid_json", key,
						`%q appears more than once in the request body; send each field once.`, truncateRunes(key, 64))
				}
				seen[key] = struct{}{}
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		case '[':
			for dec.More() {
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		}
		return nil
	}
	return walk()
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
			return invalidRequestf("unsupported_parameter", name, `%q is not supported by image generation: a mask or markup describes an edit region. Send the request to %s with the source image in "images" instead.`, name, imageEditEndpoint)
		case "style":
			return invalidRequest("unsupported_parameter", name,
				`"style" is a retired DALL-E parameter and the upstream image models do not accept it; describe the desired look in "prompt" instead.`)
		case "frame_count", "frame_duration_ms":
			return invalidRequestf("unsupported_parameter", name,
				`%q only applies to animated GIF output, and this deployment returns one static PNG or JPEG image; remove it or set "output_format" to "png"/"jpeg".`, name)
		case "svg":
			return invalidRequest("unsupported_parameter", name,
				`"svg" was not accepted: this deployment returns one raster PNG or JPEG image and cannot emit SVG output.`)
		case "reference":
			return invalidRequestf("unsupported_parameter", name,
				`%q was not accepted; this deployment follows the OpenAI Images contract, which passes reference images to %s in "images".`, name, imageEditEndpoint)
		case "file_id":
			return invalidRequest("unsupported_parameter", name,
				`"file_id" was not accepted: this deployment has no Files API. Send the image as a base64 data URL in "images" or as a multipart image part.`)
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
		{"quality", &req.Quality}, {"complexity", &req.Complexity}, {"background", &req.Background},
		{"output_format", &req.OutputFormat}, {"response_format", &req.ResponseFormat},
		{"input_fidelity", &req.InputFidelity}, {"moderation", &req.Moderation},
		{"user", &req.User}, {"safety_identifier", &req.SafetyIdentifier},
	} {
		raw, ok := fields[field.name]
		if !ok {
			continue
		}
		if err := json.Unmarshal(raw, field.target); err != nil {
			return invalidRequestf("invalid_image_request", field.name, `%q must be a string.`, field.name)
		}
	}
	for _, field := range []struct {
		name   string
		target *int
	}{
		{"output_compression", &req.OutputCompression}, {"partial_images", &req.PartialImages},
	} {
		raw, ok := fields[field.name]
		if !ok {
			continue
		}
		if err := json.Unmarshal(raw, field.target); err != nil {
			return invalidRequestf("invalid_image_request", field.name, `%q must be an integer when provided, or omitted.`, field.name)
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

	req.Model = normalizeImageModel(req.Model)
	if req.Model == "" {
		return invalidRequestf("invalid_image_request", "model",
			`"model" must be one of: standard, fine, %s, %s (dated snapshots such as %s-2026-09-08 are also accepted).`, defaultImageGenerationModel, fineImageGenerationModel, defaultImageGenerationModel)
	}

	if req.N < 1 || req.N > 10 {
		return invalidRequestf("invalid_image_request", "n", `"n" must be the integer 1 (received %d); this deployment returns one image per request.`, req.N)
	}
	if req.N != 1 {
		return invalidRequest("unsupported_parameter", "n",
			`"n" must be 1: this deployment returns one image per call. Send one request per image instead.`)
	}
	size, err := parseImageSize(req.Size)
	if err != nil {
		return err
	}
	req.Size = size.Requested
	req.SizeSpec = size
	switch quality := strings.ToLower(strings.TrimSpace(req.Quality)); quality {
	case "low", "medium", "high", "auto":
		req.Quality = quality
	case "standard":
		req.Quality = "medium"
	case "hd":
		req.Quality = "high"
	case "xhigh", "max":
		return invalidRequestf("invalid_image_request", "quality",
			`"quality" %q is not available here: this deployment supports low, medium, high and auto (aliases: standard=medium, hd=high).`, quality)
	default:
		return invalidRequest("invalid_image_request", "quality",
			`"quality" must be one of: low, medium, high, auto (aliases: standard=medium, hd=high).`)
	}
	switch complexity := strings.ToLower(strings.TrimSpace(req.Complexity)); complexity {
	case "low", "high":
		req.Complexity = complexity
	case "", "auto", "medium":
		req.Complexity = "medium"
	default:
		return invalidRequest("invalid_image_request", "complexity",
			`"complexity" must be one of: low, medium, high, auto; medium is the model's own default.`)
	}
	switch background := strings.TrimSpace(req.Background); background {
	case "auto", "opaque":
		req.Background = background
	default:
		return invalidRequest("unsupported_parameter", "background",
			`"background" must be "auto" or "opaque": transparent output needs an alpha-capable encoder this deployment does not run, so the upstream request always asks for an opaque image.`)
	}
	req.OutputFormat = strings.TrimSpace(req.OutputFormat)
	switch req.OutputFormat {
	case "png", "jpeg":
	default:
		return invalidRequestf("unsupported_parameter", "output_format", `"output_format" must be "png" or "jpeg" (webp, gif and svg are not supported); received %q.`, truncateRunes(req.OutputFormat, 32))
	}
	req.ResponseFormat = strings.TrimSpace(req.ResponseFormat)
	switch req.ResponseFormat {
	case "b64_json", "url":
	default:
		return invalidRequestf("unsupported_parameter", "response_format",
			`"response_format" must be "b64_json" or "url"; received %q. "url" returns an inline "data:image/...;base64," URL because this deployment hosts no image gallery.`, truncateRunes(req.ResponseFormat, 32))
	}
	switch fidelity := strings.ToLower(strings.TrimSpace(req.InputFidelity)); fidelity {
	case "low", "high":
		req.InputFidelity = fidelity
	case "", "auto":
		req.InputFidelity = "low"
	default:
		return invalidRequest("invalid_image_request", "input_fidelity",
			`"input_fidelity" must be "low" or "high" (default low); high asks the model to preserve source identity and fine detail.`)
	}
	switch moderation := strings.ToLower(strings.TrimSpace(req.Moderation)); moderation {
	case "auto", "low":
		req.Moderation = moderation
	case "":
		req.Moderation = "auto"
	default:
		return invalidRequest("invalid_image_request", "moderation",
			`"moderation" must be "auto" or "low"; it is accepted for compatibility but the upstream image service applies its own fixed moderation.`)
	}
	if req.OutputCompression < 0 || req.OutputCompression > 100 {
		return invalidRequestf("invalid_image_request", "output_compression",
			`"output_compression" must be an integer from 0 to 100 (received %d); it is accepted for compatibility, but this deployment performs no local re-encoding.`, req.OutputCompression)
	}
	if req.PartialImages < 0 || req.PartialImages > 3 {
		return invalidRequestf("invalid_image_request", "partial_images",
			`"partial_images" must be an integer from 0 to 3 (received %d).`, req.PartialImages)
	}
	if req.PartialImages > 0 {
		return invalidRequest("unsupported_parameter", "partial_images",
			`"partial_images" must be 0 or omitted: this deployment answers with one synchronous JSON body and cannot emit progressive previews.`)
	}
	if utf8.RuneCountInString(req.User) > maxImageUserRunes {
		return invalidRequestf("invalid_image_request", "user", `"user" must be at most %d characters (received %d).`, maxImageUserRunes, utf8.RuneCountInString(req.User))
	}
	if utf8.RuneCountInString(req.SafetyIdentifier) > maxImageSafetyIdentifierRunes {
		return invalidRequestf("invalid_image_request", "safety_identifier", `"safety_identifier" must be at most %d characters (received %d); it is accepted for compatibility and never forwarded upstream.`, maxImageSafetyIdentifierRunes, utf8.RuneCountInString(req.SafetyIdentifier))
	}
	return nil
}

// normalizeImageModel resolves the documented aliases and dated snapshots onto
// the two served model IDs. An empty result means the value is not served here.
func normalizeImageModel(raw string) string {
	switch model := strings.ToLower(strings.TrimSpace(raw)); model {
	case "standard", "auto", "gpt-image-2", defaultImageGenerationModel, defaultImageGenerationModel + "-2026-09-08":
		return defaultImageGenerationModel
	case "fine", fineImageGenerationModel, fineImageGenerationModel + "-2026-09-08":
		return fineImageGenerationModel
	}
	return ""
}

// buildImagePayload renders the exact JSON the desktop image client sends; the
// data URL images array is appended only for edit requests. Each attachment is
// base64-encoded here and not retained, so a large edit keeps one copy of the
// encoded payload rather than one copy per representation.
func buildImagePayload(req imageRequest) ([]byte, error) {
	// size and background stay at the upstream defaults: the desktop service
	// renders one default-size opaque image. The caller's framing request travels
	// in the prompt instead.
	payload := map[string]any{
		"model": req.Model, "prompt": composeImagePrompt(req, req.SizeSpec), "n": req.N, "size": "auto",
		"quality": req.Quality, "background": "auto", "output_format": req.OutputFormat,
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

// imageResponseEcho carries the caller's own values for the fields the upstream
// request really sent. A value the upstream never received is not echoed: doing
// so would report a rendering fact the gateway never asked for.
type imageResponseEcho struct {
	ResponseFormat string
	Quality        string
}

// decodeImageGenerationResponse rebuilds the documented OpenAI image envelope.
// The upstream's own data[].url is never forwarded: a caller who asked for
// "url" receives an inline data URL built from the returned bytes instead.
//
// The upstream is one synchronous image, so a response carrying more than one
// entry is rejected rather than truncated: the caller asked for n=1 and every
// returned entry would otherwise be billed as one result. Rendering facts
// (size, quality) are only ever reported when the upstream reported them; a
// value the gateway merely asked for is not evidence of what was rendered.
func decodeImageGenerationResponse(body []byte, echo imageResponseEcho) ([]byte, UsageMetrics, error) {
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
	if len(data) != 1 {
		return nil, UsageMetrics{}, fmt.Errorf("Image response contains %d images; this endpoint serves exactly one", len(data))
	}
	reportedFormat, err := imageOutputFormat(envelope["output_format"])
	if err != nil {
		return nil, UsageMetrics{}, err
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
		// The bytes decide the type, in both response formats: a base64 payload
		// that is not a PNG or JPEG would otherwise be handed to the caller as an
		// image simply because it decoded.
		mediaType := sniffImageMIME(decoded)
		servedFormat, ok := imageFormatForMIME(mediaType)
		if !ok {
			return nil, UsageMetrics{}, fmt.Errorf("Image response contained bytes that are not a PNG or JPEG image")
		}
		if reportedFormat != "" && reportedFormat != servedFormat {
			return nil, UsageMetrics{}, fmt.Errorf("Image response declared output_format %q but the bytes are %s", reportedFormat, mediaType)
		}
		kept := make(map[string]json.RawMessage, 2)
		if echo.ResponseFormat == "url" {
			// The b64_json payload is already base64, so the data URL reuses it
			// verbatim instead of encoding the bytes a second time.
			uri, marshalErr := json.Marshal("data:" + mediaType + ";base64," + encoded)
			if marshalErr != nil {
				return nil, UsageMetrics{}, marshalErr
			}
			kept["url"] = uri
		} else {
			kept["b64_json"] = image["b64_json"]
		}
		if revised, ok := image["revised_prompt"]; ok && !isJSONNull(revised) {
			var revisedPrompt string
			if json.Unmarshal(revised, &revisedPrompt) != nil {
				return nil, UsageMetrics{}, fmt.Errorf("Image response has a non-string revised_prompt")
			}
			kept["revised_prompt"] = revised
		}
		images = append(images, kept)
		if reportedFormat == "" {
			reportedFormat = servedFormat
		}
	}

	out := make(map[string]json.RawMessage, 6)
	// output_format is reported from the decoded bytes, so it can never name a
	// format the caller's image is not.
	out["output_format"], _ = json.Marshal(reportedFormat)
	if background, ok := imageBackgroundField(envelope["background"]); ok {
		out["background"] = background
	}
	// size and quality describe what the upstream rendered. When the upstream
	// omits them the gateway has no evidence, so the field is omitted instead of
	// being filled from the request: "size" is not even forwarded upstream (the
	// native payload fixes it to "auto"), and "quality" is a request-level
	// intent the response cannot vouch for.
	for _, key := range [2]string{"size", "quality"} {
		raw, ok := envelope[key]
		if !ok || isJSONNull(raw) {
			continue
		}
		var value string
		if json.Unmarshal(raw, &value) != nil || strings.TrimSpace(value) == "" {
			return nil, UsageMetrics{}, fmt.Errorf("Image response has a non-string %s", key)
		}
		out[key], _ = json.Marshal(value)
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
		// Inconsistent counters would enter the token logs as if they were real
		// measurements, so a total that does not add up is a bad response.
		if expected := usage.InputTokens + usage.OutputTokens; usage.TotalTokens != expected {
			return nil, UsageMetrics{}, fmt.Errorf("Image response token usage does not add up: total=%d input+output=%d", usage.TotalTokens, expected)
		}
		if usage.InputTokensDetails.CachedTokens > usage.InputTokens {
			return nil, UsageMetrics{}, fmt.Errorf("Image response reports more cached tokens than input tokens")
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

// imageFormatForMIME maps the bytes the upstream returned onto the output
// formats this deployment serves.
func imageFormatForMIME(mediaType string) (string, bool) {
	switch mediaType {
	case "image/png":
		return "png", true
	case "image/jpeg":
		return "jpeg", true
	}
	return "", false
}

// imageOutputFormat validates the format the upstream claims it produced. An
// absent or null value is reported as "" so the caller of this helper derives
// the format from the bytes instead.
func imageOutputFormat(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || isJSONNull(raw) {
		return "", nil
	}
	var format string
	if json.Unmarshal(raw, &format) != nil {
		return "", fmt.Errorf("Image response has a non-string output_format")
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "png":
		return "png", nil
	case "jpeg", "jpg":
		return "jpeg", nil
	}
	return "", fmt.Errorf("Image response declared an unsupported output_format %q", truncateRunes(format, 32))
}

// imageBackgroundField passes through only the documented background values; an
// unknown value is dropped rather than surfaced as part of the Images schema.
func imageBackgroundField(raw json.RawMessage) (json.RawMessage, bool) {
	if len(raw) == 0 || isJSONNull(raw) {
		return nil, false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return nil, false
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "auto", "opaque", "transparent":
		quoted, err := json.Marshal(strings.ToLower(strings.TrimSpace(value)))
		if err != nil {
			return nil, false
		}
		return quoted, true
	}
	return nil, false
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
