package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

// handleImageEdits mirrors POST /v1/images/edits onto the native synchronous
// image edit endpoint. The OpenAI contract is multipart/form-data; the desktop
// client sends the same operation as JSON with base64 data URLs, so both are
// accepted and normalized into one upstream payload.
func (g *Gateway) handleImageEdits(w http.ResponseWriter, r *http.Request) {
	header := strings.TrimSpace(r.Header.Get("Content-Type"))
	mediaType := ""
	if header != "" {
		parsed, _, parseErr := mime.ParseMediaType(header)
		if parseErr != nil {
			g.fail(w, r.Context(), newGatewayError("invalid_image_request").
				WithMessage("Content-Type could not be parsed; send multipart/form-data with a boundary, or application/json").
				WithDetail(truncateText("malformed content type: "+parseErr.Error(), 200)), failOptions{})
			return
		}
		mediaType = parsed
	}
	var (
		req imageRequest
		err error
	)
	switch mediaType {
	case "multipart/form-data":
		req, err = decodeImageEditMultipart(w, r)
	case "application/json", "":
		var body []byte
		var gerr *GatewayError
		if body, gerr = readImageBody(r, maxRequestBodyBytes); gerr != nil {
			g.fail(w, r.Context(), gerr, failOptions{})
			return
		}
		if sc := scopeFrom(r.Context()); sc != nil {
			rememberImageEditInbound(sc, r, body)
		}
		req, err = decodeImageEditJSON(body)
	default:
		g.fail(w, r.Context(), newGatewayError("invalid_image_request").
			WithMessage("Content-Type must be multipart/form-data or application/json").
			WithDetail(truncateText("unsupported content type "+mediaType, 128)), failOptions{})
		return
	}
	if err != nil {
		g.fail(w, r.Context(), normalizeRequestError(err), failOptions{})
		return
	}
	g.serveImageCall(w, r, req, "images/edits")
}

// decodeImageEditJSON accepts the desktop client's edit shape:
// {"prompt":"...","images":[{"image_url":"data:image/png;base64,..."}]}.
func decodeImageEditJSON(body []byte) (imageRequest, error) {
	fields, err := decodeImageJSONObject(body)
	if err != nil {
		return imageRequest{}, err
	}
	if err := rejectUnsupportedImageFields(fields, "mask", "markup"); err != nil {
		return imageRequest{}, err
	}
	if err := rejectUnknownImageFields(fields, imageEditFields); err != nil {
		return imageRequest{}, err
	}
	req := newImageRequest()
	if err := parseImageJSONScalars(fields, &req); err != nil {
		return imageRequest{}, err
	}
	raw, ok := fields["images"]
	if !ok {
		return imageRequest{}, invalidRequest("missing_required_parameter", "images", "images is required for image edits")
	}
	images, err := parseImageJSONImages(raw)
	if err != nil {
		return imageRequest{}, err
	}
	req.Images = images
	if err := validateImageRequest(&req); err != nil {
		return imageRequest{}, err
	}
	return req, nil
}

