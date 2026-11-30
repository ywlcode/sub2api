import { describe, expect, it, vi } from 'vitest'
import { client as apiClient, settle as flushPromises, analysis, config, deferred, overrideGet, render, wrapper } from './prioritySchedulingFixture'
import AccountPerformanceCell from '@/components/account/AccountPerformanceCell.vue'
import NewFeatureBadge from '@/components/common/NewFeatureBadge.vue'
import { NEW_FEATURE_NOTICES } from '@/constants/newFeatureNotices'

describe('priority scheduling shares account performance', () => {
  it('retains priority and financial rows without rendering retired performance evidence', async () => {
    render(); await flushPromises()
    expect(wrapper!.findAllComponents(AccountPerformanceCell)).toHaveLength(0)
    expect(wrapper!.get('[data-testid="candidate-table"]').text()).toContain('75.0')
    expect(wrapper!.find('[data-testid="latency-panel"]').exists()).toBe(false)
    expect(apiClient.put).not.toHaveBeenCalled(); expect(apiClient.post).not.toHaveBeenCalled()
  })

  it('keeps sticky clearing explicit and scoped to the reviewed actual selection', async () => {
    const latest=analysis({model:'fixture-model',group_id:17,minutes:60}).snapshot
    overrideGet((url) => url==='/admin/priority-scheduling/snapshot'?{data:{snapshot:latest}}:undefined)
    vi.mocked(apiClient.post).mockImplementation(async (url) => {
      if(url==='/admin/priority-scheduling/recompute')return {data:{before:latest,after:latest,timed_out:false,diff:[{account_id:1,account_name:'Fixture 1',changed:true,old_score:70,new_score:75,old_weight:1,new_weight:2,old_rank:2,new_rank:1,new_tier:'eligible',old_error_samples:1,new_error_samples:0}]}}
      if(url==='/admin/priority-scheduling/sticky-bindings/clear')return {data:{group_id:17,deleted:1,remaining:0,by_account:[]}}
      throw Error('unexpected mutation')
    })
    const confirm=vi.spyOn(window,'confirm').mockReturnValue(false)
    render(); await flushPromises(); await wrapper!.get('[data-testid="recompute"]').trigger('click'); await flushPromises()
    await wrapper!.get('[data-testid="clear-changed-sticky"]').trigger('click'); await flushPromises()
    expect(confirm).toHaveBeenCalled()
    expect(vi.mocked(apiClient.post).mock.calls.some(([url])=>url.endsWith('/clear'))).toBe(false)
    confirm.mockReturnValue(true)
    await wrapper!.get('[data-testid="clear-changed-sticky"]').trigger('click'); await flushPromises()
    expect(apiClient.post).toHaveBeenCalledWith('/admin/priority-scheduling/sticky-bindings/clear',{group_id:17,account_ids:[1]})
  })

  it('reads back the recomputed group after automatically switching the sticky scope', async () => {
    const latest = analysis({ model: 'fixture-model', group_id: 11, minutes: 60 }).snapshot
    const pending = deferred<any>()
    overrideGet((url, options) => {
      if (url === '/admin/priority-scheduling/config') return { data: { ...config, group_ids: [12] } }
      if (url === '/admin/priority-scheduling/snapshot') return { data: { snapshot: latest } }
      if (url === '/admin/priority-scheduling/sticky-bindings') {
        if (options.params.group_id === 11) return pending.promise
        return { data: { group_id: 12, total: 4, by_account: [{ account_id: 2, count: 4 }] } }
      }
    })
    vi.mocked(apiClient.post).mockResolvedValue({ data: { before: latest, after: latest, timed_out: false, diff: [] } })
    render(); await flushPromises()
    expect(wrapper!.get('[data-testid="sticky-group"]').element).toHaveProperty('value', '12')
    await wrapper!.get('[data-testid="recompute"]').trigger('click'); await flushPromises()
    expect(apiClient.get).toHaveBeenLastCalledWith('/admin/priority-scheduling/sticky-bindings', { params: { group_id: 11 } })
    pending.resolve({ data: { group_id: 11, total: 2, by_account: [{ account_id: 1, count: 2 }] } }); await flushPromises()
    expect(wrapper!.get('[data-testid="sticky-group"]').element).toHaveProperty('value', '11')
    expect(wrapper!.find('[data-testid="sticky-clear-1"]').exists()).toBe(true)
    expect(wrapper!.find('[data-testid="sticky-clear-2"]').exists()).toBe(false)
  })

  it('does not expose changed-sticky cleanup when the actual snapshot changes', async () => {
    const latest=analysis({model:'fixture-model',group_id:17,minutes:60}).snapshot
    overrideGet((url)=>url==='/admin/priority-scheduling/snapshot'?{data:{snapshot:latest}}:undefined)
    vi.mocked(apiClient.post).mockResolvedValue({data:{before:latest,after:{...latest,at:'2026-11-11T02:00:00Z'},timed_out:false,diff:[]}})
    render(); await flushPromises(); await wrapper!.get('[data-testid="recompute"]').trigger('click'); await flushPromises()
    expect(wrapper!.find('[data-testid="clear-changed-sticky"]').exists()).toBe(false)
  })
})


describe('retired priority performance controls', () => {
  it('keeps saved legacy settings from restoring removed controls or notices', async () => {
    overrideGet(url => url === '/admin/priority-scheduling/config' ? { data: {...config,cache_weight:40} } : undefined)
    render(); await flushPromises()
    for (const id of ['cache-weight', 'target_tps', 'target_ttft_ms', 'min_quality_percent', 'error-rate-weight', 'latency-penalty-mode']) {
      expect(wrapper!.find(`[data-testid="${id}"]`).exists()).toBe(false)
    }
    expect(wrapper!.findAllComponents(NewFeatureBadge).filter(b => b.props('noticeId') === NEW_FEATURE_NOTICES.priorityCacheWeight)).toHaveLength(0)
    expect(apiClient.put).not.toHaveBeenCalled()
  })
})
