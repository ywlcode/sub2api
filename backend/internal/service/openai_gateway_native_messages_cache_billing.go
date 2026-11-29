package service

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// A native stream exposes the start receipt immediately. Only a zero placeholder
// can be followed by a projected cumulative receipt without contradicting it.
type nativeMessagesCacheBilling struct {
	ctx      context.Context
	started  bool
	rejected bool
	id       string
	pending  string // one complete, client-ready message_delta
	raw      OpenAIUsage
}

func newNativeMessagesCacheBilling(c *gin.Context, resp *http.Response) *nativeMessagesCacheBilling {
	ctx := cacheBillingResponseContext(c, resp)
	if !cacheBillingProjectionEnabled(ctx) {
		return nil
	}
	b := &nativeMessagesCacheBilling{ctx: ctx}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b.reject("upstream_status")
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(strings.TrimSpace(encoding), "identity") {
		b.reject("unsupported_content_encoding")
	}
	if IsForceCacheBilling(ctx) {
		b.reject("forced_cache_billing")
	}
	return b
}

func (b *nativeMessagesCacheBilling) reject(reason string) {
	if b != nil && !b.rejected {
		b.rejected = true
		disableCacheBilling(b.ctx, reason)
	}
}

func nativeMessagesTextBlock(block gjson.Result) bool {
	if !cacheWireUniqueObject(block) {
		return false
	}
	switch block.Get("type").Str {
	case "text", "thinking", "redacted_thinking", "tool_use":
		return true
	}
	return false
}

func nativeMessagesTextContent(content gjson.Result) bool {
	if !content.Exists() {
		return true
	}
	if !content.IsArray() {
		return false
	}
	ok := true
	content.ForEach(func(_, block gjson.Result) bool {
		ok = nativeMessagesTextBlock(block)
		return ok
	})
	return ok
}

func nativeMessagesTokenUsage(u gjson.Result) bool {
	for _, path := range []string{"server_tool_use", "tool_usage", "iterations"} {
		if u.Get(path).Exists() {
			return false
		}
	}
	for _, path := range []string{"image_input_tokens", "image_output_tokens", "image_cache_read_tokens", "audio_tokens", "video_tokens"} {
		if _, ok := cacheWireCountsMatch(u, 0, path); !ok {
			return false
		}
	}
	return true
}

// Start usage can carry tier metadata and nested cache creation details.
// Reject unknown shapes, including null/string counters and duplicate keys.
func nativeMessagesZeroCounters(obj gjson.Result, depth int) bool {
	if depth > 3 || !cacheWireUniqueObject(obj) {
		return false
	}
	ok := true
	obj.ForEach(func(k, v gjson.Result) bool {
		switch {
		case depth == 0 && (k.Str == "speed" || k.Str == "service_tier" || k.Str == "inference_geo"):
			ok = v.Type == gjson.String
		case v.IsObject():
			switch k.Str {
			case "cache_creation", "input_tokens_details", "prompt_tokens_details", "output_tokens_details", "completion_tokens_details", "cache_write_tokens_details":
				ok = nativeMessagesZeroCounters(v, depth+1)
			default:
				ok = false
			}
		default:
			n, valid := boundedJSONNonNegativeInt(v)
			ok = valid && n == 0
		}
		return ok
	})
	return ok
}

func (b *nativeMessagesCacheBilling) check(body []byte, event string, raw OpenAIUsage) bool {
	node := gjson.GetBytes(body, "usage")
	if !nativeMessagesTokenUsage(node) {
		b.reject("ineligible_result")
		return false
	}
	// Presence is evidence for this decision only. Returning it on Usage would
	// change anti-distillation enforcement on these compatible routes.
	raw.CacheReadKnown = openAICacheReadKnownFromUsage(node)
	if !checkCacheBillingWireUsage(b.ctx, body, APIProtocolAnthropic, event, raw) {
		b.reject("invalid_upstream_usage")
		return false
	}
	b.raw = raw
	return true
}

func (b *nativeMessagesCacheBilling) metadata(c *gin.Context, r *OpenAIForwardResult, terminal string) *OpenAIForwardResult {
	m := *r
	m.UpstreamTerminalEvent, m.ResponseID = terminal, b.id
	m.ClientDisconnect = m.ClientDisconnect || OpenAIHeaderWaitDisconnected(c) || c.Request != nil && c.Request.Context().Err() != nil
	return &m
}

