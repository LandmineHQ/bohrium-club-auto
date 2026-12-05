package openai

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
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
			WithMessage(`Content-Type must be multipart/form-data with a boundary, or application/json with {"prompt":"...","images":[{"image_url":"data:image/png;base64,..."}]}`).
			WithParam("Content-Type").
			WithDetail(truncateText("unsupported content type "+mediaType, 128)), failOptions{})
		return
	}
	if err != nil {
		g.fail(w, r.Context(), normalizeRequestError(err), failOptions{})
		return
	}
	g.serveImageCall(w, r, req, "images/edits")
}

// decodeImageEditJSON accepts the desktop client's edit shape
// {"prompt":"...","images":[{"image_url":"data:image/png;base64,..."}]} as
// well as the equivalent OpenAI-compatible variants: a single "image" field, a
// bare data-URL string, or an object whose image_url nests the URL.
func decodeImageEditJSON(body []byte) (imageRequest, error) {
	fields, err := decodeImageJSONObject(body)
	if err != nil {
		return imageRequest{}, err
	}
	if err := rejectUnsupportedImageFields(fields, "markup", "file_id"); err != nil {
		return imageRequest{}, err
	}
	if err := rejectUnknownImageFields(fields, imageEditJSONAccepted, imageEditEndpoint+` (JSON body)`); err != nil {
		return imageRequest{}, err
	}
	req := newImageRequest()
	if err := parseImageJSONScalars(fields, &req); err != nil {
		return imageRequest{}, err
	}
	images, err := parseImageJSONImages(fields)
	if err != nil {
		return imageRequest{}, err
	}
	req.Images = images
	if raw, ok := fields["mask"]; ok {
		mask, maskErr := parseImageJSONMask(raw)
		if maskErr != nil {
			return imageRequest{}, maskErr
		}
		req.Mask = mask
	}
	if err := validateImageRequest(&req); err != nil {
		return imageRequest{}, err
	}
	if err := validateImageMask(&req); err != nil {
		return imageRequest{}, err
	}
	return req, nil
}

// parseImageJSONImages normalizes every accepted "image"/"images" shape into
// one attachment slice. Object entries use either the desktop shape or the chat
// shape, and bare strings are accepted because several clients send them.
func parseImageJSONImages(fields map[string]json.RawMessage) ([]imageAttachment, error) {
	rawImages, hasImages := fields["images"]
	rawImage, hasImage := fields["image"]
	if hasImages && hasImage {
		return nil, invalidRequest("invalid_image_request", "images",
			`Provide either "image" or "images", not both; "images" accepts an array of data URLs.`)
	}
	if !hasImages && !hasImage {
		return nil, invalidRequest("missing_required_parameter", "images",
			`"images" is required for image edits: an array of 1-5 images, each a "data:image/png;base64,..." string or an object shaped {"image_url":"data:image/png;base64,..."}.`)
	}
	field, raw := "images", rawImages
	if hasImage {
		field, raw = "image", rawImage
	}
	if isJSONNull(raw) {
		return nil, invalidRequestf("missing_required_parameter", field,
			`"%s" must contain 1-5 reference images (received null).`, field)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		// A single object or string is a one-image request.
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '"') {
			return nil, invalidRequestf("invalid_image_request", field,
				`"%s" must be an array of 1-5 images, or a single image string/object; received a %s.`, field, describeRawJSONKind(trimmed))
		}
		items = []json.RawMessage{raw}
	}
	if len(items) == 0 {
		return nil, invalidRequestf("missing_required_parameter", field,
			`"%s" must contain 1-5 reference images (received 0).`, field)
	}
	if len(items) > maxImageInputs {
		return nil, invalidRequestf("unsupported_parameter", field, `"%s" may contain at most %d reference images (received %d); reduce the array and retry.`, field, maxImageInputs, len(items))
	}
	images := make([]imageAttachment, 0, len(items))
	for i, item := range items {
		image, err := parseImageJSONAttachment(item)
		if err != nil {
			return nil, invalidRequest("invalid_image_request", fmt.Sprintf("%s[%d]", field, i), err.Error())
		}
		images = append(images, image)
	}
	return images, nil
}

