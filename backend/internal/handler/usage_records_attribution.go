package handler

import "strings"

// Match the existing user CSV's bounded client-declared attribution. These
// labels are display metadata, never authorization or billing identities.
func usageCSVAttribution(row usageRecord, zh bool) (string, string) {
	labels := map[string]string{"session": "Session", "thread": "Thread", "agent": "Agent", "parentThread": "Parent thread", "parentAgent": "Parent agent", "main": "Main agent", "subagent": "Subagent", "compaction": "Compaction", "auxiliary": "Auxiliary", "workflow": "Workflow", "prewarm": "Prewarm", "memory": "Memory", "unknown": "Unidentified", "unknownClient": "Unknown client"}
	if zh {
		labels = map[string]string{"session": "会话", "thread": "线程", "agent": "代理", "parentThread": "父线程", "parentAgent": "父代理", "main": "主代理", "subagent": "子代理", "compaction": "压缩", "auxiliary": "辅助请求", "workflow": "工作流", "prewarm": "预热", "memory": "记忆整理", "unknown": "未识别", "unknownClient": "未识别客户端"}
	}
	context := row.ClientContext
	session := usageCSVString(row.SessionID)
	if context != nil {
		session = context.SessionID
		if session == "" {
			session = context.ThreadID
		}
	}
	var ids []string
	add := func(key, value string) {
		if value != "" {
			ids = append(ids, labels[key]+": "+value)
		}
	}
	if context != nil && context.SessionID == "" && context.ThreadID != "" {
		add("thread", session)
	} else {
		add("session", session)
	}
	if context != nil {
		if context.ThreadID != session {
			add("thread", context.ThreadID)
		}
		add("agent", context.AgentID)
		add("parentThread", context.ParentThreadID)
		add("parentAgent", context.ParentAgentID)
	}
	clients := map[string]string{"codex": "Codex", "claude_code": "Claude Code", "opencode": "OpenCode", "dsh": "dsh"}
	client := ""
	if context != nil {
		client = clients[context.Client]
	}
	if client == "" {
		ua := strings.ToLower(usageCSVString(row.UserAgent))
		switch {
		case strings.Contains(ua, "codex"):
			client = clients["codex"]
		case strings.Contains(ua, "claude-cli"), strings.Contains(ua, "claude-code"):
			client = clients["claude_code"]
		case strings.Contains(ua, "opencode"):
			client = clients["opencode"]
		case strings.Contains(ua, "deepseek-harness"), strings.HasPrefix(ua, "dsh/"):
			client = clients["dsh"]
		default:
			client = labels["unknownClient"]
		}
	}
	var kinds []string
	if context != nil {
		if context.AgentRole == "main" || context.AgentRole == "subagent" {
			kinds = append(kinds, labels[context.AgentRole])
		}
		switch context.RequestKind {
		case "compaction", "auxiliary", "workflow", "prewarm", "memory":
			kinds = append(kinds, labels[context.RequestKind])
		}
	}
	if len(kinds) == 0 {
		kinds = append(kinds, labels["unknown"])
	}
	parts := append([]string{client}, kinds...)
	if context != nil && context.AgentType != "" {
		parts = append(parts, context.AgentType)
	}
	return strings.Join(ids, " · "), strings.Join(parts, " · ")
}
