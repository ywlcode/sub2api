<template>
  <aside role="note" class="flex items-start gap-2 rounded-lg border border-amber-200 bg-amber-50 px-4 py-3 text-sm text-amber-900 dark:border-amber-800 dark:bg-amber-950 dark:text-amber-200">
    <Icon name="exclamationTriangle" size="sm" class="mt-0.5 shrink-0" aria-hidden="true" />
    <i18n-t keypath="admin.usage.report.retentionNotice" tag="p" scope="global">
      <template #date><time :datetime="retainedFrom">{{ boundary }}</time></template>
    </i18n-t>
  </aside>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
import { formatDateTime } from '@/utils/format'

const props = defineProps<{ retainedFrom: string }>()
const { locale } = useI18n()
const boundary = computed(() => formatDateTime(props.retainedFrom, {
  year: 'numeric', month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit',
  second: '2-digit', timeZoneName: 'short',
}, locale.value))
</script>
