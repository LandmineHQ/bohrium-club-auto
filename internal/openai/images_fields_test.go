package openai_test

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/http"
	"strings"
	"testing"
)

// smallPNG builds a valid, decodable-header PNG with the requested framing. The
// image data is intentionally minimal: only the signature and IHDR frame are
// used by the gateway, so a stub IDAT keeps the fixture short.
func smallPNG(t *testing.T, width, height uint32) []byte {
	t.Helper()
	var buf []byte
	buf = append(buf, 0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a)
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // colour type RGBA
	buf = appendPNGChunk(buf, "IHDR", ihdr)
	buf = appendPNGChunk(buf, "IDAT", []byte{0x78, 0x9c, 0x63, 0x00, 0x00, 0x00, 0x01, 0x00, 0x01})
	buf = appendPNGChunk(buf, "IEND", nil)
	return buf
}

func appendPNGChunk(dst []byte, kind string, payload []byte) []byte {
	length := make([]byte, 4)
	binary.BigEndian.PutUint32(length, uint32(len(payload)))
	dst = append(dst, length...)
	chunk := append([]byte(kind), payload...)
	dst = append(dst, chunk...)
	checksum := make([]byte, 4)
	binary.BigEndian.PutUint32(checksum, crc32.ChecksumIEEE(chunk))
	return append(dst, checksum...)
}

func pngDataURL(data []byte) string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(data)
}

// TestImageGenerationsAcceptFullOpenAIFields drives one generation request that
// uses every honored field at once and checks the exact upstream payload, so a
// field can never be silently forwarded to the fixed native contract.
func TestImageGenerationsAcceptFullOpenAIFields(t *testing.T) {
	_, gwSrv, _, _, apiKey, captured := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}],"size":"1024x1024","quality":"medium"}`)
	})
	body := `{"model":"gpt-image-2.5-flare-2026-09-08","prompt":"a quiet lab bench",` +
		`"size":"1536x1024","quality":"high","complexity":"low","background":"opaque",` +
		`"output_format":"jpeg","response_format":"url","moderation":"low",` +
		`"output_compression":80,"user":"u-1","safety_identifier":"s-1"}`
	resp := postImageGeneration(t, gwSrv.URL, apiKey, body)
	raw := readAll(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}

	captured.mu.Lock()
	native := captured.body
	captured.mu.Unlock()
	if len(native) != 7 {
		t.Fatalf("unexpected upstream fields: %v", native)
	}
	if native["model"] != "gpt-image-2.5-flare" || native["size"] != "auto" ||
		native["background"] != "auto" || native["quality"] != "high" || native["output_format"] != "jpeg" {
		t.Fatalf("unexpected upstream payload: %v", native)
	}
	prompt, _ := native["prompt"].(string)
	for _, want := range []string{
		"Framing: compose the image in a 3:2 aspect ratio (target 1536x1024 pixels).",
		"Render quality: maximum fidelity, sharp edges, fine detail throughout.",
		"Composition: keep the scene simple and direct, with few elements.",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("composed prompt is missing %q: %q", want, prompt)
		}
	}
	for _, unwanted := range []string{"moderation", "complexity", "user", "safety_identifier", "input_fidelity"} {
		if _, leaked := native[unwanted]; leaked {
			t.Fatalf("%s leaked into the upstream payload: %v", unwanted, native)
		}
	}

	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	// The upstream reported its own size and quality, so those win over the
	// caller's guidance values.
	if out["size"] != "1024x1024" || out["quality"] != "medium" {
		t.Fatalf("upstream rendering facts were overwritten: %s", raw)
	}
	data, ok := out["data"].([]any)
	if !ok || len(data) != 1 {
		t.Fatalf("unexpected data: %s", raw)
	}
	entry, _ := data[0].(map[string]any)
	uri, _ := entry["url"].(string)
	if !strings.HasPrefix(uri, "data:image/png;base64,") {
		t.Fatalf("url response is not an inline data URL: %s", raw)
	}
	if _, kept := entry["b64_json"]; kept {
		t.Fatalf("url response also carried b64_json: %s", raw)
	}
	if strings.Contains(string(raw), "example.invalid") {
		t.Fatalf("unexpected external reference: %s", raw)
	}
}

// TestImageGenerationOmitsUnreportedRenderingFacts pins the reporting rule: size
// and quality are rendering facts, so a field the upstream did not report is
// omitted. In particular "size" never travels upstream (the native payload fixes
// it to "auto"), so echoing the request would state a framing the image does not
// have.
func TestImageGenerationOmitsUnreportedRenderingFacts(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "requested framing and quality", body: `{"prompt":"draw","size":"1024x1536","quality":"low"}`},
		{name: "auto framing and quality", body: `{"prompt":"draw","size":"auto","quality":"auto"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}]}`)
			})
			raw := readAll(t, postImageGeneration(t, gwSrv.URL, apiKey, tc.body))
			var out map[string]any
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"size", "quality"} {
				if value, present := out[key]; present {
					t.Fatalf("%s=%v was reported without upstream evidence (%s)", key, value, raw)
				}
			}
			if out["output_format"] != "png" {
				t.Fatalf("output_format must come from the decoded bytes: %s", raw)
			}
		})
	}
}

// TestImageEditsMaskBecomesGuidanceWithoutTraveling checks that a valid mask is
// accepted as a region directive while the upstream request still carries only
// the source images the caller supplied.
func TestImageEditsMaskBecomesGuidanceWithoutTraveling(t *testing.T) {
	source := smallPNG(t, 64, 64)
	_, gwSrv, _, _, apiKey, captured := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}]}`)
	})
	body := `{"prompt":"replace the sky","size":"1024x1536","input_fidelity":"high",` +
		`"images":[{"image_url":"` + pngDataURL(source) + `"}],` +
		`"mask":"` + pngDataURL(source) + `"}`
	resp, raw := postImageEditJSON(t, gwSrv.URL, apiKey, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}

	captured.mu.Lock()
	native := captured.body
	question := captured.execPayload.Question
	captured.mu.Unlock()
	if len(native) != 8 || native["size"] != "auto" {
		t.Fatalf("unexpected upstream payload: %v", native)
	}
	images, ok := native["images"].([]any)
	if !ok || len(images) != 1 {
		t.Fatalf("the mask must not travel upstream: %v", native["images"])
	}
	prompt, _ := native["prompt"].(string)
	for _, want := range []string{
		"Framing: compose the image in a 2:3 aspect ratio (target 1024x1536 pixels).",
		"Preserve the identity, likeness and fine detail of the source image.",
		"Region edit: apply the requested change only to the area the instruction describes",
		"Edit the provided source image(s)",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("composed edit prompt is missing %q: %q", want, prompt)
		}
	}
	if strings.Contains(prompt, "Generate an image from this description.") {
		t.Fatalf("an edit prompt carried the generation directive: %q", prompt)
	}
	// The run identity records the caller's own question, never the composed
	// directives, so billing and telemetry describe what was actually asked.
	if question != "replace the sky" {
		t.Fatalf("run question was rewritten: %q", question)
	}
}

