<template>
  <section class="card space-y-3 p-4" data-testid="upstream-channel-manager">
    <div class="flex flex-wrap items-center justify-between gap-2"><h2 class="font-semibold">{{ t('upstreamEntities.title') }}</h2><button type="button" class="btn btn-secondary" data-testid="open-channel-manager" :disabled="busy" @click="open">{{ t('upstreamEntities.manage') }}</button></div>
    <p class="text-sm text-gray-500">{{ t('upstreamEntities.history') }}</p>
    <template v-if="opened">
      <slot />
      <div class="flex flex-wrap gap-2"><input v-model="search" class="input" :placeholder="t('upstreamEntities.search')" /><button type="button" class="btn btn-secondary" :disabled="busy" @click="load(1)">{{ t('upstreamEntities.load') }}</button><button type="button" class="btn btn-primary" data-testid="new-upstream-channel" :disabled="busy" @click="begin()">{{ t('upstreamEntities.create') }}</button></div>
      <div class="overflow-x-auto">
        <table class="w-full min-w-[850px] text-left text-sm">
          <thead><tr>
            <th>ID / {{ t('upstreamEntities.code') }}</th><th>{{ t('upstreamEntities.name') }}</th>
            <th>{{ t('upstreamEntities.remark') }}</th><th>{{ t('upstreamEntities.promptCacheShadow') }}</th>
            <th>{{ t('upstreamEntities.cacheBilling') }}</th><th>{{ t('upstreamEntities.members') }}</th><th>{{ t('upstreamEntities.actions') }}</th>
          </tr></thead>
          <tbody><tr v-for="c in items" :key="c.id" class="border-t">
            <td class="p-2">#{{ c.id }} · {{ c.code }}</td><td>{{ c.name }}</td>
            <td class="max-w-80 whitespace-pre-wrap break-words">{{ c.remark || t('upstreamEntities.noRemark') }}</td>
            <td data-testid="channel-shadow-status">{{ shadowStatus(listShadowBlocked ? undefined : c.prompt_cache_shadow_enabled) }}</td>
            <td data-testid="channel-billing-status">
              {{ billingStatus(c.prompt_cache_billing_mode) }}
              <span v-if="c.prompt_cache_billing_mode === 'max_cache' && c.prompt_cache_client_policy" class="block text-xs text-gray-500">
                {{ clientModeLabel(c.prompt_cache_client_policy.mode) }}
              </span>
            </td>
            <td>{{ c.members }}</td>
            <td><button type="button" class="btn btn-secondary" data-testid="edit-upstream-channel" :disabled="busy" @click="begin(c.id)">{{ t('upstreamEntities.edit') }}</button><button type="button" class="btn btn-secondary" :disabled="busy" @click="showMembers(c)">{{ t('upstreamEntities.members') }}</button></td>
          </tr></tbody>
        </table>
      </div>
      <div class="flex gap-3"><button type="button" :disabled="busy || page <= 1" @click="load(page - 1)">{{ t('profitOps.previous') }}</button><span>{{ page }} · {{ total }}</span><button type="button" :disabled="busy || page * 20 >= total" @click="load(page + 1)">{{ t('profitOps.next') }}</button></div>
      <div v-if="draft" class="space-y-3 rounded-lg border p-3" data-testid="channel-entity-draft">
        <label class="block">{{ t('upstreamEntities.code') }}<input v-model="draft.code" class="input w-full" :disabled="draft.id > 0 || busy" maxlength="64" data-testid="channel-code" /></label>
        <label class="block">{{ t('upstreamEntities.name') }}<input v-model="draft.name" class="input w-full" :disabled="busy" data-testid="channel-name" /></label>
        <label class="block">{{ t('upstreamEntities.remark') }}<textarea v-model="draft.remark" class="input w-full" :disabled="busy" data-testid="channel-remark" /></label>
        <label class="flex items-center gap-2"><input v-model="draft.prompt_cache_shadow_enabled" type="checkbox" :disabled="busy || !shadowSupported" data-testid="channel-shadow-enabled" />{{ t('upstreamEntities.promptCacheShadow') }}</label>
        <p class="text-sm text-gray-500">{{ t('upstreamEntities.promptCacheShadowHint') }}</p>
        <p v-if="!shadowSupported" class="text-sm text-gray-500" data-testid="channel-shadow-unavailable">{{ t('upstreamEntities.promptCacheShadowUnavailable') }}</p>
        <label class="block">
          {{ t('upstreamEntities.cacheBilling') }}
          <select v-model="draft.prompt_cache_billing_mode" class="input block w-full sm:w-auto" :disabled="busy || !billingSupported" data-testid="channel-billing-mode">
            <option v-if="!billingSupported" :value="draft.prompt_cache_billing_mode">{{ t('common.notAvailable') }}</option>
            <template v-else>
              <option value="upstream">{{ t('upstreamEntities.cacheBillingUpstream') }}</option>
              <option value="max_cache">{{ t('upstreamEntities.cacheBillingMax') }}</option>
            </template>
          </select>
        </label>
        <p class="text-sm text-gray-500">{{ t('upstreamEntities.cacheBillingHint') }}</p>
        <p v-if="!billingSupported" class="text-sm text-gray-500">{{ t('upstreamEntities.cacheBillingUnavailable') }}</p>
        <fieldset v-if="clientPolicySupported" class="min-w-0 space-y-2" :disabled="busy" data-testid="channel-client-policy">
          <legend class="font-medium">{{ t('upstreamEntities.cacheClients') }}</legend>
          <div class="inline-flex max-w-full flex-wrap rounded-lg bg-gray-100 p-1 dark:bg-dark-800">
            <label v-for="mode in clientModes" :key="mode" class="cursor-pointer">
              <input v-model="clients.mode" type="radio" class="peer sr-only" name="cache-client-mode" :value="mode" :data-testid="'channel-client-' + mode" />
              <span class="block rounded-md px-3 py-1.5 text-sm text-gray-600 peer-checked:bg-white peer-checked:text-primary-700 peer-checked:shadow-sm peer-focus-visible:ring-2 peer-focus-visible:ring-primary-500 dark:text-gray-300 dark:peer-checked:bg-dark-600 dark:peer-checked:text-primary-300">
                {{ clientModeLabel(mode) }}
              </span>
            </label>
          </div>
          <template v-if="clients.mode !== 'all'">
            <label class="block text-sm">
              {{ t(clients.mode === 'blacklist' ? 'upstreamEntities.cacheClientExclude' : 'upstreamEntities.cacheClientInclude') }}
              <textarea
                v-model="clients[clients.mode]"
                class="input mt-1 block w-full max-w-2xl font-mono text-sm"
                :rows="clients.mode === 'blacklist' ? 4 : 2"
                spellcheck="false"
                data-testid="channel-client-list"
              />
            </label>
            <p class="text-sm text-gray-500">{{ t('upstreamEntities.cacheClientHint') }}</p>
            <p v-if="!clientPolicy[clients.mode].length" class="text-sm text-amber-700 dark:text-amber-400">
              {{ t(clients.mode === 'whitelist' ? 'upstreamEntities.cacheClientEmptyWhitelist' : 'upstreamEntities.cacheClientEmptyBlacklist') }}
            </p>
          </template>
          <p v-if="invalidClientList" role="alert" class="text-sm text-red-600">
            {{ t('upstreamEntities.cacheClientInvalid', { mode: clientModeLabel(invalidClientList) }) }}
          </p>
        </fieldset>
        <p v-if="latestSaved" class="whitespace-pre-wrap text-sm">{{ t('upstreamEntities.currentRemark') }}：{{ latestSaved }}</p>
        <p v-if="latestChannel" class="text-sm" data-testid="channel-shadow-latest">{{ t('upstreamEntities.promptCacheShadowCurrent') }}：{{ shadowStatus(shadowEditable(latestChannel) ? latestChannel.prompt_cache_shadow_enabled : undefined) }}</p>
        <p v-if="latestChannel" class="text-sm" data-testid="channel-billing-latest">{{ t('upstreamEntities.cacheBillingCurrent', { mode: billingStatus(latestChannel.prompt_cache_billing_mode) }) }}</p>
        <p v-if="clientPolicySupported && latestChannel?.prompt_cache_client_policy" class="break-words text-sm" data-testid="channel-client-latest">
          {{ t('upstreamEntities.cacheClientCurrent', { mode: clientModeLabel(latestChannel.prompt_cache_client_policy.mode) }) }}
          <span v-if="latestChannel.prompt_cache_client_policy.mode !== 'all'"> · {{ latestChannel.prompt_cache_client_policy[latestChannel.prompt_cache_client_policy.mode].join(', ') || '—' }}</span>
        </p>
        <p>{{ t('upstreamEntities.impact') }} {{ draft.members }} {{ t('upstreamEntities.accountsUnit') }}</p>
        <label class="flex gap-2"><input :key="confirmationVersion" v-model="confirmed" type="checkbox" :disabled="busy || needsRead" data-testid="confirm-channel-edit" />{{ t(draft.id ? 'upstreamEntities.confirmEdit' : 'upstreamEntities.confirmNewChannel') }}</label>
        <p v-if="invalid" class="text-red-600">{{ t('upstreamEntities.validation') }}</p>
        <div class="flex flex-wrap gap-2"><button type="button" class="btn btn-primary" data-testid="save-upstream-channel" :disabled="busy || invalid || !!invalidClientList || needsRead || !confirmed" @click="save">{{ t('upstreamEntities.save') }}</button><button type="button" class="btn btn-secondary" :disabled="busy" @click="draft = null; error = ''">{{ t('upstreamEntities.cancel') }}</button><button v-if="draft.id" type="button" class="btn btn-secondary" :disabled="busy" @click="readLatest">{{ t('upstreamEntities.readLatest') }}</button><button v-if="draft.id" type="button" class="btn btn-danger" data-testid="delete-upstream-channel" :disabled="busy || !confirmed || draft.members > 0 || needsRead" @click="remove">{{ t('upstreamEntities.delete') }}</button></div>
        <p v-if="draft.id && draft.members" class="text-sm">{{ t('upstreamEntities.deleteBlocked') }}</p>
      </div>
      <section v-if="memberChannel" class="space-y-2 border-t pt-3"><h3>{{ memberChannel.name }} #{{ memberChannel.id }} · {{ t('upstreamEntities.members') }} {{ membersTotal }}</h3><p class="text-xs">{{ t('upstreamEntities.bounded') }}</p><label v-for="m in members" :key="m.account_id" class="block"><input v-model="selectedIds" type="checkbox" :value="m.account_id" /> #{{ m.account_id }} {{ m.account_name }} {{ m.deleted ? t('profitOps.deleted') : '' }}</label><AccountUpstreamChannelBinding :account-ids="selectedIds" @saved="reloadMembers" /><div class="flex gap-3"><button type="button" :disabled="memberPage <= 1 || busy" @click="showMembers(memberChannel, memberPage - 1)">{{ t('profitOps.previous') }}</button><span>{{ memberPage }}</span><button type="button" :disabled="memberPage * 20 >= membersTotal || busy" @click="showMembers(memberChannel, memberPage + 1)">{{ t('profitOps.next') }}</button></div></section>
    </template>
    <p v-if="error" role="alert" class="text-red-600" data-testid="channel-entity-error">{{ error }}</p><p v-if="saved" role="status">{{ t('upstreamEntities.saved') }}</p>
  </section>
