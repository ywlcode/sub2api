import { mount, flushPromises } from '@vue/test-utils'
import { beforeEach, expect, it, vi } from 'vitest'
import UpstreamChannelManager from '../UpstreamChannelManager.vue'
import { listUpstreamChannels, getUpstreamChannel, saveUpstreamChannel, deleteUpstreamChannel, type UpstreamChannelDetail } from '@/api/admin/upstreamChannels'
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string, params?: { mode?: string }) => params?.mode ? `${key} ${params.mode}` : key }) }))
vi.mock('@/api/admin/upstreamChannels', () => ({ listUpstreamChannels: vi.fn(), getUpstreamChannel: vi.fn(), saveUpstreamChannel: vi.fn(), deleteUpstreamChannel: vi.fn(), getChannelMembers: vi.fn() }))
const entity = { id: 7, code: 'supplier-a', name: '渠道A', remark: '旧备注', revision: 3, members: 2, prompt_cache_shadow_enabled: true }
beforeEach(() => { vi.resetAllMocks(); vi.mocked(listUpstreamChannels).mockResolvedValue({ items: [entity], total: 1 }); vi.mocked(getUpstreamChannel).mockImplementation(async () => ({ ...entity })); vi.mocked(saveUpstreamChannel).mockResolvedValue({ ...entity, remark: '新备注', revision: 4 }) })
it('confirms multi-account impact, keeps immutable ID/code, saves then GETs and cancels without writes', async () => {
 const w = mount(UpstreamChannelManager, { props: { expanded: true } }); await flushPromises(); await w.get('[data-testid="edit-upstream-channel"]').trigger('click'); await flushPromises()
 expect(w.get('[data-testid="channel-code"]').attributes('disabled')).toBeDefined(); expect(w.get('[data-testid="delete-upstream-channel"]').attributes('disabled')).toBeDefined()
 await w.get('[data-testid="channel-remark"]').setValue('取消草稿')
 await w.findAll('button').find(b => b.text() === 'upstreamEntities.cancel')!.trigger('click'); await flushPromises()
 expect(saveUpstreamChannel).not.toHaveBeenCalled(); expect(w.find('[data-testid="channel-entity-draft"]').exists()).toBe(false)
 await w.get('[data-testid="edit-upstream-channel"]').trigger('click'); await flushPromises()
 expect((w.get('[data-testid="channel-remark"]').element as HTMLTextAreaElement).value).toBe('旧备注')
 await w.get('[data-testid="channel-remark"]').setValue('新备注'); expect(w.get('[data-testid="save-upstream-channel"]').attributes('disabled')).toBeDefined(); await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 vi.mocked(getUpstreamChannel).mockResolvedValue({ ...entity, remark: '新备注', revision: 4 }); await w.get('[data-testid="save-upstream-channel"]').trigger('click'); await flushPromises()
 expect(saveUpstreamChannel).toHaveBeenCalledWith(7, expect.objectContaining({ code: 'supplier-a', remark: '新备注', revision: 3, confirm: true })); expect(getUpstreamChannel).toHaveBeenCalledTimes(3); expect(w.find('[data-testid="channel-entity-draft"]').exists()).toBe(false); expect(deleteUpstreamChannel).not.toHaveBeenCalled(); w.unmount()
})
it('keeps failed drafts and validates Unicode character counts', async () => {
 const w = mount(UpstreamChannelManager, { props: { expanded: true } }); await flushPromises(); await w.get('[data-testid="new-upstream-channel"]').trigger('click'); await w.get('[data-testid="channel-code"]').setValue('supplier-new'); await w.get('[data-testid="channel-name"]').setValue('新渠道')
 await w.get('[data-testid="channel-remark"]').setValue('中'.repeat(501)); expect(w.get('[data-testid="save-upstream-channel"]').attributes('disabled')).toBeDefined()
 await w.get('[data-testid="channel-remark"]').setValue('😀'.repeat(500)); expect(w.get('[data-testid="save-upstream-channel"]').attributes('disabled')).toBeDefined(); await w.get('[data-testid="confirm-channel-edit"]').setValue(true); expect(w.get('[data-testid="save-upstream-channel"]').attributes('disabled')).toBeUndefined()
 vi.mocked(saveUpstreamChannel).mockRejectedValueOnce(new Error('offline')); await w.get('[data-testid="save-upstream-channel"]').trigger('click'); await flushPromises(); expect((w.get('[data-testid="channel-remark"]').element as HTMLTextAreaElement).value).toBe('😀'.repeat(500)); expect(w.get('[data-testid="channel-entity-error"]').exists()).toBe(true); w.unmount()
})

