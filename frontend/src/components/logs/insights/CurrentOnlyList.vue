<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { RouteLocationRaw } from 'vue-router'
import type { LogComparedWindow, LogPlanCurrentStatement, LogPlansOnlyInCurrent } from '@/api/models'
import { fmtCompact, fmtMs } from '@/utils/format'
import { copyToClipboard, highlightSql, truncateSql, SQL_PREVIEW_MAX } from '@/utils/sql'
import '@/assets/sql-highlight.css'

const props = defineProps<{
  list: LogPlansOnlyInCurrent
  baseline: LogComparedWindow
  // The comparison was asked for one statement.
  singleStatement?: boolean
  plansLink: (queryId: string) => RouteLocationRaw
  reportLink: (queryId: string) => RouteLocationRaw
}>()

const emit = defineEmits<{
  showSql: [item: LogPlanCurrentStatement]
}>()

const { t } = useI18n()

const skippedText = computed(() => {
  const reason = props.list.skipped_reason
  if (!reason) return ''

  return reason === 'baseline_no_plans' && props.singleStatement
    ? t('logs.insights.compare.onlyCurrent.skippedStatement')
    : t(`logs.insights.compare.onlyCurrent.skipped.${reason}`)
})

// Read while comparing; the settings of a stored current window may be older.
const thresholdText = computed(() => {
  const c = props.baseline.summary.configuration
  const ms = c?.log_min_duration_ms ?? 0
  if (!c || ms <= 0) return ''

  return t('logs.insights.compare.onlyCurrent.threshold', {
    instance: c.instance,
    ms: fmtCompact(ms),
  })
})

const notParsed = computed(() =>
  props.baseline.summary.plans.not_parsed.reduce((sum, n) => sum + n.count, 0),
)

const showNotParsed = computed(
  () =>
    notParsed.value > 0 &&
    (props.list.statements.length > 0 || props.list.skipped_reason === 'baseline_no_plans'),
)
</script>

<template>
  <section>
    <h3 class="text-subtitle-1 font-weight-medium">
      {{ t('logs.insights.compare.onlyCurrent.title')
      }}<template v-if="!list.skipped_reason">: {{ fmtCompact(list.total) }}</template>
    </h3>

    <v-alert v-if="skippedText" type="info" variant="tonal" density="compact" class="mt-2">
      {{ skippedText }}
    </v-alert>

    <div v-if="list.statements.length" class="text-caption text-medium-emphasis">
      {{ t('logs.insights.compare.onlyCurrent.caption') }}
      <template v-if="thresholdText">{{ thresholdText }}</template>
      <template v-if="list.total > list.statements.length">
        {{
          t('logs.insights.compare.onlyCurrent.shown', {
            shown: list.statements.length,
            total: fmtCompact(list.total),
          })
        }}
      </template>
    </div>

    <div v-if="showNotParsed" class="text-caption text-medium-emphasis mt-1">
      {{ t('logs.insights.compare.onlyCurrent.notParsed', { n: fmtCompact(notParsed) }) }}
    </div>

    <div v-if="list.other_query_id > 0" class="text-caption text-medium-emphasis mt-1">
      {{
        t('logs.insights.compare.onlyCurrent.otherQueryId', { n: fmtCompact(list.other_query_id) })
      }}
    </div>

    <v-card
      v-for="(s, i) in list.statements"
      :key="`${i}:${s.query_id ?? ''}`"
      variant="outlined"
      class="mt-3"
      data-testid="current-only-statement"
    >
      <v-card-text>
        <div v-if="s.query_id" class="d-flex align-center flex-wrap ga-2 mb-2">
          <span class="text-body-2">queryid: <span class="text-mono">{{ s.query_id }}</span></span>
          <v-btn
            icon="mdi-content-copy"
            variant="text"
            size="x-small"
            :title="t('logs.insights.plans.copyQueryId')"
            @click="copyToClipboard(s.query_id)"
          />
          <v-spacer />
          <!-- A new tab: the page reads its address only when it mounts. -->
          <v-btn
            :to="plansLink(s.query_id)"
            target="_blank"
            size="small"
            variant="text"
            prepend-icon="mdi-file-tree-outline"
          >
            {{ t('logs.insights.compare.onlyCurrent.currentPlans') }}
          </v-btn>
          <v-btn
            :to="reportLink(s.query_id)"
            size="small"
            variant="text"
            prepend-icon="mdi-chart-box-outline"
          >
            {{ t('logs.insights.compare.onlyCurrent.queryReport') }}
          </v-btn>
        </div>

        <v-row dense>
          <v-col cols="6" md="3">
            <div class="text-caption text-medium-emphasis">
              {{ t('logs.insights.plans.count') }}
            </div>
            <div class="text-body-2">{{ fmtCompact(s.count) }}</div>
          </v-col>
          <v-col cols="6" md="3">
            <div class="text-caption text-medium-emphasis">{{ t('logs.insights.plans.sum') }}</div>
            <div class="text-body-2">{{ fmtMs(s.sum_ms, t) }}</div>
          </v-col>
          <v-col cols="6" md="3">
            <div class="text-caption text-medium-emphasis">p50</div>
            <div class="text-body-2">{{ fmtMs(s.p50_ms, t) }}</div>
          </v-col>
          <v-col cols="6" md="3">
            <div class="text-caption text-medium-emphasis">p95</div>
            <div class="text-body-2">{{ fmtMs(s.p95_ms, t) }}</div>
          </v-col>
        </v-row>

        <div class="d-flex align-start mt-2">
          <code
            class="sql-highlight text-mono text-body-2 text-medium-emphasis flex-grow-1"
            v-html="highlightSql(truncateSql(s.query_text))"
          ></code>
          <v-btn
            icon="mdi-content-copy"
            variant="text"
            size="x-small"
            class="ml-1 flex-shrink-0"
            @click="copyToClipboard(s.query_text)"
          />
          <v-btn
            v-if="s.query_text.length > SQL_PREVIEW_MAX"
            size="small"
            variant="text"
            class="ml-1 flex-shrink-0"
            @click="emit('showSql', s)"
          >
            {{ t('report.showSql') }}
          </v-btn>
        </div>
      </v-card-text>
    </v-card>
  </section>
</template>
