package service

import (
	"bytes"
	"context"
	"math"
	"mime"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func cacheBillingProjectionEnabled(ctx context.Context) bool {
	return cacheBillingAttemptFromContext(ctx) != nil
}

// Converted response handlers may only have the upstream HTTP response. Use its
// attempt identity even when a retry selected an account without max billing.
func cacheBillingResponseContext(c *gin.Context, resp *http.Response) context.Context {
	var ctx context.Context
	if resp != nil && resp.Request != nil {
		ctx = resp.Request.Context()
	} else if c != nil && c.Request != nil {
		ctx = c.Request.Context()
	} else {
		return context.Background()
	}
	if cacheBillingProjectionEnabled(ctx) {
		if resp != nil && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
			disableCacheBilling(ctx, "unsuccessful_http_status")
		}
		if resp != nil && len(resp.Header.Values("Content-Type")) > 0 {
			ct, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
			if err != nil || len(resp.Header.Values("Content-Type")) != 1 ||
				(ct != "text/event-stream" && ct != "application/json" && !strings.HasSuffix(ct, "+json")) {
				disableCacheBilling(ctx, "unsupported_content_type")
			}
		}
		if c != nil && c.Request != nil {
			if OpenAIHeaderWaitDisconnected(c) {
				disableCacheBilling(ctx, "client_disconnected")
			}
			// The transport can release its admission context as soon as
			// headers arrive. Only the downstream request owns client lifetime.
			return cacheWireClientContext{Context: c.Request.Context(), values: context.WithoutCancel(ctx)}
		}
	}
	return ctx
}

type cacheWireClientContext struct {
	context.Context
	values context.Context
}

func (c cacheWireClientContext) Value(key any) any { return c.values.Value(key) }

var cacheWireReadFields = []string{
	"input_tokens_details.cached_tokens", "prompt_tokens_details.cached_tokens",
	"input_tokens_details.cache_read_tokens", "prompt_tokens_details.cache_read_tokens",
	"cache_read_input_tokens", "cache_read_tokens", "cached_tokens", "prompt_cache_hit_tokens",
}

var cacheWireUncachedFields = []string{
	"uncached_input_tokens", "uncached_tokens", "cache_miss_tokens", "prompt_cache_miss_tokens",
	"input_tokens_details.uncached_tokens", "prompt_tokens_details.uncached_tokens",
	"input_tokens_details.cache_miss_tokens", "prompt_tokens_details.cache_miss_tokens",
}

var cacheWireCreationFields = []string{
	"cache_write_tokens", "cache_creation_input_tokens", "cache_write_input_tokens", "cache_creation_tokens",
	"input_tokens_details.cache_creation_input_tokens", "prompt_tokens_details.cache_creation_input_tokens",
	"input_tokens_details.cache_write_tokens", "prompt_tokens_details.cache_write_tokens",
	"input_tokens_details.cache_creation_tokens", "prompt_tokens_details.cache_creation_tokens",
}

// Only walk envelope and usage objects. Keys named "usage" in messages, tool
// arguments, output items, or provider extensions are never candidates.
func cacheWireUniqueObject(obj gjson.Result) bool {
	if !obj.IsObject() {
		return false
	}
	seen := make(map[string]struct{})
	unique := true
	obj.ForEach(func(k, _ gjson.Result) bool {
		_, duplicate := seen[k.Str]
		if duplicate {
			unique = false
			return false
		}
		seen[k.Str] = struct{}{}
		return true
	})
	return unique
}

func cacheWireMessagesSuccessStop(reason string) bool {
	return reason == "end_turn" || reason == "stop_sequence" || reason == "tool_use"
}

func cacheWireChatSuccessStop(reason string) bool {
	return reason == "stop" || reason == "tool_calls" || reason == "function_call"
}

