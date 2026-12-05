package openai

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// 1x1 GIF and WebP headers are enough for the magic-byte sniffer, and neither
// format is served by this deployment.
var (
	adversarialGIF  = []byte("GIF89a" + strings.Repeat("\x00", 16))
	adversarialWebP = append(append([]byte("RIFF"), 0, 0, 0, 0), []byte("WEBP")...)
)

func encodeImageFixture(data []byte) string {
	return base64.StdEncoding.EncodeToString(data)
}

func mustInternalPNG(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(internalTestPNG)
	if err != nil {
		t.Fatalf("fixture is not base64: %v", err)
	}
	return data
}

// TestDecodeImageResponseRequiresServedBytes pins the response-side type rule:
// the bytes decide, in both response formats, and only PNG/JPEG are served.
func TestDecodeImageResponseRequiresServedBytes(t *testing.T) {
	png := mustInternalPNG(t)
	// Minimal JPEG: SOI plus a third 0xFF marker byte, which is what the sniffer
	// keys on.
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}
	cases := []struct {
		name   string
		bytes  []byte
		format string
		url    bool
	}{
		{name: "plain text is not an image", bytes: []byte("hello"), format: "png"},
		{name: "gif is not served", bytes: adversarialGIF, format: "png"},
		{name: "webp is not served", bytes: adversarialWebP, format: "png"},
		{name: "text via url format", bytes: []byte("hello"), format: "png", url: true},
		{name: "gif via url format", bytes: adversarialGIF, format: "png", url: true},
		{name: "declared png but jpeg bytes", bytes: jpeg, format: "png"},
		{name: "declared format is not a served format", bytes: png, format: "webp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{
				"data":          []map[string]any{{"b64_json": encodeImageFixture(tc.bytes)}},
				"output_format": tc.format,
			})
			format := "b64_json"
			if tc.url {
				format = "url"
			}
			if _, _, err := decodeImageGenerationResponse(body, imageResponseEcho{ResponseFormat: format}); err == nil {
				t.Fatalf("bytes %x with output_format %q were accepted", tc.bytes, tc.format)
			}
		})
	}
}

// TestDecodeImageResponseDerivesFormatFromBytes covers the case where the
// upstream reports no format: the bytes still decide, and a JPEG is reported as
// jpeg rather than as the request's default png.
func TestDecodeImageResponseDerivesFormatFromBytes(t *testing.T) {
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}
	body, _ := json.Marshal(map[string]any{
		"data": []map[string]any{{"b64_json": encodeImageFixture(jpeg)}},
	})
	rendered, _, err := decodeImageGenerationResponse(body, imageResponseEcho{ResponseFormat: "b64_json"})
	if err != nil {
		t.Fatalf("valid jpeg was rejected: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(rendered, &out); err != nil {
		t.Fatal(err)
	}
	if out["output_format"] != "jpeg" {
		t.Fatalf("output_format must follow the bytes: %v", out["output_format"])
	}
}

// TestDecodeImageResponseRejectsMultipleImages keeps the synchronous single-image
// contract on the response side too.
func TestDecodeImageResponseRejectsMultipleImages(t *testing.T) {
	png := encodeImageFixture(mustInternalPNG(t))
	body, _ := json.Marshal(map[string]any{
		"data": []map[string]any{{"b64_json": png}, {"b64_json": png}},
	})
	if _, _, err := decodeImageGenerationResponse(body, imageResponseEcho{ResponseFormat: "b64_json"}); err == nil {
		t.Fatal("a two-image response was accepted by a single-image endpoint")
	}
}

// TestDecodeImageResponseValidatesMetadata rejects metadata whose type or value
// would break the Images schema the gateway promises.
func TestDecodeImageResponseValidatesMetadata(t *testing.T) {
	png := encodeImageFixture(mustInternalPNG(t))
	base := func() map[string]any {
		return map[string]any{"data": []map[string]any{{"b64_json": png}}}
	}
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{name: "object size", mutate: func(m map[string]any) { m["size"] = map[string]any{"w": 1} }},
		{name: "numeric quality", mutate: func(m map[string]any) { m["quality"] = 3 }},
		{name: "blank size", mutate: func(m map[string]any) { m["size"] = "  " }},
		{name: "numeric revised_prompt", mutate: func(m map[string]any) {
			m["data"] = []map[string]any{{"b64_json": png, "revised_prompt": 7}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			envelope := base()
			tc.mutate(envelope)
			body, _ := json.Marshal(envelope)
			if _, _, err := decodeImageGenerationResponse(body, imageResponseEcho{ResponseFormat: "b64_json"}); err == nil {
				t.Fatalf("metadata %#v was accepted", envelope)
			}
		})
	}
}

