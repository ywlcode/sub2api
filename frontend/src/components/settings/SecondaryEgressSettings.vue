<template>
  <section v-if="rows.length || loadError" class="card">
    <header class="border-b border-gray-100 p-6 dark:border-dark-700">
      <h2 class="text-lg font-semibold">{{ t('admin.settings.secondaryEgress.title') }}</h2>
      <p class="mt-1 text-sm text-gray-500">{{ t('admin.settings.secondaryEgress.description') }}</p>
    </header>
    <div v-if="loadError" class="p-6" role="alert">
      {{ t('admin.settings.secondaryEgress.failed') }}
      <button type="button" class="btn btn-secondary" @click="load">{{ t('admin.settings.secondaryEgress.retry') }}</button>
    </div>
    <div v-for="row in rows" :key="row.node" class="space-y-4 p-6">
      <h3 class="font-medium">{{ t('admin.settings.secondaryEgress.node', { node: row.node }) }}</h3>
      <label class="block">
        <span class="input-label">{{ t('admin.settings.secondaryEgress.processing') }}</span>
        <input v-model.trim="row.processing_proxy_url" type="url" class="input" placeholder="http://proxy:17981" spellcheck="false" />
        <span class="text-xs text-gray-500">{{ t('admin.settings.secondaryEgress.processingHint') }}</span>
      </label>
      <div class="space-y-3">
        <div>
          <span class="input-label">{{ t('admin.settings.secondaryEgress.forward') }}</span>
          <p class="text-xs text-gray-500">{{ t('admin.settings.secondaryEgress.forwardHint') }}</p>
        </div>
        <div
          v-for="(proxy, index) in row.forward_proxies"
          :key="`${row.node}-${index}`"
          class="grid items-end gap-3 md:grid-cols-[8rem_minmax(0,1fr)_auto]"
        >
          <label class="block">
            <span class="input-label">{{ t('admin.settings.secondaryEgress.priority') }}</span>
            <input v-model.number="proxy.priority" type="number" min="1" max="1000000" class="input" />
          </label>
          <label class="block">
            <span class="input-label">{{ t('admin.settings.secondaryEgress.proxyUrl') }}</span>
            <input v-model.trim="proxy.url" type="url" class="input" placeholder="http://proxy:17982" spellcheck="false" />
          </label>
          <button type="button" class="btn btn-secondary btn-sm" @click="removeForward(row, index)">
            {{ t('admin.settings.secondaryEgress.remove') }}
          </button>
        </div>
        <button type="button" class="btn btn-secondary btn-sm" @click="addForward(row)">
          {{ t('admin.settings.secondaryEgress.add') }}
        </button>
        <p v-if="!row.forward_proxies.length" class="text-xs text-gray-500">
          {{ t('admin.settings.secondaryEgress.nodeDefault') }}
        </p>
      </div>
      <button type="button" class="btn btn-primary btn-sm" :disabled="saving === row.node" @click="save(row)">{{ t('common.save') }}</button>
    </div>
  </section>
</template>
<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAppStore } from '@/stores'
import {
  listSecondaryEgress,
  updateSecondaryEgress,
  type SecondaryEgressRow,
  type SecondaryForwardProxy,
} from '@/api/admin/settings'
const { t } = useI18n()
const app = useAppStore()
const rows = ref<SecondaryEgressRow[]>([])
const loadError = ref(false)
const saving = ref('')
function normalize(row: SecondaryEgressRow): SecondaryEgressRow {
  const configured = row.forward_proxies?.length
    ? row.forward_proxies
    : row.forward_proxy_url
      ? [{ url: row.forward_proxy_url, priority: 1 }]
      : []
  return { ...row, forward_proxies: configured.map(proxy => ({ ...proxy })) }
}
async function load() {
  try { rows.value = (await listSecondaryEgress()).map(normalize); loadError.value = false }
  catch { loadError.value = true }
}
function addForward(row: SecondaryEgressRow) {
  const highest = row.forward_proxies.reduce((value, proxy) => Math.max(value, Number(proxy.priority) || 0), 0)
  row.forward_proxies.push({ url: '', priority: highest + 10 })
}
function removeForward(row: SecondaryEgressRow, index: number) {
  row.forward_proxies.splice(index, 1)
}
async function save(row: SecondaryEgressRow) {
  saving.value = row.node
  try {
    const proxies: SecondaryForwardProxy[] = row.forward_proxies
      .map(proxy => ({ url: proxy.url.trim(), priority: Number(proxy.priority) }))
      .sort((a, b) => a.priority - b.priority || a.url.localeCompare(b.url))
    const saved = await updateSecondaryEgress(row.node, {
      processing_proxy_url: row.processing_proxy_url,
      forward_proxy_url: proxies[0]?.url || '',
      forward_proxies: proxies,
    })
    Object.assign(row, normalize({ node: row.node, ...saved }))
    app.showSuccess(t('admin.settings.secondaryEgress.saved'))
  } catch (err) {
    app.showError(err instanceof Error ? err.message : t('admin.settings.secondaryEgress.failed'))
  } finally { saving.value = '' }
}
onMounted(load)
</script>
