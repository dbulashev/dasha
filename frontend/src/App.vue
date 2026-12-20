<script setup lang="ts">
import { computed, provide, ref, watch } from 'vue'
import { useThemeStore } from './stores/theme'
import { useAuthStore } from './stores/auth'
import { useClustersStore } from './stores/clusters'
import { useInstanceInfoStore } from './stores/instanceInfo'
import { useSnapshotsStatusStore } from './stores/snapshotsStatus'
import { useAutosnapshotStatusStore } from './stores/autosnapshotStatus'
import { useI18n } from 'vue-i18n'
import { AuthInfoMode } from '@/api/models'
import { errorKey, type GlobalError } from './composables/useViewError'
import { useSectionVisibility } from './composables/useSectionVisibility'
import { sectionByRouteName } from './utils/palette/sections'

const { t } = useI18n()
const themeStore = useThemeStore()
const authStore = useAuthStore()
const clusterStore = useClustersStore()
const instanceInfoStore = useInstanceInfoStore()
const snapshotsStatusStore = useSnapshotsStatusStore()
const autosnapshotStatusStore = useAutosnapshotStatusStore()

watch(
  () => authStore.initialized && !authStore.requiresLogin,
  (ready) => {
    if (ready) {
      snapshotsStatusStore.ensureLoaded()
      autosnapshotStatusStore.ensureLoaded()
    }
  },
  { immediate: true },
)

const globalError = ref<GlobalError | null>(null)
provide(errorKey, globalError)

import { useRoute, useRouter } from 'vue-router'

const route = useRoute()
const router = useRouter()

import ClusterHostDbSelector from './components/ClusterHostDbSelector.vue'
import HostRoleLabel from './components/HostRoleLabel.vue'
import LoginCard from './components/auth/LoginCard.vue'
import UserMenu from './components/auth/UserMenu.vue'
import SettingsDialog from './components/prefs/SettingsDialog.vue'
import ErrorAlert from './components/ErrorAlert.vue'
import CommandPalette from './components/palette/CommandPalette.vue'
import PaletteButton from './components/palette/PaletteButton.vue'

const settingsOpen = ref(false)
const paletteOpen = ref(false)

// Settings live in the user menu, which exists only for a signed-in OIDC user;
// otherwise the gear moves to the toolbar so the language picker stays reachable.
const settingsInToolbar = computed(() => authStore.mode !== AuthInfoMode.oidc || !authStore.user)

function withQuery(base: string) {
  const cluster = route.params.clustername ?? ''
  const host = route.query.host ?? null
  const db = route.query.db ?? null

  const query: Record<string, string> = {}

  if (host) query.host = String(host)
  if (db) query.db = String(db)

  return {
    path: `/${base}/${cluster}`,
    query,
  }
}

const mainLink = computed(() => withQuery('main'))
const healthScoreLink = computed(() => withQuery('health-score'))
const connectionsLink = computed(() => withQuery('connections'))
const queriesLink = computed(() => withQuery('queries'))
const activityLink = computed(() => withQuery('activity'))
const queryStatsLink = computed(() => withQuery('query-stats'))
const queryReportLink = computed(() => withQuery('query-report'))
const queryCompareLink = computed(() => withQuery('query-compare'))
const tablesLink = computed(() => withQuery('tables'))
const tableDescribeLink = computed(() => {
  const base = withQuery('table-describe')
  const schema = route.query.schema
  const table = route.query.table
  return {
    ...base,
    query: {
      ...base.query,
      ...(schema ? { schema: String(schema) } : {}),
      ...(table ? { table: String(table) } : {}),
    },
  }
})
const indexesLink = computed(() => withQuery('indexes'))
const indexesUsageLink = computed(() => withQuery('indexes-usage'))
const indexesProblemsLink = computed(() => withQuery('indexes-problems'))
const indexesAnalysisLink = computed(() => withQuery('indexes-analysis'))
const locksLink = computed(() => withQuery('locks'))
const progressLink = computed(() => withQuery('progress'))
const fkAnalysisLink = computed(() => withQuery('fk-analysis'))
const maintenanceLink = computed(() => withQuery('maintenance'))
const schemaLintLink = computed(() => withQuery('schema-lint'))
const replicationLink = computed(() => withQuery('replication'))
const ioLink = computed(() => withQuery('io'))
const settingsLink = computed(() => withQuery('settings'))
const logsLink = computed(() => withQuery('logs'))
const logInsightsLink = computed(() => withQuery('log-insights'))
const autoSnapshotLink = computed(() => withQuery('auto-snapshot'))

const hasLogSearchClusters = computed(() => clusterStore.hasLogSearchClusters)

// On a standby, Maintenance and Schema Checks are hidden and redirect to /main:
// autovacuum/ANALYZE run only on the primary, and schema defects can only be fixed there.
const currentCluster = computed(() => String(route.params.clustername ?? ''))
const currentHost = computed(() => String(route.query.host ?? ''))

