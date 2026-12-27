import { beforeEach, describe, expect, it, vi } from 'vitest'
import { ref } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { createI18n } from 'vue-i18n'
import { createMemoryHistory, createRouter } from 'vue-router'
import { createVuetify } from 'vuetify'
import * as components from 'vuetify/components'
import * as directives from 'vuetify/directives'
import { flushPromises, mount } from '@vue/test-utils'

import enUS from '@/locales/en_US.json'
import type {
  LogComparedWindow,
  LogInsights,
  LogPlanComparison,
  LogPlanCurrentStatement,
  LogPlanRegression,
  LogPlansOnlyInCurrent,
  PlanDurationStats,
} from '@/api/models'

const getLogsPlansCompare = vi.fn()
const hostName = ref('page-host')

vi.mock('@/api/gen/default/default', () => ({
  getLogsPlansCompare: (...args: unknown[]) => getLogsPlansCompare(...args),
}))

vi.mock('@/composables/useClusterInfo', () => ({
  useClusterInfo: () => ({ hostName }),
}))

import PlanRegressions from '@/components/logs/insights/PlanRegressions.vue'

globalThis.ResizeObserver = class {
  observe() {}
  unobserve() {}
  disconnect() {}
} as unknown as typeof ResizeObserver

const vuetify = createVuetify({ components, directives })
const i18n = createI18n({ legacy: false, locale: 'en_US', messages: { en_US: enUS } })

const texts = enUS.logs.insights.compare

const CURRENT = { from: '2026-12-20T11:00:00.000Z', to: '2026-12-20T12:00:00.000Z' }
const BASELINE = { from: '2026-12-20T10:00:00.000Z', to: '2026-12-20T11:00:00.000Z' }

// Beyond Number.MAX_SAFE_INTEGER: a query_id must survive as a string.
const QUERY_ID = '-5881493265671377279'

function comparedWindow(
  bounds: { from: string; to: string },
  over: Partial<LogInsights> = {},
  notParsed = 0,
): LogComparedWindow {
  return {
    ...bounds,
    summary: {
      scanned: 100,
      partial: false,
      partial_reasons: [],
      plans: {
        records: 10,
        parsed: 10,
        not_parsed: notParsed ? [{ code: 'parse_error', count: notParsed }] : [],
        without_query_id: 0,
        total_groups: 1,
        total_duration_ms: 1000,
        max_duration_ms: 100,
        groups: [],
        dormant: [],
      },
      ...over,
    },
  }
}

function statement(over: Partial<LogPlanCurrentStatement> = {}): LogPlanCurrentStatement {
  return {
    query_id: QUERY_ID,
    query_text: 'SELECT * FROM orders',
    count: 40,
    sum_ms: 200000,
    p50_ms: 4900,
    p95_ms: 5600,
    ...over,
  }
}

function onlyInCurrent(over: Partial<LogPlansOnlyInCurrent> = {}): LogPlansOnlyInCurrent {
  return { statements: [], total: 0, other_query_id: 0, ...over }
}

function regression(over: Partial<LogPlanRegression> = {}): LogPlanRegression {
  const durations = { p50_ms: 10, p95_ms: 20 } as PlanDurationStats

  return {
    query_id: '7',
    query_text: 'SELECT 1',
    reasons: ['more_slow_runs'],
    severity: 'MEDIUM',
    added_hashes: [],
    removed_hashes: [],
    added_indexes: [],
    lost_indexes: [],
    current: durations,
    baseline: durations,
    current_count: 450,
    baseline_count: 2,
    current_total_count: 500,
    baseline_total_count: 3,
    count_ratio: 166.7,
    p50_ratio: 1,
    p95_ratio: 1,
    ...over,
  }
}

function comparison(over: Partial<LogPlanComparison> = {}): LogPlanComparison {
  return {
    partial: false,
    current: comparedWindow(CURRENT),
    baseline: comparedWindow(BASELINE),
    regressions: [],
    only_in_current: onlyInCurrent(),
    ...over,
  }
}