it('clears with an explicit empty save and reads the persisted value after remount', async () => {
 let w=mount(UpstreamChannelManager,{props:{expanded:true}});await flushPromises()
 await w.get('[data-testid="edit-upstream-channel"]').trigger('click');await flushPromises()
 await w.get('[data-testid="channel-remark"]').setValue('   ');await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 const cleared={...entity,remark:'',revision:4};vi.mocked(saveUpstreamChannel).mockResolvedValue(cleared);vi.mocked(getUpstreamChannel).mockResolvedValue(cleared);vi.mocked(listUpstreamChannels).mockResolvedValue({items:[cleared],total:1})
 await w.get('[data-testid="save-upstream-channel"]').trigger('click');await flushPromises()
 expect(saveUpstreamChannel).toHaveBeenCalledWith(7,expect.objectContaining({remark:'',revision:3,confirm:true}));expect(w.emitted('changed')).toHaveLength(1);w.unmount()
 w=mount(UpstreamChannelManager,{props:{expanded:true}});await flushPromises();expect(w.text()).toContain('upstreamEntities.noRemark')
 await w.get('[data-testid="edit-upstream-channel"]').trigger('click');await flushPromises();expect((w.get('[data-testid="channel-remark"]').element as HTMLTextAreaElement).value).toBe('');w.unmount()
})
it('retains an edited draft on GET verification failure and requires reread plus confirmation', async () => {
 const w=mount(UpstreamChannelManager,{props:{expanded:true}});await flushPromises();await w.get('[data-testid="edit-upstream-channel"]').trigger('click');await flushPromises()
 await w.get('[data-testid="channel-remark"]').setValue('新备注');await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 vi.mocked(getUpstreamChannel).mockRejectedValueOnce(new Error('readback offline'))
 await w.get('[data-testid="save-upstream-channel"]').trigger('click');await flushPromises()
 expect(w.emitted('changed')).toBeUndefined();expect(w.get('[data-testid="channel-entity-error"]').exists()).toBe(true);expect((w.get('[data-testid="channel-remark"]').element as HTMLTextAreaElement).value).toBe('新备注');expect(w.get('[data-testid="save-upstream-channel"]').attributes('disabled')).toBeDefined()
 vi.mocked(getUpstreamChannel).mockResolvedValue({...entity,remark:'别人保存的备注',revision:5})
 await w.findAll('button').find(b=>b.text()==='upstreamEntities.readLatest')!.trigger('click');await flushPromises()
 expect(w.text()).toContain('别人保存的备注');expect((w.get('[data-testid="channel-remark"]').element as HTMLTextAreaElement).value).toBe('新备注');expect(w.get('[data-testid="save-upstream-channel"]').attributes('disabled')).toBeDefined()
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true);expect(w.get('[data-testid="save-upstream-channel"]').attributes('disabled')).toBeUndefined();w.unmount()
})

it('loads an enabled simulated cache into the status column and labelled checkbox', async () => {
 const w = mount(UpstreamChannelManager, { props: { expanded: true } })
 await flushPromises()
 expect(w.get('[data-testid="channel-shadow-status"]').text()).toBe('upstreamEntities.promptCacheShadowEnabled')
 await w.get('[data-testid="edit-upstream-channel"]').trigger('click')
 await flushPromises()
 const checkbox = w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]')
 expect(checkbox.element.checked).toBe(true)
 expect(checkbox.element.disabled).toBe(false)
 expect(checkbox.element.closest('label')?.textContent).toContain('upstreamEntities.promptCacheShadow')
 expect(w.get('[data-testid="channel-shadow-latest"]').text()).toContain('upstreamEntities.promptCacheShadowEnabled')
 expect(w.text()).toContain('upstreamEntities.promptCacheShadowHint')
 w.unmount()
})