// TestImageEditsRejectMaskFramingMismatch proves the mask must share the first
// source image's dimensions, which is the only framing check the gateway can do.
func TestImageEditsRejectMaskFramingMismatch(t *testing.T) {
	_, gwSrv, _, _, apiKey, _ := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		t.Error("a mismatched mask reached upstream")
		w.WriteHeader(http.StatusInternalServerError)
	})
	body := `{"prompt":"replace the sky","images":[{"image_url":"` + pngDataURL(smallPNG(t, 64, 64)) + `"}],` +
		`"mask":"` + pngDataURL(smallPNG(t, 32, 32)) + `"}`
	resp, raw := postImageEditJSON(t, gwSrv.URL, apiKey, body)
	if resp.StatusCode != http.StatusBadRequest || errorCode(t, raw) != "invalid_image_request" {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "same size") {
		t.Fatalf("the framing mismatch was not explained: %s", raw)
	}
}

// TestImageEditsAcceptImageShapes covers the accepted spellings of the source
// image field, all of which normalize to the same upstream array.
func TestImageEditsAcceptImageShapes(t *testing.T) {
	_, gwSrv, _, _, apiKey, captured := setupTestGatewayEnv(t, true, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+testGeneratedPNG+`"}]}`)
	})
	dataURL := imageEditDataURL(t)
	cases := []struct {
		name  string
		body  string
		count int
	}{
		{"images object array", `{"prompt":"x","images":[{"image_url":"` + dataURL + `"}]}`, 1},
		{"images bare strings", `{"prompt":"x","images":["` + dataURL + `","` + dataURL + `"]}`, 2},
		{"images single object", `{"prompt":"x","images":{"image_url":"` + dataURL + `"}}`, 1},
		{"nested image_url object", `{"prompt":"x","images":[{"image_url":{"url":"` + dataURL + `"}}]}`, 1},
		{"singular image string", `{"prompt":"x","image":"` + dataURL + `"}`, 1},
		{"singular image object", `{"prompt":"x","image":{"image_url":"` + dataURL + `"}}`, 1},
		{"singular image array", `{"prompt":"x","image":["` + dataURL + `"]}`, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := postImageEditJSON(t, gwSrv.URL, apiKey, tc.body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
			}
			captured.mu.Lock()
			images, _ := captured.body["images"].([]any)
			captured.mu.Unlock()
			if len(images) != tc.count {
				t.Fatalf("upstream carried %d images, want %d", len(images), tc.count)
			}
		})
	}
}