// parseImageJSONAttachment reads one image reference: a bare data URL, the
// desktop {"image_url":"data:..."} object, or the chat-style nested form.
func parseImageJSONAttachment(raw json.RawMessage) (imageAttachment, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return imageAttachment{}, fmt.Errorf("image entry is empty")
	}
	if trimmed[0] == '"' {
		var dataURL string
		if err := json.Unmarshal(trimmed, &dataURL); err != nil {
			return imageAttachment{}, fmt.Errorf("image entry must be a string or an object")
		}
		return canonicalImageDataURL(dataURL)
	}
	var object struct {
		ImageURL json.RawMessage `json:"image_url"`
		URL      string          `json:"url"`
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&object); err != nil {
		return imageAttachment{}, fmt.Errorf(`image entry must be a "data:image/png;base64,..." string or an object shaped {"image_url":"data:image/png;base64,..."}`)
	}
	value := object.URL
	if len(bytes.TrimSpace(object.ImageURL)) > 0 && !isJSONNull(object.ImageURL) {
		var nested struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(object.ImageURL, &value); err != nil {
			dec := json.NewDecoder(bytes.NewReader(object.ImageURL))
			dec.DisallowUnknownFields()
			if nestedErr := dec.Decode(&nested); nestedErr != nil {
				return imageAttachment{}, fmt.Errorf(`image_url must be a "data:image/png;base64,..." string, or an object shaped {"url":"data:image/png;base64,..."}`)
			}
			value = nested.URL
		}
	}
	if value == "" {
		return imageAttachment{}, fmt.Errorf(`image entry is missing "image_url"`)
	}
	return canonicalImageDataURL(value)
}

// describeRawJSONKind names the JSON literal at the start of a malformed value
// so the error can quote it without echoing caller content.
func describeRawJSONKind(trimmed []byte) string {
	if len(trimmed) == 0 {
		return "empty"
	}
	switch trimmed[0] {
	case '{':
		return "object"
	case '"':
		return "string"
	case '[':
		return "array"
	case 'n':
		return "null"
	case 't', 'f':
		return "boolean"
	default:
		return "number"
	}
}

// parseImageJSONMask validates the optional edit mask. It is a guidance image:
// the upstream request carries only text, so the mask's framing is checked here
// and its region becomes a prompt directive.
func parseImageJSONMask(raw json.RawMessage) (*imageAttachment, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	var object struct {
		ImageURL json.RawMessage `json:"image_url"`
	}
	if err := json.Unmarshal(raw, &object); err == nil && len(bytes.TrimSpace(object.ImageURL)) > 0 {
		raw = object.ImageURL
	}
	var dataURL string
	if err := json.Unmarshal(raw, &dataURL); err != nil {
		return nil, invalidRequest("invalid_image_request", "mask",
			`"mask" must be a PNG data URL shaped "data:image/png;base64,...".`)
	}
	mask, err := canonicalMaskDataURL(dataURL, "mask")
	if err != nil {
		return nil, err
	}
	return &mask, nil
}

// canonicalMaskDataURL decodes a mask and enforces the PNG-only rule; the mask
// has to be PNG because its framing is compared with the source image.
func canonicalMaskDataURL(raw, field string) (imageAttachment, error) {
	var attachment imageAttachment
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		return attachment, invalidRequestf("unsupported_parameter", field,
			`Remote %s URLs are not fetched; send the PNG bytes as a "data:image/png;base64," string.`, field)
	}
	if !strings.HasPrefix(trimmed, "data:") {
		return attachment, invalidRequestf("invalid_image_request", field,
			`%s must be a PNG data URL shaped "data:image/png;base64,...".`, field)
	}
	header, encoded, ok := strings.Cut(trimmed[len("data:"):], ",")
	if !ok {
		return attachment, invalidRequestf("invalid_image_request", field,
			`%s is not a valid data URL; expected "data:image/png;base64,...".`, field)
	}
	meta := strings.Split(header, ";")
	mediaType := strings.ToLower(strings.TrimSpace(meta[0]))
	if mediaType != "image/png" {
		return attachment, invalidRequestf("invalid_image_request", field,
			`%s must be image/png (received %q); export the mask as PNG so its area can be mapped onto the source image.`, field, truncateRunes(mediaType, 32))
	}
	isBase64 := false
	for _, param := range meta[1:] {
		if strings.EqualFold(strings.TrimSpace(param), "base64") {
			isBase64 = true
		}
	}
	if !isBase64 {
		return attachment, invalidRequestf("invalid_image_request", field,
			`%s must be base64 encoded: append ";base64," before the data.`, field)
	}
	encoded = strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
			return -1
		}
		return r
	}, encoded)
	data, err := decodeBase64Image(encoded)
	if err != nil || len(data) == 0 {
		return attachment, invalidRequestf("invalid_image_request", field,
			`%s contains invalid or empty base64 data.`, field)
	}
	if len(data) > maxImageInputBytes {
		return attachment, invalidRequestf("invalid_image_request", field,
			`%s must be at most %d MiB (received %d MiB); downscale it and retry.`, field, maxImageInputBytes>>20, len(data)>>20)
	}
	if sniffImageMIME(data) != "image/png" {
		return attachment, invalidRequestf("invalid_image_request", field,
			`%s content must be a PNG image; the base64 payload did not match the PNG signature.`, field)
	}
	return imageAttachment{MediaType: "image/png", Data: data}, nil
}

