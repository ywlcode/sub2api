package openai_ws_v2

import "testing"

func TestFrameResponseIDRequiresCompleteUnambiguousJSON(t *testing.T) {
	for _, tc := range []struct {
		name, frame, id string
		valid, terminal bool
	}{
		{"nested", `{"response":{"id":"provider1"}}`, "provider1", true, true},
		{"alias", `{"response_id":"provider2"}`, "provider2", true, false},
		{"matching_alias", `{"response_id":"r","response":{"id":"r"},"id":"evt_1"}`, "r", true, true},
		{"legacy", `{"id":"resp_legacy"}`, "resp_legacy", true, true},
		{"top_event_id", `{"id":"evt_1"}`, "", true, true},
		{"missing", `{"type":"response.completed","response":{"usage":{"input_tokens":1}}}`, "", true, true},
		{"previous_response", `{"previous_response_id":"resp_1"}`, "", true, false},
		{"truncated", `{"type":"response.completed","response":{"id":"resp_old","usage":`, "", false, true},
		{"trailing_bytes", `{"response_id":"resp_old"} x`, "", false, true},
		{"concatenated", `{"response_id":"resp_old"}{"response_id":"resp_current"}`, "", false, true},
		{"same_duplicate", `{"response":{"id":"resp_old","id":"resp_old"},"response":{"id":"resp_old"}}`, "resp_old", true, true},
		{"duplicate_missing", `{"response":{"id":"resp_old"},"response":{}}`, "", false, true},
		{"duplicate_nested", `{"response":{"id":"resp_old","i\u0064":"resp_current"}}`, "", false, true},
		{"duplicate_envelope", `{"response":{"id":"resp_old"},"r\u0065sponse":{"id":"resp_current"}}`, "", false, true},
		{"duplicate_alias", `{"response_id":"resp_old","response_id":"resp_current"}`, "", false, true},
		{"duplicate_legacy", `{"id":"resp_old","id":"resp_current"}`, "", false, true},
		{"duplicate_type", `{"type":"response.completed","type":"response.created","response_id":"resp_old"}`, "", false, true},
		{"aliases_disagree", `{"response":{"id":"resp_old"},"response_id":"resp_current"}`, "", false, true},
		{"legacy_disagrees", `{"response_id":"resp_old","id":"resp_current"}`, "", false, true},
		{"number", `{"response":{"id":9}}`, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, valid := FrameResponseID([]byte(tc.frame), tc.terminal)
			if id != tc.id || valid != tc.valid {
				t.Fatalf("got (%q, %t), want (%q, %t)", id, valid, tc.id, tc.valid)
			}
		})
	}
}
