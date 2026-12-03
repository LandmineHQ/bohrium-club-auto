package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
	"unicode"
)

// Callable-model callers correct themselves from the error body alone, so every
// caller-side parameter rejection states three things: which field failed, the
// constraint it violated, and the values that would be accepted. The OpenAI
// envelope already carries the machine-readable half (type/param/code); these
// helpers keep the human/LLM-readable half consistent across the image, search
// and fetch endpoints.

// paramError rejects one field with a message that names the accepted values.
func paramError(param, format string, args ...any) error {
	return invalidRequestf("invalid_request_parameter", param, format, args...)
}

// acceptedValues renders an enumeration for an error message.
func acceptedValues(values []string) string {
	return strings.Join(values, ", ")
}

// clipIdentifier bounds and sanitizes a caller-supplied field name before it is
// echoed into an error message. Without this a single 32 MiB request could carry
// a multi-megabyte "parameter name" straight into the response and process log.
func clipIdentifier(name string, maxRunes int) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == 0x7f {
			return -1
		}
		return r
	}, name)
	runes := []rune(name)
	if len(runes) <= maxRunes {
		return name
	}
	return string(runes[:maxRunes]) + "…"
}

// unknownParameter reports an unsupported field together with the complete set
// of fields the endpoint accepts, so a retrying model can drop or rename it.
func unknownParameter(endpoint, name string, accepted []string) error {
	name = clipIdentifier(name, 64)
	return invalidRequest("unsupported_parameter", name,
		fmt.Sprintf("Unsupported parameter %q for %s; accepted parameters: %s. Remove it or replace it with an accepted one.",
			name, endpoint, acceptedValues(accepted)))
}

// decodeEndpointJSON decodes exactly one JSON object into target. Unsupported
// fields, wrong value types and malformed bodies are reported in caller terms
// instead of leaking Go decoder text.
func decodeEndpointJSON(raw []byte, target any, endpoint string, accepted []string) error {
	var fields map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&fields); err != nil || fields == nil {
		return invalidRequest("invalid_json", "",
			fmt.Sprintf("Request body for %s must be a single JSON object with parameters: %s.", endpoint, acceptedValues(accepted)))
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return invalidRequest("invalid_json", "",
			fmt.Sprintf("Request body for %s must contain exactly one JSON object.", endpoint))
	}
	var unknown []string
	for name := range fields {
		if !containsStringFold(accepted, name) {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return unknownParameter(endpoint, unknown[0], accepted)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) && typeErr.Field != "" {
			return paramError(typeErr.Field, "%q must be %s (received %s).",
				clipIdentifier(typeErr.Field, 64), jsonKindName(typeErr.Type), describeJSONValue(typeErr.Value))
		}
		return invalidRequest("invalid_json", "",
			fmt.Sprintf("Request body for %s must be a single JSON object with parameters: %s.", endpoint, acceptedValues(accepted)))
	}
	return nil
}

// containsStringFold matches JSON field names the way encoding/json does, so a
// caller that changes the case of a known field keeps working.
func containsStringFold(values []string, want string) bool {
	for _, value := range values {
		if strings.EqualFold(value, want) {
			return true
		}
	}
	return false
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// jsonKindName names the JSON type a caller must send for a Go field type.
func jsonKindName(t reflect.Type) string {
	if t == nil {
		return "a valid value"
	}
	switch t.Kind() {
	case reflect.String:
		return "a string"
	case reflect.Bool:
		return "a boolean (true or false)"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "an integer"
	case reflect.Float32, reflect.Float64:
		return "a number"
	case reflect.Slice, reflect.Array:
		return "an array"
	case reflect.Map, reflect.Struct:
		return "a JSON object"
	case reflect.Ptr:
		return jsonKindName(t.Elem())
	default:
		return "a valid value"
	}
}

// describeJSONValue turns the decoder's value description into readable prose.
func describeJSONValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "an incompatible value"
	}
	if literal, ok := strings.CutPrefix(value, "number "); ok {
		return "the number " + clipIdentifier(literal, 32)
	}
	switch value {
	case "string":
		return "a string"
	case "bool":
		return "a boolean"
	case "array":
		return "an array"
	case "object":
		return "a JSON object"
	case "null":
		return "null"
	default:
		return "an incompatible value"
	}
}

// jsonFieldPresent reports whether a JSON object carries the field at all, which
// distinguishes a missing required parameter from an empty one.
func jsonFieldPresent(raw []byte, name string) bool {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return false
	}
	for key := range fields {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

// rejectNullJSONFields rejects explicit null for fields whose absent/default
// behavior is the only caller-facing contract. Null is a common model mistake,
// so the message points at omitting the field instead.
func rejectNullJSONFields(raw []byte, fields ...string) error {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return err
	}
	for _, field := range fields {
		value, exists := values[field]
		if exists && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return paramError(field, "%q must not be null; omit it to use the default.", field)
		}
	}
	return nil
}