// A previously exposed receipt cannot be reclassified after the fact. Do not
// mistake a nullable usage placeholder or an output item's tool JSON for one.
func cacheWireEarlyResponsesUsage(body []byte, event string) bool {
	root := gjson.ParseBytes(body)
	if !gjson.ValidBytes(body) || !cacheWireUniqueObject(root) {
		return true
	}
	// gjson.Get returns the first matching key. A client may choose the last.
	// Verify both envelopes before using either one's nullable usage field.
	response := root.Get("response")
	if response.Type != gjson.Null && !cacheWireUniqueObject(response) {
		return true
	}
	kind := root.Get("type").Str
	if kind == "" {
		kind = event
	}
	if (kind == "response.completed" || kind == "response.done") && (event == "" || kind == event) {
		return false
	}
	return response.Get("usage").Type != gjson.Null || root.Get("usage").Type != gjson.Null
}

// event is the original wire event when validating source evidence. For a
// rendered client object it is inferred from that protocol's own envelope.
func cacheWireUsageNode(body []byte, protocol, event string) (gjson.Result, bool) {
	if !gjson.ValidBytes(body) {
		return gjson.Result{}, false
	}
	root := gjson.ParseBytes(body)
	if !cacheWireUniqueObject(root) || root.Get("error").Type != gjson.Null || root.Get("incomplete_details").Type != gjson.Null ||
		root.Get("data.usage").Type != gjson.Null || root.Get("data.response.usage").Type != gjson.Null {
		return gjson.Result{}, false
	}
	kind, object := root.Get("type").String(), root.Get("object").String()
	usagePath := "usage"
	switch protocol {
	case APIProtocolResponses:
		response := root
		if kind != "" || event == "response.completed" || event == "response.done" {
			if kind == "" {
				kind = event
			}
			if (kind != "response.completed" && kind != "response.done") || event != "" && event != kind {
				return gjson.Result{}, false
			}
			response = root.Get("response")
			if !cacheWireUniqueObject(response) || root.Get("usage").Type != gjson.Null {
				return gjson.Result{}, false
			}
			usagePath = "response.usage"
		} else if event != "" && event != "json" || object != "" && object != "response" ||
			(root.Get("status").String() != "completed" && (root.Get("id").Type != gjson.String || !root.Get("output").IsArray())) {
			return gjson.Result{}, false
		}
		for _, obj := range []gjson.Result{root, response} {
			status := obj.Get("status")
			if status.Exists() && (status.Type != gjson.String || status.Str != "completed") ||
				obj.Get("error").Type != gjson.Null || obj.Get("incomplete_details").Type != gjson.Null {
				return gjson.Result{}, false
			}
		}
	case APIProtocolChatCompletions:
		if kind != "" || event != "" && event != "json" && event != "chat.completion.chunk" ||
			object != "" && object != "chat.completion" && object != "chat.completion.chunk" ||
			event == "json" && object == "chat.completion.chunk" || event == "chat.completion.chunk" && object == "chat.completion" {
			return gjson.Result{}, false
		}
		choices := root.Get("choices")
		if !choices.IsArray() {
			return gjson.Result{}, false
		}
		chunks := choices.Array()
		if (event == "json" || object == "chat.completion") && len(chunks) == 0 {
			return gjson.Result{}, false
		}
		for _, choice := range chunks {
			if !cacheWireUniqueObject(choice) || !cacheWireChatSuccessStop(choice.Get("finish_reason").String()) {
				return gjson.Result{}, false
			}
		}
	case APIProtocolAnthropic:
		switch kind {
		case "message":
			if event != "" && event != "json" {
				return gjson.Result{}, false
			}
			// Source helpers may combine counters from a verified message_stop.
			// The final client JSON must carry its actual stop reason.
			reason := root.Get("stop_reason")
			if (event == "" || reason.Exists()) && !cacheWireMessagesSuccessStop(reason.String()) {
				return gjson.Result{}, false
			}
		case "message_delta":
			if event != "" && event != kind || !cacheWireUniqueObject(root.Get("delta")) || !cacheWireMessagesSuccessStop(root.Get("delta.stop_reason").String()) {
				return gjson.Result{}, false
			}
		case "message_start":
			// Only the upstream proof helper accepts a start snapshot.
			if event != kind || !cacheWireUniqueObject(root.Get("message")) {
				return gjson.Result{}, false
			}
			usagePath = "message.usage"
		default:
			return gjson.Result{}, false
		}
	default:
		return gjson.Result{}, false
	}
	if usagePath != "response.usage" && root.Get("response.usage").Type != gjson.Null {
		return gjson.Result{}, false
	}
	usage := gjson.GetBytes(body, usagePath)
	if !cacheWireUniqueObject(usage) {
		return gjson.Result{}, false
	}
	for _, path := range []string{"input_tokens_details", "prompt_tokens_details", "output_tokens_details", "completion_tokens_details",
		"cache_creation", "input_tokens_details.cache_write_tokens_details", "prompt_tokens_details.cache_write_tokens_details"} {
		if details := usage.Get(path); details.Exists() && !cacheWireUniqueObject(details) {
			return gjson.Result{}, false
		}
	}
	return usage, true
}

