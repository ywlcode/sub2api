package service

import (
	"strings"

	"github.com/tidwall/gjson"
)

// ToolContinuationSignals 聚合工具续链相关信号，避免重复遍历 input。
type ToolContinuationSignals struct {
	HasFunctionCallOutput              bool
	HasFunctionCallOutputMissingCallID bool
	HasToolCallContext                 bool
	HasItemReference                   bool
	HasItemReferenceForAllCallIDs      bool
	FunctionCallOutputCallIDs          []string
}

// FunctionCallOutputValidation 汇总 function_call_output 关联性校验结果。
type FunctionCallOutputValidation struct {
	ContextCoversAllCallIDs            bool
	HasFunctionCallOutput              bool
	HasToolCallContext                 bool
	HasFunctionCallOutputMissingCallID bool
	HasItemReferenceForAllCallIDs      bool
}

func isCodexToolCallContextItemType(typ string) bool {
	switch strings.TrimSpace(typ) {
	case "tool_call",
		"function_call",
		"local_shell_call",
		"tool_search_call",
		"custom_tool_call",
		"mcp_tool_call":
		return true
	default:
		return false
	}
}

// This list is shared with the conservative orphan-output fast rejection.
var codexToolCallOutputItemTypes = [...]string{
	"function_call_output",
	"tool_search_output",
	"custom_tool_call_output",
	"mcp_tool_call_output",
}

func isCodexToolCallOutputItemType(typ string) bool {
	typ = strings.TrimSpace(typ)
	for _, outputType := range codexToolCallOutputItemTypes {
		if typ == outputType {
			return true
		}
	}
	return false
}

// IsHostedToolSearchItem identifies native server discovery history without a
// client pairing ID. An item ID identifies the history entry itself. Require
// the discovery payload so malformed or client-side results stay on the normal
// call_id validation path.
func IsHostedToolSearchItem(item map[string]any) bool {
	kind, _ := item["type"].(string)
	if kind != "tool_search_call" && kind != "tool_search_output" {
		return false
	}
	if id := item["call_id"]; id != nil && id != "" {
		return false
	}
	execution, exists := item["execution"]
	if exists && execution != "server" && execution != "" {
		return false
	}
	if kind == "tool_search_output" {
		_, ok := item["tools"].([]any)
		return ok
	}
	// Without explicit execution, keep the legacy item-ID fallback for
	// calls that can still be paired with a client result.
	_, ok := item["arguments"].(map[string]any)
	return ok && (execution == "server" || item["id"] == nil)
}

// NeedsToolContinuation 判定请求是否需要工具调用续链处理。
// 满足以下任一信号即视为续链：previous_response_id、input 内包含工具输出/item_reference、
// 或显式声明 tools/tool_choice。
func NeedsToolContinuation(reqBody map[string]any) bool {
	if reqBody == nil {
		return false
	}
	if hasNonEmptyString(reqBody["previous_response_id"]) {
		return true
	}
	if hasToolsSignal(reqBody) {
		return true
	}
	if hasToolChoiceSignal(reqBody) {
		return true
	}
	input, ok := reqBody["input"].([]any)
	if !ok {
		return false
	}
	for _, item := range input {
		itemMap, ok := item.(map[string]any)
		if !ok {
			continue
		}
		itemType, _ := itemMap["type"].(string)
		if isCodexToolCallItemType(itemType) || itemType == "item_reference" {
			return true
		}
	}
	return false
}

