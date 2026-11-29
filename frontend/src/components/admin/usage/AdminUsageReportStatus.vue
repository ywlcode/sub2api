<template>
  <div class="card flex flex-wrap items-center justify-between gap-3 p-4">
    <div role="status" aria-live="polite" class="min-w-0 text-sm text-gray-700 dark:text-gray-300">
      <p>{{ t('admin.usage.report.' + state) }}</p>
      <p v-if="error" class="mt-1 break-words text-red-600 dark:text-red-400">{{ error }}</p>
      <p v-if="total > 0" class="mt-1 tabular-nums text-gray-500">
        {{ t('admin.usage.report.progress', { completed, total }) }}
      </p>
    </div>
    <button v-if="busy" type="button" class="btn btn-secondary" @click="$emit('pause')">{{ t('admin.usage.report.pause') }}</button>
    <button v-else type="button" class="btn btn-secondary" @click="$emit('resume')">
      {{ t(state === 'expired' ? 'admin.usage.report.recreate' : 'admin.usage.report.resume') }}
    </button>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { ReportState } from '@/composables/useAdminUsageReport'

const props = defineProps<{ state: ReportState; completed: number; total: number; error: string }>()
defineEmits<{ pause: []; resume: [] }>()
const { t } = useI18n()
const busy = computed(() => ['loading', 'pending', 'running'].includes(props.state))
</script>