// validateImageMask enforces the mask framing rules that can be checked without
// decoding: the mask must match the first source image's size when both carry
// readable PNG dimensions, and it must still fit the input budget.
func validateImageMask(req *imageRequest) error {
	if req.Mask == nil {
		return nil
	}
	if len(req.Images) == 0 {
		return invalidRequest("invalid_image_request", "mask",
			`"mask" needs the source image in "images" so the edited area can be described.`)
	}
	maskWidth, maskHeight, ok := pngImageDimensions(req.Mask.Data)
	if !ok {
		return invalidRequest("invalid_image_request", "mask",
			`"mask" must be a PNG image whose dimensions can be read.`)
	}
	if sourceWidth, sourceHeight, ok := pngImageDimensions(req.Images[0].Data); ok {
		if sourceWidth != maskWidth || sourceHeight != maskHeight {
			return invalidRequestf("invalid_image_request", "mask",
				`"mask" must have the same size as the first source image: mask is %dx%d, source is %dx%d.`, maskWidth, maskHeight, sourceWidth, sourceHeight)
		}
	}
	return nil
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
		return imageRequest{}, invalidRequestf("invalid_image_request", "", `Content-Type must be multipart/form-data with a boundary. Accepted form fields: %s, plus 1-5 image parts named image, image[], image[N], images, images[], or images[N].`,
			acceptedValues(imageScalarFields))
	}
	fields := make(map[string]string)
	var images []imageAttachment
	var mask *imageAttachment
	// The OpenAI contract names the image part "image"; some clients use
	// "images". Both work, but mixing them in one request is ambiguous.
	sawImage, sawImages := false, false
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
			if strings.HasPrefix(name, "images") {
				sawImages = true
			} else {
				sawImage = true
			}
			if sawImage && sawImages {
				_ = part.Close()
				return imageRequest{}, invalidRequest("invalid_image_request", "images",
					`Name every image part either "image" or "images", not both; the two spellings are aliases.`)
			}
			if len(images) >= maxImageInputs {
				_ = part.Close()
				return imageRequest{}, invalidRequestf("unsupported_parameter", name, `At most %d image parts are accepted (received more); send 1-%d images named image, image[], image[N], images, images[] or images[N].`, maxImageInputs, maxImageInputs)
			}
			image, readErr := readImagePart(part)
			_ = part.Close()
			if readErr != nil {
				return imageRequest{}, readErr
			}
			images = append(images, image)
			continue
		}
		if name == "mask" {
			if mask != nil {
				_ = part.Close()
				return imageRequest{}, invalidRequest("invalid_image_request", "mask", `"mask" must not be repeated: send one PNG mask.`)
			}
			parsed, readErr := readMaskPart(part)
			_ = part.Close()
			if readErr != nil {
				return imageRequest{}, readErr
			}
			mask = &parsed
			continue
		}
		if name == "markup" {
			_ = part.Close()
			return imageRequest{}, invalidRequestf("unsupported_parameter", name,
				`%q is not supported: the upstream edit request carries text only, so a markup overlay cannot be applied. Remove it and describe the change in "prompt".`, name)
		}
		if name == "file_id" {
			_ = part.Close()
			return imageRequest{}, invalidRequest("unsupported_parameter", name,
				`"file_id" is not supported: this deployment has no Files API. Upload the image bytes as a part instead.`)
		}
		if !containsString(imageScalarFields, name) {
			_ = part.Close()
			return imageRequest{}, unknownParameter(imageEditEndpoint+" (multipart form)", name, imageMultipartAccepted)
		}
		if _, exists := fields[name]; exists {
			_ = part.Close()
			return imageRequest{}, invalidRequestf("invalid_image_request", name, `%q must not be repeated: send the field once.`, name)
		}
		value, readErr := readImageFormField(part, maxImageFormField, name)
		_ = part.Close()
		if readErr != nil {
			return imageRequest{}, readErr
		}
		fields[name] = value
	}
	if len(images) == 0 {
		return imageRequest{}, invalidRequest("missing_required_parameter", "image",
			`At least one "image" part is required for image edits: upload 1-5 PNG, JPEG, WebP or GIF images as file parts or base64 data URLs.`)
	}
	req := newImageRequest()
	if err := parseImageStringScalars(fields, &req); err != nil {
		return imageRequest{}, err
	}
	req.Images = images
	req.Mask = mask
	if err := validateImageRequest(&req); err != nil {
		return imageRequest{}, err
	}
	if err := validateImageMask(&req); err != nil {
		return imageRequest{}, err
	}
	return req, nil
}

