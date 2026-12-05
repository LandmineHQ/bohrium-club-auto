package openai

import (
	"regexp"
	"strconv"
	"strings"
)

// The desktop image services always render at the model's own default size, so a
// caller's "size" cannot be forwarded. It is still parsed exactly: an illegal
// framing is rejected before any upstream call, and a legal one is turned into a
// composition directive in the prompt plus an echo in the response. The parsed
// shape therefore separates "what the caller asked for" from "what upstream
// renders".
type imageSizeSpec struct {
	// Requested is the normalized caller value: "auto" or "WIDTHxHEIGHT".
	Requested string
	Width     int
	Height    int
	// Aspect is the reduced framing, for example "1:1", "3:2" or "16:9".
	Aspect string
}

const (
	// The accepted window follows the image models' documented framing limits:
	// both edges are multiples of 16, the aspect ratio stays between 1:3 and 3:1,
	// the long edge stays at or below 3840, and the pixel count stays inside
	// 1024x1024 .. 3840x2160.
	imageSizeMultiple  = 16
	imageSizeMinWidth  = 1024
	imageSizeMinHeight = 512
	imageSizeMaxEdge   = 3840
	imageSizeMinArea   = 1024 * 1024
	imageSizeMaxArea   = 3840 * 2160
)

var imageSizePattern = regexp.MustCompile(`^([0-9]{2,4})\s*[xX×]\s*([0-9]{2,4})$`)

// parseImageSize normalizes "auto" or a pixel framing and reports a caller-side
// error that names the violated constraint.
func parseImageSize(raw string) (imageSizeSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "auto") {
		return imageSizeSpec{Requested: "auto"}, nil
	}
	match := imageSizePattern.FindStringSubmatch(trimmed)
	if match == nil {
		return imageSizeSpec{}, invalidRequestf("invalid_image_request", "size",
			`"size" must be "auto" or a pixel size shaped WIDTHxHEIGHT, for example "1024x1024", "1536x1024" or "1024x1536"; received %q.`, truncateRunes(trimmed, 32))
	}
	width, wErr := strconv.Atoi(match[1])
	height, hErr := strconv.Atoi(match[2])
	if wErr != nil || hErr != nil || width <= 0 || height <= 0 {
		return imageSizeSpec{}, invalidRequestf("invalid_image_request", "size",
			`"size" must be "auto" or a pixel size shaped WIDTHxHEIGHT with positive integers; received %q.`, truncateRunes(trimmed, 32))
	}
	if width%imageSizeMultiple != 0 || height%imageSizeMultiple != 0 {
		return imageSizeSpec{}, invalidRequestf("invalid_image_request", "size",
			`"size" %dx%d is not allowed: width and height must both be multiples of %d.`, width, height, imageSizeMultiple)
	}
	if width < imageSizeMinWidth || height < imageSizeMinHeight || width > imageSizeMaxEdge || height > imageSizeMaxEdge {
		return imageSizeSpec{}, invalidRequestf("invalid_image_request", "size",
			`"size" %dx%d is not allowed: width must be %d-%d and height %d-%d pixels.`, width, height,
			imageSizeMinWidth, imageSizeMaxEdge, imageSizeMinHeight, imageSizeMaxEdge)
	}
	if area := width * height; area < imageSizeMinArea || area > imageSizeMaxArea {
		return imageSizeSpec{}, invalidRequestf("invalid_image_request", "size",
			`"size" %dx%d is not allowed: the image must contain between %d and %d pixels.`, width, height, imageSizeMinArea, imageSizeMaxArea)
	}
	// 1:3 .. 3:1 tested with integers so the boundary is exact.
	if height*3 < width || width*3 < height {
		return imageSizeSpec{}, invalidRequestf("invalid_image_request", "size",
			`"size" %dx%d is not allowed: the aspect ratio must stay between 1:3 and 3:1.`, width, height)
	}
	return imageSizeSpec{
		Requested: strconv.Itoa(width) + "x" + strconv.Itoa(height),
		Width:     width,
		Height:    height,
		Aspect:    reducedAspect(width, height),
	}, nil
}

// reducedAspect renders the framing in the lowest whole-number terms.
func reducedAspect(width, height int) string {
	divisor := greatestCommonDivisor(width, height)
	if divisor <= 0 {
		return strconv.Itoa(width) + ":" + strconv.Itoa(height)
	}
	return strconv.Itoa(width/divisor) + ":" + strconv.Itoa(height/divisor)
}

func greatestCommonDivisor(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	if a < 0 {
		return -a
	}
	return a
}
