package service

import "strings"

// Wire names are also accepted as products. Keep legacy rows in
// frontend/src/utils/usageClientContext.ts in sync with these aliases.
var usageClientLabels = map[string]string{
	"codex": "Codex", "claude_code": "Claude Code", "opencode": "OpenCode", "dsh": "dsh",
	"zcode": "ZCode", "hapi": "HAPI", "pi": "Pi", "orca": "Orca", "cpa": "CPA",
	"cursor": "Cursor", "cline": "Cline", "roo_code": "Roo Code", "kilo_code": "Kilo Code",
	"windsurf": "Windsurf", "aider": "Aider", "gemini_cli": "Gemini CLI", "qwen_code": "Qwen Code",
	"workbuddy": "WorkBuddy", "omp": "OMP", "t3": "T3", "litellm": "LiteLLM",
	"go_http_client": "Go-http-client", "python_httpx": "python-httpx", "openai_sdk": "OpenAI SDK",
	"kimi_cli": "Kimi CLI", "goose": "Goose",
}

var usageClientAliases = map[string]string{
	"codex_cli_rs": "codex", "codex_cli": "codex", "codex_tui": "codex",
	"codex_vscode": "codex", "codex_exec": "codex", "codex_desktop": "codex",
	"codex_app": "codex", "codex_app_server": "codex", "codex_chatgpt_desktop": "codex",
	"codex_vscode_copilot": "codex", "codex_atlas": "codex", "codex_sdk_ts": "codex",
	"codex_mesh": "codex", "codex_app_server_mcp": "codex", "codex_model_capability_check": "codex",
	"@openai/codex": "codex", "openai_codex": "codex",
	"claude": "claude_code", "claude_cli": "claude_code", "claude_code_vscode": "claude_code",
	"@anthropic_ai/claude_code": "claude_code",
	"deepseek_harness":          "dsh", "dsh_agent_adapter": "dsh",
	"pi_coding_agent": "pi", "pi_cli": "pi", "orca_desktop": "orca", "orca_cli": "orca",
	"cliproxyapi": "cpa", "cli_proxy_api": "cpa", "cliproxyapi_plus": "cpa",
	"roocode": "roo_code", "kilocode": "kilo_code", "geminicli": "gemini_cli",
	"openai": "openai_sdk", "openai_python": "openai_sdk", "openai_node": "openai_sdk",
}

func UsageClientLabel(client string) string {
	return usageClientLabels[client]
}

func usageProductClient(product string) string {
	key := strings.ReplaceAll(product, "-", "_")
	if alias := usageClientAliases[key]; alias != "" {
		return alias
	}
	if usageClientLabels[key] != "" {
		return key
	}
	return ""
}

// Match whole product names, including a Codex (client; version) trailer.
// A scoped package has a slash inside the name before its version separator.
func userAgentProducts(ua string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for token := range strings.FieldsFuncSeq(strings.ToLower(ua), func(r rune) bool {
			switch r {
			case ' ', '\t', '(', ')', ';', ',':
				return true
			}
			return false
		}) {
			start := 0
			if token[0] == '@' {
				start = strings.IndexByte(token, '/') + 1
			}
			if slash := strings.IndexByte(token[start:], '/'); slash >= 0 {
				token = token[:start+slash]
			}
			if token != "" && !yield(token) {
				return
			}
		}
	}
}

func UsageClientFromUserAgent(ua string) string {
	_, client := primaryUsageProduct(ua)
	return client
}

// A known application takes precedence over its library and any trailing
// compatibility markers. Keep the product for version-independent rules.
func primaryUsageProduct(ua string) (string, string) {
	var fallback, transport string
	for product := range userAgentProducts(ua) {
		client := usageProductClient(product)
		switch client {
		case "":
			if fallback == "" {
				fallback = product
			}
		case "go_http_client", "python_httpx", "openai_sdk":
			if transport == "" {
				fallback, transport = product, client
			}
		default:
			return product, client
		}
	}
	return fallback, transport
}