// readMaskPart reads one mask part. Text parts may hold a data URL or base64
// PNG; file parts are the PNG bytes themselves.
func readMaskPart(part interface {
	io.Reader
	FileName() string
}) (imageAttachment, error) {
	if part.FileName() != "" {
		data, err := io.ReadAll(io.LimitReader(part, maxImageInputBytes+1))
		if err != nil {
			return imageAttachment{}, imagePartReadError(err, "Failed to read the mask part")
		}
		return maskFromBytes(data)
	}
	value, err := readImageFormField(part, int64(maxImageInputBytes)*4/3+4096, "mask")
	if err != nil {
		return imageAttachment{}, err
	}
	trimmed := strings.TrimSpace(value)
	if strings.HasPrefix(trimmed, "data:") {
		return canonicalMaskDataURL(trimmed, "mask")
	}
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		return imageAttachment{}, invalidRequest("unsupported_parameter", "mask",
			`Remote mask URLs are not fetched; send the PNG bytes as a part or a "data:image/png;base64," string.`)
	}
	data, decodeErr := decodeBase64Image(strings.Map(dropASCIISpace, trimmed))
	if decodeErr != nil || len(data) == 0 {
		return imageAttachment{}, invalidRequest("invalid_image_request", "mask",
			`"mask" must be a PNG file part, a "data:image/png;base64," string, or raw base64 PNG bytes.`)
	}
	return maskFromBytes(data)
}

func maskFromBytes(data []byte) (imageAttachment, error) {
	if len(data) == 0 {
		return imageAttachment{}, invalidRequest("invalid_image_request", "mask", `"mask" is empty; upload a PNG mask.`)
	}
	if len(data) > maxImageInputBytes {
		return imageAttachment{}, invalidRequestf("invalid_image_request", "mask",
			`"mask" must be at most %d MiB (received %d MiB); downscale it and retry.`, maxImageInputBytes>>20, len(data)>>20)
	}
	if sniffImageMIME(data) != "image/png" {
		return imageAttachment{}, invalidRequest("invalid_image_request", "mask",
			`"mask" content must be a PNG image: the bytes did not match the PNG signature.`)
	}
	return imageAttachment{MediaType: "image/png", Data: data}, nil
}

func dropASCIISpace(r rune) rune {
	switch r {
	case ' ', '\n', '\r', '\t':
		return -1
	}
	return r
}

