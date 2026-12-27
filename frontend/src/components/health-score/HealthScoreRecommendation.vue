<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRoute } from 'vue-router'
import {
  getHealthScoreHighDeadRatioTables,
  getHealthScoreHorizonBlockingSessions,
  getHealthScoreLowHotUpdateTables,
  getHealthScoreTablesAutovacuumOff,
  getHealthScoreXidWraparoundDatabases,
} from '@/api/gen/default/default'
import type { HealthScoreRecommendation } from '@/api/models/index'
import { fmtNum } from '@/utils/format'
import { useClusterInfo } from '@/composables/useClusterInfo'
import { usePaginatedApiLoader } from '@/composables/useApiLoader'
import PaginationControls from '@/components/PaginationControls.vue'
import { INLINE_SPECS, RULES_WITH_INLINE_DETAILS, fmtXidAge } from './inlineDetails'
import { recObjects, type RecObject } from './recObjects'
import HealthScoreObjectList from './HealthScoreObjectList.vue'
import { usePrefsStore } from '@/stores/prefs'
import { useInstanceInfoStore } from '@/stores/instanceInfo'
import { IO_MIN_VERSION_NUM } from '@/components/io/types'

const prefs = usePrefsStore()
const instanceInfoStore = useInstanceInfoStore()

const props = defineProps<{
  rec: HealthScoreRecommendation
  // Drill-down DB from ?database=; distinct from the global ?db= selector, which is the fallback.
  database?: string | null
}>()

const { t, te } = useI18n()
const route = useRoute()
const { clusterName, hostName, databaseName, currentCluster } = useClusterInfo()

// Resolved by the backend: the session's database for activity rules, the snapshot's for per-database ones; null means instance-wide.
const recDatabase = computed(() => props.rec.database || null)

// A session can sit in a database with no pool (not in the cluster config): worth naming, but nothing to route to.
const recDatabaseTracked = computed(() => {
  const dbs = currentCluster.value?.databases
  if (!recDatabase.value || !dbs?.length) return true
  return dbs.includes(recDatabase.value)
})

const effectiveDatabase = computed(
  () =>
    props.database ||
    (recDatabaseTracked.value ? recDatabase.value : null) ||
    databaseName.value ||
    '',
)

const expanded = ref(false)

// Backend sends plain paths like "/queries?tab=stats"; add cluster/host/db context, as App.vue#withQuery does.
const relatedLink = computed(() => {
  const raw = props.rec.related_route
  if (!raw) return null

  const [path, search] = raw.split('?')
  const cluster = (route.params.clustername as string) ?? ''
  const host = route.query.host ? String(route.query.host) : null
  // The finding's own database wins: pages like Running Queries filter by the connected database and would open empty.
  const db = effectiveDatabase.value || (route.query.db ? String(route.query.db) : null)

  const query: Record<string, string> = {}
  if (search) {
    for (const [k, v] of new URLSearchParams(search)) query[k] = v
  }
  if (host) query.host = host
  if (db) query.db = db

  return {
    path: `${path}/${cluster}`,
    query,
  }
})

const LOG_PRESET_BY_RULE: Record<string, string> = {
  deadlocks_rate: 'deadlock',
  requested_checkpoint_ratio: 'checkpoint',
}

const logsLink = computed(() => {
  const preset = LOG_PRESET_BY_RULE[props.rec.rule_id]
  if (!preset || !currentCluster.value?.supports_logs) return null
  const query: Record<string, string> = { preset }
  if (hostName.value) query.log_host = hostName.value
  return { path: `/logs/${clusterName.value}`, query }
})

// pg_stat_io separates a cold bulkread cache from a real miss; PG 16+ only, same gate as the I/O menu item.
const ioLink = computed(() => {
  if (props.rec.rule_id !== 'low_cache_hit_ratio') return null

  const cluster = String(route.params.clustername ?? '')
  const host = String(route.query.host ?? '')
  if ((instanceInfoStore.known(cluster, host)?.VersionNum ?? 0) < IO_MIN_VERSION_NUM) return null

  return { path: `/io/${cluster}`, query: host ? { host } : {} }
})

const i18nBase = computed(() => `healthScore.recommendations.${props.rec.rule_id}`)

const i18nContext = computed<Record<string, unknown>>(() => {
  const raw = props.rec.metric_value
  // Rounded for display: raw values carry full float precision. metric_pct is for rules whose
  // metric_value is a 0..1 ratio (HOT, newpage, requested_checkpoints, lock_pool_saturation).
  const ctx: Record<string, unknown> = {
    metric_value: fmtNum(raw),
    metric_pct: Number.isFinite(raw) ? (raw * 100).toFixed(1) : raw,
  }
  for (const [key, val] of Object.entries(props.rec.context ?? {})) {
    ctx[key] = fmtNum(val)
  }
  return ctx
})

const title = computed(() => t(`${i18nBase.value}.title`, i18nContext.value))
const short = computed(() => t(`${i18nBase.value}.short`, i18nContext.value))
const detailKey = computed(() =>
  props.rec.context?.cold === true && te(`${i18nBase.value}.detailCold`)
    ? `${i18nBase.value}.detailCold`
    : `${i18nBase.value}.detail`,
)
const hasDetail = computed(() => te(detailKey.value))
const detail = computed(() => (hasDetail.value ? t(detailKey.value, i18nContext.value) : ''))