// AnalyzeToolContinuationSignals 单次遍历 input，提取工具输出/工具调用上下文/item_reference 相关信号。
// 字段名保留 FunctionCallOutput 是为了兼容既有调用点；语义覆盖 Codex 的所有工具输出
// （function_call_output/tool_search_output/custom_tool_call_output/mcp_tool_call_output）。
func AnalyzeToolContinuationSignals(reqBody map[string]any) ToolContinuationSignals {
	signals := ToolContinuationSignals{}
	if reqBody == nil {
		return signals
	}
	input, ok := reqBody["input"].([]any)
	if !ok {
		return signals
	}

	var callIDs map[string]struct{}
	var referenceIDs map[string]struct{}

	for _, item := range input {
		itemMap, ok := item.(map[string]any)
		if !ok {
			continue
		}
		itemType, _ := itemMap["type"].(string)
		switch {
		case isCodexToolCallContextItemType(itemType):
			callID, _ := itemMap["call_id"].(string)
			if strings.TrimSpace(callID) != "" {
				signals.HasToolCallContext = true
			}
		case isCodexToolCallOutputItemType(itemType):
			signals.HasFunctionCallOutput = true
			callID, _ := itemMap["call_id"].(string)
			callID = strings.TrimSpace(callID)
			if callID == "" {
				signals.HasFunctionCallOutputMissingCallID = true
				continue
			}
			if callIDs == nil {
				callIDs = make(map[string]struct{})
			}
			callIDs[callID] = struct{}{}
		case itemType == "item_reference":
			signals.HasItemReference = true
			idValue, _ := itemMap["id"].(string)
			idValue = strings.TrimSpace(idValue)
			if idValue == "" {
				continue
			}
			if referenceIDs == nil {
				referenceIDs = make(map[string]struct{})
			}
			referenceIDs[idValue] = struct{}{}
		}
	}

	if len(callIDs) == 0 {
		return signals
	}
	signals.FunctionCallOutputCallIDs = make([]string, 0, len(callIDs))
	allReferenced := len(referenceIDs) > 0
	for callID := range callIDs {
		signals.FunctionCallOutputCallIDs = append(signals.FunctionCallOutputCallIDs, callID)
		if allReferenced {
			if _, ok := referenceIDs[callID]; !ok {
				allReferenced = false
			}
		}
	}
	signals.HasItemReferenceForAllCallIDs = allReferenced
	return signals
}

// Collect IDs across the whole input. Calls and references can follow their
// results, and one matching pair says nothing about the rest of the history.
type toolOutputValidation struct {
	result                     FunctionCallOutputValidation
	outputs, calls, references map[string]struct{}
}

func (v *toolOutputValidation) observe(kind, id, execution string) {
	id = strings.TrimSpace(id)
	switch {
	case kind == "tool_search_call" && execution == "server":
		// A server discovery item ID cannot pair with a client result.
		return
	case isCodexToolCallOutputItemType(kind):
		// Hosted tool discovery has no client call ID, including the implicit
		// server form accepted by native Responses providers.
		if kind == "tool_search_output" && (execution == "server" || (execution == "" && id == "")) {
			return
		}
		v.result.HasFunctionCallOutput = true
		if id == "" {
			v.result.HasFunctionCallOutputMissingCallID = true
			return
		}
		if v.outputs == nil {
			v.outputs = make(map[string]struct{})
		}
		v.outputs[id] = struct{}{}
	case id != "" && isCodexToolCallContextItemType(kind):
		v.result.HasToolCallContext = true
		if v.calls == nil {
			v.calls = make(map[string]struct{})
		}
		v.calls[id] = struct{}{}
	case id != "" && kind == "item_reference":
		if v.references == nil {
			v.references = make(map[string]struct{})
		}
		v.references[id] = struct{}{}
	}
}

func (v *toolOutputValidation) finish() FunctionCallOutputValidation {
	result := v.result
	if len(v.outputs) == 0 || result.HasFunctionCallOutputMissingCallID {
		return result
	}
	result.HasItemReferenceForAllCallIDs = true
	for id := range v.outputs {
		if _, ok := v.references[id]; ok {
			continue
		}
		result.HasItemReferenceForAllCallIDs = false
		if _, ok := v.calls[id]; !ok {
			return result
		}
	}
	result.ContextCoversAllCallIDs = true
	return result
}

