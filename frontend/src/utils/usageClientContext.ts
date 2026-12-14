import type { UsageClientContext, UsageLog } from '@/types'

export type UsageContextRow = Pick<UsageLog, 'session_id' | 'client_context' | 'user_agent'>
type Translate = (key: string) => string

type UsageClient = NonNullable<UsageClientContext['client']>
const clients: Record<UsageClient, string> = {
  codex: 'Codex', claude_code: 'Claude Code', opencode: 'OpenCode', dsh: 'dsh',
  zcode: 'ZCode', hapi: 'HAPI', pi: 'Pi', orca: 'Orca', cpa: 'CPA',
  cursor: 'Cursor', cline: 'Cline', roo_code: 'Roo Code', kilo_code: 'Kilo Code',
  windsurf: 'Windsurf', aider: 'Aider', gemini_cli: 'Gemini CLI', qwen_code: 'Qwen Code',
  workbuddy: 'WorkBuddy', omp: 'OMP', t3: 'T3', litellm: 'LiteLLM',
  go_http_client: 'Go-http-client', python_httpx: 'python-httpx', openai_sdk: 'OpenAI SDK',
  kimi_cli: 'Kimi CLI', goose: 'Goose',
}

// Historical rows may have only the raw User-Agent. Mirror UsageClientFromUserAgent
// on complete product tokens so short names such as Pi cannot match HAPI.
const aliases = new Map<string, UsageClient>([
  ['codex_cli_rs', 'codex'], ['codex_cli', 'codex'], ['codex_tui', 'codex'],
  ['codex_vscode', 'codex'], ['codex_exec', 'codex'], ['codex_desktop', 'codex'],
  ['codex_app', 'codex'], ['codex_app_server', 'codex'], ['codex_chatgpt_desktop', 'codex'],
  ['codex_vscode_copilot', 'codex'], ['codex_atlas', 'codex'], ['codex_sdk_ts', 'codex'],
  ['codex_mesh', 'codex'], ['codex_app_server_mcp', 'codex'], ['codex_model_capability_check', 'codex'],
  ['@openai/codex', 'codex'], ['openai_codex', 'codex'],
  ['claude', 'claude_code'], ['claude_cli', 'claude_code'], ['claude_code_vscode', 'claude_code'],
  ['@anthropic_ai/claude_code', 'claude_code'],
  ['deepseek_harness', 'dsh'], ['dsh_agent_adapter', 'dsh'],
  ['pi_coding_agent', 'pi'], ['pi_cli', 'pi'], ['orca_desktop', 'orca'], ['orca_cli', 'orca'],
  ['cliproxyapi', 'cpa'], ['cli_proxy_api', 'cpa'], ['cliproxyapi_plus', 'cpa'],
  ['roocode', 'roo_code'], ['kilocode', 'kilo_code'], ['geminicli', 'gemini_cli'],
  ['openai', 'openai_sdk'], ['openai_python', 'openai_sdk'], ['openai_node', 'openai_sdk'],
])
for (const key of Object.keys(clients) as UsageClient[]) aliases.set(key, key)

export function usageClientName(row: UsageContextRow): string {
  const declared = row.client_context?.client
  if (declared && Object.prototype.hasOwnProperty.call(clients, declared)) return clients[declared]
  if (!row.user_agent) return ''
  let transport = ''
  for (const part of row.user_agent.toLowerCase().split(/[ \t();,]+/)) {
    const productStart = part.startsWith('@') ? part.indexOf('/') + 1 : 0
    const version = part.indexOf('/', productStart)
    const product = version === -1 ? part : part.slice(0, version)
    const key = aliases.get(product.replace(/-/g, '_'))
    if (!key) continue
    if (key !== 'go_http_client' && key !== 'python_httpx' && key !== 'openai_sdk') return clients[key]
    if (!transport) transport = clients[key]
  }
  return transport
}

export function usageSessionID(row: UsageContextRow): string {
  // Only legacy rows fall back to session_id. A new rejected identity must
  // not be resurrected from the older, less strict extractor.
  return row.client_context ? (row.client_context.session_id || row.client_context.thread_id || '') : (row.session_id || '')
}

export function usageContextIDs(row: UsageContextRow): { key: string; value: string }[] {
  const context = row.client_context
  const result: { key: string; value: string }[] = []
  const session = usageSessionID(row)
  if (session) result.push({ key: context?.thread_id && !context.session_id ? 'thread' : 'session', value: session })
  if (context?.thread_id && context.thread_id !== session) result.push({ key: 'thread', value: context.thread_id })
  if (context?.agent_id) result.push({ key: 'agent', value: context.agent_id })
  if (context?.parent_thread_id) result.push({ key: 'parentThread', value: context.parent_thread_id })
  if (context?.parent_agent_id) result.push({ key: 'parentAgent', value: context.parent_agent_id })
  return result
}

export function usageSourceKinds(context?: UsageClientContext | null): string[] {
  const result: string[] = []
  if (context?.agent_role === 'main' || context?.agent_role === 'subagent') result.push(context.agent_role)
  if (['compaction', 'auxiliary', 'workflow', 'prewarm', 'memory'].includes(context?.request_kind ?? '')) {
    result.push(context!.request_kind!)
  }
  return result.length ? result : ['unknown']
}

export function usageSessionText(row: UsageContextRow, t: Translate): string {
  return usageContextIDs(row).map(({ key, value }) => `${t(`usage.attribution.${key}`)}: ${value}`).join(' · ')
}

export function usageRequestSourceText(row: UsageContextRow, t: Translate): string {
  return [usageClientName(row) || t('usage.attribution.unknownClient'),
    ...usageSourceKinds(row.client_context).map(kind => t(`usage.attribution.${kind}`)),
    row.client_context?.agent_type,
  ].filter(Boolean).join(' · ')
}