async function render(data: LogPlanComparison, props: { host?: string; queryId?: string } = {}) {
  getLogsPlansCompare.mockResolvedValue({ status: 200, data })

  const page = { template: '<div />' }
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/log-insights/:clustername?', name: 'log-insights', component: page },
      { path: '/query-report/:clustername?', name: 'query-report', component: page },
    ],
  })
  await router.push('/log-insights/c1?host=page-host&db=app')

  const wrapper = mount(PlanRegressions, {
    props: {
      clusterName: 'c1',
      serviceType: 'postgresql',
      ...CURRENT,
      // A linked baseline makes the comparison run on mount.
      initialBaseline: { mode: 'previous', from: '', to: '' },
      ...props,
    },
    global: { plugins: [vuetify, i18n, router] },
  })
  await flushPromises()

  const link = (path: string) => {
    const a = wrapper
      .findAll('[data-testid="current-only-statement"] a')
      .find((el) => el.attributes('href')?.startsWith(path))
    if (!a) return null

    const url = new URL(a.attributes('href') ?? '', 'http://localhost')
    return {
      path: url.pathname,
      query: Object.fromEntries(url.searchParams),
      target: a.attributes('target'),
    }
  }

  return { wrapper, link }
}

describe('PlanRegressions', () => {
  beforeEach(() => {
    localStorage.clear()
    hostName.value = 'page-host'
    setActivePinia(createPinia())
    vi.clearAllMocks()
  })

  describe('without regressions', () => {
    it('says nothing got worse when the list is empty too', async () => {
      const { wrapper } = await render(comparison())

      expect(wrapper.text()).toContain(texts.noRegressions)
      expect(wrapper.text()).not.toContain(texts.onlyCurrent.title)
    })

    it.each([
      ['statements', onlyInCurrent({ statements: [statement()], total: 1 })],
      ['statements under another query_id', onlyInCurrent({ other_query_id: 4 })],
    ])('limits the claim to shared statements with %s', async (_, list) => {
      const { wrapper } = await render(comparison({ only_in_current: list }))

      expect(wrapper.text()).toContain(texts.noRegressionsShared)
      expect(wrapper.text()).not.toContain(texts.noRegressions)
      expect(wrapper.text()).toContain(texts.onlyCurrent.title)
    })

    it('names a baseline cut short', async () => {
      const { wrapper } = await render(
        comparison({ only_in_current: onlyInCurrent({ skipped_reason: 'baseline_partial' }) }),
      )

      expect(wrapper.text()).toContain(texts.noRegressionsShared)
      expect(wrapper.text()).toContain(texts.onlyCurrent.skipped.baseline_partial)
    })

    it('makes no claim against a baseline without plans', async () => {
      const { wrapper } = await render(
        comparison({
          baseline: comparedWindow(BASELINE, {}, 3),
          only_in_current: onlyInCurrent({ skipped_reason: 'baseline_no_plans' }),
        }),
      )

      expect(wrapper.text()).not.toContain(texts.noRegressions)
      expect(wrapper.text()).not.toContain(texts.noRegressionsShared)
      expect(wrapper.text()).toContain(texts.onlyCurrent.skipped.baseline_no_plans)
      expect(wrapper.text()).toContain('Plans not parsed in the baseline: 3.')
    })

    it('speaks of the one statement compared', async () => {
      const { wrapper } = await render(
        comparison({ only_in_current: onlyInCurrent({ skipped_reason: 'baseline_no_plans' }) }),
        { queryId: QUERY_ID },
      )

      expect(wrapper.text()).toContain(texts.onlyCurrent.skippedStatement)
      expect(wrapper.text()).not.toContain(texts.onlyCurrent.skipped.baseline_no_plans)
    })
  })

  it('shows the list under the regressions', async () => {
    const { wrapper } = await render(
      comparison({
        regressions: [regression()],
        only_in_current: onlyInCurrent({ statements: [statement()], total: 1 }),
      }),
    )
    const text = wrapper.text()

    expect(text).not.toContain(texts.noRegressions)
    expect(text).not.toContain(texts.noRegressionsShared)
    expect(text.indexOf(texts.onlyCurrent.title)).toBeGreaterThan(
      text.indexOf(texts.reason.more_slow_runs),
    )
  })

  describe('slow runs', () => {
    it('shows the plans of every shape', async () => {
      const { wrapper } = await render(comparison({ regressions: [regression()] }))
      const cell = wrapper.get('[data-testid="slow-runs"]').text()

      expect(cell).toContain('3 → 500')
      expect(cell).toContain('167×')
      expect(cell).not.toContain('the baseline rate')
    })

    it('says the ratio compares rates when the windows differ in length', async () => {
      const { wrapper } = await render(
        comparison({
          baseline: comparedWindow({ ...BASELINE, from: '2026-12-20T09:00:00.000Z' }),
          regressions: [regression()],
        }),
      )

      expect(wrapper.get('[data-testid="slow-runs"]').text()).toContain('167× the baseline rate')
    })

    it('has no cell without the reason', async () => {
      const { wrapper } = await render(
        comparison({ regressions: [regression({ reasons: ['slower'] })] }),
      )

      expect(wrapper.find('[data-testid="slow-runs"]').exists()).toBe(false)
    })
  })

  describe('the list', () => {
    const list = onlyInCurrent({ statements: [statement()], total: 14, other_query_id: 2 })

    it('explains what it holds and what it leaves out', async () => {
      const configuration = { instance: 'db-1', auto_explain: true, log_min_duration_ms: 1000 }
      const { wrapper } = await render(
        comparison({
          baseline: comparedWindow(BASELINE, { configuration }, 3),
          only_in_current: list,
        }),
      )
      const text = wrapper.text()

      expect(text).toContain(texts.onlyCurrent.caption)
      expect(text).toMatch(/Current threshold on db-1: 1\D?000 ms\./)
      expect(text).toContain('Showing 1 of 14.')
      expect(text).toContain('Plans not parsed in the baseline: 3.')
      expect(text).toContain('Neither shown nor compared: 2.')
    })

    it('shows no threshold when every statement is logged', async () => {
      const configuration = { instance: 'db-1', auto_explain: true, log_min_duration_ms: 0 }
      const { wrapper } = await render(
        comparison({
          baseline: comparedWindow(BASELINE, { configuration }),
          only_in_current: list,
        }),
      )

      expect(wrapper.text()).not.toContain('Current threshold')
    })

    it('links to the stored scan in a new tab', async () => {
      const { link } = await render(
        comparison({
          current: comparedWindow(CURRENT, { scan_id: 'scan-1' }),
          only_in_current: list,
        }),
      )

      expect(link('/log-insights')).toEqual({
        path: '/log-insights/c1',
        query: {
          host: 'page-host',
          db: 'app',
          query_id: QUERY_ID,
          scan_id: 'scan-1',
          tab: 'plans',
          range: 'custom',
          ...CURRENT,
        },
        target: '_blank',
      })
    })

    it('links to the window when no scan was stored', async () => {
      const { link } = await render(comparison({ only_in_current: list }), { host: 'db-2' })

      expect(link('/log-insights')?.query).toEqual({
        host: 'page-host',
        db: 'app',
        query_id: QUERY_ID,
        range: 'custom',
        ...CURRENT,
        log_host: 'db-2',
      })
    })

    it.each([
      ['the compared host', 'db-2', 'db-2'],
      ['the host of the page', undefined, 'page-host'],
    ])('opens the query report on %s', async (_, host, want) => {
      const { link } = await render(comparison({ only_in_current: list }), { host })

      expect(link('/query-report')).toMatchObject({
        path: '/query-report/c1',
        query: { host: want, queryid: QUERY_ID, scope: 'instance' },
      })
    })

    it('keeps the query report on the host selected when the comparison ran', async () => {
      const { wrapper, link } = await render(comparison({ only_in_current: list }))

      hostName.value = 'other-host'
      await wrapper.vm.$nextTick()

      expect(link('/query-report')?.query.host).toBe('page-host')
    })

    it('has no links for a statement without query_id', async () => {
      const { wrapper } = await render(
        comparison({
          only_in_current: onlyInCurrent({
            statements: [statement({ query_id: undefined })],
            total: 1,
          }),
        }),
      )
      const card = wrapper.get('[data-testid="current-only-statement"]')

      expect(card.text()).toContain('orders')
      expect(card.findAll('a')).toHaveLength(0)
    })
  })
})