it('explicitly saves false and confirms it by readback before reporting success', async () => {
 const w = mount(UpstreamChannelManager, { props: { expanded: true } })
 await flushPromises()
 await w.get('[data-testid="edit-upstream-channel"]').trigger('click')
 await flushPromises()
 await w.get('[data-testid="channel-shadow-enabled"]').setValue(false)
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 const disabled = { ...entity, prompt_cache_shadow_enabled: false, revision: 4 }
 vi.mocked(saveUpstreamChannel).mockResolvedValue(disabled)
 let finishReadback!: (value: typeof entity) => void
 vi.mocked(getUpstreamChannel).mockReturnValueOnce(new Promise(resolve => { finishReadback = resolve }))
 vi.mocked(listUpstreamChannels).mockResolvedValue({ items: [disabled], total: 1 })
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(saveUpstreamChannel).toHaveBeenCalledWith(7, {
  code: entity.code, name: entity.name, remark: entity.remark, revision: 3, confirm: true,
  prompt_cache_shadow_enabled: false
 })
 expect(getUpstreamChannel).toHaveBeenLastCalledWith(7)
 expect(w.emitted('changed')).toBeUndefined()
 expect(w.find('[role="status"]').exists()).toBe(false)
 expect(w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]').element.disabled).toBe(true)
 finishReadback(disabled)
 await flushPromises()
 expect(w.emitted('changed')).toHaveLength(1)
 expect(w.get('[role="status"]').text()).toBe('upstreamEntities.saved')
 expect(w.find('[data-testid="channel-entity-draft"]').exists()).toBe(false)
 expect(w.get('[data-testid="channel-shadow-status"]').text()).toBe('upstreamEntities.promptCacheShadowDisabled')
 w.unmount()
})

it('does not retry a conflict, preserves the draft on reread, and shows the latest switch before reconfirmation', async () => {
 const current = { ...entity, prompt_cache_billing_supported: true, prompt_cache_billing_mode: 'upstream' } as const
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(current)
 const w = mount(UpstreamChannelManager, { props: { expanded: true } })
 await flushPromises()
 await w.get('[data-testid="edit-upstream-channel"]').trigger('click')
 await flushPromises()
 const billing = w.get<HTMLSelectElement>('[data-testid="channel-billing-mode"]')
 expect(billing.element.value).toBe('upstream')
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 await billing.setValue('max_cache')
 expect(w.get<HTMLInputElement>('[data-testid="confirm-channel-edit"]').element.checked).toBe(false)
 expect(w.get<HTMLButtonElement>('[data-testid="save-upstream-channel"]').element.disabled).toBe(true)
 await w.get('[data-testid="channel-name"]').setValue('草稿名称')
 await w.get('[data-testid="channel-remark"]').setValue('草稿备注')
 await w.get('[data-testid="channel-shadow-enabled"]').setValue(false)
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 vi.mocked(saveUpstreamChannel).mockRejectedValueOnce({ response: { status: 409 } })
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(w.get('[data-testid="channel-entity-error"]').text()).toBe('upstreamEntities.conflict')
 expect(getUpstreamChannel).toHaveBeenCalledTimes(1)
 expect(w.get<HTMLButtonElement>('[data-testid="save-upstream-channel"]').element.disabled).toBe(true)
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 expect(saveUpstreamChannel).toHaveBeenCalledTimes(1)
 expect(w.emitted('changed')).toBeUndefined()
 expect(w.find('[role="status"]').exists()).toBe(false)

 vi.mocked(getUpstreamChannel).mockResolvedValueOnce({ ...current, name: '别人名称', remark: '别人备注', members: 5, revision: 8 })
 await w.findAll('button').find(b => b.text() === 'upstreamEntities.readLatest')!.trigger('click')
 await flushPromises()
 expect(w.get<HTMLInputElement>('[data-testid="channel-name"]').element.value).toBe('草稿名称')
 expect(w.get<HTMLTextAreaElement>('[data-testid="channel-remark"]').element.value).toBe('草稿备注')
 expect(w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]').element.checked).toBe(false)
 expect(billing.element.value).toBe('max_cache')
 expect(w.get('[data-testid="channel-billing-latest"]').text()).toContain('upstreamEntities.cacheBillingUpstream')
 expect(w.text()).toContain('别人名称 · 别人备注')
 expect(w.text()).toContain('upstreamEntities.impact 5 upstreamEntities.accountsUnit')
 expect(w.get('[data-testid="channel-shadow-latest"]').text()).toContain('upstreamEntities.promptCacheShadowEnabled')
 expect(w.get<HTMLInputElement>('[data-testid="confirm-channel-edit"]').element.checked).toBe(false)
 expect(w.get<HTMLButtonElement>('[data-testid="save-upstream-channel"]').element.disabled).toBe(true)
 expect(saveUpstreamChannel).toHaveBeenCalledTimes(1)

 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 const written = { ...current, prompt_cache_billing_mode: 'max_cache' as const, name: '草稿名称', remark: '草稿备注', members: 5, revision: 9, prompt_cache_shadow_enabled: false }
 vi.mocked(saveUpstreamChannel).mockResolvedValueOnce(written)
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(written)
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(saveUpstreamChannel).toHaveBeenLastCalledWith(7, expect.objectContaining({ revision: 8, confirm: true, prompt_cache_shadow_enabled: false, prompt_cache_billing_mode: 'max_cache' }))
 expect(w.emitted('changed')).toHaveLength(1)
 w.unmount()
})