// Rules in RULES_WITH_INLINE_DETAILS fetch a typed dataset when expanded and hide the i18n `sql` snippet;
// ALTER SYSTEM fix rules (autovacuum_disabled, track_counts_disabled, track_io_timing_disabled) keep it, since the SQL is the action.
const hasInline = computed(() => RULES_WITH_INLINE_DETAILS.has(props.rec.rule_id))
const inlineSpec = computed(() => INLINE_SPECS[props.rec.rule_id])

const hasSql = computed(() => !hasInline.value && te(`${i18nBase.value}.sql`))
const sql = computed(() => (hasSql.value ? t(`${i18nBase.value}.sql`, i18nContext.value) : ''))

const inlineError = ref<string | null>(null)

// Lists can be long, so each endpoint is paged with limit/offset instead of capped server-side.
function inlineFetcher(limit: number, offset: number): Promise<{ data: unknown; status: number }> {
  const cluster = clusterName.value as string
  const host = hostName.value as string
  const db = effectiveDatabase.value

  switch (props.rec.rule_id) {
    case 'xid_wraparound_risk':
      return getHealthScoreXidWraparoundDatabases({
        cluster_name: cluster,
        instance: host,
        limit,
        offset,
      })
    case 'tables_with_autovacuum_off':
      return getHealthScoreTablesAutovacuumOff({
        cluster_name: cluster,
        instance: host,
        database: db,
        limit,
        offset,
      })
    case 'low_hot_update_ratio':
      return getHealthScoreLowHotUpdateTables({
        cluster_name: cluster,
        instance: host,
        database: db,
        limit,
        offset,
      })
    case 'high_max_dead_ratio':
      return getHealthScoreHighDeadRatioTables({
        cluster_name: cluster,
        instance: host,
        database: db,
        limit,
        offset,
      })
    case 'horizon_lag_xids':
      return getHealthScoreHorizonBlockingSessions({
        cluster_name: cluster,
        instance: host,
        limit,
        offset,
      })
    default:
      // Listed in RULES_WITH_INLINE_DETAILS but no case here: contract drift, fail loudly.
      return Promise.reject(
        new Error(
          `No inline-detail fetcher for rule "${props.rec.rule_id}" ` +
            `(cluster=${cluster}, instance=${host}, database=${db || '-'})`,
        ),
      )
  }
}

// Lazy: fetches only when expanded and the context is complete. Any deps change resets to page 1; re-expanding reloads.
const {
  items: inlineRows,
  loading: inlineLoading,
  page,
  hasMore,
  load,
} = usePaginatedApiLoader<Record<string, unknown>>(
  (limit, offset) => {
    inlineError.value = null
    return inlineFetcher(limit, offset)
  },
  {
    pageSize: () => prefs.pageSize,
    deps: [expanded, clusterName, hostName, effectiveDatabase, () => props.rec.rule_id],
    guard: () =>
      expanded.value &&
      hasInline.value &&
      !!clusterName.value &&
      !!hostName.value &&
      (!inlineSpec.value?.needsDatabase || !!effectiveDatabase.value),
    onError: (msg) => {
      inlineError.value = msg
    },
  },
)

const objectList = computed(() => recObjects(props.rec.context))

function coldObjectValue(obj: RecObject): string {
  const value = t('healthScore.cold.objectValue', {
    dead: fmtNum(obj.dead_ratio, 1),
    xid: fmtXidAge(obj.relfrozenxid_age),
    days: obj.no_writes_days ?? 0,
  })
  return obj.never_vacuumed === true ? `${value}, ${t('healthScore.cold.neverVacuumed')}` : value
}

const showExpander = computed(
  () => hasDetail.value || hasSql.value || hasInline.value || !!objectList.value,
)

const severityColor = computed(() => {
  switch (props.rec.severity) {
    case 'HIGH':
      return 'error'
    case 'MEDIUM':
      return 'warning'
    case 'LOW':
      return 'info'
    default:
      return 'default'
  }
})

const severityIcon = computed(() => {
  switch (props.rec.severity) {
    case 'HIGH':
      return 'mdi-alert-octagon'
    case 'MEDIUM':
      return 'mdi-alert'
    case 'LOW':
      return 'mdi-information-outline'
    default:
      return 'mdi-circle-outline'
  }
})

const copied = ref(false)

async function copySql() {
  try {
    await navigator.clipboard.writeText(sql.value)
    copied.value = true
    setTimeout(() => {
      copied.value = false
    }, 1500)
  } catch {
    // Clipboard API unavailable; ignore.
  }
}
</script>

