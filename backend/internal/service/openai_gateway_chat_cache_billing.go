package service

import (
	"context"
	"strings"

	"github.com/tidwall/gjson"
)

// A native Chat stream reports usage before its success sentinel. Forward all
// content immediately. Hold only a single, bounded usage frame and its sentinel
// until both SSE delimiters have arrived. On ambiguity replay the original tail.
type cacheBillingChatStream struct {
	ctx                         context.Context
	disabled, inFrame, finished bool
	responseID                  string
	source, client, sentinel    string
	clientEnd, separator        string
}

func newCacheBillingChatStream(ctx context.Context) *cacheBillingChatStream {
	if !cacheBillingProjectionEnabled(ctx) {
		return nil
	}
	return &cacheBillingChatStream{ctx: ctx}
}

func (t *cacheBillingChatStream) fallback(reason string, write func(string)) {
	if t == nil || t.disabled {
		return
	}
	t.disabled = true
	disableCacheBilling(t.ctx, reason)
	if t.client != "" {
		write(t.client + t.clientEnd)
		if t.separator != "" {
			write(t.separator)
		}
		if t.sentinel != "" {
			write(t.sentinel)
		}
		t.source, t.client, t.sentinel = "", "", ""
	}
}

// Return true only when an applied projection reached the complete [DONE]
// boundary: the provider has finished this turn, even on a kept-open socket.
func (t *cacheBillingChatStream) relay(sourceLine, clientLine, ending string, visible bool, result func() *OpenAIForwardResult, write func(string)) bool {
	if t == nil || t.disabled {
		write(clientLine + ending)
		return false
	}
	if ending != "\n" && ending != "\r\n" {
		t.fallback("incomplete_chat_terminator", write)
		write(clientLine + ending)
		return false
	}
	source, data := extractOpenAISSEDataLine(sourceLine)
	if t.client != "" {
		switch {
		case t.separator == "" && sourceLine == "":
			t.separator = ending
			return false
		case t.separator != "" && t.sentinel == "" && data && strings.TrimSpace(source) == "[DONE]":
			t.sentinel = clientLine + ending
			return false
		case t.sentinel != "" && sourceLine == "":
			r := result()
			r.UpstreamTerminalEvent = "[DONE]"
			r.ResponseID = t.responseID
			body, _ := extractOpenAISSEDataLine(t.client)
			line := t.client
			if checkCacheBillingWireUsage(t.ctx, []byte(t.source), APIProtocolChatCompletions, "chat.completion.chunk", r.Usage) {
				projected := rewriteCacheBillingClientUsage(t.ctx, []byte(body), APIProtocolChatCompletions, r.Usage, r)
				line = t.client[:len(t.client)-len(body)] + string(projected)
			}
			write(line + t.clientEnd)
			write(t.separator)
			write(t.sentinel)
			write(clientLine + ending)
			t.disabled = true
			t.source, t.client, t.sentinel = "", "", ""
			return r.CacheBilling != nil && r.CacheBilling.Applied
		default:
			t.fallback("ambiguous_chat_usage_sequence", write)
		}
	} else if sourceLine == "" {
		t.inFrame = false
	} else if strings.HasPrefix(sourceLine, ":") {
		// Comments contain no protocol data and are forwarded immediately.
	} else if !data || t.inFrame {
		t.fallback("unsupported_sse_frame", write)
	} else if strings.TrimSpace(source) == "[DONE]" {
		t.fallback("missing_terminal_usage", write)
	} else {
		t.inFrame = true
		if t.observe(source, clientLine, visible, write) {
			t.clientEnd = ending
			return false
		}
	}
	write(clientLine + ending)
	return false
}

func (t *cacheBillingChatStream) observe(source, clientLine string, visible bool, write func(string)) bool {
	root := gjson.Parse(source)
	choices := root.Get("choices")
	if !gjson.Valid(source) || !cacheWireUniqueObject(root) || !choices.IsArray() ||
		root.Get("error").Type != gjson.Null || root.Get("type").Exists() ||
		(root.Get("object").Exists() && root.Get("object").Str != "chat.completion.chunk") {
		t.fallback("unsupported_chat_chunk", write)
		return false
	}
	if id := root.Get("id"); id.Exists() {
		if id.Type != gjson.String || id.Str == "" || (t.responseID != "" && id.Str != t.responseID) {
			t.fallback("conflicting_chat_response_id", write)
			return false
		}
		t.responseID = id.Str
	}
	list := choices.Array()
	var choice gjson.Result
	if len(list) > 0 {
		choice = list[0]
		index, valid := boundedJSONNonNegativeInt(choice.Get("index"))
		if len(list) != 1 || !cacheWireUniqueObject(choice) || (choice.Get("index").Exists() && (!valid || index != 0)) || t.finished {
			t.fallback("ambiguous_chat_choice", write)
			return false
		}
		if stop := choice.Get("finish_reason"); stop.Type != gjson.Null {
			t.finished = cacheWireChatSuccessStop(stop.Str)
			if !t.finished {
				t.fallback("unsuccessful_terminal", write)
				return false
			}
		}
	}
	if root.Get("usage").Type == gjson.Null {
		return false
	}
	client, clientData := extractOpenAISSEDataLine(clientLine)
	// Some providers put usage alongside actual output or repeat it during
	// generation. Do not delay those bytes or expose two different bases.
	if !visible || !t.finished || !clientData || !gjson.Get(client, "usage").IsObject() ||
		len(source)+len(clientLine) > openAIFirstOutputStageMaxBytes ||
		(choice.Exists() && (!choice.Get("delta").IsObject() || len(choice.Get("delta").Map()) != 0)) {
		t.fallback("nonterminal_chat_usage", write)
		return false
	}
	t.source, t.client = source, clientLine
	return true
}
