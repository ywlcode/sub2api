import { flushPromises, mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { describe, expect, it, vi } from 'vitest'
import { defineComponent, h, Teleport } from 'vue'
import { createI18n } from 'vue-i18n'
import { createMemoryHistory, createRouter, RouterLink } from 'vue-router'
import App from '@/App.vue'
import NewFeatureBadge from '@/components/common/NewFeatureBadge.vue'
import zhCommon from '@/i18n/locales/zh/common'
import { useAppStore } from '@/stores/app'

vi.mock('@/api/setup', () => ({ getSetupStatus: async () => ({ needs_setup: false }) }))

const noticePage = defineComponent({
  props: { noticeId: { type: String, required: true } },
  setup(props) {
    return () => h('main', [
      h('h1', props.noticeId),
      h(RouterLink, { to: '/next' }, () => 'Next'),
      h(NewFeatureBadge, { noticeId: props.noticeId, userId: 41 }),
      h(Teleport, { to: 'body' }, [
        h(NewFeatureBadge, { noticeId: props.noticeId, userId: 41, compact: true }),
      ]),
    ])
  },
})

describe('release notices in the application', () => {
  it.each([false, true])('hides existing and future notices across navigation (returning admin: %s)', async (returning) => {
    const key = 'sub2api:new-feature-notices:v1:41'
    if (returning) localStorage.setItem(key, '["earlier-release"]')
    else localStorage.removeItem(key)
    const pinia = createPinia()
    vi.spyOn(useAppStore(pinia), 'fetchPublicSettings').mockResolvedValue(null)
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [
        { path: '/', component: noticePage, props: { noticeId: 'current-release' } },
        { path: '/next', component: noticePage, props: { noticeId: 'future-release' } },
      ],
    })
    await router.push('/')
    const host = document.body.appendChild(document.createElement('div'))
    const wrapper = mount(App, {
      attachTo: host,
      global: {
        plugins: [pinia, router, createI18n({ legacy: false, locale: 'zh', messages: { zh: zhCommon } })],
        stubs: { Toast: true, NavigationProgress: true, AnnouncementPopup: true, AdminComplianceDialog: true },
      },
    })
    try {
      expect(wrapper.get('h1').text()).toBe('current-release')
      expect(document.querySelector('[data-testid="new-feature-badge"]')).toBeNull()
      await wrapper.get('a').trigger('click')
      await flushPromises()
      expect(wrapper.get('h1').text()).toBe('future-release')
      expect(document.querySelector('[data-testid="new-feature-badge"]')).toBeNull()
      expect(pinia.state.value).not.toHaveProperty('newFeatureNotices')
    } finally {
      wrapper.unmount()
      host.remove()
      localStorage.removeItem(key)
    }
  })
})
