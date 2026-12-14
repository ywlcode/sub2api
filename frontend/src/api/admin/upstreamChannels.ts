import { apiClient } from '../client'
export type PromptCacheBillingMode = 'upstream' | 'max_cache'
export interface PromptCacheClientPolicy {
  mode: 'all' | 'blacklist' | 'whitelist'
  blacklist: string[]
  whitelist: string[]
}
export interface UpstreamChannel {
  id: number
  code: string
  name: string
  remark: string
  revision: number
  members: number
  prompt_cache_shadow_enabled: boolean
  prompt_cache_billing_mode?: PromptCacheBillingMode
  prompt_cache_client_policy?: PromptCacheClientPolicy
}
interface BillingCapability { prompt_cache_billing_supported?: boolean }
export type UpstreamChannelDetail = UpstreamChannel & BillingCapability
type UpstreamChannelList = { items: UpstreamChannel[]; total: number } & BillingCapability
export interface ChannelBinding { account_id: number; account_name: string; deleted: boolean; channel_id: number; revision: number; channel?: UpstreamChannel }
export interface ChannelDraft {
  code?: string
  name: string
  remark: string
  revision?: number
  confirm?: boolean
  prompt_cache_shadow_enabled?: boolean
  prompt_cache_billing_mode?: PromptCacheBillingMode
  prompt_cache_client_policy?: PromptCacheClientPolicy
}
export async function listUpstreamChannels(search = '', page = 1) { return (await apiClient.get<UpstreamChannelList>('/admin/upstream-channels', { params: { search, page, page_size: 20 } })).data }
export async function getUpstreamChannel(id: number) { return (await apiClient.get<UpstreamChannelDetail>(`/admin/upstream-channels/${id}`)).data }
export async function saveUpstreamChannel(id: number, body: ChannelDraft) { return id ? (await apiClient.put<UpstreamChannelDetail>(`/admin/upstream-channels/${id}`, body)).data : (await apiClient.post<UpstreamChannelDetail>('/admin/upstream-channels', body)).data }
export async function deleteUpstreamChannel(id: number, revision: number) { return (await apiClient.delete(`/admin/upstream-channels/${id}`, { data: { revision, confirm: true } })).data }
export async function readChannelBindings(ids: number[], options?: { signal?: AbortSignal }) { return (await apiClient.get<{ items: ChannelBinding[] }>('/admin/upstream-channel-bindings', { params: { account_ids: ids.join(',') }, ...options })).data.items }
export async function bindChannelAccounts(channel_id: number, bindings: ChannelBinding[], options?: { signal?: AbortSignal }) { return (await apiClient.put<{ items: ChannelBinding[] }>('/admin/upstream-channel-bindings', { channel_id, bindings: bindings.map(({ account_id, channel_id, revision }) => ({ account_id, channel_id, revision })), confirm: true }, options)).data.items }
export async function getChannelMembers(id: number, page = 1) { return (await apiClient.get<{ items: ChannelBinding[]; total: number }>(`/admin/upstream-channels/${id}/members`, { params: { page, page_size: 20 } })).data }
