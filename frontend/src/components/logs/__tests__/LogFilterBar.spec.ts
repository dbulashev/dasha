import { beforeEach, describe, expect, it } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { createI18n } from 'vue-i18n'
import { createMemoryHistory, createRouter } from 'vue-router'
import { createVuetify } from 'vuetify'
import * as components from 'vuetify/components'
import * as directives from 'vuetify/directives'
import { flushPromises, mount } from '@vue/test-utils'

import enUS from '@/locales/en_US.json'
import LogFilterBar from '@/components/logs/LogFilterBar.vue'
import type { LogFilters } from '@/components/logs/types'

globalThis.ResizeObserver = class {
  observe() {}
  unobserve() {}
  disconnect() {}
} as unknown as typeof ResizeObserver

const HOUR = 60 * 60 * 1000

async function open(query: Record<string, string>) {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [{ path: '/logs', component: { template: '<div />' } }],
  })
  await router.push({ path: '/logs', query })

  const wrapper = mount(LogFilterBar, {
    props: { hosts: ['db-1', 'db-2'], streams: ['postgresql'], loading: false },
    global: {
      plugins: [
        router,
        createVuetify({ components, directives }),
        createI18n({ legacy: false, locale: 'en_US', messages: { en_US: enUS } }),
      ],
    },
  })
  await flushPromises()

  const searches = (wrapper.emitted('search') ?? []) as [LogFilters][]
  expect(searches).toHaveLength(1)

  const f = searches[0][0]
  return { ...f, hours: (Date.parse(f.to) - Date.parse(f.from)) / HOUR }
}

describe('LogFilterBar preset links', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    localStorage.clear()
  })

  it.each([
    ['without a host', {}, ''],
    ['with a host', { log_host: 'db-2' }, 'db-2'],
    ['with a host the cluster does not have', { log_host: 'gone' }, ''],
  ])('searches a day %s', async (_, query, host) => {
    const f = await open({ preset: 'checkpoint', ...query })

    expect(f).toMatchObject({ preset: 'checkpoint', includes: ['point'], host, hours: 24 })
  })

  it('keeps the window of a saved search', async () => {
    const f = await open({
      preset: 'checkpoint',
      message: 'point',
      severity: 'LOG',
      range: '3h',
      log_host: 'db-1',
    })

    expect(f).toMatchObject({ preset: 'checkpoint', host: 'db-1', hours: 3 })
  })
})
