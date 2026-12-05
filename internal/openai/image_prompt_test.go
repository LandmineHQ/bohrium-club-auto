package openai

import (
	"strings"
	"testing"
)

func TestParseImageSizeAcceptsAndRejects(t *testing.T) {
	accepted := []struct {
		raw    string
		size   string
		aspect string
		width  int
		height int
	}{
		{raw: "auto", size: "auto"},
		{raw: "AUTO", size: "auto"},
		{raw: "  1024x1024 ", size: "1024x1024", aspect: "1:1", width: 1024, height: 1024},
		{raw: "1536x1024", size: "1536x1024", aspect: "3:2", width: 1536, height: 1024},
		{raw: "1024x1536", size: "1024x1536", aspect: "2:3", width: 1024, height: 1536},
		{raw: "1920x1088", size: "1920x1088", aspect: "30:17", width: 1920, height: 1088},
		{raw: "2048X1024", size: "2048x1024", aspect: "2:1", width: 2048, height: 1024},
		{raw: "1088x1920", size: "1088x1920", aspect: "17:30", width: 1088, height: 1920},
	}
	for _, tc := range accepted {
		spec, err := parseImageSize(tc.raw)
		if err != nil {
			t.Fatalf("parseImageSize(%q) failed: %v", tc.raw, err)
		}
		if spec.Requested != tc.size || spec.Aspect != tc.aspect || spec.Width != tc.width || spec.Height != tc.height {
			t.Fatalf("parseImageSize(%q) = %+v, want %s/%s/%dx%d", tc.raw, spec, tc.size, tc.aspect, tc.width, tc.height)
		}
	}

	rejected := []struct{ name, raw string }{
		{name: "non multiple of sixteen", raw: "1023x1023"},
		{name: "odd modern framing", raw: "1920x1080"},
		{name: "below the minimum width", raw: "512x1024"},
		{name: "below the minimum height", raw: "1024x256"},
		{name: "above the maximum edge", raw: "4096x4096"},
		{name: "above the maximum area", raw: "3840x3840"},
		{name: "aspect beyond three to one", raw: "3840x1024"},
		{name: "aspect beyond one to three", raw: "1024x3840"},
		{name: "not a framing", raw: "square"},
		{name: "single number", raw: "1024"},
		{name: "three parts", raw: "1024x1024x1024"},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseImageSize(tc.raw)
			if err == nil {
				t.Fatalf("parseImageSize(%q) accepted an illegal framing", tc.raw)
			}
			gerr := normalizeRequestError(err)
			if gerr.Code != "invalid_image_request" || gerr.Param != "size" {
				t.Fatalf("parseImageSize(%q) error = %+v", tc.raw, gerr)
			}
		})
	}
}

func TestComposeImagePromptIsDeterministic(t *testing.T) {
	base := imageRequest{Prompt: "a blue molecule", Quality: "medium", Complexity: "medium", SizeSpec: imageSizeSpec{Requested: "auto"}}
	if got, want := composeImagePrompt(base, base.SizeSpec), "a blue molecule\n\nRender quality: balanced detail and clarity.\nGenerate an image from this description."; got != want {
		t.Fatalf("default prompt = %q, want %q", got, want)
	}
	if got := composeImagePrompt(base, base.SizeSpec); strings.Contains(got, "Framing:") || strings.Contains(got, "Composition:") {
		t.Fatalf("default prompt added guidance the caller did not ask for: %q", got)
	}

	framed := base
	framed.Quality, framed.Complexity = "auto", "auto"
	framed.SizeSpec = imageSizeSpec{Requested: "1536x1024", Width: 1536, Height: 1024, Aspect: "3:2"}
	got := composeImagePrompt(framed, framed.SizeSpec)
	if !strings.Contains(got, "Framing: compose the image in a 3:2 aspect ratio (target 1536x1024 pixels).") {
		t.Fatalf("framing directive missing: %q", got)
	}
	if strings.Contains(got, "Render quality:") || strings.Contains(got, "Composition:") {
		t.Fatalf("auto levels added guidance: %q", got)
	}

	edit := base
	edit.Images = []imageAttachment{{MediaType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}}}
	got = composeImagePrompt(edit, edit.SizeSpec)
	if !strings.Contains(got, "Edit the provided source image(s)") || strings.Contains(got, "Generate an image from this description.") {
		t.Fatalf("edit prompt chose the wrong mode: %q", got)
	}
	if strings.Contains(got, "Region edit:") {
		t.Fatalf("an edit without a mask described a region: %q", got)
	}

	masked := edit
	masked.Mask = &imageAttachment{MediaType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}}
	masked.InputFidelity = "high"
	got = composeImagePrompt(masked, masked.SizeSpec)
	if !strings.Contains(got, "Region edit: apply the requested change only to the area the instruction describes") {
		t.Fatalf("mask directive missing: %q", got)
	}
	if !strings.Contains(got, "Preserve the identity, likeness and fine detail of the source image.") {
		t.Fatalf("high input fidelity directive missing: %q", got)
	}
	if strings.Contains(got, "Generate an image from this description.") {
		t.Fatalf("masked edit carried the generation directive: %q", got)
	}
	if first, second := composeImagePrompt(masked, masked.SizeSpec), composeImagePrompt(masked, masked.SizeSpec); first != second {
		t.Fatalf("prompt composition is not deterministic:\n%q\n%q", first, second)
	}

	plain := edit
	plain.InputFidelity = "low"
	if got := composeImagePrompt(plain, plain.SizeSpec); strings.Contains(got, "Preserve the identity") {
		t.Fatalf("low input fidelity added a preservation directive: %q", got)
	}
}

func TestPNGImageDimensionsReadsTheHeader(t *testing.T) {
	if _, _, ok := pngImageDimensions([]byte("not a png")); ok {
		t.Fatal("non-PNG bytes reported readable dimensions")
	}
	// A PNG signature with a non-IHDR first chunk must not be trusted.
	bad := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, make([]byte, 16)...)
	if _, _, ok := pngImageDimensions(bad); ok {
		t.Fatal("a PNG without IHDR reported readable dimensions")
	}
}
