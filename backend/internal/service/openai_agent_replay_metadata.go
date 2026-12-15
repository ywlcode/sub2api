package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

// PrepareOpenAIAgentReplayBody is a pre-snapshot stage, never a final-wire
// exemption. Only output metadata is portable here. Readable reasoning,
// ciphertext, tool relationships, array order and JSON numbers remain intact.
// The caller must forward these bytes and freeze them before account builders.
func (s *OpenAIGatewayService) PrepareOpenAIAgentReplayBody(c *gin.Context, body []byte) ([]byte, error) {
	if !s.preserveOpenAIAgentHistory(c, body) {
		return body, nil
	}
	if !utf8.Valid(body) || !openAIEncryptedJSONUnambiguous(body) {
		return nil, openAIAgentRecoveryError("wire_changed")
	}
	return normalizeOpenAIReplayMetadata(body)
}

// Keep historical callers on the original metadata-only projection.
func (s *OpenAIGatewayService) prepareOpenAIAgentOAuthReplay(ctx context.Context, account *Account, body []byte) (context.Context, []byte, error) {
	return s.prepareOpenAIAgentNativeReplay(ctx, account, body, false)
}

// Derive the selected account's expected wire from the immutable source,
// before any forwarding builders run. Protected HTTP turns use HTTP Responses
// even if the account normally accelerates through the native WS pool.
func (s *OpenAIGatewayService) prepareOpenAIAgentNativeReplay(ctx context.Context, account *Account, body []byte, clientHTTP bool) (context.Context, []byte, error) {
	r := openAIAgentRecoveryFromContext(ctx)
	if r == nil || !r.preservesHistory() || r.omittedHistory || r.omittedErrorHistory || !r.supportsNativeAccount(account) {
		return ctx, body, nil
	}
	if len(r.replaySource) == 0 || openAIAgentRecoveryInputDigest(body) != r.inputDigest ||
		openAI409ControlsDigest(body) != openAI409ControlsDigest(r.replaySource) {
		return ctx, nil, openAIAgentRecoveryRefusal(ctx, "input_integrity")
	}
	if account.IsDeepSeekVolcengineCompatibilityEnabled() {
		return prepareVolcengineAgentReplay(ctx, account, body, r)
	}
	// A protected API-key dispatch can use the native path even on an account
	// configured for passthrough. The flattening adapter changes tool identities
	// and is not an allowed projection for intact encrypted history.
	passthroughEnabled := account.IsOpenAIPassthroughEnabled() && !openAI409UsesNativeAPIKey(ctx, account)
	// Native v2 compaction uses the same HTTP /responses namespace policy as
	// an ordinary subagent turn. The legacy /compact adapter is separate.
	stripNamespaces := clientHTTP && (!r.disallowLearning || (r.nativeCompaction && r.subagentDispatch)) && !passthroughEnabled &&
		shouldStripOpenAIResponsesInputNamespaces(account, OpenAIUpstreamTransportHTTPSSE, false) &&
		!shouldFlattenOpenAIResponsesNamespaces(account, OpenAIUpstreamTransportHTTPSSE, false, false)
	projected, err := s.projectOpenAIAgentAccountReplayWithNamespaces(ctx, account, r.replaySource, "http", stripNamespaces)
	if err != nil {
		return ctx, nil, err
	}
	// A channel/account alias may first resolve to Astra here. Apply only
	// the final ceiling to the verified source before freezing the native input.
	model := resolveOpenAIAccountUpstreamModelForRequest(account, gjson.GetBytes(body, "model").String(), false)
	projected, _, err = enforceOpenAIGPT63PersistentCeilingFromContext(ctx, account, model, projected)
	if err != nil {
		return ctx, nil, err
	}
	next, err := sjson.SetRawBytes(body, "input", []byte(gjson.GetBytes(projected, "input").Raw))
	if err != nil {
		return ctx, nil, err
	}
	if tools := gjson.GetBytes(projected, "tools"); tools.Exists() {
		next, err = sjson.SetRawBytes(next, "tools", []byte(tools.Raw))
		if err != nil {
			return ctx, nil, err
		}
	}
	private := *r
	private.nativeInputDigest = openAIAgentRecoveryInputDigest(projected)
	private.nativeReplayPrepared = true
	private.nativeAccountID = account.ID
	return context.WithValue(ctx, openAIAgentRecoveryContextKey{}, &private), next, nil
}

func (s *OpenAIGatewayService) projectOpenAIAgentAccountReplay(ctx context.Context, account *Account, source []byte, transport string) ([]byte, error) {
	return s.projectOpenAIAgentAccountReplayWithNamespaces(ctx, account, source, transport, false)
}