// pngImageDimensions reads the IHDR width and height of a PNG, which is the only
// framing information the mask check needs. The IHDR chunk itself is verified
// (length, type, field range and CRC) so a truncated or hand-assembled header
// cannot supply a size the image does not really have.
func pngImageDimensions(data []byte) (int, int, bool) {
	const (
		signatureEnd = 8
		chunkHeader  = 8  // length + type
		ihdrDataLen  = 13 // width, height, bit depth, color type, compression, filter, interlace
		ihdrEnd      = signatureEnd + chunkHeader + ihdrDataLen
		crcLen       = 4
	)
	if len(data) < ihdrEnd+crcLen || sniffImageMIME(data) != "image/png" {
		return 0, 0, false
	}
	if binary.BigEndian.Uint32(data[signatureEnd:signatureEnd+4]) != ihdrDataLen {
		return 0, 0, false
	}
	if string(data[12:16]) != "IHDR" {
		return 0, 0, false
	}
	width := int(binary.BigEndian.Uint32(data[16:20]))
	height := int(binary.BigEndian.Uint32(data[20:24]))
	if width <= 0 || height <= 0 {
		return 0, 0, false
	}
	// bit depth and colour type are constrained by the PNG specification; a
	// header outside those values is not a decodable PNG.
	validDepth := map[byte]bool{1: true, 2: true, 4: true, 8: true, 16: true}
	validColor := map[byte]bool{0: true, 2: true, 3: true, 4: true, 6: true}
	if !validDepth[data[24]] || !validColor[data[25]] || data[26] != 0 || data[27] != 0 || data[28] > 1 {
		return 0, 0, false
	}
	stored := binary.BigEndian.Uint32(data[29:33])
	if crc32.ChecksumIEEE(data[12:29]) != stored {
		return 0, 0, false
	}
	return width, height, true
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
// browser FormData helpers: image, image[], image[0], and their plural forms.
// An explicit index must be a decimal number inside the accepted image count:
// "image[foo]" is not a spelling any client emits, and an out-of-range index
// would silently disagree with the documented 1-5 image contract.
func isImagePartName(name string) bool {
	base, index, hasIndex := name, "", false
	if open := strings.IndexByte(name, '['); open >= 0 {
		if !strings.HasSuffix(name, "]") {
			return false
		}
		base, index, hasIndex = name[:open], name[open+1:len(name)-1], true
	}
	if base != "image" && base != "images" {
		return false
	}
	if !hasIndex || index == "" {
		// "image" / "images" / "image[]" / "images[]"
		return true
	}
	for _, digit := range index {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	position, err := strconv.Atoi(index)
	if err != nil {
		return false
	}
	return position < maxImageInputs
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
			return attachment, invalidRequestf("invalid_image_request", "image",
				"Each image must be at most %d MiB (received %d MiB); downscale it and retry.", maxImageInputBytes>>20, len(data)>>20)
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
		return attachment, invalidRequest("unsupported_parameter", "image",
			`Remote image URLs are not fetched; upload the PNG, JPEG, WebP or GIF bytes as a file part, or send a "data:image/...;base64," string.`)
	}
	// Some clients send a file part without a filename; accept the bytes when
	// they are a supported image instead of insisting on the data-URL form.
	if parsed, sniffErr := dataURLForImageBytes([]byte(value)); sniffErr == nil {
		return parsed, nil
	}
	return attachment, invalidRequest("invalid_image_request", "image",
		`"image" must be a file upload of PNG, JPEG, WebP or GIF bytes, or a "data:image/...;base64," string; received text that is neither.`)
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
		case "complexity":
			req.Complexity = value
		case "background":
			req.Background = value
		case "output_format":
			req.OutputFormat = value
		case "response_format":
			req.ResponseFormat = value
		case "n":
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil {
				return invalidRequestf("invalid_image_request", "n", `"n" must be the integer 1 (received %q); this deployment returns one image per request.`, truncateText(value, 24))
			}
			req.N = n
		case "output_compression":
			compression, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil {
				return invalidRequestf("invalid_image_request", name, `%q must be an integer from 0 to 100 (received %q).`, name, truncateText(value, 24))
			}
			req.OutputCompression = compression
		case "partial_images":
			partial, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil {
				return invalidRequestf("invalid_image_request", name, `%q must be an integer from 0 to 3 (received %q).`, name, truncateText(value, 24))
			}
			req.PartialImages = partial
		case "input_fidelity":
			req.InputFidelity = value
		case "moderation":
			req.Moderation = value
		case "stream":
			stream, err := strconv.ParseBool(strings.TrimSpace(value))
			if err != nil {
				return invalidRequest("invalid_image_request", "stream",
					`"stream" must be true or false; send false or omit it.`)
			}
			if stream {
				return invalidRequest("unsupported_parameter", "stream",
					`"stream" must be false or omitted: responses are returned as one synchronous JSON body, never as SSE.`)
			}
		case "user":
			req.User = value
		case "safety_identifier":
			req.SafetyIdentifier = value
		default:
			return invalidRequestf("invalid_image_request", name, `%q is not an accepted form field; accepted fields: %s.`, name, acceptedValues(imageScalarFields))
		}
	}
	return nil
}