</template>
<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { listUpstreamChannels, getUpstreamChannel, saveUpstreamChannel, deleteUpstreamChannel, getChannelMembers, type UpstreamChannel, type UpstreamChannelDetail, type PromptCacheBillingMode, type PromptCacheClientPolicy, type ChannelBinding } from '@/api/admin/upstreamChannels'
import AccountUpstreamChannelBinding from '@/components/account/AccountUpstreamChannelBinding.vue'
const props = defineProps<{ expanded?: boolean }>()
const emit = defineEmits<{ changed: [] }>()
const { t } = useI18n()
const items = ref<UpstreamChannel[]>([]), total = ref(0), page = ref(1), search = ref(''), opened = ref(false), busy = ref(false), error = ref(''), saved = ref(false), confirmed = ref(false), needsRead = ref(false)
const latestSaved = ref('')
const confirmationVersion = ref(0)
const shadowSupported = ref(false), latestChannel = ref<UpstreamChannelDetail | null>(null)
const listBillingSupported = ref(false)
const observedShadowSupport = ref(false), listShadowBlocked = ref(false)
// Values the draft started from; fields still equal to them are not the admin's edits.
const draftBase = ref<UpstreamChannel | null>(null)
const draft = ref<UpstreamChannel | null>(null), memberChannel = ref<UpstreamChannel | null>(null), members = ref<ChannelBinding[]>([]), membersTotal = ref(0), memberPage = ref(1), selectedIds = ref<number[]>([])
const invalid = computed(() => !draft.value || !/^[a-z0-9][a-z0-9_-]{0,63}$/.test(draft.value.code) || !draft.value.name.trim() || Array.from(draft.value.name.trim()).length > 100 || Array.from(draft.value.remark.trim()).length > 500)
function shadowStatus(value: unknown) { return t(typeof value !== 'boolean' ? 'upstreamEntities.promptCacheShadowNotAvailable' : value ? 'upstreamEntities.promptCacheShadowEnabled' : 'upstreamEntities.promptCacheShadowDisabled') }
function isBillingMode(value: unknown): value is PromptCacheBillingMode {
 return value === 'upstream' || value === 'max_cache'
}
function billingStatus(mode: unknown) {
 if (mode === 'max_cache') return t('upstreamEntities.cacheBillingMax')
 if (mode === 'upstream') return t('upstreamEntities.cacheBillingUpstream')
 return t('upstreamEntities.cacheBillingUnknown')
}
// Replicas report billing as unsupported and never observe prompt caches either.
// Older servers omit the flag and still accept the shadow switch.
function shadowEditable(channel: UpstreamChannelDetail) {
 return typeof channel.prompt_cache_shadow_enabled === 'boolean' && channel.prompt_cache_billing_supported !== false
}
function editableBillingMode(channel: UpstreamChannelDetail | null) {
 if (channel?.prompt_cache_billing_supported === true && isBillingMode(channel.prompt_cache_billing_mode)) return channel.prompt_cache_billing_mode
}
const billingSupported = computed(() => draft.value?.id ? editableBillingMode(latestChannel.value) !== undefined : listBillingSupported.value)
const clientLists = ['blacklist', 'whitelist'] as const
const clientModes = ['all', ...clientLists] as const
const defaultClients: PromptCacheClientPolicy = {
 mode: 'blacklist', blacklist: ['ZCode', 'claude', 'Go-http-client', 'python-httpx'], whitelist: ['codex']
}
const clients = reactive({ mode: defaultClients.mode, blacklist: '', whitelist: '' })
const clientPolicySupported = computed(() => billingSupported.value && (!draft.value?.id || !!latestChannel.value?.prompt_cache_client_policy))
function clientModeLabel(mode: PromptCacheClientPolicy['mode']) {
 return t('upstreamEntities.cacheClientModes.' + mode)
}
function clientNameKey(name: string) {
 return name.toLowerCase().replace(/\/$/, '')
}
function parseClients(value: string) {
 const names = new Map<string, string>()
 for (const name of value.split(/[\s,，]+/)) {
  const key = clientNameKey(name)
  if (name && !names.has(key)) names.set(key, name)
 }
 return [...names.values()]
}
const clientPolicy = computed<PromptCacheClientPolicy>(() => ({
 mode: clients.mode, blacklist: parseClients(clients.blacklist), whitelist: parseClients(clients.whitelist)
}))
const invalidClientList = computed(() => {
 if (!clientPolicySupported.value) return
 return clientLists.find(list => {
  const names = clientPolicy.value[list]
  return names.length > 64 || names.some(name => name.length > 80 || !/^(?:@[A-Za-z0-9._+-]+\/)?[A-Za-z0-9@._+:-]+\/?$/.test(name))
 })
})
function sameNames(a: string[], b: string[]) {
 return a.length === b.length && a.every((name, i) => clientNameKey(name) === clientNameKey(b[i]))
}
function loadClients(next = defaultClients, base?: PromptCacheClientPolicy) {
 if (!base || clients.mode === base.mode) clients.mode = next.mode
 for (const list of clientLists) {
  if (!base || sameNames(clientPolicy.value[list], base[list])) clients[list] = next[list].join('\n')
 }
}
function resetConfirmation() {
 if (!confirmed.value) return
 confirmed.value = false
 // Recreate the checkbox even when a check and its invalidation share a render.
 confirmationVersion.value++
}
watch([
 () => draft.value?.code, () => draft.value?.name, () => draft.value?.remark,
 () => draft.value?.prompt_cache_shadow_enabled, () => draft.value?.prompt_cache_billing_mode, billingSupported,
 clientPolicySupported, clientPolicy
], resetConfirmation, { flush: 'sync' })
async function load(next = page.value) {
 busy.value = true
 error.value = ''
 try {
  const result = await listUpstreamChannels(search.value, next)
  items.value = result.items
  total.value = result.total
  page.value = next
  listBillingSupported.value = result.prompt_cache_billing_supported === true
  listShadowBlocked.value = result.prompt_cache_billing_supported === false
  if (result.items.length > 0) observedShadowSupport.value = result.items.every(c => typeof c.prompt_cache_shadow_enabled === 'boolean')
 } catch {
  listBillingSupported.value = false
  error.value = t('upstreamEntities.failed')
 } finally { busy.value = false }
}
function open() { opened.value = true; void load(1) }
function editableChannel(channel: UpstreamChannelDetail): UpstreamChannel {
 return { ...channel, prompt_cache_shadow_enabled: channel.prompt_cache_shadow_enabled === true, prompt_cache_billing_mode: editableBillingMode(channel) }
}
async function begin(id = 0) {
 error.value = ''; saved.value = false; resetConfirmation()
 if (!id) {
  loadClients()
  latestSaved.value = ''; latestChannel.value = null; needsRead.value = false; draftBase.value = null
  shadowSupported.value = observedShadowSupport.value && !listShadowBlocked.value
  draft.value = { id: 0, code: '', name: '', remark: '', revision: 0, members: 0, prompt_cache_shadow_enabled: false, prompt_cache_billing_mode: 'upstream' }; return
 }
 busy.value = true
 try {
  const fresh = await getUpstreamChannel(id)
  latestSaved.value = ''; needsRead.value = false
  observedShadowSupport.value = typeof fresh.prompt_cache_shadow_enabled === 'boolean'
  shadowSupported.value = shadowEditable(fresh); latestChannel.value = fresh
  draft.value = editableChannel(fresh)
  draftBase.value = editableChannel(fresh)
  loadClients(fresh.prompt_cache_client_policy)
 } catch { error.value = t('upstreamEntities.failed') } finally { busy.value = false }
}
async function readLatest() {
 if (!draft.value?.id) return
 busy.value = true
 resetConfirmation()
 try {
  const fresh = await getUpstreamChannel(draft.value.id)
  latestSaved.value = `${fresh.name} · ${fresh.remark}`
  // Keep only what this admin changed. Untouched fields follow the latest save,
  // so retrying after a conflict cannot silently revert another admin's policy.
  const latest = editableChannel(fresh), base = draftBase.value, edit = draft.value
  if (edit.name === base?.name) edit.name = latest.name
  if (edit.remark === base?.remark) edit.remark = latest.remark
  if (typeof fresh.prompt_cache_shadow_enabled !== 'boolean' || edit.prompt_cache_shadow_enabled === base?.prompt_cache_shadow_enabled) edit.prompt_cache_shadow_enabled = latest.prompt_cache_shadow_enabled
  if (!latest.prompt_cache_billing_mode || !isBillingMode(edit.prompt_cache_billing_mode) || edit.prompt_cache_billing_mode === base?.prompt_cache_billing_mode) edit.prompt_cache_billing_mode = latest.prompt_cache_billing_mode
  loadClients(latest.prompt_cache_client_policy, base?.prompt_cache_client_policy)
  draftBase.value = latest
  latestChannel.value = fresh
  observedShadowSupport.value = typeof fresh.prompt_cache_shadow_enabled === 'boolean'
  shadowSupported.value = shadowEditable(fresh)
  draft.value.revision = fresh.revision
  draft.value.members = fresh.members
  needsRead.value = false
  error.value = ''
 } catch {
  needsRead.value = true
  error.value = t('upstreamEntities.failed')
 } finally { busy.value = false }
}
async function save() {
 if (!draft.value || invalid.value || invalidClientList.value || busy.value || needsRead.value || !confirmed.value) return
 busy.value = true; error.value = ''; saved.value = false
 try {
  const shadow = shadowSupported.value ? { prompt_cache_shadow_enabled: draft.value.prompt_cache_shadow_enabled } : {}
  const mode = billingSupported.value && isBillingMode(draft.value.prompt_cache_billing_mode) ? draft.value.prompt_cache_billing_mode : undefined
  const policy = clientPolicySupported.value ? clientPolicy.value : undefined
  const billing = mode === undefined ? {} : { prompt_cache_billing_mode: mode, ...(policy && { prompt_cache_client_policy: policy }) }
  const written = await saveUpstreamChannel(draft.value.id, { code: draft.value.code, name: draft.value.name.trim(), remark: draft.value.remark.trim(), revision: draft.value.revision, confirm: confirmed.value, ...shadow, ...billing })
  draft.value.prompt_cache_billing_mode = mode
  draft.value.id = written.id; draft.value.code = written.code; draft.value.revision = written.revision; needsRead.value = true
  const fresh = await getUpstreamChannel(written.id)
  if (fresh.id === written.id) latestChannel.value = fresh
  if (mode !== undefined && [written, fresh].some(channel => channel.prompt_cache_billing_supported !== true || channel.prompt_cache_billing_mode !== mode)) throw new Error('billing readback')
  if (policy && [written, fresh].some(channel => {
   const savedPolicy = channel.prompt_cache_client_policy
   return savedPolicy?.mode !== policy.mode || clientLists.some(list => !sameNames(savedPolicy[list], policy[list]))
  })) throw new Error('client policy readback')
  if (fresh.id !== written.id || fresh.name !== draft.value.name.trim() || fresh.remark !== draft.value.remark.trim() || fresh.revision !== written.revision || (shadow.prompt_cache_shadow_enabled !== undefined && fresh.prompt_cache_shadow_enabled !== shadow.prompt_cache_shadow_enabled)) throw new Error('readback')
  draft.value = null; needsRead.value = false; saved.value = true; await load(); emit('changed')
 } catch (cause) { resetConfirmation(); const e = cause as { status?: number; response?: { status?: number } }; needsRead.value = (draft.value?.id ?? 0) > 0; error.value = t((e.status ?? e.response?.status) === 409 ? 'upstreamEntities.conflict' : 'upstreamEntities.readbackFailed') }
 finally { busy.value = false }
}
async function remove() { if (!draft.value?.id || draft.value.members || !confirmed.value || needsRead.value) return; busy.value = true; error.value = ''; try { await deleteUpstreamChannel(draft.value.id, draft.value.revision); draft.value = null; await load(); emit('changed') } catch { needsRead.value = true; error.value = t('upstreamEntities.deleteBlocked') } finally { busy.value = false } }
async function showMembers(channel: UpstreamChannel, next = 1) { busy.value = true; error.value = ''; try { const result = await getChannelMembers(channel.id, next); memberChannel.value = channel; members.value = result.items; membersTotal.value = result.total; memberPage.value = next; selectedIds.value = [] } catch { error.value = t('upstreamEntities.failed') } finally { busy.value = false } }
function reloadMembers() { if (memberChannel.value) void showMembers(memberChannel.value, memberPage.value); void load(); emit('changed') }
onMounted(() => { if (props.expanded) open() })
</script>