func (s *OpenAIGatewayService) projectOpenAIAgentAccountReplayWithNamespaces(ctx context.Context, account *Account, source []byte, transport string, stripNamespaces bool) ([]byte, error) {
	projected := append([]byte(nil), source...)
	if account.UsesOpenAICodexProtocol() {
		var err error
		projected, err = projectOpenAIOAuthReasoningMetadata(projected)
		if err != nil {
			return nil, err
		}
	}
	if stripNamespaces {
		// Reuse the wire policy for declared calls, but never bless a change
		// to a user message, reasoning item or opaque envelope as tool metadata.
		keepCalls := shouldKeepOpenAIResponsesToolCallNamespaces(account, OpenAIUpstreamTransportHTTPSSE, false, false, projected)
		var err error
		projected, err = stripOpenAIResponsesItemNamespaces(projected, keepCalls, true)
		if err != nil {
			return nil, err
		}
	}
	// Auto mode retains its existing transport-boundary body preservation.
	projected = s.normalizeRequestTimezone(ctx, account, projected, transport)
	// Even metadata on an opaque item is part of its protected identity.
	// Refuse that projection; never authorize it by replacing the item proof.
	if !slices.Equal(openAIAgentRecoveryItemDigests(source), openAIAgentRecoveryItemDigests(projected)) {
		return nil, openAIAgentRecoveryRefusal(ctx, "input_integrity")
	}
	return projected, nil
}

// Match the existing OAuth stateless reasoning contract without its general
// input filter: no readable content, ciphertext, item or tool relationship is
// removed. Missing/null summary becomes []; a nonempty summary stays exact.
func projectOpenAIOAuthReasoningMetadata(body []byte) ([]byte, error) {
	var source map[string]any
	if err := decodeOpenAIJSONUseNumber(body, &source); err != nil {
		return nil, err
	}
	input, _ := source["input"].([]any)
	for _, value := range input {
		item, ok := value.(map[string]any)
		if !ok || strings.TrimSpace(firstNonEmptyString(item["type"])) != "reasoning" {
			continue
		}
		delete(item, "id")
		if item["summary"] == nil {
			item["summary"] = []any{}
		}
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	return sjson.SetRawBytes(body, "input", encoded)
}

func normalizeOpenAIResponsesReasoningContentReplayProtected(body []byte, protected bool) ([]byte, bool, error) {
	if protected {
		return body, false, nil
	}
	return normalizeOpenAIResponsesReasoningContentReplay(body)
}

func normalizeOpenAIAPIKeyStoreFalseReasoningReplayProtected(body []byte, knownStoreFalse, protected bool) ([]byte, bool, error) {
	if protected {
		return body, false, nil
	}
	return normalizeOpenAIAPIKeyStoreFalseReasoningReplay(body, knownStoreFalse)
}

// The allowlist is internal and fixed. Never attach bodies, ciphertext, item
// digests, route URLs or credentials, including in unexpected-stage fallback.
func openAIAgentRecoveryRefusal(ctx context.Context, stage string) error {
	switch stage {
	case "input_integrity", "body_unreadable", "unsupported_adapter", "route_identity":
	default:
		stage = "route_identity"
	}
	if r := openAIAgentRecoveryFromContext(ctx); r != nil && r.disableOwnerBinding {
		logger.FromContext(ctx).Warn("openai.encrypted_agent_recovery_refused", zap.String("stage", stage))
	}
	return openAIRecoveryDiagnosticError("wire_changed", stage, openAIAgentRecoveryFromContext(ctx))
}

// Shared with readable Beta preparation. This deliberately excludes OAuth
// system promotion, namespace flattening, timezone and call reconstruction.
func normalizeOpenAIReplayMetadata(body []byte) ([]byte, error) {
	clean, _, err := sanitizeOpenAIResponsesInputItemIDs(body)
	if err != nil {
		return nil, err
	}
	var source map[string]any
	if err := decodeOpenAIJSONUseNumber(clean, &source); err != nil {
		return nil, err
	}
	input, _ := source["input"].([]any)
	storeFalse := gjson.GetBytes(clean, "store").Type == gjson.False
	changed := false
	for _, value := range input {
		item, ok := value.(map[string]any)
		if !ok || strings.TrimSpace(firstNonEmptyString(item["type"])) != "reasoning" {
			continue
		}
		if _, exists := item["status"]; exists {
			delete(item, "status")
			changed = true
		}
		encrypted, _ := item["encrypted_content"].(string)
		if !storeFalse || strings.TrimSpace(encrypted) == "" {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(firstNonEmptyString(item["id"])), "rs_") {
			delete(item, "id")
			changed = true
		}
		if item["summary"] == nil {
			item["summary"] = []any{}
			changed = true
		}
	}
	if !changed {
		return clean, nil
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	return sjson.SetRawBytes(clean, "input", encoded)
}