// ValidateFunctionCallOutputContextBytes reads only tool metadata, without
// decoding large input texts or tool results. Str rejects non-string IDs.
func ValidateFunctionCallOutputContextBytes(body []byte) FunctionCallOutputValidation {
	var validation toolOutputValidation
	input := parseRawJSONView(body).Get("input")
	if !input.IsArray() {
		return validation.result
	}
	input.ForEach(func(_, item gjson.Result) bool {
		kind := strings.TrimSpace(item.Get("type").Str)
		switch {
		case kind == "item_reference":
			validation.observe(kind, item.Get("id").Str, "")
		case kind == "tool_search_output":
			validation.observe(kind, item.Get("call_id").Str, item.Get("execution").Str)
		case isCodexToolCallOutputItemType(kind):
			validation.observe(kind, item.Get("call_id").Str, "")
		case isCodexToolCallContextItemType(kind):
			// Match the call-side fallback in sanitizeOpenAIResponsesOrphanToolOutputs.
			// A result's own item ID cannot substitute for its call_id.
			id := item.Get("call_id").Str
			if strings.TrimSpace(id) == "" {
				id = item.Get("id").Str
			}
			execution := ""
			if kind == "tool_search_call" {
				execution = item.Get("execution").Str
			}
			validation.observe(kind, id, execution)
		}
		return true
	})
	return validation.finish()
}

// ToolCallOutputContextCoverage 描述 input 中工具输出与可重建上下文的覆盖关系，
// 用于判断剥离 previous_response_id 后上游能否仅凭 input 重建工具续链。
type ToolCallOutputContextCoverage struct {
	HasFunctionCallOutput bool
	// ContextCoversAllCallIDs 表示每个工具输出的 call_id 都能在 input 内找到
	// 同 call_id 的工具调用上下文项或同 id 的 item_reference，且不存在缺失 call_id 的输出。
	// 任一输出无法由 input 自身重建时为 false，此时剥离 previous_response_id 会导致
	// 上游以 "No tool call found for function call output" 拒绝请求。
	ContextCoversAllCallIDs bool
}

// AnalyzeToolCallOutputContextCoverageBytes 全量扫描 input，按 call_id 精确匹配工具输出
// 与可重建上下文。不能复用 ValidateFunctionCallOutputContextBytes 的 HasToolCallContext：
// 该标志只代表"存在某一个上下文项"，部分覆盖的续链仍会被上游拒绝。
func AnalyzeToolCallOutputContextCoverageBytes(body []byte) ToolCallOutputContextCoverage {
	coverage := ToolCallOutputContextCoverage{}
	if len(body) == 0 {
		return coverage
	}
	input := parseRawJSONView(body).Get("input")
	if !input.IsArray() && !input.IsObject() {
		return coverage
	}

	missingCallID := false
	var outputCallIDs map[string]struct{}
	var contextIDs map[string]struct{}
	analyzeItem := func(item gjson.Result) {
		if !item.IsObject() {
			return
		}
		itemType := item.Get("type").String()
		switch {
		case isCodexToolCallOutputItemType(itemType):
			coverage.HasFunctionCallOutput = true
			callID := strings.TrimSpace(item.Get("call_id").String())
			if callID == "" {
				missingCallID = true
				return
			}
			if outputCallIDs == nil {
				outputCallIDs = make(map[string]struct{})
			}
			outputCallIDs[callID] = struct{}{}
		case isCodexToolCallContextItemType(itemType):
			callID := strings.TrimSpace(item.Get("call_id").String())
			if callID == "" {
				return
			}
			if contextIDs == nil {
				contextIDs = make(map[string]struct{})
			}
			contextIDs[callID] = struct{}{}
		case itemType == "item_reference":
			idValue := strings.TrimSpace(item.Get("id").String())
			if idValue == "" {
				return
			}
			if contextIDs == nil {
				contextIDs = make(map[string]struct{})
			}
			contextIDs[idValue] = struct{}{}
		}
	}
	if input.IsArray() {
		input.ForEach(func(_, item gjson.Result) bool {
			analyzeItem(item)
			return true
		})
	} else {
		analyzeItem(input)
	}

	if !coverage.HasFunctionCallOutput || missingCallID {
		return coverage
	}
	for callID := range outputCallIDs {
		if _, ok := contextIDs[callID]; !ok {
			return coverage
		}
	}
	coverage.ContextCoversAllCallIDs = true
	return coverage
}

