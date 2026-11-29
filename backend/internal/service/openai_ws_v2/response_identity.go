package openai_ws_v2

import (
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
)

// A missing field is distinct from an object that explicitly supplies an ID.
// Repeated envelopes must agree even when one of them omits the ID entirely.
type responseIdentityField struct {
	value string
	seen  bool
}

func (f *responseIdentityField) accept(value string) bool {
	if f.seen {
		return f.value == value
	}
	f.value, f.seen = value, true
	return true
}

func (f *responseIdentityField) acceptID(value gjson.Result) bool {
	return value.Type == gjson.String && value.Str != "" && strings.TrimSpace(value.Str) == value.Str && f.accept(value.Str)
}

// FrameResponseID identifies a response only when all interpretations of its
// identity fields agree. An ordinary top-level event ID belongs to a separate
// namespace. Legacy terminals sometimes use a top-level resp_ ID instead.
func FrameResponseID(frame []byte, terminal bool) (string, bool) {
	if !json.Valid(frame) {
		return "", false
	}
	root := gjson.ParseBytes(frame)
	if !root.IsObject() {
		return "", false
	}
	var nested, explicit, top, event responseIdentityField
	valid := true
	root.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "type":
			valid = value.Type == gjson.String && event.accept(value.Str)
		case "response":
			if !value.IsObject() && value.Type != gjson.Null {
				valid = false
				break
			}
			var id responseIdentityField
			value.ForEach(func(k, v gjson.Result) bool {
				valid = k.Str != "id" || id.acceptID(v)
				return valid
			})
			valid = valid && nested.accept(id.value)
		case "response_id":
			valid = explicit.acceptID(value)
		case "id":
			if terminal {
				id := ""
				if value.Type == gjson.String && strings.HasPrefix(value.Str, "resp_") {
					id = value.Str
				}
				valid = top.accept(id)
			}
		}
		return valid
	})
	var id responseIdentityField
	for _, field := range [...]responseIdentityField{nested, explicit, top} {
		if field.value != "" && !id.accept(field.value) {
			valid = false
		}
	}
	if !valid {
		return "", false
	}
	// The relay can retain this ID after delivery. Do not retain the full
	// parsed JSON string via the small substring containing the ID.
	return strings.Clone(id.value), true
}