it('takes another admin\'s saved policy on reread for fields this draft did not change', async () => {
 const current = { ...entity, prompt_cache_billing_supported: true, prompt_cache_billing_mode: 'upstream' } as const
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(current)
 const w = mount(UpstreamChannelManager, { props: { expanded: true } })
 await flushPromises()
 await w.get('[data-testid="edit-upstream-channel"]').trigger('click')
 await flushPromises()
 await w.get('[data-testid="channel-remark"]').setValue('只改备注')
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 vi.mocked(saveUpstreamChannel).mockRejectedValueOnce({ response: { status: 409 } })
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(w.get('[data-testid="channel-entity-error"]').text()).toBe('upstreamEntities.conflict')

 const other = { ...current, name: '别人名称', prompt_cache_billing_mode: 'max_cache' as const, prompt_cache_shadow_enabled: false, revision: 8 }
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(other)
 await w.findAll('button').find(b => b.text() === 'upstreamEntities.readLatest')!.trigger('click')
 await flushPromises()
 expect(w.get<HTMLInputElement>('[data-testid="channel-name"]').element.value).toBe('别人名称')
 expect(w.get<HTMLTextAreaElement>('[data-testid="channel-remark"]').element.value).toBe('只改备注')
 expect(w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]').element.checked).toBe(false)
 expect(w.get<HTMLSelectElement>('[data-testid="channel-billing-mode"]').element.value).toBe('max_cache')

 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 const written = { ...other, remark: '只改备注', revision: 9 }
 vi.mocked(saveUpstreamChannel).mockResolvedValueOnce(written)
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(written)
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(saveUpstreamChannel).toHaveBeenLastCalledWith(7, { code: entity.code, name: '别人名称', remark: '只改备注', revision: 8, confirm: true, prompt_cache_shadow_enabled: false, prompt_cache_billing_mode: 'max_cache' })
 expect(w.emitted('changed')).toHaveLength(1)
 w.unmount()
})

it.each([
 { requested: false, actual: true },
 { requested: true, actual: false },
 { requested: false, actual: undefined }
])('rejects simulated cache readback $actual after requesting $requested', async ({ requested, actual }) => {
 const w = mount(UpstreamChannelManager, { props: { expanded: true } })
 await flushPromises()
 await w.get('[data-testid="edit-upstream-channel"]').trigger('click')
 await flushPromises()
 await w.get('[data-testid="channel-shadow-enabled"]').setValue(requested)
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 const written = { ...entity, revision: 4, prompt_cache_shadow_enabled: requested }
 const fresh = { ...written, prompt_cache_shadow_enabled: actual ?? false }
 if (actual === undefined) Reflect.deleteProperty(fresh, 'prompt_cache_shadow_enabled')
 vi.mocked(saveUpstreamChannel).mockResolvedValueOnce(written)
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(fresh)
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(w.emitted('changed')).toBeUndefined()
 expect(w.find('[role="status"]').exists()).toBe(false)
 expect(w.get('[data-testid="channel-entity-error"]').text()).toBe('upstreamEntities.readbackFailed')
 expect(w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]').element.checked).toBe(requested)
 expect(w.get<HTMLButtonElement>('[data-testid="save-upstream-channel"]').element.disabled).toBe(true)
 expect(saveUpstreamChannel).toHaveBeenCalledTimes(1)
 w.unmount()
})

it.each([false, true])('defaults a new channel to false and explicitly saves %s when list capability is known', async enabled => {
 // A false field still proves backend support; do not infer support from truthiness.
 vi.mocked(listUpstreamChannels).mockResolvedValue({ items: [{ ...entity, prompt_cache_shadow_enabled: false }], total: 1 })
 const w = mount(UpstreamChannelManager, { props: { expanded: true } })
 await flushPromises()
 await w.get('[data-testid="new-upstream-channel"]').trigger('click')
 const checkbox = w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]')
 expect(checkbox.element.checked).toBe(false)
 expect(checkbox.element.disabled).toBe(false)
 await checkbox.setValue(enabled)
 await w.get('[data-testid="channel-code"]').setValue('supplier-new')
 await w.get('[data-testid="channel-name"]').setValue('新渠道')
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 const created = { ...entity, id: 9, code: 'supplier-new', name: '新渠道', remark: '', revision: 1, members: 0, prompt_cache_shadow_enabled: enabled }
 vi.mocked(saveUpstreamChannel).mockResolvedValueOnce(created)
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(created)
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(saveUpstreamChannel).toHaveBeenCalledWith(0, { code: 'supplier-new', name: '新渠道', remark: '', revision: 0, confirm: true, prompt_cache_shadow_enabled: enabled })
 expect(getUpstreamChannel).toHaveBeenCalledWith(9)
 expect(w.emitted('changed')).toHaveLength(1)
 w.unmount()
})