// TestDecodeImageResponseValidatesUsage rejects counters that cannot be true, so
// an inconsistent upstream cannot poison the token logs.
func TestDecodeImageResponseValidatesUsage(t *testing.T) {
	png := encodeImageFixture(mustInternalPNG(t))
	cases := []struct {
		name  string
		usage map[string]any
		want  bool
	}{
		{name: "consistent", usage: map[string]any{"input_tokens": 8, "output_tokens": 5, "total_tokens": 13}, want: true},
		{name: "total does not add up", usage: map[string]any{"input_tokens": 1, "output_tokens": 2, "total_tokens": 999}},
		{name: "more cached than input", usage: map[string]any{"input_tokens": 4, "output_tokens": 1, "total_tokens": 5, "input_tokens_details": map[string]any{"cached_tokens": 5}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{
				"data":  []map[string]any{{"b64_json": png}},
				"usage": tc.usage,
			})
			_, _, err := decodeImageGenerationResponse(body, imageResponseEcho{ResponseFormat: "b64_json"})
			if tc.want && err != nil {
				t.Fatalf("valid usage was rejected: %v", err)
			}
			if !tc.want && err == nil {
				t.Fatalf("usage %#v was accepted", tc.usage)
			}
		})
	}
}

// TestDecodeImageJSONObjectRejectsDuplicateKeys pins that a repeated key is an
// error in both orders, including inside a nested object: the decoder keeps the
// last value, so accepting it would let one spelling silently overwrite another.
func TestDecodeImageJSONObjectRejectsDuplicateKeys(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "duplicate scalar first", body: `{"prompt":"ok","prompt":"bad"}`},
		{name: "duplicate scalar last", body: `{"n":2,"prompt":"ok","n":1}`},
		{name: "duplicate nested key", body: `{"prompt":"ok","images":[{"image_url":{"url":"a","url":"b"}}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeImageJSONObject([]byte(tc.body)); err == nil {
				t.Fatalf("duplicate key was accepted: %s", tc.body)
			} else if gerr, ok := err.(*GatewayError); ok && gerr.Param == "" {
				t.Fatalf("duplicate key error should name the key: %+v", gerr)
			}
		})
	}
	if _, err := decodeImageJSONObject([]byte(`{"prompt":"ok","n":1}`)); err != nil {
		t.Fatalf("a legal body was rejected: %v", err)
	}
}

// TestPNGImageDimensionsRejectsMalformedHeaders covers the mask/source size check:
// a header that is truncated, mis-declared, out of range or fails its CRC must not
// supply a size.
func TestPNGImageDimensionsRejectsMalformedHeaders(t *testing.T) {
	valid := mustInternalPNG(t)
	if width, height, ok := pngImageDimensions(valid); !ok || width != 1 || height != 1 {
		t.Fatalf("valid PNG was rejected: %dx%d ok=%v", width, height, ok)
	}
	truncated := append([]byte(nil), valid[:24]...)
	badLength := append([]byte(nil), valid...)
	badLength[8], badLength[9], badLength[10], badLength[11] = 0, 0, 0, 0
	badCRC := append([]byte(nil), valid...)
	badCRC[29] ^= 0xff
	badDepth := append([]byte(nil), valid...)
	badDepth[24] = 3
	badColor := append([]byte(nil), valid...)
	badColor[25] = 1
	zeroWidth := append([]byte(nil), valid...)
	zeroWidth[16], zeroWidth[17], zeroWidth[18], zeroWidth[19] = 0, 0, 0, 0
	cases := []struct {
		name string
		data []byte
	}{
		{name: "truncated before IHDR data", data: truncated},
		{name: "IHDR length is not 13", data: badLength},
		{name: "IHDR CRC mismatch", data: badCRC},
		{name: "illegal bit depth", data: badDepth},
		{name: "illegal colour type", data: badColor},
		{name: "zero width", data: zeroWidth},
		{name: "not a PNG", data: []byte("GIF89a")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if width, height, ok := pngImageDimensions(tc.data); ok {
				t.Fatalf("malformed header was accepted as %dx%d", width, height)
			}
		})
	}
}

// TestIsImagePartName enforces the documented multipart spellings: the index must
// be a small decimal, so an arbitrary bracket suffix is not treated as an image.
func TestIsImagePartName(t *testing.T) {
	accepted := []string{"image", "images", "image[]", "images[]", "image[0]", "image[4]", "images[2]"}
	for _, name := range accepted {
		if !isImagePartName(name) {
			t.Fatalf("%q should be an image part", name)
		}
	}
	rejected := []string{"image[foo]", "image[9]", "image[-1]", "image[1]extra", "image[", "file", "imagex"}
	for _, name := range rejected {
		if isImagePartName(name) {
			t.Fatalf("%q should not be an image part", name)
		}
	}
}
