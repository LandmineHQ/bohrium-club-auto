package openai

import (
	"encoding/json"
	"fmt"
	"strings"
)

// contentImagePartPath locates the first image part inside a message payload so
// a modality rejection can name the offending field.
func contentImagePartPath(base string, index int, content any) string {
	parts, ok := content.([]any)
	if !ok {
		return fmt.Sprintf("%s[%d].content", base, index)
	}
	for j, part := range parts {
		pm, ok := part.(map[string]any)
		if !ok {
			continue
		}
		typ := strings.ToLower(strings.TrimSpace(fmt.Sprint(pm["type"])))
		if typ == "image_url" || typ == "input_image" || typ == "image" {
			return fmt.Sprintf("%s[%d].content[%d]", base, index, j)
		}
		if _, has := pm["image_url"]; has {
			return fmt.Sprintf("%s[%d].content[%d]", base, index, j)
		}
	}
	return fmt.Sprintf("%s[%d].content", base, index)
}

func pickMaxTokens(a, b *int) int {
	if a != nil && *a > 0 {
		return *a
	}
	if b != nil && *b > 0 {
		return *b
	}
	return 0
}

func flattenContentToText(v any) string {
	switch c := v.(type) {
	case nil:
		return ""
	case string:
		return c
	case []any:
		var parts []string
		for _, el := range c {
			m, ok := el.(map[string]any)
			if !ok {
				continue
			}
			if t, ok := m["text"].(string); ok && t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n")
	default:
		b, _ := json.Marshal(c)
		return string(b)
	}
}

func normalizeChatContent(v any) (any, string, bool) {
	switch c := v.(type) {
	case nil:
		return "", "", false
	case string:
		return c, c, false
	case []any:
		out := make([]map[string]any, 0, len(c))
		var texts []string
		hasImg := false
		for _, el := range c {
			m, ok := el.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "text", "input_text", "output_text":
				t, _ := m["text"].(string)
				texts = append(texts, t)
				out = append(out, map[string]any{"type": "text", "text": t})
			case "image_url":
				hasImg = true
				out = append(out, m)
			case "input_image":
				hasImg = true
				imgURL := extractImageURL(m["image_url"])
				if imgURL != "" {
					iu := map[string]any{"url": imgURL}
					if d, ok := m["detail"].(string); ok && d != "" {
						iu["detail"] = d
					}
					out = append(out, map[string]any{"type": "image_url", "image_url": iu})
				}
			default:
				out = append(out, m)
			}
		}
		return out, strings.Join(texts, "\n"), hasImg
	default:
		s := flattenContentToText(v)
		return s, s, false
	}
}

func normalizeResponsesMessageContent(v any, role string) ([]map[string]any, string, bool) {
	textType := "input_text"
	if strings.EqualFold(role, "assistant") {
		textType = "output_text"
	}
	switch c := v.(type) {
	case nil:
		return []map[string]any{}, "", false
	case string:
		return []map[string]any{{"type": textType, "text": c}}, c, false
	case []any:
		out := make([]map[string]any, 0, len(c))
		var texts []string
		hasImg := false
		for _, el := range c {
			m, ok := el.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "text", "input_text", "output_text":
				t, _ := m["text"].(string)
				texts = append(texts, t)
				pt := typ
				if pt == "text" {
					pt = textType
				}
				part := map[string]any{"type": pt, "text": t}
				if pt == "output_text" {
					part["annotations"] = []any{}
				}
				out = append(out, part)
			case "input_image":
				hasImg = true
				imgURL := extractImageURL(m["image_url"])
				part := map[string]any{"type": "input_image", "image_url": imgURL}
				if d, ok := m["detail"].(string); ok && d != "" {
					part["detail"] = d
				}
				out = append(out, part)
			case "image_url":
				hasImg = true
				imgURL := extractImageURL(m["image_url"])
				part := map[string]any{"type": "input_image", "image_url": imgURL}
				if iu, ok := m["image_url"].(map[string]any); ok {
					if d, ok := iu["detail"].(string); ok && d != "" {
						part["detail"] = d
					}
				}
				out = append(out, part)
			default:
				out = append(out, m)
			}
		}
		return out, strings.Join(texts, "\n"), hasImg
	default:
		s := flattenContentToText(v)
		return []map[string]any{{"type": textType, "text": s}}, s, false
	}
}

