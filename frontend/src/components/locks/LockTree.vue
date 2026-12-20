<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import type { QueryBlocked } from '@/api/models/index'
import SqlDialog from '@/components/queries/SqlDialog.vue'
import { fmtMs as fmtMsUtil } from '@/utils/format'
import { copyToClipboard, highlightSql, SQL_PREVIEW_MAX, truncateSql } from '@/utils/sql'
import '@/assets/sql-highlight.css'

const props = defineProps<{ items: QueryBlocked[]; loading?: boolean; showDatabase?: boolean }>()

const { t } = useI18n()

function fmtDuration(ms: number | null | undefined, fallback: string): string {
  return ms == null ? fallback : fmtMsUtil(ms, t)
}

const sqlDialogVisible = ref(false)
const sqlDialogPid = ref('')
const sqlDialogSql = ref('')

function showSql(pid: number, sql: string) {
  sqlDialogPid.value = String(pid)
  sqlDialogSql.value = sql
  sqlDialogVisible.value = true
}

interface LockTreeNode {
  pid: number
  user: string
  database: string
  query: string
  duration: string
  mode: string
  state: string
  blocked: {
    pid: number
    user: string
    query: string
    duration: string
    mode: string
    lockedItem: string
  }[]
}

// A pair is always inside one database, so the node carries the name of the blocked side.
const lockTree = computed<LockTreeNode[]>(() => {
  const map = new Map<number, LockTreeNode>()
  for (const item of props.items) {
    let node = map.get(item.BlockingPid)
    if (!node) {
      node = {
        pid: item.BlockingPid,
        user: item.BlockingUser,
        database: item.BlockedDatabase,
        query: item.CurrentOrRecentQueryInBlockingProcess,
        duration: fmtDuration(item.BlockingDurationMs, item.BlockingDuration),
        mode: item.BlockingMode,
        state: item.StateOfBlockingProcess,
        blocked: [],
      }
      map.set(item.BlockingPid, node)
    }
    node.blocked.push({
      pid: item.BlockedPid,
      user: item.BlockedUser,
      query: item.BlockedQuery,
      duration: fmtDuration(item.BlockedDurationMs, item.BlockedDuration),
      mode: item.BlockedMode,
      lockedItem: item.LockedItem,
    })
  }
  return Array.from(map.values())
})
</script>

<template>
  <v-progress-linear v-if="loading" indeterminate />
  <div v-else-if="lockTree.length === 0" class="text-medium-emphasis">
    {{ t('locks.noActiveLocks') }}
  </div>
  <div v-else>
    <v-card v-for="node in lockTree" :key="node.pid" variant="outlined" class="mb-3">
      <v-card-title class="text-subtitle-1 d-flex align-center ga-2">
        <v-icon color="error" size="small">mdi-lock</v-icon>
        <span>PID {{ node.pid }} ({{ node.user }})</span>
        <v-chip
          v-if="props.showDatabase && node.database"
          size="small"
          variant="tonal"
          prepend-icon="mdi-database"
        >
          {{ node.database }}
        </v-chip>
        <v-chip size="small" color="warning" variant="tonal">{{ node.state }}</v-chip>
        <v-chip size="small" variant="tonal">{{ node.mode }}</v-chip>
        <v-chip size="small" variant="tonal">{{ node.duration }}</v-chip>
      </v-card-title>
      <v-card-subtitle v-if="node.query" class="d-flex align-center lock-query">
        <code
          class="sql-highlight text-mono text-body-2 text-medium-emphasis sql-truncate"
          v-html="highlightSql(truncateSql(node.query))"
        />
        <v-btn
          icon="mdi-content-copy"
          variant="text"
          size="x-small"
          class="ml-1 flex-shrink-0"
          @click="copyToClipboard(node.query)"
        />
        <v-btn
          v-if="node.query.length > SQL_PREVIEW_MAX"
          size="small"
          variant="text"
          class="ml-1 flex-shrink-0"
          @click="showSql(node.pid, node.query)"
        >
          {{ t('report.showSql') }}
        </v-btn>
      </v-card-subtitle>
      <v-card-text>
        <div class="text-caption text-medium-emphasis mb-1">
          {{ t('locks.blockedProcesses', { count: node.blocked.length }) }}:
        </div>
        <v-list density="compact" lines="two">
          <v-list-item
            v-for="(b, i) in node.blocked"
            :key="`${node.pid}-${b.pid}-${i}`"
            prepend-icon="mdi-arrow-right-bold"
          >
            <v-list-item-title class="d-flex align-center ga-2">
              <span>PID {{ b.pid }} ({{ b.user }})</span>
              <v-chip size="x-small" variant="tonal">{{ b.mode }}</v-chip>
              <v-chip size="x-small" variant="tonal">{{ b.duration }}</v-chip>
              <v-chip size="x-small" color="info" variant="tonal">{{ b.lockedItem }}</v-chip>
            </v-list-item-title>
            <v-list-item-subtitle v-if="b.query" class="d-flex align-center lock-query">
              <code
                class="sql-highlight text-mono text-body-2 sql-truncate"
                v-html="highlightSql(truncateSql(b.query))"
              />
              <v-btn
                icon="mdi-content-copy"
                variant="text"
                size="x-small"
                class="ml-1 flex-shrink-0"
                @click="copyToClipboard(b.query)"
              />
              <v-btn
                v-if="b.query.length > SQL_PREVIEW_MAX"
                size="small"
                variant="text"
                class="ml-1 flex-shrink-0"
                @click="showSql(b.pid, b.query)"
              >
                {{ t('report.showSql') }}
              </v-btn>
            </v-list-item-subtitle>
          </v-list-item>
        </v-list>
      </v-card-text>
    </v-card>
  </div>

  <SqlDialog
    v-model="sqlDialogVisible"
    :query-id="sqlDialogPid"
    :sql="sqlDialogSql"
    :label="t('header.pid')"
  />
</template>

<style scoped>
.lock-query {
  min-width: 0;
  opacity: 1;
}

.sql-truncate {
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  min-width: 0;
  flex: 1 1 0;
}
</style>
