<template>
  <section class="space-y-1.5 border-t border-gray-700 pt-1.5" data-testid="cache-billing-detail">
    <h3 class="font-semibold text-gray-300">{{ t('admin.usage.cacheBilling.title') }}</h3>
    <p v-if="!decision" class="text-gray-400">{{ t('admin.usage.cacheBilling.missing') }}</p>
    <template v-else>
      <table class="w-full border-spacing-0 text-right tabular-nums">
        <thead class="text-gray-300">
          <tr>
            <td></td>
            <th scope="col" class="px-2">{{ t('admin.usage.cacheBilling.upstream') }}</th>
            <th scope="col">{{ t('admin.usage.cacheBilling.charged') }}</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="row in comparison" :key="row.key">
            <th scope="row" class="text-left font-normal text-gray-400">{{ t('admin.usage.cacheBilling.' + row.key) }}</th>
            <td class="px-2">{{ row.upstream }}</td>
            <td>{{ row.charged }}</td>
          </tr>
        </tbody>
      </table>
      <dl class="grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1">
        <template v-for="item in metadata" :key="item.key">
          <dt class="text-gray-400">{{ t('admin.usage.cacheBilling.' + item.key) }}</dt>
          <dd class="break-words text-right">{{ item.value }}</dd>
        </template>
      </dl>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { AdminCacheBillingDecision, AdminCacheBillingUsage } from '@/types'
import { formatUsageCacheRate } from '@/utils/usageCacheRate'

const props = defineProps<{ decision?: AdminCacheBillingDecision; showCacheRate: boolean }>()
const { t } = useI18n()
const unknown = () => t('common.unknown')
const count = (value: number | null) => value == null ? unknown() : value.toLocaleString()

function displayBuckets(usage: AdminCacheBillingUsage) {
  const { total_input_tokens: total, cache_read_tokens: read, cache_creation_tokens: write } = usage
  const uncached = read == null || read < 0 || write < 0 || total < read + write ? null : total - read - write
  return {
    totalInput: count(total),
    uncachedInput: count(uncached),
    cacheRead: count(read),
    cacheWrite: count(write),
    output: count(usage.output_tokens),
    hitRate: uncached == null ? unknown() : formatUsageCacheRate({
      input_tokens: uncached, cache_read_tokens: read, cache_creation_tokens: write,
    }) ?? '—',
  }
}

const comparison = computed(() => {
  if (!props.decision) return []
  const upstream = displayBuckets(props.decision.upstream)
  const charged = displayBuckets(props.decision.effective)
  const keys = ['totalInput', 'uncachedInput', 'cacheRead', 'cacheWrite', 'output', 'hitRate'] as const
  return keys.filter(key => key !== 'hitRate' || props.showCacheRate)
    .map(key => ({ key, upstream: upstream[key], charged: charged[key] }))
})

const metadata = computed(() => {
  const d = props.decision
  if (!d) return []
  return [
    { key: 'simulated', value: count(d.simulated_cache_read_tokens) },
    { key: 'policy', value: d.policy || unknown() },
    { key: 'applied', value: t(d.applied ? 'common.yes' : 'common.no') },
    ...(d.fallback_reason ? [{ key: 'fallbackReason', value: d.fallback_reason }] : []),
    { key: 'upstreamBaseCost', value: d.upstream_base_cost == null ? unknown() : '$' + d.upstream_base_cost.toFixed(8) },
    { key: 'channel', value: d.channel_id },
    { key: 'revision', value: d.channel_revision },
    { key: 'algorithm', value: d.algorithm || unknown() },
    { key: 'version', value: d.version },
  ]
})
</script>