func responsesContentToChatContent(v any) (any, string, bool) {
	switch c := v.(type) {
	case nil:
		return "", "", false
	case string:
		return c, c, false
	case []any:
		parts := make([]map[string]any, 0, len(c))
		var texts []string
		hasImg := false
		for _, el := range c {
			m, ok := el.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "input_text", "output_text", "text":
				t, _ := m["text"].(string)
				texts = append(texts, t)
				parts = append(parts, map[string]any{"type": "text", "text": t})
			case "refusal":
				r, _ := m["refusal"].(string)
				texts = append(texts, r)
				parts = append(parts, map[string]any{"type": "text", "text": r})
			case "input_image", "image_url":
				imgURL := extractImageURL(m["image_url"])
				if imgURL == "" {
					imgURL, _ = m["url"].(string)
				}
				if imgURL != "" {
					hasImg = true
					iu := map[string]any{"url": imgURL}
					if d, ok := m["detail"].(string); ok && d != "" {
						iu["detail"] = d
					}
					parts = append(parts, map[string]any{"type": "image_url", "image_url": iu})
				}
			case "input_file":
				fn, _ := m["filename"].(string)
				fd, _ := m["file_data"].(string)
				fu, _ := m["file_url"].(string)
				desc := "[Attached file"
				if fn != "" {
					desc += ": " + fn
				}
				if fu != "" {
					desc += " (" + fu + ")"
				}
				desc += "]"
				if fd != "" && len(fd) < 4096 && !strings.HasPrefix(fd, "data:") {
					desc += "\n" + fd
				}
				texts = append(texts, desc)
				parts = append(parts, map[string]any{"type": "text", "text": desc})
			}
		}
		plain := strings.Join(texts, "\n")
		if !hasImg {
			return plain, plain, false
		}
		return parts, plain, true
	default:
		s := flattenContentToText(v)
		return s, s, false
	}
}

func chatContentToResponsesParts(v any, role string) ([]map[string]any, string, bool) {
	return normalizeResponsesMessageContent(v, role)
}

func extractImageURL(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case map[string]any:
		if u, ok := x["url"].(string); ok {
			return u
		}
	}
	return ""
}

func extractReasoningItemText(item map[string]any) string {
	var parts []string
	if arr, ok := item["content"].([]any); ok {
		for _, el := range arr {
			if m, ok := el.(map[string]any); ok {
				if t, _ := m["text"].(string); t != "" {
					parts = append(parts, t)
				}
			}
		}
	}
	if len(parts) == 0 {
		if arr, ok := item["summary"].([]any); ok {
			for _, el := range arr {
				if m, ok := el.(map[string]any); ok {
					if t, _ := m["text"].(string); t != "" {
						parts = append(parts, t)
					}
				}
			}
		}
	}
	return strings.Join(parts, "\n")
}

func extractFunctionCallOutput(v any) (string, []string) {
	switch o := v.(type) {
	case nil:
		return "", nil
	case string:
		return o, nil
	case []any:
		var texts []string
		var imgs []string
		for _, el := range o {
			m, ok := el.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "input_text", "output_text", "text":
				if t, _ := m["text"].(string); t != "" {
					texts = append(texts, t)
				}
			case "input_image", "image_url":
				if u := extractImageURL(m["image_url"]); u != "" {
					imgs = append(imgs, u)
				}
			}
		}
		txt := strings.Join(texts, "\n")
		if txt == "" && len(imgs) > 0 {
			txt = "(see attached image)"
		}
		return txt, imgs
	default:
		b, _ := json.Marshal(o)
		return string(b), nil
	}
}
