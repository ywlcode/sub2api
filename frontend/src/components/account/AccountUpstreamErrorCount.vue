<template>
  <div
    v-if="count != null"
    class="flex items-center gap-1 text-xs"
    data-testid="today-upstream-errors"
  >
    <span class="text-gray-500 dark:text-gray-400">{{ t('admin.accounts.stats.upstreamErrors') }}:</span>
    <span :class="count > 0 ? 'font-medium text-red-600 dark:text-red-400' : 'font-medium text-gray-700 dark:text-gray-300'">
      {{ formatNumber(count) }}
    </span>
  </div>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import { formatNumber } from '@/utils/format'

defineProps<{ count?: number | null }>()
const { t } = useI18n()
</script>
