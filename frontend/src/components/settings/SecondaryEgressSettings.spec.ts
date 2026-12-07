import { mount, flushPromises } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { expect, it, vi } from 'vitest'
import SecondaryEgressSettings from './SecondaryEgressSettings.vue'
import zh from '@/i18n/locales/zh'
const api = vi.hoisted(() => ({ listSecondaryEgress: vi.fn(), updateSecondaryEgress: vi.fn() }))
const notices = vi.hoisted(() => ({ showSuccess: vi.fn(), showError: vi.fn() }))
vi.mock('@/api/admin/settings', () => api)
vi.mock('@/stores', () => ({ useAppStore: () => notices }))
it('edits an ordered forwarding proxy list for only the selected paired site', async () => {
  api.listSecondaryEgress.mockResolvedValue([{
    node: 'office',
    processing_proxy_url: '',
    forward_proxy_url: 'http://proxy:17982',
    forward_proxies: [{ url: 'http://proxy:17982', priority: 10 }],
  }])
  api.updateSecondaryEgress.mockImplementation(async (_node, settings) => settings)
  const w = mount(SecondaryEgressSettings, { global: { plugins: [createI18n({ legacy: false, locale: 'zh', messages: { zh } })] } })
  await flushPromises()
  let inputs = w.findAll('input')
  await inputs[0].setValue('http://proxy:9101')
  await inputs[1].setValue('20')
  await inputs[2].setValue('http://proxy:9103')
  const add = w.findAll('button').find(button => button.text() === '添加代理')!
  await add.trigger('click')
  inputs = w.findAll('input')
  await inputs[3].setValue('10')
  await inputs[4].setValue('http://proxy:9102')
  const save = w.findAll('button').find(button => button.text() === '保存')!
  await save.trigger('click')
  await flushPromises()
  expect(api.updateSecondaryEgress).toHaveBeenCalledWith('office', {
    processing_proxy_url: 'http://proxy:9101',
    forward_proxy_url: 'http://proxy:9102',
    forward_proxies: [
      { url: 'http://proxy:9102', priority: 10 },
      { url: 'http://proxy:9103', priority: 20 },
    ],
  })
  expect(notices.showSuccess).toHaveBeenCalledOnce()
  w.unmount()
})
