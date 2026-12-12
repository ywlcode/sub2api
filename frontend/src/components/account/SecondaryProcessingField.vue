<script setup lang="ts">
import { useId } from 'vue'
import { useI18n } from 'vue-i18n'
import type { SiteAccountPlacement } from './siteAccountPlacement'

const placement = defineModel<SiteAccountPlacement>({ default: 'primary' })
const { t } = useI18n()
const fieldId = useId()
const hintId = useId()
</script>

<template>
  <div>
    <label :for="fieldId" class="input-label">{{ t('admin.accounts.secondaryProcessing.title') }}</label>
    <select :id="fieldId" v-model="placement" class="input" data-testid="site-account-placement" :aria-describedby="hintId">
      <option value="primary">{{ t('admin.accounts.secondaryProcessing.primary') }}</option>
      <option value="secondary">{{ t('admin.accounts.secondaryProcessing.secondary') }}</option>
      <option value="both">{{ t('admin.accounts.secondaryProcessing.both') }}</option>
    </select>
    <p :id="hintId" class="mt-1 text-xs text-gray-500 dark:text-gray-400">
      {{ t('admin.accounts.secondaryProcessing.hint') }}
    </p>
  </div>
</template>
