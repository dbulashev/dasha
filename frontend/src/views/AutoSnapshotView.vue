<script setup lang="ts">
import { ref, computed, onMounted } from 'vue'
import { useI18n } from 'vue-i18n'
import {
  getAutosnapshotConfig,
  putAutosnapshotConfig,
  getAutosnapshotTriggerEvents,
  getAutosnapshotStatus,
} from '@/api/gen/default/default'
import type { AutoSnapshotConfig, AutoSnapshotStatus, TriggerEvent } from '@/api/models'
import { AuthInfoMode } from '@/api/models'
import { useAuthStore } from '@/stores/auth'
import { useAutosnapshotStatusStore } from '@/stores/autosnapshotStatus'
import { useViewError } from '@/composables/useViewError'
import { usePaginatedApiLoader } from '@/composables/useApiLoader'
import { assertOk } from '@/utils/api'
import { fmtDateTime, fromDateTimeInput, withZoneLabel } from '@/utils/format'
import { getErrorMessage } from '@/utils/error'
import { outcomeI18nKey, triggerI18nKey } from '@/utils/autosnapshot'
import AutoSnapshotClustersTab from '@/components/autosnapshot/AutoSnapshotClustersTab.vue'
import AutoSnapshotSummaryTab from '@/components/autosnapshot/AutoSnapshotSummaryTab.vue'
import PaginationControls from '@/components/PaginationControls.vue'

const { t } = useI18n()
const { onError, clearError } = useViewError()
const authStore = useAuthStore()
const statusStore = useAutosnapshotStatusStore()

const isAdmin = computed(
  () => authStore.mode === AuthInfoMode.none || authStore.user?.role === 'admin',
)

const tab = ref<'settings' | 'clusters' | 'history' | 'summary'>('settings')

const status = ref<AutoSnapshotStatus | null>(null)
const lastEvent = ref<TriggerEvent | null>(null)

const daemonAlive = computed(() => status.value?.Leader?.IsAlive === true)

async function loadStatus() {
  try {
    status.value = assertOk<AutoSnapshotStatus>(await getAutosnapshotStatus())
  } catch {
    status.value = null
  }
  try {
    const body = assertOk<TriggerEvent[]>(
      await getAutosnapshotTriggerEvents({ limit: 1, offset: 0 } as Parameters<
        typeof getAutosnapshotTriggerEvents
      >[0]),
    )
    lastEvent.value = body?.[0] ?? null
  } catch {
    lastEvent.value = null
  }
}

const cfg = ref<AutoSnapshotConfig | null>(null)
const cfgLoading = ref(false)
const saveOk = ref(false)
const formRef = ref<{ validate: () => Promise<{ valid: boolean }> } | null>(null)

const directionOptions = computed(() => [
  { value: 'both', title: t('autosnapshot.direction.both') },
  { value: 'master_to_replica', title: t('autosnapshot.direction.masterToReplica') },
  { value: 'replica_to_master', title: t('autosnapshot.direction.replicaToMaster') },
])

const GIB = 1024 ** 3
const retentionGiB = computed({
  get: () => (cfg.value ? Math.round((cfg.value.RetentionBytes / GIB) * 100) / 100 : 0),
  set: (v) => {
    if (cfg.value) cfg.value.RetentionBytes = Math.max(0, Math.round((Number(v) || 0) * GIB))
  },
})

const durationRe = /^(\d+(\.\d+)?(ns|us|µs|ms|s|m|h))+$/
const durationRule = (v: string) =>
  durationRe.test((v ?? '').trim()) || t('autosnapshot.invalidDuration')
const positiveRule = (v: number) => (Number(v) >= 0 ? true : t('autosnapshot.mustBePositive'))
const coldWindowRule = (v: number) =>
  Number.isInteger(Number(v)) && Number(v) >= 1 && Number(v) <= 90
    ? true
    : t('autosnapshot.hot.coldWindowRange')