func cacheWireCountsMatch(usage gjson.Result, expected int, paths ...string) (found, valid bool) {
	for _, path := range paths {
		v := usage.Get(path)
		if !v.Exists() {
			continue
		}
		count, ok := boundedJSONNonNegativeInt(v)
		if !ok || count != expected {
			return true, false
		}
		found = true
	}
	return found, true
}

func cacheWireUsageMatches(usage gjson.Result, protocol string, raw OpenAIUsage, source bool) bool {
	if !raw.CacheReadKnown || !validCacheBillingBuckets(raw) || raw.cacheReadMediaObserved ||
		raw.ImageInputTokens != 0 || raw.ImageOutputTokens != 0 || raw.ImageCacheReadTokens != 0 || raw.NativeToolUsage != nil {
		return false
	}
	creation := raw.billingUsageTokens().CacheCreationTokens
	ordinary := raw.InputTokens - raw.CacheReadInputTokens - creation
	if ordinary < 0 || raw.InputTokens > math.MaxInt-raw.OutputTokens {
		return false
	}
	input := raw.InputTokens
	requiredInput, requiredOutput := "input_tokens", "output_tokens"
	if protocol == APIProtocolAnthropic {
		input = ordinary
	}
	if protocol == APIProtocolChatCompletions {
		requiredInput, requiredOutput = "prompt_tokens", "completion_tokens"
	}
	if !usage.Get(requiredInput).Exists() || !usage.Get(requiredOutput).Exists() {
		return false
	}
	// A converter may synthesize total_tokens. For OpenAI source receipts,
	// require the upstream itself to have reported the sum.
	if source && protocol != APIProtocolAnthropic && !usage.Get("total_tokens").Exists() {
		return false
	}
	for _, check := range []struct {
		count int
		paths []string
	}{
		{input, []string{"input_tokens"}}, {raw.InputTokens, []string{"prompt_tokens"}},
		{raw.OutputTokens, []string{"output_tokens", "completion_tokens"}},
		{raw.InputTokens + raw.OutputTokens, []string{"total_tokens"}},
		{raw.CacheCreation5mTokens, []string{"cache_creation.ephemeral_5m_input_tokens"}},
		{raw.CacheCreation1hTokens, []string{"cache_creation.ephemeral_1h_input_tokens"}},
		{raw.CacheCreation30mInputTokens, []string{"input_tokens_details.cache_write_tokens_details.ttl_30m_tokens", "prompt_tokens_details.cache_write_tokens_details.ttl_30m_tokens"}},
		{raw.CacheCreation12hInputTokens, []string{"input_tokens_details.cache_write_tokens_details.ttl_12h_tokens", "prompt_tokens_details.cache_write_tokens_details.ttl_12h_tokens"}},
	} {
		if _, valid := cacheWireCountsMatch(usage, check.count, check.paths...); !valid {
			return false
		}
	}
	if found, valid := cacheWireCountsMatch(usage, creation, cacheWireCreationFields...); !valid ||
		creation > 0 && !found && (raw.CacheCreation5mTokens+raw.CacheCreation1hTokens != creation ||
			raw.CacheCreation5mTokens > 0 && !usage.Get("cache_creation.ephemeral_5m_input_tokens").Exists() ||
			raw.CacheCreation1hTokens > 0 && !usage.Get("cache_creation.ephemeral_1h_input_tokens").Exists()) {
		return false
	}
	for _, group := range []string{"input_tokens_details", "prompt_tokens_details", "output_tokens_details", "completion_tokens_details"} {
		if _, valid := cacheWireCountsMatch(usage, 0, group+".image_tokens", group+".audio_tokens", group+".video_tokens"); !valid {
			return false
		}
	}
	if _, ok := cacheWireCountsMatch(usage, 0, "image_input_tokens", "image_output_tokens", "image_cache_read_tokens", "audio_tokens", "video_tokens"); !ok {
		return false
	}
	if found, valid := cacheWireCountsMatch(usage, raw.CacheReadInputTokens, cacheWireReadFields...); !valid || source && !found {
		return false
	}
	for _, path := range cacheWireUncachedFields {
		field := usage.Get(path)
		if field.Exists() {
			n, ok := boundedJSONNonNegativeInt(field)
			// Providers can include cache creation in misses. Moving input to
			// reads reduces either convention by exactly the same number.
			if !ok || n != ordinary && n != raw.InputTokens-raw.CacheReadInputTokens {
				return false
			}
		}
	}
	return true
}

