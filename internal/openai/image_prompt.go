package openai

import (
	"fmt"
	"strings"
)

// The upstream image services take a free-form prompt and a fixed scalar
// contract, so framing, complexity, render strength, edit preservation and the
// edited region can only travel as instructions. composeImagePrompt appends
// those instructions deterministically: nothing is randomized, and a parameter
// that needs no guidance contributes no text.
//
// The directives describe image semantics only. They never claim that upstream
// applied a pixel-exact mask, produced a requested pixel size, or honoured an
// output-compression setting. A mask is not forwarded either, so the region is
// named through the caller's own instruction rather than as an overlay.
func composeImagePrompt(req imageRequest, size imageSizeSpec) string {
	directives := make([]string, 0, 6)
	if size.Requested != "auto" && size.Aspect != "" {
		directives = append(directives, fmt.Sprintf(
			"Framing: compose the image in a %s aspect ratio (target %dx%d pixels).",
			size.Aspect, size.Width, size.Height))
	}
	if directive := qualityDirective(req.Quality); directive != "" {
		directives = append(directives, directive)
	}
	if directive := complexityDirective(req.Complexity); directive != "" {
		directives = append(directives, directive)
	}
	if len(req.Images) > 0 {
		if req.InputFidelity == "high" {
			directives = append(directives, "Preserve the identity, likeness and fine detail of the source image.")
		}
		if req.Mask != nil {
			directives = append(directives, "Region edit: apply the requested change only to the area the instruction describes; leave every other region unchanged, including geometry, text and lighting.")
		}
		directives = append(directives, "Edit the provided source image(s) as instructed above; keep unmentioned content and layout unchanged.")
	} else {
		directives = append(directives, "Generate an image from this description.")
	}
	return req.Prompt + "\n\n" + strings.Join(directives, "\n")
}

// qualityDirective maps a render level onto observable image properties. "auto"
// adds nothing: the caller asked the model to decide, so naming a detail level
// would override that choice.
func qualityDirective(quality string) string {
	switch quality {
	case "low":
		return "Render quality: simple composition, minimal fine detail, clean shapes."
	case "medium":
		return "Render quality: balanced detail and clarity."
	case "high":
		return "Render quality: maximum fidelity, sharp edges, fine detail throughout."
	}
	return ""
}

// complexityDirective maps scene complexity onto a compositional instruction.
// The default level adds nothing, since the model's own default already applies.
func complexityDirective(complexity string) string {
	switch complexity {
	case "low":
		return "Composition: keep the scene simple and direct, with few elements."
	case "high":
		return "Composition: build a layered scene with clearly coordinated elements."
	}
	return ""
}