// Structural check only; the backend parses authoritatively and answers 400
// on anything this lets through.
const cronTerm = String.raw`(\*(\/\d+)?|\d+(-\d+)?(\/\d+)?)`
const cronFieldRe = new RegExp(`^${cronTerm}(,${cronTerm})*$`)
const cronRule = (v: string) => {
  let s = (v ?? '').trim()
  if (!s) return t('autosnapshot.hot.scheduleRequired')
  s = s.replace(/^(CRON_)?TZ=\S+\s+/, '')
  const fields = s.split(/\s+/)
  if (fields.length !== 5 || !fields.every((f) => cronFieldRe.test(f))) {
    return t('autosnapshot.hot.scheduleInvalid')
  }
  return true
}

function goDurationToMs(v: string): number | null {
  const unit: Record<string, number> = {
    ns: 1e-6,
    us: 1e-3,
    µs: 1e-3,
    ms: 1,
    s: 1000,
    m: 60000,
    h: 3600000,
  }
  const re = /(\d+(?:\.\d+)?)(ns|us|µs|ms|s|m|h)/g
  let total = 0
  let matched = false
  let m: RegExpExecArray | null
  while ((m = re.exec((v ?? '').trim())) !== null) {
    matched = true
    total += parseFloat(m[1]) * unit[m[2]]
  }
  return matched ? total : null
}

// Mirrors autosnapshot/validation.go: the baseline window must be at least twice the
// spike duration, or a sustained spike inflates its own baseline.
const spikeDurationRule = (v: string) => {
  const spike = goDurationToMs(v)
  const window = goDurationToMs(cfg.value?.Defaults.ActivitySpike.WindowSize ?? '')
  if (spike === null || window === null) return true
  return 2 * spike <= window || t('autosnapshot.spikeDurationTooLong')
}

// Mirrors the backend bounds in http/autosnapshot.go.
const probeCountRule = (v: number) =>
  (Number.isInteger(Number(v)) && Number(v) >= 1 && Number(v) <= 20) ||
  t('autosnapshot.locks.probeCountRange')
const probeIntervalRule = (v: string) => {
  const ms = goDurationToMs(v)
  return (ms !== null && ms >= 100 && ms <= 5000) || t('autosnapshot.locks.probeIntervalRange')
}

async function loadConfig() {
  cfgLoading.value = true
  try {
    cfg.value = assertOk<AutoSnapshotConfig>(await getAutosnapshotConfig())
  } catch (e) {
    onError(getErrorMessage(e), e)
  } finally {
    cfgLoading.value = false
  }
}

async function saveConfig() {
  if (!cfg.value) return
  const v = await formRef.value?.validate()
  if (v && !v.valid) return
  clearError()
  saveOk.value = false
  try {
    // Orval's fetch resolves on HTTP errors; without the status check a 400 would show "saved".
    const res = await putAutosnapshotConfig(cfg.value)
    if (res.status !== 204) {
      onError(res.status === 400 ? t('autosnapshot.saveInvalid') : `HTTP ${res.status}`)
      return
    }
    saveOk.value = true
    statusStore.invalidateCache()
    await statusStore.ensureLoaded()
    await loadStatus()
  } catch (e) {
    onError(getErrorMessage(e), e)
  }
}

const HISTORY_PAGE_SIZE = 15
const filterCluster = ref('')
const filterOutcome = ref('')
const filterTriggerType = ref('')
const filterFrom = ref('')
const filterTo = ref('')

// Only snapshot_created and error are persisted (skips are debug logs).
const outcomeValues = ['snapshot_created', 'error']
const triggerTypeValues = ['activity_spike', 'role_change', 'activity_drop', 'deferred']

const outcomeOptions = computed(() =>
  outcomeValues.map((v) => ({ value: v, title: t(outcomeI18nKey(v), v) })),
)
const triggerTypeOptions = computed(() =>
  triggerTypeValues.map((v) => ({ value: v, title: t(triggerI18nKey(v), v) })),
)