func checkCacheBillingWireUsage(ctx context.Context, body []byte, protocol, event string, raw OpenAIUsage) bool {
	if !cacheBillingProjectionEnabled(ctx) {
		return false
	}
	u, ok := cacheWireUsageNode(body, protocol, event)
	if !ok || !cacheWireUsageMatches(u, protocol, raw, true) {
		disableCacheBilling(ctx, "invalid_upstream_usage")
		return false
	}
	return true
}

// Preflight every edit before asking for a decision. Rendering then consists
// solely of copying original bytes and substituting decimal integers.
type cacheWireCounter struct {
	start, end int
	raw        int
	read       bool
}

type cacheWirePatch struct {
	offset, end int
	usage       string
	fields      []cacheWireCounter
}

func prepareCacheWirePatch(body []byte, protocol string, raw OpenAIUsage) (*cacheWirePatch, bool) {
	u, ok := cacheWireUsageNode(body, protocol, "")
	if !ok || !cacheWireUsageMatches(u, protocol, raw, false) {
		return nil, false
	}
	canonical := "input_tokens_details.cached_tokens"
	switch protocol {
	case APIProtocolChatCompletions:
		canonical = "prompt_tokens_details.cached_tokens"
	case APIProtocolAnthropic:
		canonical = "cache_read_input_tokens"
	}
	patch := &cacheWirePatch{offset: u.Index, end: u.Index + len(u.Raw), usage: u.Raw}
	if !u.Get(canonical).Exists() {
		// Some converters omit zero-valued details. Source presence has
		// already been checked against the untouched upstream document.
		var err error
		patch.usage, err = sjson.Set(patch.usage, canonical, raw.CacheReadInputTokens)
		if err != nil {
			return nil, false
		}
	}
	add := func(path string, read bool) {
		field := gjson.Get(patch.usage, path)
		if n, ok := boundedJSONNonNegativeInt(field); ok {
			patch.fields = append(patch.fields, cacheWireCounter{field.Index, field.Index + len(field.Raw), n, read})
		}
	}
	for _, path := range cacheWireReadFields {
		add(path, true)
	}
	for _, path := range cacheWireUncachedFields {
		add(path, false)
	}
	if protocol == APIProtocolAnthropic {
		add("input_tokens", false)
	}
	sort.Slice(patch.fields, func(i, j int) bool { return patch.fields[i].start < patch.fields[j].start })
	return patch, true
}

