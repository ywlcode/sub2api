<script setup lang="ts">
import { useId } from 'vue'
import { useI18n } from 'vue-i18n'
import type { RequestCompression } from './requestCompression'

const mode = defineModel<RequestCompression>({ default: 'off' })
const { t } = useI18n()
const fieldId = useId()
const hintId = useId()
</script>

<template>
  <div>
    <label :for="fieldId" class="input-label">{{ t('admin.accounts.requestGzip.title') }}</label>
    <select :id="fieldId" v-model="mode" class="input" data-testid="request-compression" :aria-describedby="hintId">
      <option value="off">{{ t('admin.accounts.requestGzip.off') }}</option>
      <option value="gzip">{{ t('admin.accounts.requestGzip.gzip') }}</option>
      <option value="auto">{{ t('admin.accounts.requestGzip.auto') }}</option>
    </select>
    <p :id="hintId" class="mt-1 text-xs text-gray-500 dark:text-gray-400">
      {{ t('admin.accounts.requestGzip.hint') }}
    </p>
  </div>
</template>