it('disables unavailable legacy switches while allowing other fields to save without sending the field', async () => {
 const legacy = { ...entity }
 Reflect.deleteProperty(legacy, 'prompt_cache_shadow_enabled')
 vi.mocked(listUpstreamChannels).mockResolvedValue({ items: [legacy], total: 1 })
 vi.mocked(getUpstreamChannel).mockResolvedValue(legacy)
 const w = mount(UpstreamChannelManager, { props: { expanded: true } })
 await flushPromises()
 expect(w.get('[data-testid="channel-shadow-status"]').text()).toBe('upstreamEntities.promptCacheShadowNotAvailable')
 await w.get('[data-testid="edit-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]').element.disabled).toBe(true)
 expect(w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]').element.checked).toBe(false)
 expect(w.get('[data-testid="channel-shadow-unavailable"]').text()).toBe('upstreamEntities.promptCacheShadowUnavailable')
 expect(w.get('[data-testid="channel-shadow-latest"]').text()).toContain('upstreamEntities.promptCacheShadowNotAvailable')
 expect(w.get<HTMLInputElement>('[data-testid="channel-name"]').element.disabled).toBe(false)
 await w.get('[data-testid="channel-remark"]').setValue('兼容旧接口')
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 const updated = { ...legacy, remark: '兼容旧接口', revision: 4 }
 vi.mocked(saveUpstreamChannel).mockResolvedValueOnce(updated)
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(updated)
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(saveUpstreamChannel).toHaveBeenCalledWith(7, { code: entity.code, name: entity.name, remark: '兼容旧接口', revision: 3, confirm: true })
 expect(w.emitted('changed')).toHaveLength(1)
 w.unmount()
})

it('remembers observed backend support when search results become empty', async () => {
 const w = mount(UpstreamChannelManager, { props: { expanded: true } })
 await flushPromises()
 vi.mocked(listUpstreamChannels).mockResolvedValueOnce({ items: [], total: 0 })
 await w.get('input[placeholder="upstreamEntities.search"]').setValue('no-match')
 await w.findAll('button').find(b => b.text() === 'upstreamEntities.load')!.trigger('click')
 await flushPromises()
 await w.get('[data-testid="new-upstream-channel"]').trigger('click')
 expect(w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]').element.disabled).toBe(false)
 expect(w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]').element.checked).toBe(false)
 expect(w.find('[data-testid="channel-shadow-unavailable"]').exists()).toBe(false)
 w.unmount()
})

it.each(['empty', 'legacy'])('keeps new channels off and omits the field when the list is %s', async capability => {
 const legacy = { ...entity }
 Reflect.deleteProperty(legacy, 'prompt_cache_shadow_enabled')
 const items = capability === 'empty' ? [] : [legacy]
 vi.mocked(listUpstreamChannels).mockResolvedValue({ items, total: items.length })
 const w = mount(UpstreamChannelManager, { props: { expanded: true } })
 await flushPromises()
 await w.get('[data-testid="new-upstream-channel"]').trigger('click')
 expect(w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]').element.disabled).toBe(true)
 expect(w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]').element.checked).toBe(false)
 expect(w.find('[data-testid="channel-shadow-unavailable"]').exists()).toBe(true)
 await w.get('[data-testid="channel-code"]').setValue('supplier-new')
 await w.get('[data-testid="channel-name"]').setValue('新渠道')
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 const created = { ...legacy, id: 9, code: 'supplier-new', name: '新渠道', remark: '', revision: 1, members: 0 }
 vi.mocked(saveUpstreamChannel).mockResolvedValueOnce(created)
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(created)
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(saveUpstreamChannel).toHaveBeenCalledWith(0, { code: 'supplier-new', name: '新渠道', remark: '', revision: 0, confirm: true })
 expect(w.emitted('changed')).toHaveLength(1)
 w.unmount()
})

const supportedChannel: UpstreamChannelDetail = {
 ...entity, prompt_cache_billing_supported: true, prompt_cache_billing_mode: 'max_cache'
}
const defaultClients = {
 mode: 'blacklist' as const, blacklist: ['ZCode', 'claude', 'Go-http-client', 'python-httpx'], whitelist: ['codex']
}
const openManager = async () => {
 const wrapper = mount(UpstreamChannelManager, { props: { expanded: true } })
 await flushPromises()
 return wrapper
}