// ValidateFunctionCallOutputContext uses the same HTTP rules on decoded input.
func ValidateFunctionCallOutputContext(reqBody map[string]any) FunctionCallOutputValidation {
	var validation toolOutputValidation
	input, _ := reqBody["input"].([]any)
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		kind, _ := item["type"].(string)
		kind = strings.TrimSpace(kind)
		id, _ := item["call_id"].(string)
		if kind == "item_reference" {
			id, _ = item["id"].(string)
		} else if isCodexToolCallContextItemType(kind) {
			id = firstNonEmptyString(id, item["id"])
		}
		execution, _ := item["execution"].(string)
		validation.observe(kind, id, execution)
	}
	return validation.finish()
}

// HasFunctionCallOutput 判断 input 是否包含任意 Codex 工具输出，用于触发续链校验。
// 名称保留 function_call_output 是为了兼容既有调用点。
func HasFunctionCallOutput(reqBody map[string]any) bool {
	return AnalyzeToolContinuationSignals(reqBody).HasFunctionCallOutput
}

// HasToolCallContext 判断 input 是否包含带 call_id 的工具调用上下文，
// 用于判断工具输出是否具备可关联的上下文。
func HasToolCallContext(reqBody map[string]any) bool {
	return AnalyzeToolContinuationSignals(reqBody).HasToolCallContext
}

// FunctionCallOutputCallIDs 提取 input 中工具输出的 call_id 集合。
// 仅返回非空 call_id，用于与 item_reference.id 做匹配校验。
func FunctionCallOutputCallIDs(reqBody map[string]any) []string {
	return AnalyzeToolContinuationSignals(reqBody).FunctionCallOutputCallIDs
}

// HasFunctionCallOutputMissingCallID 判断是否存在缺少 call_id 的工具输出。
func HasFunctionCallOutputMissingCallID(reqBody map[string]any) bool {
	return AnalyzeToolContinuationSignals(reqBody).HasFunctionCallOutputMissingCallID
}

// HasItemReferenceForCallIDs 判断 item_reference.id 是否覆盖所有 call_id。
// 用于仅依赖引用项完成续链场景的校验。
func HasItemReferenceForCallIDs(reqBody map[string]any, callIDs []string) bool {
	if reqBody == nil || len(callIDs) == 0 {
		return false
	}
	input, ok := reqBody["input"].([]any)
	if !ok {
		return false
	}
	referenceIDs := make(map[string]struct{})
	for _, item := range input {
		itemMap, ok := item.(map[string]any)
		if !ok {
			continue
		}
		itemType, _ := itemMap["type"].(string)
		if itemType != "item_reference" {
			continue
		}
		idValue, _ := itemMap["id"].(string)
		idValue = strings.TrimSpace(idValue)
		if idValue == "" {
			continue
		}
		referenceIDs[idValue] = struct{}{}
	}
	if len(referenceIDs) == 0 {
		return false
	}
	for _, callID := range callIDs {
		if _, ok := referenceIDs[strings.TrimSpace(callID)]; !ok {
			return false
		}
	}
	return true
}

// hasNonEmptyString 判断字段是否为非空字符串。
func hasNonEmptyString(value any) bool {
	stringValue, ok := value.(string)
	return ok && strings.TrimSpace(stringValue) != ""
}

// hasToolsSignal 判断 tools 字段是否显式声明（存在且不为空）。
func hasToolsSignal(reqBody map[string]any) bool {
	raw, exists := reqBody["tools"]
	if !exists || raw == nil {
		return false
	}
	if tools, ok := raw.([]any); ok {
		return len(tools) > 0
	}
	return false
}

// hasToolChoiceSignal 判断 tool_choice 是否显式声明（非空或非 nil）。
func hasToolChoiceSignal(reqBody map[string]any) bool {
	raw, exists := reqBody["tool_choice"]
	if !exists || raw == nil {
		return false
	}
	switch value := raw.(type) {
	case string:
		return strings.TrimSpace(value) != ""
	case map[string]any:
		return len(value) > 0
	default:
		return false
	}
}
