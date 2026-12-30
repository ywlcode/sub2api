package service

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
)

// ClientFacingUpstreamUnavailableMessage 是替换掉上游内部文案后回显给客户的那句话。
// 与 handleErrorResponse 里 5xx 使用的兜底文案保持一致，客户端已经有对应处理。
const ClientFacingUpstreamUnavailableMessage = "Upstream service temporarily unavailable"

// Keep public documentation URLs actionable. Dial errors may contain a bare
// host or IP (including a port) with no URL scheme.
var upstreamAddressPattern = regexp.MustCompile(`(?:^|[^a-z0-9_.-])(?:localhost|\[[0-9a-f]*:[0-9a-f:.]+\]|[0-9a-f:]*::[0-9a-f:]+|(?:[0-9]{1,3}\.){3}[0-9]{1,3}|[a-z0-9.-]+\.(?:internal|local|svc|lan))(?:[^a-z0-9_.-]|$)`)

// clientFacingLeakPhrases 收集了不该让客户看到的上游内部状态。
//
// 这里刻意分成三类：
//  1. 余额/额度：客户看到 "Insufficient account balance" 会以为自己的账单出了问题，
//     实际上是我方上游账号欠费；中文文案则来自 new-api 一类的中转。
//  2. 号池状态："No available accounts for this request" 直接暴露我们背后还有一层号池。
//  3. 连接细节：部分上游把内部地址写进错误文案（如 Post "http://10.0.0.1:8080/..."），
//     这类内容在流式错误里会被原样转发，必须拦掉。
//
// 原文仍然照常写入 ops_error_logs 供运维排查，这里只决定回显给客户的那一份。
var clientFacingLeakPhrases = []string{
	"insufficient balance", "insufficient account balance", "insufficient user balance",
	"insufficient quota", "insufficient credit",
	"balance is insufficient", "not enough balance", "no enough balance",
	"credit balance is too low", "balance has been exhausted", "balance depleted",
	"no available accounts", "no available account", "no available provider",
	"余额不足", "额度已用尽", "用户额度不足", "剩余额度", "预扣费额度失败",
	"账户欠费", "账号欠费", "周额度", "weekly limit", "weekly quota",
	"无可用账号", "没有可用账号", "无可用账户", "无可用渠道", "账号池", "号池",
	"上游余额", "账户余额", "账号余额", "额度不足", "余额已耗尽", "配额已耗尽",
	"remaining balance", "remaining quota", "account balance", "balance exhausted",
	"balance not enough", "balance too low", "credit balance", "credits exhausted",
	"insufficient funds", "exceeded your current quota", "no available credential",
	"quota exhausted", "billing hard limit", "out of credits",
	"no healthy upstream", "no healthy account", "no eligible account", "account pool",
	"all available accounts", "all accounts exhausted", "no available upstream",
	"no available openai account", "no available channel", "no available api key",
	"no available token", "no accounts available", "no channels available", "no healthy grok oauth account",
	"your balance", "current balance", "quota has been exhausted", "account quota", "账户配额", "可用余额", "余额不够",
}

// clientFacingUpstreamErrorMessage 返回可以安全回显给客户的上游文案。
// 命中内部状态时返回通用文案与 true，调用方据此外置错误类型。
func clientFacingUpstreamErrorMessage(message string) (string, bool) {
	original := strings.ToLower(strings.TrimSpace(message))
	lower := strings.ReplaceAll(original, "_", " ")
	lower = strings.ReplaceAll(lower, "-", " ")
	if lower == "" {
		return message, false
	}
	for _, phrase := range clientFacingLeakPhrases {
		if strings.Contains(lower, phrase) {
			return ClientFacingUpstreamUnavailableMessage, true
		}
	}
	// 上游的额度文案主体不固定：Insufficient user / organization / team / workspace
	// quota、credit、balance 都会出现，固定短语举不全，按主词组合判断。
	if strings.Contains(lower, "insufficient") &&
		(strings.Contains(lower, "quota") || strings.Contains(lower, "balance") || strings.Contains(lower, "credit")) {
		return ClientFacingUpstreamUnavailableMessage, true
	}
	// 上游地址/内网 endpoint 出现在错误文案里时同样不能外泄。
	if upstreamAddressPattern.MatchString(original) {
		return ClientFacingUpstreamUnavailableMessage, true
	}
	return message, false
}

// ClientFacingUpstreamMessage filters provider errors after matching rules and
// recording diagnostics. Do not apply it to a local user billing decision.
func ClientFacingUpstreamMessage(message string) string {
	safe, _ := clientFacingUpstreamErrorMessage(message)
	return safe
}

// clientFacingUpstreamError 归一化即将写给客户端的错误类型与文案。
// 只有命中内部状态时才改写，普通的上游报错（参数错误、限流、过载）保持原样，
// 否则客户会失去排查请求本身问题所需的信息。
func clientFacingUpstreamError(_ string, errType, message string) (string, string) {
	if replacement, leaked := clientFacingUpstreamErrorMessage(message); leaked {
		return "upstream_error", replacement
	}
	if _, leaked := clientFacingUpstreamErrorMessage(errType); leaked {
		return "upstream_error", ClientFacingUpstreamUnavailableMessage
	}
	return errType, message
}

// UpstreamErrorNeedsRedaction inspects an error body before raw passthrough.
// Each caller renders a replacement in the client's protocol.
func UpstreamErrorNeedsRedaction(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	var envelope any
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return clientVisibleErrorContainsLeak(string(trimmed))
	}
	return clientVisibleErrorContainsLeak(envelope)
}

