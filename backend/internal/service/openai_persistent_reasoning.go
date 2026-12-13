package service

import (
	"bytes"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const persistentReasoningPath = "reasoning.experimental.persistent"

// Public Responses uses a deadline object. Older relays also send the boolean flag.
func persistentOption(v gjson.Result) bool { return v.IsObject() || v.Type == gjson.True }
func hasPersistentReasoning(body []byte) bool {
	return (bytes.Contains(body, []byte("persistent")) || JSONMayEscapePlainASCII(body)) && persistentOption(gjson.GetBytes(body, persistentReasoningPath))
}

// Ultra is a Codex preset, not a valid fixed Astra API effort.
func gpt63FixedCeiling(level string) string {
	if level == "ultra" {
		return "max"
	}
	return level
}

// A later partial update (e.g. verbosity) does not cancel the active reasoning
// configuration. Never edit a superseded update: it is part of the cache prefix.
func activeResponsesUpdate(body []byte, astra bool) (int, string) {
	if !bytes.Contains(body, []byte(responsesConfigurationUpdate)) && !JSONMayEscapePlainASCII(body) {
		return -1, ""
	}
	input := parseRawJSONView(body).Get("input")
	if !input.IsArray() {
		return -1, ""
	}
	last, idx, effort := -1, 0, ""
	input.ForEach(func(_, item gjson.Result) bool {
		if item.Get("type").Str == responsesConfigurationUpdate {
			raw := strings.TrimSpace(item.Get("reasoning.effort").Str)
			if astra && persistentOption(item.Get(persistentReasoningPath)) {
				raw = "disabled"
			}
			if normalizeReasoningEffortMappingSource(raw) != "" || (astra && (strings.EqualFold(raw, "disabled") || strings.EqualFold(raw, "persistent"))) {
				last, effort = idx, raw
			}
		}
		idx++
		return true
	})
	return last, effort
}

func setFixedResponsesEffort(body []byte, prefix, effort string) ([]byte, error) {
	path := prefix + persistentReasoningPath
	if gjson.GetBytes(body, path).Exists() {
		var err error
		body, err = sjson.DeleteBytes(body, path)
		if err != nil {
			return nil, err
		}
		experimental := prefix + "reasoning.experimental"
		if len(gjson.GetBytes(body, experimental).Map()) == 0 {
			body, err = sjson.DeleteBytes(body, experimental)
			if err != nil {
				return nil, err
			}
		}
	}
	return sjson.SetBytes(body, prefix+"reasoning.effort", effort)
}

// Keep usage labels independent from the public API's fixed effort vocabulary.
func astraResponsesEffort(body []byte, models ...string) string {
	if len(body) == 0 {
		return ""
	}
	model := firstNonEmpty(models...)
	if model != "" && openai.GPT63ModelID(model) == "" {
		return ""
	}
	if !bytes.Contains(body, []byte("persistent")) && !bytes.Contains(body, []byte("disabled")) && !bytes.Contains(body, []byte(responsesConfigurationUpdate)) && !JSONMayEscapePlainASCII(body) {
		return ""
	}
	view, payload := openAIRequestPayload(body)
	if model == "" && openai.GPT63ModelID(view.Get("model").String()) == "" {
		return ""
	}
	if idx, effort := activeResponsesUpdate(payload, true); idx >= 0 {
		return astraUsageEffort(effort)
	}
	if persistentOption(view.Get(persistentReasoningPath)) || strings.EqualFold(strings.TrimSpace(view.Get("reasoning.effort").Str), "disabled") || strings.EqualFold(strings.TrimSpace(view.Get("reasoning_effort").Str), "disabled") {
		return "persistent"
	}
	return ""
}

func astraUsageEffort(effort string) string {
	if strings.EqualFold(strings.TrimSpace(effort), "disabled") {
		return "persistent"
	}
	return normalizeReasoningEffortMappingSource(effort)
}

func astraDecodedEffort(req map[string]any, models ...string) string {
	model, _ := req["model"].(string)
	if openai.GPT63ModelID(firstNonEmpty(firstNonEmpty(models...), model)) == "" {
		return ""
	}
	read := func(item map[string]any) string {
		reasoning, _ := item["reasoning"].(map[string]any)
		experimental, _ := reasoning["experimental"].(map[string]any)
		if _, ok := experimental["persistent"].(map[string]any); ok || experimental["persistent"] == true {
			return "persistent"
		}
		effort, _ := reasoning["effort"].(string)
		if effort == "" {
			effort, _ = item["reasoning_effort"].(string)
		}
		return astraUsageEffort(effort)
	}
	items, _ := req["input"].([]any)
	for i := len(items) - 1; i >= 0; i-- {
		item, _ := items[i].(map[string]any)
		if item["type"] == responsesConfigurationUpdate {
			if effort := read(item); effort != "" {
				return effort
			}
		}
	}
	if read(req) == "persistent" {
		return "persistent"
	}
	return ""
}