func (p *cacheWirePatch) render(body []byte, extra int) []byte {
	out := make([]byte, 0, len(body)+len(p.usage)-(p.end-p.offset)+len(p.fields)*4)
	out = append(out, body[:p.offset]...)
	from := 0
	for _, f := range p.fields {
		out = append(out, p.usage[from:f.start]...)
		n := f.raw - extra
		if f.read {
			n = f.raw + extra
		}
		out = strconv.AppendInt(out, int64(n), 10)
		from = f.end
	}
	out = append(out, p.usage[from:]...)
	return append(out, body[p.end:]...)
}

func rewriteCacheBillingClientUsage(ctx context.Context, body []byte, protocol string, raw OpenAIUsage, result *OpenAIForwardResult) []byte {
	if !cacheBillingProjectionEnabled(ctx) || result == nil {
		return body
	}
	switch result.UpstreamTerminalEvent {
	case "json", "response.completed", "response.done", "[DONE]", "message_stop", "chat.completion":
	default:
		disableCacheBilling(ctx, "unsuccessful_terminal")
		return body
	}
	if ctx.Err() != nil || result.ClientDisconnect {
		disableCacheBilling(ctx, "client_disconnected")
		return body
	}
	if coding := strings.TrimSpace(result.UpstreamHeaders.Get("Content-Encoding")); len(result.UpstreamHeaders.Values("Content-Encoding")) > 1 ||
		coding != "" && !strings.EqualFold(coding, "identity") {
		disableCacheBilling(ctx, "unsupported_content_encoding")
		return body
	}
	patch, ok := prepareCacheWirePatch(body, protocol, raw)
	if !ok {
		disableCacheBilling(ctx, "unrenderable_client_usage")
		return body
	}
	d := decideCacheBilling(ctx, raw, result)
	if d == nil || !d.Applied {
		return body
	}
	return patch.render(body, d.Effective.CacheReadInputTokens-raw.CacheReadInputTokens)
}

// Converters generate a single, terminated event with one data line. Inspect
// only that line, and preserve its event name, separator and framing verbatim.
func rewriteCacheBillingClientSSE(ctx context.Context, sse, protocol string, raw OpenAIUsage, result *OpenAIForwardResult) string {
	if !cacheBillingProjectionEnabled(ctx) {
		return sse
	}
	at, size := -1, 0
	event := ""
	for start := 0; start < len(sse); {
		rest := sse[start:]
		line, _, newline := strings.Cut(rest, "\n")
		if !newline {
			disableCacheBilling(ctx, "unsupported_sse_frame")
			return sse
		}
		trimmed := strings.TrimSuffix(line, "\r")
		if trimmed == "" && start+len(line)+1 != len(sse) {
			disableCacheBilling(ctx, "unsupported_sse_frame")
			return sse
		}
		if name, ok := extractOpenAISSEEventLine(trimmed); ok {
			event = name
		}
		if payload, ok := extractOpenAISSEDataLine(trimmed); ok {
			if at >= 0 {
				disableCacheBilling(ctx, "unsupported_sse_frame")
				return sse
			}
			at, size = start+len(trimmed)-len(payload), len(payload)
		}
		start += len(line) + 1
	}
	if at < 0 || (!strings.HasSuffix(sse, "\n\n") && !strings.HasSuffix(sse, "\r\n\r\n")) {
		disableCacheBilling(ctx, "unsupported_sse_frame")
		return sse
	}
	payload := []byte(sse[at : at+size])
	kind := gjson.GetBytes(payload, "type").String()
	if event != "" && kind != "" && kind != event {
		disableCacheBilling(ctx, "conflicting_sse_event")
		return sse
	}
	switch protocol {
	case APIProtocolResponses:
		if kind != "response.completed" && kind != "response.done" {
			return sse
		}
	case APIProtocolAnthropic:
		if kind != "message_delta" {
			return sse
		}
	case APIProtocolChatCompletions:
		if !gjson.GetBytes(payload, "usage").IsObject() {
			return sse
		}
	}
	projected := rewriteCacheBillingClientUsage(ctx, payload, protocol, raw, result)
	if bytes.Equal(projected, payload) {
		return sse
	}
	return sse[:at] + string(projected) + sse[at+size:]
}