func parseImageJSONImages(raw json.RawMessage) ([]imageAttachment, error) {
	var items []struct {
		ImageURL string `json:"image_url"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&items); err != nil {
		return nil, invalidRequest("invalid_image_request", "images", "images must be an array of {\"image_url\": \"data:image/...\"} objects")
	}
	if len(items) == 0 {
		return nil, invalidRequest("missing_required_parameter", "images", "images must contain at least one image")
	}
	if len(items) > maxImageInputs {
		return nil, invalidRequest("unsupported_parameter", "images", fmt.Sprintf("At most %d reference images are supported", maxImageInputs))
	}
	images := make([]imageAttachment, 0, len(items))
	for i, item := range items {
		image, err := canonicalImageDataURL(item.ImageURL)
		if err != nil {
			return nil, invalidRequest("invalid_image_request", fmt.Sprintf("images[%d].image_url", i), err.Error())
		}
		images = append(images, image)
	}
	return images, nil
}

// decodeImageEditMultipart streams the OpenAI multipart edit contract: one or
// more image parts plus the shared scalar fields. Image bytes are sniffed and
// re-encoded as base64 data URLs; nothing is written to disk.
func decodeImageEditMultipart(w http.ResponseWriter, r *http.Request) (imageRequest, error) {
	if sc := scopeFrom(r.Context()); sc != nil {
		// The body is streamed, so only the request metadata can be retained.
		sc.rememberInboundMeta(r)
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	reader, err := r.MultipartReader()
	if err != nil {
		return imageRequest{}, invalidRequest("invalid_image_request", "", "Request body must be multipart/form-data with a boundary")
	}
	fields := make(map[string]string)
	var images []imageAttachment
	for {
		part, partErr := reader.NextPart()
		if errors.Is(partErr, io.EOF) {
			break
		}
		if partErr != nil {
			return imageRequest{}, multipartReadError(partErr)
		}
		name := strings.TrimSpace(part.FormName())
		if isImagePartName(name) {
			if len(images) >= maxImageInputs {
				_ = part.Close()
				return imageRequest{}, invalidRequest("unsupported_parameter", name, fmt.Sprintf("At most %d reference images are supported", maxImageInputs))
			}
			image, readErr := readImagePart(part)
			_ = part.Close()
			if readErr != nil {
				return imageRequest{}, readErr
			}
			images = append(images, image)
			continue
		}
		if name == "mask" || name == "markup" {
			_ = part.Close()
			return imageRequest{}, invalidRequest("unsupported_parameter", name, "Image "+name+" is not supported by this deployment")
		}
		if !imageMultipartFields[name] {
			_ = part.Close()
			return imageRequest{}, invalidRequest("invalid_image_request", name, "Unsupported image parameter: "+name)
		}
		if _, exists := fields[name]; exists {
			_ = part.Close()
			return imageRequest{}, invalidRequest("invalid_image_request", name, "Image parameter "+name+" must not be repeated")
		}
		value, readErr := readImageFormField(part, maxImageFormField, name)
		_ = part.Close()
		if readErr != nil {
			return imageRequest{}, readErr
		}
		fields[name] = value
	}
	if len(images) == 0 {
		return imageRequest{}, invalidRequest("missing_required_parameter", "image", "At least one image part is required for image edits")
	}
	req := newImageRequest()
	if err := parseImageStringScalars(fields, &req); err != nil {
		return imageRequest{}, err
	}
	req.Images = images
	if err := validateImageRequest(&req); err != nil {
		return imageRequest{}, err
	}
	return req, nil
}

// rememberImageEditInbound keeps the caller body for error evidence, but never
// retains a multi-megabyte JSON document: an edit body carries base64 images.
// Above the threshold only the request metadata is kept, which still names the
// method, path, content type, and declared length.
func rememberImageEditInbound(sc *requestScope, r *http.Request, body []byte) {
	if len(body) <= 1<<20 {
		sc.rememberInbound(r, body)
		return
	}
	sc.rememberInboundMeta(r)
}

// isImagePartName accepts the part names used by the OpenAI SDKs and by
// browser FormData helpers: image, image[], and image[0].
func isImagePartName(name string) bool {
	return name == "image" || name == "image[]" || (strings.HasPrefix(name, "image[") && strings.HasSuffix(name, "]"))
}

// readImagePart accepts a file upload or a text/data-URL image part, because
// some clients post the data URL as a form field instead of a file.
func readImagePart(part interface {
	io.Reader
	FileName() string
}) (imageAttachment, error) {
	var attachment imageAttachment
	if part.FileName() != "" {
		data, err := io.ReadAll(io.LimitReader(part, maxImageInputBytes+1))
		if err != nil {
			return attachment, imagePartReadError(err, "Failed to read the image part")
		}
		if len(data) > maxImageInputBytes {
			return attachment, invalidRequest("invalid_image_request", "image", fmt.Sprintf("Each image must be at most %d MiB", maxImageInputBytes>>20))
		}
		parsed, err := dataURLForImageBytes(data)
		if err != nil {
			return attachment, invalidRequest("invalid_image_request", "image", err.Error())
		}
		return parsed, nil
	}
	value, err := readImageFormField(part, int64(maxImageInputBytes)*4/3+4096, "image")
	if err != nil {
		return attachment, err
	}
	if strings.HasPrefix(strings.TrimSpace(value), "data:") {
		parsed, uriErr := canonicalImageDataURL(value)
		if uriErr != nil {
			return attachment, invalidRequest("invalid_image_request", "image", uriErr.Error())
		}
		return parsed, nil
	}
	if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") {
		return attachment, invalidRequest("unsupported_parameter", "image", "Remote image URLs are not fetched; upload the image bytes or send a data URL")
	}
	// Some clients send a file part without a filename; accept the bytes when
	// they are a supported image instead of insisting on the data-URL form.
	if parsed, sniffErr := dataURLForImageBytes([]byte(value)); sniffErr == nil {
		return parsed, nil
	}
	return attachment, invalidRequest("invalid_image_request", "image", "image must be a file upload or a base64 data URL")
}

// imagePartReadError maps a body-cap overflow raised while reading a part onto
// the same 413 the part-boundary path produces.
func imagePartReadError(err error, fallback string) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return invalidRequest("payload_too_large", "", "Request payload exceeds 32 MiB limit.")
	}
	return invalidRequest("invalid_image_request", "", fallback)
}

func readImageFormField(part io.Reader, limit int64, name string) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(part, limit+1))
	if err != nil {
		return "", imagePartReadError(err, "Failed to read the "+name+" field")
	}
	if int64(len(raw)) > limit {
		return "", invalidRequest("invalid_image_request", name, name+" field is too large")
	}
	return string(raw), nil
}

func multipartReadError(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return invalidRequest("payload_too_large", "", "Request payload exceeds 32 MiB limit.")
	}
	return invalidRequest("invalid_image_request", "", "Malformed multipart body")
}

// parseImageStringScalars applies the scalar fields as received in multipart
// form data, which arrive as strings regardless of their logical type.
func parseImageStringScalars(fields map[string]string, req *imageRequest) error {
	for _, name := range imageScalarFields {
		value, ok := fields[name]
		if !ok {
			continue
		}
		switch name {
		case "prompt":
			req.Prompt = value
		case "model":
			req.Model = value
		case "size":
			req.Size = value
		case "quality":
			req.Quality = value
		case "background":
			req.Background = value
		case "output_format":
			req.OutputFormat = value
		case "response_format":
			req.ResponseFormat = value
		case "n":
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil {
				return invalidRequest("invalid_image_request", "n", "n must be an integer between 1 and 10")
			}
			req.N = n
		case "stream":
			stream, err := strconv.ParseBool(strings.TrimSpace(value))
			if err != nil {
				return invalidRequest("invalid_image_request", "stream", "stream must be true or false")
			}
			if stream {
				return invalidRequest("unsupported_parameter", "stream", "Streaming image generation is not supported; omit stream or send false")
			}
		case "user", "safety_identifier":
			// Accepted for OpenAI compatibility; the native endpoint has no equivalent.
		default:
			return invalidRequest("invalid_image_request", name, "Unsupported image parameter: "+name)
		}
	}
	return nil
}