// route.path is watched so a navigation refreshes the info once its TTL has expired.
watch(
  [
    currentCluster,
    currentHost,
    () => authStore.initialized && !authStore.requiresLogin,
    () => route.path,
  ],
  ([cluster, host, ready]) => {
    if (ready && cluster && host) instanceInfoStore.ensure(cluster, host)
  },
  { immediate: true },
)

const { isAdmin, isReplica, menuVisible } = useSectionVisibility({
  cluster: currentCluster,
  host: currentHost,
})

watch(
  [isReplica, () => route.name],
  ([replica, name]) => {
    if (replica && sectionByRouteName(name)?.rule === 'primaryOnly') {
      router.replace({ path: `/main/${currentCluster.value}`, query: route.query })
    }
  },
  { immediate: true },
)

const fleetPage = computed(() => route.name === 'fleet')

// Admin-only during the fleet overview's trial period.
watch(
  [fleetPage, isAdmin, () => authStore.initialized],
  ([fleet, admin, ready]) => {
    if (ready && fleet && !admin) {
      router.replace({ path: `/main/${currentCluster.value}`, query: route.query })
    }
  },
  { immediate: true },
)

const drawer = ref(true)

const tablesGroupOpen = computed(() => {
  const path = route.path
  return path.includes('/tables') || path.includes('/table-describe')
})

const queriesGroupOpen = computed(() => {
  const path = route.path
  return path.startsWith('/queries') || path.startsWith('/activity')
})

const indexesGroupOpen = computed(() => {
  return route.path.includes('/indexes')
})

const logsGroupOpen = computed(() => {
  return route.path.includes('/logs') || route.path.includes('/log-insights')
})

watch(
  () => route.path,
  () => {
    // Persistent errors (e.g. no clusters) survive navigation.
    if (clusterStore.clusterList?.length) {
      globalError.value = null
    }
  },
)
</script>

