package service

import (
	"crypto/sha256"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Sibling Codex workers share a session and inherited ciphertext. Only an
// explicit, consistent child thread can narrow a consumption observation.
// The window ID, turn ID and parent session are not child identities.
func openAIAgentConsumerThread(c *gin.Context, body []byte) string {
	if c == nil || c.Request == nil {
		return ""
	}
	var thread, parent string
	merge := func(target *string, raw string) bool {
		value := sanitizeSessionID(raw)
		if value == "" || (*target != "" && *target != value) {
			return false
		}
		*target = value
		return true
	}
	for _, name := range []string{"thread-id", "thread_id", codexParentThreadIDHeader} {
		target := &thread
		if name == codexParentThreadIDHeader {
			target = &parent
		}
		for _, raw := range c.Request.Header.Values(name) {
			if !merge(target, raw) {
				return ""
			}
		}
	}
	mergeField := func(view gjson.Result, field string, target *string) bool {
		v := view.Get(field)
		return !v.Exists() || (v.Type == gjson.String && merge(target, v.String()))
	}
	mergeTurn := func(raw string) bool {
		if len(raw) > 8192 || !openAIEncryptedJSONUnambiguous([]byte(raw)) {
			return false
		}
		view := gjson.Parse(raw)
		return view.IsObject() && mergeField(view, "thread_id", &thread) && mergeField(view, "parent_thread_id", &parent)
	}
	for _, raw := range c.Request.Header.Values(codexTurnMetadataHeader) {
		if !mergeTurn(raw) {
			return ""
		}
	}
	if openAIWSMayContainClientMetadata(body) {
		root := parseRawJSONView(body)
		views := []gjson.Result{root}
		if strings.HasPrefix(root.Get("type").String(), "response.") && root.Get("response").IsObject() {
			views = append(views, root.Get("response"))
		}
		for _, view := range views {
			meta := view.Get("client_metadata")
			if !meta.Exists() {
				continue
			}
			if !meta.IsObject() || !mergeField(meta, "thread_id", &thread) || !mergeField(meta, codexParentThreadIDHeader, &parent) {
				return ""
			}
			if turn := meta.Get(codexTurnMetadataHeader); turn.Exists() && !mergeTurn(turn.String()) {
				return ""
			}
		}
	}
	if thread == parent {
		return ""
	}
	return thread
}

// The original key already scopes an item by API key, group, session and
// model. Never substitute the child key for output ownership or tool proofs.
func openAIAgentConsumerKey(key [32]byte, thread string) [32]byte {
	return sha256.Sum256([]byte("agent-consumer:v1:" + string(key[:]) + thread))
}

func (r *openAIAgentRecoveryRequest) inputRecordKey(key [32]byte) [32]byte {
	if scoped, ok := r.consumerKeys[key]; ok {
		return scoped
	}
	return key
}