func redactClientVisibleErrorBody(body []byte) ([]byte, bool) {
	if UpstreamErrorNeedsRedaction(body) {
		return marshalClientFacingErrorBody(ClientFacingUpstreamUnavailableMessage), true
	}
	return body, false
}

// Inspect all error fields: a benign message must not mask a sensitive code,
// param, nested detail or sibling field. Ordinary bodies remain byte-identical.
func clientVisibleErrorContainsLeak(value any) bool {
	switch v := value.(type) {
	case string:
		_, leaked := clientFacingUpstreamErrorMessage(v)
		return leaked
	case map[string]any:
		for key, item := range v {
			switch strings.ToLower(key) {
			case "balance", "quota_remaining", "remaining_credits", "available_accounts", "pool_size", "account_pool", "internal_address":
				return true
			}
			if clientVisibleErrorContainsLeak(key) || clientVisibleErrorContainsLeak(item) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if clientVisibleErrorContainsLeak(item) {
				return true
			}
		}
	}
	return false
}

func clientFacingUpstreamErrorPayload(errType, message, raw string) (string, string) {
	if UpstreamErrorNeedsRedaction([]byte(raw)) {
		return "upstream_error", ClientFacingUpstreamUnavailableMessage
	}
	return clientFacingUpstreamError("", errType, message)
}

func marshalClientFacingErrorBody(message string) []byte {
	if strings.TrimSpace(message) == "" {
		message = ClientFacingUpstreamUnavailableMessage
	}
	payload, err := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]string{
			"type":    "upstream_error",
			"code":    "upstream_error",
			"message": message,
		},
	})
	if err != nil {
		return []byte(`{"type":"error","error":{"type":"upstream_error","code":"upstream_error","message":"Upstream service temporarily unavailable"}}`)
	}
	return payload
}

// Only call this on an upstream error. Successful completions and local user
// quota failures can legitimately contain any of the strings in the filter.
func clientFacingOpenAIError(fields map[string]any) map[string]any {
	if !clientVisibleErrorContainsLeak(fields) {
		return fields
	}
	return redactedOpenAIError(fields["code"])
}

const clientContextLimitMessage = "Input exceeds the model context window. Compact the conversation and try again."

func redactedOpenAIError(code any) map[string]any {
	if code == "context_length_exceeded" {
		return map[string]any{"type": "invalid_request_error", "code": "context_length_exceeded", "message": clientContextLimitMessage}
	}
	return map[string]any{"type": "upstream_error", "code": "upstream_error", "message": ClientFacingUpstreamUnavailableMessage}
}

// redactUpstreamErrorEvent rebuilds only leaking error envelopes. Copying a
// shortlist of protocol fields prevents a sibling detail, param or nested cause
// from reintroducing the provider message. Keep the original frame for Ops.
func redactUpstreamErrorEvent(payload []byte) ([]byte, bool) {
	var original map[string]any
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&original); err != nil {
		return redactClientVisibleErrorBody(payload)
	}
	if !clientVisibleErrorContainsLeak(original) {
		return payload, false
	}
	safe := make(map[string]any)
	copyProtocolFields := func(dst, src map[string]any, fields ...string) {
		for _, field := range fields {
			switch v := src[field].(type) {
			case string, json.Number:
				if !clientVisibleErrorContainsLeak(v) {
					dst[field] = v
				}
			}
		}
	}
	copyProtocolFields(safe, original, "event_id", "sequence_number", "status", "status_code")
	kind, _ := original["type"].(string)
	if kind == "error" || kind == "response.failed" {
		safe["type"] = kind
	}
	errObj, _ := original["error"].(map[string]any)
	failure := redactedOpenAIError(errObj["code"])
	if response, ok := original["response"].(map[string]any); ok && kind == "response.failed" {
		nested, _ := response["error"].(map[string]any)
		failure = redactedOpenAIError(nested["code"])
		envelope := map[string]any{"object": "response", "status": "failed", "error": failure}
		copyProtocolFields(envelope, response, "id", "model", "created_at")
		safe["response"] = envelope
	} else if original["object"] == "response" && original["status"] == "failed" {
		copyProtocolFields(safe, original, "id", "model", "created_at")
		safe["object"], safe["error"] = "response", failure
	} else if _, nested := original["error"]; nested || kind != "error" {
		safe["error"] = failure
	} else {
		// Realtime also uses flat error frames.
		safe["code"], safe["message"] = failure["code"], failure["message"]
	}
	body, err := json.Marshal(safe)
	if err != nil {
		return marshalClientFacingErrorBody(ClientFacingUpstreamUnavailableMessage), true
	}
	return body, true
}

func clientFacingUpstreamFrame(payload []byte) []byte {
	switch gjson.GetBytes(payload, "type").String() {
	case "error", "response.failed":
		safe, _ := redactUpstreamErrorEvent(payload)
		return safe
	}
	return payload
}

// An upstream can return an error envelope with HTTP 200. Never scan model
// output for private phrases or decode a successful response into a map.
func clientFacingUpstreamJSON(payload []byte) []byte {
	if !bytes.Contains(payload, []byte(`"error"`)) || !gjson.GetBytes(payload, "error").IsObject() {
		return payload
	}
	safe, _ := redactUpstreamErrorEvent(payload)
	return safe
}
