package service

import (
	"context"
	"strings"
	"unicode"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Tool continuations can repeat an acknowledged assignment without the Codex
// parent header. Only an exact scoped record for every agent item qualifies.
func (r *openAIAgentRecoveryRequest) isKnownVolcengineAssignment(ctx context.Context, c *gin.Context, body []byte) bool {
	if c == nil || r.conflict || r.mixedOwners || r.lookupErr != nil || r.disallowLearning || GetOpenAIClientTransport(c) == OpenAIClientTransportWS {
		return false
	}
	group := apiKeyGroup(getAPIKeyFromContext(c))
	if group == nil || group.BlockSubagents {
		return false
	}
	platform, resolved := ResolvedTargetPlatformFromContext(ctx)
	if !resolved {
		platform = group.Platform
	}
	if platform != PlatformDeepseek || gjson.GetBytes(body, "previous_response_id").String() != "" {
		return false
	}
	for _, key := range r.keys {
		if !r.known[key] {
			return false
		}
	}
	return len(gjson.GetBytes(body, `input.#(type=="agent_message")#.type`).Array()) == len(r.keys)
}

// Derive both expected inputs from the frozen request. Forward still runs the
// ordinary builders and installs the reverse mapping for any client tools.
func prepareVolcengineAgentReplay(ctx context.Context, account *Account, body []byte, r *openAIAgentRecoveryRequest) (context.Context, []byte, error) {
	native, err := promoteVolcengineAdditionalTools(account, r.replaySource)
	if err != nil {
		return ctx, nil, err
	}
	if shouldAdaptDeepSeekResponsesClientTools(account, native, false) {
		native, _, err = adaptVolcengineResponsesClientTools(native)
		if err != nil {
			return ctx, nil, err
		}
	}
	native = normalizeDeepSeekResponsesRequestBody(account, native)
	wire, err := normalizeVolcengineRequestBody(account, native, APIProtocolResponses)
	if err != nil {
		return ctx, nil, err
	}
	wireDigest := openAIAgentRecoveryInputDigest(wire)
	projected := *r
	projected.nativeReplayPrepared = true
	projected.nativeAccountID = account.ID
	projected.nativeInputDigest = openAIAgentRecoveryInputDigest(native)
	projected.arkWireInputDigest = &wireDigest
	return context.WithValue(ctx, openAIAgentRecoveryContextKey{}, &projected), body, nil
}

// Codex custom providers may wrap literal task text in an encrypted_content
// part. Translate text parts in order; an unreadable part invalidates the
// entire assignment, even when another part contains a readable envelope.
func volcengineAgentMessage(item map[string]any) (map[string]any, error) {
	unsupported := openAIAgentRecoveryError("volcengine_agent_message_unsupported")
	if ciphertext := item["encrypted_content"]; ciphertext != nil && ciphertext != "" {
		return nil, unsupported
	}
	var text strings.Builder
	switch content := item["content"].(type) {
	case string:
		_, _ = text.WriteString(content)
	case []any:
		for _, raw := range content {
			part, _ := raw.(map[string]any)
			var value string
			switch part["type"] {
			case "text", "input_text", "output_text":
				value, _ = part["text"].(string)
			case "encrypted_content":
				value, _ = part["encrypted_content"].(string)
				// A bare opaque token cannot be distinguished from a one-word
				// assignment. Explicit input_text can carry either literally.
				v := strings.TrimSpace(value)
				if strings.HasPrefix(v, "gAAAA") || !strings.ContainsFunc(v, func(r rune) bool {
					return r == ' ' || r > unicode.MaxASCII && unicode.IsLetter(r)
				}) {
					return nil, unsupported
				}
			default:
				return nil, unsupported
			}
			if value == "" {
				return nil, unsupported
			}
			_, _ = text.WriteString(value)
		}
	}
	task := strings.TrimSpace(text.String())
	// An envelope on its own is not a delivered assignment.
	if task == "" || (strings.HasPrefix(task, "Message Type:") && strings.HasSuffix(task, "\nPayload:")) {
		return nil, unsupported
	}
	return map[string]any{"type": "message", "role": "user", "content": text.String()}, nil
}