it.each(['upstream', 'max_cache'] as const)('creates with %s using explicit support from an empty list', async mode => {
 vi.mocked(listUpstreamChannels).mockResolvedValue({ items: [], total: 0, prompt_cache_billing_supported: true })
 const w = await openManager()
 await w.get('[data-testid="new-upstream-channel"]').trigger('click')
 const policy = w.get<HTMLSelectElement>('[data-testid="channel-billing-mode"]')
 expect(policy.element.disabled).toBe(false)
 expect(policy.element.value).toBe('upstream')
 expect(w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]').element.disabled).toBe(true)
 await policy.setValue(mode)
 await w.get('[data-testid="channel-code"]').setValue('test')
 await w.get('[data-testid="channel-name"]').setValue('Test')
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 const created = { ...supportedChannel, code: 'test', name: 'Test', remark: '', revision: 1, prompt_cache_billing_mode: mode, prompt_cache_client_policy: defaultClients }
 vi.mocked(saveUpstreamChannel).mockResolvedValueOnce(created)
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(created)
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(saveUpstreamChannel).toHaveBeenCalledWith(0, { code: 'test', name: 'Test', remark: '', revision: 0, confirm: true, prompt_cache_billing_mode: mode, prompt_cache_client_policy: defaultClients })
 expect(getUpstreamChannel).toHaveBeenCalledWith(created.id)
 expect(w.emitted('changed')).toHaveLength(1)
 w.unmount()
})

it('keeps independent client lists across modes, invalidates confirmation and saves an empty whitelist', async () => {
 const channel = { ...supportedChannel, prompt_cache_client_policy: defaultClients }
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(channel)
 const w = await openManager()
 await w.get('[data-testid="edit-upstream-channel"]').trigger('click')
 await flushPromises()
 const rules = () => w.get<HTMLTextAreaElement>('[data-testid="channel-client-list"]')
 expect(w.get<HTMLInputElement>('[data-testid="channel-client-blacklist"]').element.checked).toBe(true)
 expect(rules().element.value).toBe(defaultClients.blacklist.join('\n'))
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 await rules().setValue('ZCode/，claude\nzcode, Orca, @vendor/tool')
 expect(w.get<HTMLInputElement>('[data-testid="confirm-channel-edit"]').element.checked).toBe(false)
 await w.get('[data-testid="channel-client-all"]').setValue(true)
 expect(w.find('[data-testid="channel-client-list"]').exists()).toBe(false)
 await w.get('[data-testid="channel-client-whitelist"]').setValue(true)
 expect(rules().element.value).toBe('codex')
 await rules().setValue(' ')
 expect(w.text()).toContain('upstreamEntities.cacheClientEmptyWhitelist')
 const policy = { mode: 'whitelist' as const, blacklist: ['ZCode/', 'claude', 'Orca', '@vendor/tool'], whitelist: [] }
 const normalized = { ...policy, blacklist: ['ZCode', 'claude', 'Orca', '@vendor/tool'] }
 const savedChannel = { ...channel, revision: 4, prompt_cache_client_policy: normalized }
 vi.mocked(saveUpstreamChannel).mockResolvedValueOnce(savedChannel)
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(savedChannel)
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(saveUpstreamChannel).toHaveBeenCalledWith(7, expect.objectContaining({ prompt_cache_client_policy: policy }))
 expect(w.emitted('changed')).toHaveLength(1)
 w.unmount()
})

it('rereads a concurrent whitelist change without dropping the edited blacklist, and verifies both on save', async () => {
 const channel = { ...supportedChannel, prompt_cache_client_policy: defaultClients }
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(channel)
 const w = await openManager()
 await w.get('[data-testid="edit-upstream-channel"]').trigger('click')
 await flushPromises()
 for (const invalid of ['bad*', 'ZCode/4.2.0', 'x'.repeat(81), Array.from({ length: 65 }, (_, i) => 'cli' + i).join(',')]) {
  await w.get('[data-testid="channel-client-list"]').setValue(invalid)
  await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
  expect(w.get<HTMLButtonElement>('[data-testid="save-upstream-channel"]').element.disabled).toBe(true)
 }
 await w.get('[data-testid="channel-client-list"]').setValue('HAPI')
 const changed = { ...defaultClients, mode: 'whitelist' as const, whitelist: ['codex', 'pi'] }
 const fresh = { ...channel, revision: 8, prompt_cache_client_policy: changed }
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(fresh)
 await w.findAll('button').find(button => button.text() === 'upstreamEntities.readLatest')!.trigger('click')
 await flushPromises()
 expect(w.get<HTMLTextAreaElement>('[data-testid="channel-client-list"]').element.value).toBe('codex\npi')
 await w.get('[data-testid="channel-client-all"]').setValue(true)
 const policy = { ...changed, mode: 'all' as const, blacklist: ['HAPI'] }
 vi.mocked(saveUpstreamChannel).mockResolvedValueOnce({ ...fresh, prompt_cache_client_policy: policy })
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce({ ...fresh, prompt_cache_client_policy: { ...policy, whitelist: [] } })
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(saveUpstreamChannel).toHaveBeenCalledWith(7, expect.objectContaining({ revision: 8, prompt_cache_client_policy: policy }))
 expect(w.emitted('changed')).toBeUndefined()
 expect(w.get('[data-testid="channel-entity-error"]').text()).toBe('upstreamEntities.readbackFailed')
 w.unmount()
})