// Filters are deps: changing one reloads from page 1.
const {
  items: events,
  loading: histLoading,
  page,
  hasMore,
  load: loadEvents,
} = usePaginatedApiLoader<TriggerEvent>(
  (limit, offset) => {
    const params: Record<string, unknown> = { limit, offset }
    if (filterCluster.value) params.cluster_name = filterCluster.value
    if (filterOutcome.value) params.outcome = filterOutcome.value
    if (filterTriggerType.value) params.trigger_type = filterTriggerType.value
    // Day bounds are wall clock in the display zone, like the table timestamps.
    const from = filterFrom.value ? fromDateTimeInput(`${filterFrom.value}T00:00:00`) : null
    const to = filterTo.value ? fromDateTimeInput(`${filterTo.value}T23:59:59.999`) : null
    if (from) params.from = from.toISOString()
    if (to) params.to = to.toISOString()
    return getAutosnapshotTriggerEvents(
      params as Parameters<typeof getAutosnapshotTriggerEvents>[0],
    )
  },
  {
    pageSize: HISTORY_PAGE_SIZE,
    deps: [filterCluster, filterOutcome, filterTriggerType, filterFrom, filterTo],
    guard: () => true,
    onError,
  },
)

function outcomeColor(o: string): string {
  if (o === 'snapshot_created') return 'success'
  if (o === 'error') return 'error'
  return 'warning'
}

function snapshotLink(item: TriggerEvent) {
  return {
    name: 'query-report',
    params: { clustername: item.ClusterName },
    query: {
      host: item.Instance,
      ...(item.Database ? { db: item.Database } : {}),
      snapshot: item.SnapshotId as string,
    },
  }
}

const ctxHidden = new Set(['trigger', 'host'])
function contextRows(ctx: Record<string, unknown> | undefined) {
  if (!ctx) return []
  return Object.entries(ctx)
    .filter(([k]) => !ctxHidden.has(k))
    .map(([k, v]) => ({ label: t(`autosnapshot.context.${k}`, k), value: fmtCtxValue(k, v) }))
}
function fmtCtxValue(key: string, v: unknown): string {
  if (v == null) return '—'
  if (key === 'threshold_pct') return `+${v}%`
  if (key === 'coverage') return `${Math.round(Number(v) * 100)}%`
  if (key === 'baseline') return Number(v).toFixed(1)
  if (key === 'duration' || key === 'window_size') return String(v).replace(/(\d)\.\d+s/, '$1s')
  return String(v)
}

const historyHeaders = computed(() => [
  { title: t('autosnapshot.history.when'), key: 'CreatedAt' },
  { title: t('autosnapshot.history.cluster'), key: 'ClusterName' },
  { title: t('autosnapshot.history.instance'), key: 'Instance' },
  { title: t('autosnapshot.history.trigger'), key: 'TriggerType' },
  { title: t('autosnapshot.history.outcome'), key: 'Outcome' },
])

onMounted(() => {
  loadStatus()
  loadConfig()
})
</script>

