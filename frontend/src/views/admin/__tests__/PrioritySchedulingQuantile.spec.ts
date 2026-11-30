import { describe, expect, it } from 'vitest'
import { client as apiClient, settle as flushPromises, render, wrapper } from './prioritySchedulingFixture'
import zh from '@/i18n/locales/zh/priorityScheduling'
import en from '@/i18n/locales/en/priorityScheduling'

describe('priority configuration after performance retirement', () => {
  it('preserves financial window and capacity controls without performance targets', async () => {
    render(); await flushPromises()
    for (const id of ['latency-percentile', 'latency-measurement', 'target_tps', 'target_ttft_ms', 'min_quality_percent']) {
      expect(wrapper!.find(`[data-testid="${id}"]`).exists()).toBe(false)
    }
    await wrapper!.get('[data-testid="window_minutes"]').setValue(120)
    await wrapper!.get('[data-testid="max_load_percent"]').setValue(80)
    await wrapper!.get('form').trigger('submit'); await flushPromises()
    expect(apiClient.put).toHaveBeenCalledWith('/admin/priority-scheduling/config',expect.objectContaining({window_minutes:120,max_load_percent:80}))
  })
  it('describes the remaining rules in both languages', () => {
    expect(zh.rule).toContain('已停用')
    expect(en.rule).toContain('disabled')
  })
})