func (b *nativeMessagesCacheBilling) json(c *gin.Context, original, client []byte, r *OpenAIForwardResult) []byte {
	if b == nil || b.rejected {
		return client
	}
	root := gjson.ParseBytes(original)
	if root.Get("type").Str != "message" || !cacheWireMessagesSuccessStop(root.Get("stop_reason").Str) ||
		root.Get("incomplete_details").Type != gjson.Null || (root.Get("status").Exists() && root.Get("status").Str != "completed") {
		b.reject("unsuccessful_terminal")
		return client
	}
	if !nativeMessagesTextContent(root.Get("content")) {
		b.reject("ineligible_result")
		return client
	}
	if !b.check(original, "json", r.Usage) {
		return client
	}
	b.id = root.Get("id").Str
	return rewriteCacheBillingClientUsage(b.ctx, client, APIProtocolAnthropic, b.raw, b.metadata(c, r, "json"))
}

// Inspect the untouched event before the relay's semantic-error and terminal
// handlers. The caller releases a held delta verbatim as soon as proof fails.
func (b *nativeMessagesCacheBilling) observe(lines, data []string, name, payload string, usage *ClaudeUsage) {
	if b == nil || b.rejected {
		return
	}
	names := 0
	for _, wireLine := range lines {
		line := strings.TrimSuffix(strings.TrimSuffix(wireLine, "\n"), "\r")
		if strings.HasPrefix(line, "event:") {
			names++
		}
		if line == "event" || line == "data" {
			b.reject("unsupported_sse_frame")
			return
		}
	}
	if names > 1 || len(data) > 1 || (len(data) == 0 && names != 0) {
		b.reject("unsupported_sse_frame")
		return
	}
	root := gjson.Parse(payload)
	kind := root.Get("type").Str
	if b.pending != "" && kind != "message_stop" {
		b.reject("nonfinal_message_delta")
		return
	}
	if len(data) == 0 { // comment or empty frame
		return
	}
	if !gjson.Valid(payload) || !cacheWireUniqueObject(root) || name != "" && name != kind || root.Get("error").Type != gjson.Null {
		b.reject("invalid_upstream_event")
		return
	}
	// Some compatible endpoints repeat the message identity on later
	// events. A receipt belonging to a different message is ambiguous.
	if id := root.Get("message_id"); b.started && id.Exists() && (id.Type != gjson.String || id.Str != b.id) {
		b.reject("conflicting_message_identity")
		return
	}
	if kind != "message_delta" && root.Get("usage").Exists() || kind != "message_start" && root.Get("message").Exists() {
		b.reject("conflicting_upstream_usage")
		return
	}
	switch kind {
	case "message_start":
		msg := root.Get("message")
		u := msg.Get("usage")
		if b.started || !cacheWireUniqueObject(msg) || msg.Get("stop_reason").Type != gjson.Null || msg.Get("error").Type != gjson.Null ||
			!u.Get("input_tokens").Exists() || !nativeMessagesZeroCounters(u, 0) {
			b.reject("conflicting_message_start_usage")
			return
		}
		if !nativeMessagesTextContent(msg.Get("content")) || !nativeMessagesTokenUsage(u) {
			b.reject("ineligible_result")
			return
		}
		b.started, b.id = true, msg.Get("id").Str
	case "message_delta":
		if !b.started || !cacheWireUniqueObject(root.Get("delta")) || !cacheWireMessagesSuccessStop(root.Get("delta.stop_reason").Str) {
			b.reject("unsuccessful_terminal")
			return
		}
		// A terminal candidate contains only completion metadata. In
		// particular, never hold a provider extension carrying visible text.
		root.Get("delta").ForEach(func(key, _ gjson.Result) bool {
			if key.Str != "stop_reason" && key.Str != "stop_sequence" {
				b.reject("unsupported_messages_delta")
				return false
			}
			return true
		})
		if !b.rejected {
			b.check([]byte(payload), kind, claudeUsageToOpenAIUsage(usage))
		}
	case "message_stop":
		if b.pending == "" || root.Get("delta").Exists() || root.Get("stop_reason").Exists() || root.Get("incomplete_details").Type != gjson.Null {
			b.reject("missing_terminal_usage")
		}
	case "ping":
	case "content_block_start", "content_block_delta", "content_block_stop":
		if !b.started {
			b.reject("invalid_upstream_event")
			return
		}
		if kind == "content_block_start" && !nativeMessagesTextBlock(root.Get("content_block")) {
			b.reject("ineligible_result")
		}
		if kind == "content_block_delta" {
			switch root.Get("delta.type").Str {
			case "text_delta", "thinking_delta", "signature_delta", "input_json_delta":
			default:
				b.reject("unsupported_messages_delta")
			}
		}
	default:
		b.reject("unsupported_messages_event")
	}
}