<template>
  <div>
    <h1 class="text-h5 mb-4 d-flex align-center ga-2">
      <v-icon icon="mdi-camera-timer" />
      {{ t('autosnapshot.menu') }}
    </h1>

    <v-card class="mb-4">
      <v-card-text class="d-flex align-center flex-wrap ga-4">
        <v-chip
          :color="status?.Enabled ? 'success' : undefined"
          :prepend-icon="status?.Enabled ? 'mdi-check-circle' : 'mdi-pause-circle'"
          size="small"
          label
        >
          {{
            status?.Enabled ? t('autosnapshot.status.enabled') : t('autosnapshot.status.disabled')
          }}
        </v-chip>

        <v-chip
          :color="daemonAlive ? 'success' : 'warning'"
          :prepend-icon="daemonAlive ? 'mdi-heart-pulse' : 'mdi-heart-broken'"
          size="small"
          label
        >
          {{
            daemonAlive
              ? t('autosnapshot.status.daemonActive')
              : t('autosnapshot.status.daemonDown')
          }}
        </v-chip>

        <span
          v-if="daemonAlive && status?.Leader?.LastHeartbeat"
          class="text-caption text-medium-emphasis"
        >
          {{ t('autosnapshot.status.lastHeartbeat') }}:
          {{ fmtDateTime(status.Leader.LastHeartbeat) }}
        </span>

        <v-spacer />

        <span v-if="lastEvent" class="text-caption text-medium-emphasis d-flex align-center ga-2">
          {{ t('autosnapshot.status.lastEvent') }}:
          {{ fmtDateTime(lastEvent.CreatedAt) }}
          <v-chip :color="outcomeColor(lastEvent.Outcome)" size="x-small" label>
            {{ t(outcomeI18nKey(lastEvent.Outcome), lastEvent.Outcome) }}
          </v-chip>
        </span>
        <span v-else class="text-caption text-medium-emphasis">
          {{ t('autosnapshot.status.noEvents') }}
        </span>

        <span v-if="status?.LastHotSnapshotAt" class="text-caption text-medium-emphasis">
          {{ t('autosnapshot.status.lastHotSnapshot') }}:
          {{ fmtDateTime(status.LastHotSnapshotAt) }}
        </span>
      </v-card-text>
    </v-card>

    <v-tabs v-model="tab" color="primary" class="mb-4">
      <v-tab value="settings">{{ t('autosnapshot.tabs.settings') }}</v-tab>
      <v-tab value="clusters">{{ t('autosnapshot.tabs.clusters') }}</v-tab>
      <v-tab value="history">{{ t('autosnapshot.tabs.history') }}</v-tab>
      <v-tab value="summary">{{ t('autosnapshot.tabs.summary') }}</v-tab>
    </v-tabs>

    <v-window v-model="tab">
      <v-window-item value="settings">
        <v-skeleton-loader v-if="cfgLoading" type="card, card, card" />

        <v-form v-else-if="cfg" ref="formRef">
          <v-alert
            v-if="saveOk"
            type="success"
            variant="tonal"
            density="compact"
            class="mb-4"
            closable
            @click:close="saveOk = false"
          >
            {{ t('autosnapshot.saved') }}
          </v-alert>

          <v-card class="mb-4">
            <v-card-text>
              <div class="text-overline text-medium-emphasis mb-1">
                {{ t('autosnapshot.groupPgss') }}
              </div>
              <v-card variant="outlined" class="mb-3">
                <v-card-title class="text-subtitle-1">{{
                  t('autosnapshot.globalSection')
                }}</v-card-title>
                <v-card-text>
                  <div class="text-caption text-medium-emphasis mb-2">
                    {{ t('autosnapshot.resetQueryStatsHint') }}
                  </div>
                  <v-row dense>
                    <v-col cols="12" sm="6" md="3">
                      <v-switch
                        v-model="cfg.Enabled"
                        :label="t('autosnapshot.enabled')"
                        :disabled="!isAdmin"
                        color="primary"
                        density="compact"
                        hide-details
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-switch
                        v-model="cfg.ResetQueryStats"
                        :label="t('autosnapshot.resetQueryStats')"
                        :disabled="!isAdmin"
                        color="primary"
                        density="compact"
                        hide-details
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model="cfg.PollInterval"
                        :label="t('autosnapshot.pollInterval')"
                        :disabled="!isAdmin"
                        :rules="[durationRule]"
                        density="compact"
                        placeholder="30s"
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model="cfg.MaxSnapshotFrequency"
                        :label="t('autosnapshot.maxFrequency')"
                        :disabled="!isAdmin"
                        :rules="[durationRule]"
                        density="compact"
                        placeholder="1h"
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model.number="cfg.MinBaselineActive"
                        :label="t('autosnapshot.minBaseline')"
                        :disabled="!isAdmin"
                        :rules="[positiveRule]"
                        type="number"
                        density="compact"
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model.number="retentionGiB"
                        :label="t('autosnapshot.retentionGiB')"
                        :disabled="!isAdmin"
                        :rules="[positiveRule]"
                        :hint="t('autosnapshot.retentionBytesHint')"
                        type="number"
                        density="compact"
                        persistent-hint
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model.number="cfg.RetentionMinDays"
                        :label="t('autosnapshot.retentionMinDays')"
                        :disabled="!isAdmin"
                        :rules="[positiveRule]"
                        type="number"
                        density="compact"
                      />
                    </v-col>
                  </v-row>
                </v-card-text>
              </v-card>

              <v-card variant="outlined" class="mb-3">
                <v-card-title class="text-subtitle-1">{{
                  t('autosnapshot.activitySpike')
                }}</v-card-title>
                <v-card-text>
                  <div class="text-caption text-medium-emphasis mb-2">
                    {{ t('autosnapshot.spikeFieldsHint') }}
                  </div>
                  <v-row dense>
                    <v-col cols="12" sm="6" md="3">
                      <v-switch
                        v-model="cfg.Defaults.ActivitySpike.Enabled"
                        :label="t('autosnapshot.enabled')"
                        :disabled="!isAdmin"
                        color="primary"
                        density="compact"
                        hide-details
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model="cfg.Defaults.ActivitySpike.WindowSize"
                        :label="t('autosnapshot.windowSize')"
                        :disabled="!isAdmin"
                        :rules="[durationRule]"
                        density="compact"
                        placeholder="30m"
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model.number="cfg.Defaults.ActivitySpike.ActiveThresholdPct"
                        :label="t('autosnapshot.thresholdPct')"
                        :disabled="!isAdmin"
                        :rules="[positiveRule]"
                        type="number"
                        density="compact"
                        suffix="%"
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model="cfg.Defaults.ActivitySpike.SpikeDuration"
                        :label="t('autosnapshot.spikeDuration')"
                        :disabled="!isAdmin"
                        :rules="[durationRule, spikeDurationRule]"
                        density="compact"
                        placeholder="2m"
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model="cfg.Defaults.ActivitySpike.RecoveryDuration"
                        :label="t('autosnapshot.recoveryDuration')"
                        :disabled="!isAdmin"
                        :rules="[durationRule]"
                        density="compact"
                        placeholder="0s"
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model="cfg.Defaults.ActivitySpike.DeferredInterval"
                        :label="t('autosnapshot.deferredInterval')"
                        :disabled="!isAdmin"
                        :rules="[durationRule]"
                        density="compact"
                        placeholder="0s"
                      />
                    </v-col>
                  </v-row>
                </v-card-text>
              </v-card>

              <v-card variant="outlined" class="mb-3">
                <v-card-title class="text-subtitle-1">{{
                  t('autosnapshot.locks.title')
                }}</v-card-title>
                <v-card-text>
                  <div class="text-caption text-medium-emphasis mb-2">
                    {{ t('autosnapshot.locks.hint') }}
                  </div>
                  <v-row dense>
                    <v-col cols="12" sm="6" md="3">
                      <v-switch
                        v-model="cfg.CaptureLocks"
                        :label="t('autosnapshot.locks.capture')"
                        :disabled="!isAdmin"
                        color="primary"
                        density="compact"
                        hide-details
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model.number="cfg.LockProbeCount"
                        :label="t('autosnapshot.locks.probeCount')"
                        :disabled="!isAdmin || !cfg.CaptureLocks"
                        :rules="[probeCountRule]"
                        type="number"
                        density="compact"
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model="cfg.LockProbeInterval"
                        :label="t('autosnapshot.locks.probeInterval')"
                        :disabled="!isAdmin || !cfg.CaptureLocks"
                        :rules="[durationRule, probeIntervalRule]"
                        density="compact"
                        placeholder="500ms"
                      />
                    </v-col>
                  </v-row>
                </v-card-text>
              </v-card>

              <v-card variant="outlined">
                <v-card-title class="text-subtitle-1">{{
                  t('autosnapshot.roleChange')
                }}</v-card-title>
                <v-card-text>
                  <v-row dense>
                    <v-col cols="12" sm="6" md="3">
                      <v-switch
                        v-model="cfg.Defaults.RoleChange.Enabled"
                        :label="t('autosnapshot.enabled')"
                        :disabled="!isAdmin"
                        color="primary"
                        density="compact"
                        hide-details
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="4">
                      <v-select
                        v-model="cfg.Defaults.RoleChange.Direction"
                        :items="directionOptions"
                        :label="t('autosnapshot.direction.label')"
                        :disabled="!isAdmin"
                        density="compact"
                        hide-details
                      />
                    </v-col>
                  </v-row>
                </v-card-text>
              </v-card>

              <v-divider class="my-4" />
              <div class="text-overline text-medium-emphasis mb-1">
                {{ t('autosnapshot.groupHot') }}
              </div>

              <v-card variant="outlined">
                <v-card-title class="text-subtitle-1">{{
                  t('autosnapshot.hot.title')
                }}</v-card-title>
                <v-card-text>
                  <div class="text-caption text-medium-emphasis mb-1">
                    {{ t('autosnapshot.hot.hint') }}
                  </div>
                  <div class="text-caption text-medium-emphasis mb-2">
                    {{ t('autosnapshot.hot.fieldsHint') }}
                  </div>
                  <v-row dense>
                    <v-col cols="12" sm="6" md="3">
                      <v-switch
                        v-model="cfg.HotEnabled"
                        :label="t('autosnapshot.enabled')"
                        :disabled="!isAdmin"
                        color="primary"
                        density="compact"
                        hide-details
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model="cfg.HotSchedule"
                        :label="t('autosnapshot.hot.schedule')"
                        :disabled="!isAdmin || !cfg.HotEnabled"
                        :rules="[cronRule]"
                        density="compact"
                        placeholder="0 3 * * *"
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model.number="cfg.HotTopN"
                        :label="t('autosnapshot.hot.topN')"
                        :disabled="!isAdmin || !cfg.HotEnabled"
                        :rules="[positiveRule]"
                        type="number"
                        density="compact"
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model.number="cfg.HotRetentionDays"
                        :label="t('autosnapshot.hot.retentionDays')"
                        :disabled="!isAdmin || !cfg.HotEnabled"
                        :rules="[positiveRule]"
                        type="number"
                        density="compact"
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="3">
                      <v-text-field
                        v-model.number="cfg.HotColdWindowDays"
                        :label="t('autosnapshot.hot.coldWindowDays')"
                        :hint="t('autosnapshot.hot.coldWindowHint')"
                        persistent-hint
                        :disabled="!isAdmin || !cfg.HotEnabled"
                        :rules="[coldWindowRule]"
                        type="number"
                        density="compact"
                      />
                    </v-col>
                  </v-row>
                </v-card-text>
              </v-card>

              <v-divider class="my-4" />
              <div class="text-overline text-medium-emphasis mb-1">
                {{ t('autosnapshot.groupIo') }}
              </div>

              <v-card variant="outlined">
                <v-card-title class="text-subtitle-1">{{
                  t('autosnapshot.io.title')
                }}</v-card-title>
                <v-card-text>
                  <div class="text-caption text-medium-emphasis mb-1">
                    {{ t('autosnapshot.io.hint') }}
                  </div>
                  <div class="text-caption text-medium-emphasis mb-2">
                    {{ t('autosnapshot.io.fieldsHint') }}
                  </div>
                  <v-row dense>
                    <v-col cols="12" sm="6" md="4">
                      <v-switch
                        v-model="cfg.IOEnabled"
                        :label="t('autosnapshot.enabled')"
                        :disabled="!isAdmin"
                        color="primary"
                        density="compact"
                        hide-details
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="4">
                      <v-text-field
                        v-model="cfg.IOSchedule"
                        :label="t('autosnapshot.io.schedule')"
                        :disabled="!isAdmin || !cfg.IOEnabled"
                        :rules="[cronRule]"
                        density="compact"
                        placeholder="*/5 * * * *"
                      />
                    </v-col>
                    <v-col cols="12" sm="6" md="4">
                      <v-text-field
                        v-model.number="cfg.IORetentionDays"
                        :label="t('autosnapshot.io.retentionDays')"
                        :disabled="!isAdmin || !cfg.IOEnabled"
                        :rules="[positiveRule]"
                        type="number"
                        density="compact"
                      />
                    </v-col>
                  </v-row>
                </v-card-text>
              </v-card>
            </v-card-text>
          </v-card>

          <v-btn
            v-if="isAdmin"
            color="primary"
            variant="flat"
            prepend-icon="mdi-content-save"
            @click="saveConfig"
          >
            {{ t('autosnapshot.save') }}
          </v-btn>
        </v-form>
      </v-window-item>

      <v-window-item value="clusters">
        <AutoSnapshotClustersTab />
      </v-window-item>

      <v-window-item value="history">
        <v-card>
          <v-card-text class="pb-0">
            <v-row dense>
              <v-col cols="12" sm="6" md="4">
                <v-text-field
                  v-model="filterCluster"
                  :label="t('autosnapshot.filter.cluster')"
                  density="compact"
                  hide-details
                  clearable
                />
              </v-col>
              <v-col cols="6" sm="6" md="2">
                <v-select
                  v-model="filterOutcome"
                  :items="outcomeOptions"
                  :label="t('autosnapshot.filter.outcome')"
                  density="compact"
                  hide-details
                  clearable
                />
              </v-col>
              <v-col cols="6" sm="6" md="2">
                <v-select
                  v-model="filterTriggerType"
                  :items="triggerTypeOptions"
                  :label="t('autosnapshot.filter.triggerType')"
                  density="compact"
                  hide-details
                  clearable
                />
              </v-col>
              <v-col cols="6" sm="6" md="2">
                <v-text-field
                  v-model="filterFrom"
                  :label="withZoneLabel(t('autosnapshot.filter.from'))"
                  type="date"
                  density="compact"
                  hide-details
                  clearable
                />
              </v-col>
              <v-col cols="6" sm="6" md="2">
                <v-text-field
                  v-model="filterTo"
                  :label="withZoneLabel(t('autosnapshot.filter.to'))"
                  type="date"
                  density="compact"
                  hide-details
                  clearable
                />
              </v-col>
            </v-row>
          </v-card-text>

          <v-data-table
            :headers="historyHeaders"
            :items="events"
            :loading="histLoading"
            item-value="Id"
            hover
            show-expand
            :expand-on-click="false"
            :items-per-page="HISTORY_PAGE_SIZE"
            hide-default-footer
          >
            <template #item.CreatedAt="{ item }">
              {{ fmtDateTime(item.CreatedAt) }}
            </template>
            <template #item.TriggerType="{ item }">
              {{ t(triggerI18nKey(item.TriggerType), item.TriggerType) }}
            </template>
            <template #item.Outcome="{ item }">
              <div class="d-flex align-center ga-2">
                <v-chip :color="outcomeColor(item.Outcome)" size="small" label>
                  {{ t(outcomeI18nKey(item.Outcome), item.Outcome) }}
                </v-chip>
                <v-btn
                  v-if="item.SnapshotId"
                  v-tooltip="t('autosnapshot.history.openSnapshot')"
                  :aria-label="t('autosnapshot.history.openSnapshot')"
                  icon="mdi-open-in-new"
                  size="x-small"
                  variant="text"
                  :to="snapshotLink(item)"
                />
              </div>
            </template>
            <template #expanded-row="{ columns, item }">
              <tr>
                <td :colspan="columns.length" class="pa-3">
                  <template v-if="contextRows(item.TriggerContext).length">
                    <div
                      v-for="row in contextRows(item.TriggerContext)"
                      :key="row.label"
                      class="d-flex text-body-2"
                    >
                      <span class="text-medium-emphasis" style="min-width: 220px">{{
                        row.label
                      }}</span>
                      <span>{{ row.value }}</span>
                    </div>
                  </template>
                  <span v-else class="text-medium-emphasis">{{
                    t('autosnapshot.history.noContext')
                  }}</span>
                  <div v-if="item.ErrorMessage" class="mt-2 text-error">
                    {{ item.ErrorMessage }}
                  </div>
                </td>
              </tr>
            </template>
          </v-data-table>

          <PaginationControls :page="page" :has-more="hasMore" @update:page="loadEvents" />
        </v-card>
      </v-window-item>

      <v-window-item value="summary">
        <AutoSnapshotSummaryTab />
      </v-window-item>
    </v-window>
  </div>
</template>