<template>
  <v-responsive class="border rounded">
    <v-app :theme="themeStore.theme">
      <template v-if="!authStore.initialized">
        <v-container class="fill-height d-flex align-center justify-center">
          <div class="text-center">
            <v-progress-circular indeterminate size="48" color="primary" class="mb-4" />
            <div class="text-h6 text-medium-emphasis">Dasha</div>
          </div>
        </v-container>
      </template>

      <template v-else-if="authStore.requiresLogin">
        <LoginCard />
      </template>

      <template v-else>
        <v-app-bar app color="primary" dark density="comfortable" elevation="2">
          <v-app-bar-nav-icon variant="text" @click.stop="drawer = !drawer" />
          <v-toolbar-title class="app-brand">
            <span class="app-brand-name">Dasha</span>
            <span class="d-none d-sm-inline">
              <v-divider vertical class="mx-2 app-brand-divider" />
              <span class="app-brand-sub">PostgreSQL Dashboard</span>
            </span>
            <HostRoleLabel v-if="!fleetPage" />
          </v-toolbar-title>
          <!-- The selector root is d-flex (display: flex !important), which beats v-show. -->
          <div v-show="!fleetPage" style="display: contents">
            <cluster-host-db-selector class="ml-4 mr-2" />
          </div>
          <template v-slot:append>
            <PaletteButton @click="paletteOpen = true" />
            <v-btn
              v-if="settingsInToolbar"
              icon="mdi-cog-outline"
              v-tooltip="t('prefs.title')"
              slim
              @click="settingsOpen = true"
            ></v-btn>
            <UserMenu />
          </template>
        </v-app-bar>

        <SettingsDialog v-if="settingsInToolbar" v-model="settingsOpen" />
        <CommandPalette v-model="paletteOpen" />

        <v-navigation-drawer
          v-model="drawer"
          :location="$vuetify.display.mobile ? 'bottom' : undefined"
        >
          <v-list nav>
            <v-list-item
              :title="t('Home')"
              prepend-icon="mdi-sigma"
              link
              :to="mainLink"
            ></v-list-item>
            <v-list-item
              :title="t('healthScore.page.menuItem')"
              prepend-icon="mdi-heart-pulse"
              link
              :to="healthScoreLink"
            ></v-list-item>
            <v-list-item
              :title="t('Connections')"
              prepend-icon="mdi-connection"
              link
              :to="connectionsLink"
            ></v-list-item>
            <v-list-group value="queries" :model-value="queriesGroupOpen">
              <template #activator="{ props }">
                <v-list-item
                  v-bind="props"
                  :title="t('Active Queries')"
                  prepend-icon="mdi-database-clock-outline"
                ></v-list-item>
              </template>
              <v-list-item :title="t('activity.menuCurrent')" link :to="queriesLink"></v-list-item>
              <v-list-item
                v-if="menuVisible('activity')"
                :title="t('activity.menu')"
                link
                :to="activityLink"
              ></v-list-item>
            </v-list-group>
            <v-list-item
              :title="t('Query Stats')"
              prepend-icon="mdi-chart-bar"
              link
              :to="queryStatsLink"
            ></v-list-item>
            <v-list-item
              :title="t('Query Report')"
              prepend-icon="mdi-file-chart-outline"
              link
              :to="queryReportLink"
            ></v-list-item>
            <v-list-item
              v-if="menuVisible('query-compare')"
              :title="t('Query Compare')"
              prepend-icon="mdi-compare"
              link
              :to="queryCompareLink"
            ></v-list-item>
            <v-list-group value="tables" :model-value="tablesGroupOpen">
              <template #activator="{ props }">
                <v-list-item
                  v-bind="props"
                  :title="t('Tables')"
                  prepend-icon="mdi-table"
                ></v-list-item>
              </template>
              <v-list-item :title="t('tables.menuOverview')" link :to="tablesLink"></v-list-item>
              <v-list-item
                :title="t('tables.menuDescribe')"
                link
                :to="tableDescribeLink"
              ></v-list-item>
            </v-list-group>
            <v-list-group value="indexes" :model-value="indexesGroupOpen">
              <template #activator="{ props }">
                <v-list-item
                  v-bind="props"
                  :title="t('Indexes')"
                  prepend-icon="mdi-family-tree"
                ></v-list-item>
              </template>
              <v-list-item :title="t('indexes.menuOverview')" link :to="indexesLink"></v-list-item>
              <v-list-item
                :title="t('indexes.menuUsage')"
                link
                :to="indexesUsageLink"
              ></v-list-item>
              <v-list-item
                :title="t('indexes.menuProblems')"
                link
                :to="indexesProblemsLink"
              ></v-list-item>
              <v-list-item
                :title="t('indexes.menuAnalysis')"
                link
                :to="indexesAnalysisLink"
              ></v-list-item>
            </v-list-group>
            <v-list-item
              :title="t('Locks')"
              prepend-icon="mdi-lock-outline"
              link
              :to="locksLink"
            ></v-list-item>
            <v-list-item
              :title="t('Operation progress')"
              prepend-icon="mdi-progress-question"
              link
              :to="progressLink"
            ></v-list-item>
            <v-list-item
              :title="t('FK Analysis')"
              prepend-icon="mdi-relation-many-to-many"
              link
              :to="fkAnalysisLink"
            ></v-list-item>
            <v-list-item
              :title="t('Replication')"
              prepend-icon="mdi-database-sync-outline"
              link
              :to="replicationLink"
            ></v-list-item>
            <v-list-item
              v-if="menuVisible('io')"
              :title="t('io.menu')"
              prepend-icon="mdi-harddisk"
              link
              :to="ioLink"
            ></v-list-item>
            <v-list-item
              v-if="menuVisible('maintenance')"
              :title="t('Maintenance')"
              prepend-icon="mdi-wrench-outline"
              link
              :to="maintenanceLink"
            ></v-list-item>
            <v-list-item
              v-if="menuVisible('schema-lint')"
              :title="t('schemaLint.page.menuItem')"
              prepend-icon="mdi-clipboard-check-outline"
              link
              :to="schemaLintLink"
            ></v-list-item>
            <v-list-item
              :title="t('Settings')"
              prepend-icon="mdi-database-settings-outline"
              link
              :to="settingsLink"
            ></v-list-item>
            <v-list-group v-if="hasLogSearchClusters" value="logs" :model-value="logsGroupOpen">
              <template #activator="{ props }">
                <v-list-item
                  v-bind="props"
                  :title="t('Logs')"
                  prepend-icon="mdi-text-box-search-outline"
                ></v-list-item>
              </template>
              <v-list-item :title="t('logs.menuSearch')" link :to="logsLink"></v-list-item>
              <v-list-item :title="t('logs.menuInsights')" link :to="logInsightsLink"></v-list-item>
            </v-list-group>
            <v-list-item
              v-if="menuVisible('auto-snapshot')"
              :title="t('autosnapshot.menu')"
              prepend-icon="mdi-camera-timer"
              link
              :to="autoSnapshotLink"
            ></v-list-item>
          </v-list>
        </v-navigation-drawer>

        <v-main>
          <ErrorAlert
            v-if="globalError"
            :code="globalError.code"
            :message="globalError.message"
            :reason="globalError.reason"
          />
          <v-container v-else>
            <router-view v-slot="{ Component }">
              <component :is="Component" />
            </router-view>
          </v-container>
        </v-main>
      </template>
    </v-app>
  </v-responsive>
</template>

<style scoped>
.app-brand {
  display: flex;
  align-items: center;
  gap: 0;
}

.app-brand-name {
  font-size: 1.25rem;
  font-weight: 700;
  letter-spacing: 0.5px;
}

.app-brand-divider {
  opacity: 0.4;
  height: 20px;
}

.app-brand-sub {
  font-size: 1.25rem;
  font-weight: 300;
  opacity: 0.7;
}
</style>
