package handler

import (
	"bytes"
	"encoding/json"
)

// normalizeCodexBootstraps shares decoding between the two independent rules.
// Ordinary conversations do not build full maps. The prefilter may accept false
// positives, but the existing duplicate-key and per-rule checks remain decisive.
func normalizeCodexBootstraps(body []byte) ([]byte, bool, bool) {
	if !mayContainCodexCallOutputCandidate(body, "automation_update", "create_thread", "send_message_to_thread") || !hasUniqueJSONMembers(body) {
		return body, false, false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var request map[string]any
	if err := decoder.Decode(&request); err != nil {
		return body, false, false
	}
	automation := normalizeCodexBootstrapObject(request, isCodexAutomationCandidate)
	delegation := normalizeCodexBootstrapObject(request, isCodexDelegationCandidate)
	if !automation && !delegation {
		return body, false, false
	}
	normalized, err := json.Marshal(request)
	if err != nil {
		return body, false, false
	}
	return normalized, automation, delegation
}