it.each([
 ['old server', {}],
 ['replica', { prompt_cache_billing_supported: false, prompt_cache_billing_mode: 'upstream' }],
 ['missing support flag', { prompt_cache_billing_mode: 'max_cache' }],
 ['unknown capability', { prompt_cache_billing_supported: 'true', prompt_cache_billing_mode: 'max_cache' }],
 ['omitted mode', { prompt_cache_billing_supported: true }],
 ['unknown mode', { prompt_cache_billing_supported: true, prompt_cache_billing_mode: 'future' }]
] as const)('omits the policy and permits other edits for %s detail', async (_case, response) => {
 vi.mocked(listUpstreamChannels).mockResolvedValue({ items: [supportedChannel], total: 1, prompt_cache_billing_supported: true })
 const detail = { ...entity, ...response } as UpstreamChannelDetail
 vi.mocked(getUpstreamChannel).mockResolvedValue(detail)
 const w = await openManager()
 expect(w.get('[data-testid="channel-billing-status"]').text()).toBe('upstreamEntities.cacheBillingMax')
 await w.get('[data-testid="edit-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(w.get<HTMLSelectElement>('[data-testid="channel-billing-mode"]').element.disabled).toBe(true)
 expect(w.find('[data-testid="channel-client-policy"]').exists()).toBe(false)
 // A replica rejects the shadow switch too; other servers still accept it.
 const replica = _case === 'replica'
 expect(w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]').element.disabled).toBe(replica)
 expect(w.find('[data-testid="channel-shadow-unavailable"]').exists()).toBe(replica)
 await w.get('[data-testid="channel-remark"]').setValue('updated')
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 const written = { ...detail, remark: 'updated', revision: 4 }
 vi.mocked(saveUpstreamChannel).mockResolvedValueOnce(written)
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(written)
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(saveUpstreamChannel).toHaveBeenCalledWith(7, { code: entity.code, name: entity.name, remark: 'updated', revision: 3, confirm: true, ...(replica ? {} : { prompt_cache_shadow_enabled: true }) })
 expect(w.emitted('changed')).toHaveLength(1)
 w.unmount()
})

it('shows the shadow switch as unavailable on a replica list and keeps new channels off', async () => {
 vi.mocked(listUpstreamChannels).mockResolvedValue({ items: [entity], total: 1, prompt_cache_billing_supported: false })
 const w = mount(UpstreamChannelManager, { props: { expanded: true } })
 await flushPromises()
 expect(w.get('[data-testid="channel-shadow-status"]').text()).toBe('upstreamEntities.promptCacheShadowNotAvailable')
 await w.get('[data-testid="new-upstream-channel"]').trigger('click')
 expect(w.get<HTMLInputElement>('[data-testid="channel-shadow-enabled"]').element.disabled).toBe(true)
 expect(w.find('[data-testid="channel-shadow-unavailable"]').exists()).toBe(true)
 w.unmount()
})

it.each([false, undefined, 'true'])('requiring explicit list support drops an open new draft’s stale confirmation after list reports %s', async flag => {
 vi.mocked(listUpstreamChannels).mockResolvedValueOnce({ items: [supportedChannel], total: 1, prompt_cache_billing_supported: true })
 const w = await openManager()
 await w.get('[data-testid="new-upstream-channel"]').trigger('click')
 await w.get('[data-testid="channel-code"]').setValue('new')
 await w.get('[data-testid="channel-name"]').setValue('New')
 await w.get('[data-testid="channel-billing-mode"]').setValue('max_cache')
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 vi.mocked(listUpstreamChannels).mockResolvedValueOnce({ items: [supportedChannel], total: 1, prompt_cache_billing_supported: flag as boolean | undefined })
 await w.findAll('button').find(button => button.text() === 'upstreamEntities.load')!.trigger('click')
 await flushPromises()
 expect(w.get<HTMLSelectElement>('[data-testid="channel-billing-mode"]').element.disabled).toBe(true)
 expect(w.get<HTMLInputElement>('[data-testid="confirm-channel-edit"]').element.checked).toBe(false)
 const created = { ...entity, code: 'new', name: 'New', remark: '', prompt_cache_shadow_enabled: false }
 vi.mocked(saveUpstreamChannel).mockResolvedValueOnce(created)
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(created)
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(saveUpstreamChannel).toHaveBeenCalledWith(0, { code: 'new', name: 'New', remark: '', revision: 0, confirm: true, prompt_cache_shadow_enabled: false })
 expect(w.emitted('changed')).toHaveLength(1)
 w.unmount()
})

it.each([
 ['PUT', 'mode mismatch', { prompt_cache_billing_mode: 'max_cache' }],
 ['PUT', 'omitted support', { prompt_cache_billing_supported: undefined }],
 ['GET', 'mode mismatch', { prompt_cache_billing_mode: 'max_cache' }],
 ['GET', 'omitted mode', { prompt_cache_billing_mode: undefined }],
 ['GET', 'replica', { prompt_cache_billing_supported: false }]
] as const)('keeps the pending edit when %s returns %s', async (method, _case, mismatch) => {
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(supportedChannel)
 const w = await openManager()
 await w.get('[data-testid="edit-upstream-channel"]').trigger('click')
 await flushPromises()
 const policy = w.get<HTMLSelectElement>('[data-testid="channel-billing-mode"]')
 expect(policy.element.value).toBe('max_cache')
 await policy.setValue('upstream')
 await w.get('[data-testid="confirm-channel-edit"]').setValue(true)
 const updated = { ...supportedChannel, revision: 4, prompt_cache_billing_mode: 'upstream' as const }
 const inconsistent = { ...updated, ...mismatch }
 vi.mocked(saveUpstreamChannel).mockResolvedValueOnce(method === 'PUT' ? inconsistent : updated)
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(method === 'GET' ? inconsistent : updated)
 await w.get('[data-testid="save-upstream-channel"]').trigger('click')
 await flushPromises()
 expect(getUpstreamChannel).toHaveBeenCalledTimes(2)
 expect(saveUpstreamChannel).toHaveBeenCalledWith(7, expect.objectContaining({ prompt_cache_billing_mode: 'upstream' }))
 expect(w.emitted('changed')).toBeUndefined()
 expect(w.get('[data-testid="channel-entity-error"]').text()).toBe('upstreamEntities.readbackFailed')
 expect(w.get<HTMLButtonElement>('[data-testid="save-upstream-channel"]').element.disabled).toBe(true)
 expect(policy.element.value).toBe('upstream')
 expect(policy.element.disabled).toBe(method === 'GET' && (_case === 'replica' || _case === 'omitted mode'))
 w.unmount()
})

it('invalidates confirmation immediately when policy changes before the checkbox rerenders', async () => {
 vi.mocked(getUpstreamChannel).mockResolvedValueOnce(supportedChannel)
 // jsdom dispatches native checkbox activation events on connected inputs.
 const host = document.body.appendChild(document.createElement('div'))
 const w = mount(UpstreamChannelManager, { attachTo: host, props: { expanded: true } })
 await flushPromises()
 await w.get('[data-testid="edit-upstream-channel"]').trigger('click')
 await flushPromises()
 const confirmation = () => w.get<HTMLInputElement>('[data-testid="confirm-channel-edit"]').element
 const policy = w.get<HTMLSelectElement>('[data-testid="channel-billing-mode"]').element
 const save = w.get<HTMLButtonElement>('[data-testid="save-upstream-channel"]').element
 confirmation().click()
 policy.value = 'upstream'
 policy.dispatchEvent(new Event('change', { bubbles: true }))
 await flushPromises()
 expect(confirmation().checked).toBe(false)
 expect(save.disabled).toBe(true)

 confirmation().click()
 await flushPromises()
 expect(save.disabled).toBe(false)
 policy.value = 'max_cache'
 policy.dispatchEvent(new Event('change', { bubbles: true }))
 save.click()
 expect(saveUpstreamChannel).not.toHaveBeenCalled()
 await flushPromises()
 expect(confirmation().checked).toBe(false)
 expect(save.disabled).toBe(true)
 w.unmount()
 host.remove()
})