<template>
  <v-card variant="outlined" class="mb-2">
    <v-card-text class="pa-3">
      <div class="d-flex align-center ga-2">
        <v-chip :color="severityColor" variant="flat" size="small" :prepend-icon="severityIcon">
          {{ rec.severity }}
        </v-chip>
        <span class="text-body-1 font-weight-medium">{{ title }}</span>
        <span
          v-if="rec.advisory"
          class="d-inline-flex align-center ga-1 text-caption text-medium-emphasis"
        >
          <v-icon size="x-small" icon="mdi-information-outline" />
          {{ t('healthScore.page.advisory') }}
        </span>
        <v-chip
          variant="tonal"
          size="small"
          :color="recDatabaseTracked ? undefined : 'warning'"
          :prepend-icon="recDatabase ? 'mdi-database' : 'mdi-server'"
          :title="
            recDatabaseTracked ? undefined : t('healthScore.recommendations.databaseNotTracked')
          "
        >
          {{ recDatabase ?? t('healthScore.recommendations.scopeCluster') }}
        </v-chip>
        <v-spacer />
        <v-btn v-if="ioLink" variant="text" size="small" :to="ioLink" append-icon="mdi-harddisk">
          {{ t('healthScore.recommendations.openIo') }}
        </v-btn>
        <v-btn
          v-if="logsLink"
          variant="text"
          size="small"
          :to="logsLink"
          append-icon="mdi-text-search"
        >
          {{ t('healthScore.recommendations.searchLogs') }}
        </v-btn>
        <v-btn
          v-if="relatedLink && !hasInline"
          variant="text"
          size="small"
          :to="relatedLink"
          append-icon="mdi-arrow-right"
        >
          {{ t('healthScore.recommendations.openRelated') }}
        </v-btn>
      </div>

      <div class="text-body-2 text-medium-emphasis mt-2">{{ short }}</div>

      <v-expand-transition>
        <div v-if="expanded" class="mt-3">
          <div v-if="detail" class="text-body-2 mb-2" style="white-space: pre-line">
            {{ detail }}
          </div>

          <HealthScoreObjectList
            v-if="objectList"
            :objects="objectList.objects"
            :more="objectList.more"
            class="mb-2"
          >
            <template v-if="rec.rule_id === 'cold_tables_maintenance'" #value="{ obj }">
              {{ coldObjectValue(obj) }}
            </template>
          </HealthScoreObjectList>

          <template v-if="hasInline && inlineSpec">
            <div class="text-caption text-medium-emphasis mb-1">
              {{ t('healthScore.inline.title') }}
            </div>
            <v-alert v-if="inlineError" type="error" variant="tonal" density="compact" class="mt-1">
              {{ inlineError }}
            </v-alert>
            <v-alert
              v-else-if="inlineSpec.needsDatabase && !effectiveDatabase"
              type="info"
              variant="tonal"
              density="compact"
              class="mt-1"
            >
              {{ t('healthScore.inline.pickDatabase') }}
            </v-alert>
            <template v-else>
              <v-progress-linear v-if="inlineLoading" indeterminate height="2" class="mt-1" />
              <v-alert
                v-else-if="!inlineRows.length"
                type="success"
                variant="tonal"
                density="compact"
                class="mt-1"
              >
                {{ t('healthScore.inline.empty') }}
              </v-alert>
              <v-table v-else density="compact" class="inline-table rounded mt-1">
                <thead>
                  <tr>
                    <th v-for="col in inlineSpec.columns(t)" :key="col.key" class="text-caption">
                      {{ col.title }}
                    </th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="(row, i) in inlineRows" :key="i">
                    <td v-for="col in inlineSpec.columns(t)" :key="col.key" :class="col.cellClass">
                      {{ col.format ? col.format(row[col.key]) : row[col.key] }}
                    </td>
                  </tr>
                </tbody>
              </v-table>
              <PaginationControls :page="page" :has-more="hasMore" @update:page="load" />
            </template>
          </template>

          <div v-if="sql" class="d-flex align-start ga-2 mt-2">
            <pre class="rec-sql flex-grow-1"><code>{{ sql }}</code></pre>
            <v-btn
              size="small"
              variant="tonal"
              :prepend-icon="copied ? 'mdi-check' : 'mdi-content-copy'"
              @click="copySql"
            >
              {{
                copied
                  ? t('healthScore.recommendations.copied')
                  : t('healthScore.recommendations.copy')
              }}
            </v-btn>
          </div>
        </div>
      </v-expand-transition>

      <div v-if="showExpander" class="mt-2">
        <v-btn
          variant="text"
          size="small"
          :append-icon="expanded ? 'mdi-chevron-up' : 'mdi-chevron-down'"
          @click="expanded = !expanded"
        >
          {{
            expanded
              ? t('healthScore.recommendations.hideHowTo')
              : t('healthScore.recommendations.showHowTo')
          }}
        </v-btn>
      </div>
    </v-card-text>
  </v-card>
</template>

<style scoped>
.rec-sql {
  background: rgba(0, 0, 0, 0.04);
  padding: 8px 12px;
  border-radius: 4px;
  font-size: 0.85em;
  overflow-x: auto;
  margin: 0;
}
.inline-table :deep(.inline-query-cell) {
  font-family: 'Roboto Mono', ui-monospace, monospace;
  font-size: 0.8em;
  white-space: pre-wrap;
  word-break: break-word;
  max-width: 420px;
}
.inline-table :deep(td) {
  font-size: 0.85em;
}
</style>
