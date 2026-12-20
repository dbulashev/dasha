import { ref, computed, onMounted, watch, nextTick } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useClustersStore } from '@/stores/clusters'
import { getClusters } from '@/api/gen/default/default'
import { assertOk, ApiError } from '@/utils/api'
import { getErrorMessage } from '@/utils/error'
import { defaultDb, defaultHost, hostItems } from '@/utils/clusters'
import { useViewError } from '@/composables/useViewError'
import { useI18n } from 'vue-i18n'

export function useClusterSelector() {
  const clusterStore = useClustersStore()
  const route = useRoute()
  const router = useRouter()

  const { t } = useI18n()
  const { onError: setGlobalError, onNotice, clearError } = useViewError()
  const loading = ref(false)
  const initialized = ref(false)

  const selectedCluster = ref<string | null>(null)
  const selectedHost = ref<string | null>(null)
  const selectedDb = ref<string | null>(null)

  // Prevents circular URL ↔ state updates.
  const isSyncing = ref(false)

  const clusterNames = computed(() =>
    ((clusterStore.clusterList?.map((c) => c.name).filter(Boolean) as string[]) ?? []).sort(),
  )

  const hostOptions = computed(() =>
    hostItems(clusterStore.clusterList?.find((c) => c.name === selectedCluster.value)),
  )

  const dbOptions = computed(() => {
    const c = clusterStore.clusterList?.find((c) => c.name === selectedCluster.value)
    return [...(c?.databases ?? [])].sort()
  })

  function resolveHost(desired: string | null, hosts: string[]): string | null {
    if (desired && hosts.includes(desired)) return desired
    return hosts[0] ?? null
  }

  function resolveDb(desired: string | null, dbs: string[]): string | null {
    if (desired && dbs.includes(desired)) return desired
    return dbs[0] ?? null
  }

  function findSimilar(needle: string, haystack: string[], max = 3): string[] {
    const lower = needle.toLowerCase()
    const substring = haystack.filter((s) => {
      const sl = s.toLowerCase()
      return sl.includes(lower) || lower.includes(sl)
    })
    if (substring.length) return substring.slice(0, max)
    return haystack
      .filter((s) => {
        const sl = s.toLowerCase()
        let i = 0
        while (i < sl.length && i < lower.length && sl[i] === lower[i]) i++
        return i >= 2
      })
      .slice(0, max)
  }

  function pushToUrl(clearExtras = false) {
    if (!selectedCluster.value) return
    const targetHost = selectedHost.value
    const targetDb = selectedDb.value
    if (!targetHost && hostOptions.value.length > 0) return

    // A cluster change drops cluster-specific query params (schema, table, snapshot);
    // a host/db change keeps them so the user stays on the same view.
    const extraQuery = clearExtras
      ? {}
      : (() => {
          const { host: _h, db: _d, ...rest } = route.query
          return rest
        })()

    router.replace({
      name: route.name!,
      params: { clustername: selectedCluster.value },
      query: {
        ...(targetHost ? { host: targetHost } : {}),
        ...(targetDb ? { db: targetDb } : {}),
        ...extraQuery,
      },
    })
  }

  // Returns false if the URL points to an unknown cluster/host.
  function syncStateFromUrl(): boolean {
    if (!clusterStore.clusterList?.length) return false

    isSyncing.value = true

    const urlCluster = route.params.clustername ? String(route.params.clustername) : null
    const urlHost = route.query.host ? String(route.query.host) : null
    const urlDb = route.query.db ? String(route.query.db) : null

    const names = clusterNames.value

    if (urlCluster && !names.includes(urlCluster)) {
      isSyncing.value = false
      const similar = findSimilar(urlCluster, names)
      const hint = similar.length
        ? t('Did you mean: {list}?', { list: similar.join(', ') })
        : t('Available clusters: {list}', { list: names.slice(0, 5).join(', ') })
      setGlobalError(
        t('Cluster not found: {name}', { name: urlCluster }) + '. ' + hint,
        new ApiError(404, ''),
      )
      return false
    }

    selectedCluster.value = urlCluster ?? names[0] ?? null

    if (selectedCluster.value) {
      const cluster = clusterStore.clusterList?.find((c) => c.name === selectedCluster.value)
      if (cluster) {
        const hosts = (cluster.instances?.map((i) => i.host_name).filter(Boolean) as string[]) ?? []
        const dbs = cluster.databases ?? []

        if (urlHost && !hosts.includes(urlHost)) {
          isSyncing.value = false
          const similar = findSimilar(urlHost, hosts)
          const hint = similar.length
            ? t('Did you mean: {list}?', { list: similar.join(', ') })
            : t('Available hosts: {list}', { list: hosts.slice(0, 5).join(', ') })
          setGlobalError(
            t('Host not found: {name}', { name: urlHost }) + '. ' + hint,
            new ApiError(404, ''),
          )
          return false
        }

        selectedHost.value = resolveHost(urlHost, hosts)
        selectedDb.value = resolveDb(urlDb, dbs)
      }
    }

    isSyncing.value = false
    clearError()
    return true
  }

  async function loadClusters() {
    await router.isReady()

    if (clusterStore.isCacheValid && clusterStore.clusterList?.length) {
      const ok = syncStateFromUrl()
      await nextTick()
      initialized.value = true
      if (ok) pushToUrl()
      return
    }

    loading.value = true
    try {
      const res = await getClusters()
      const data = assertOk(res) ?? []
      if (!data.length) {
        onNotice(
          t('No clusters available. Check backend configuration or wait for service discovery.'),
        )
        clusterStore.invalidateCache()
        return
      }
      clusterStore.setClusters(data)
      const ok = syncStateFromUrl()
      await nextTick()
      initialized.value = true
      if (ok) pushToUrl()
    } catch (err: unknown) {
      setGlobalError(getErrorMessage(err), err)
      clusterStore.invalidateCache()
    } finally {
      loading.value = false
    }
  }

  onMounted(loadClusters)

  watch(
    () => [route.params.clustername, route.query.host, route.query.db],
    () => {
      if (!initialized.value || isSyncing.value) return
      syncStateFromUrl()
    },
    { deep: true },
  )

  watch(selectedCluster, (newCluster, oldCluster) => {
    if (!initialized.value || isSyncing.value || !newCluster) return
    if (newCluster === oldCluster) return
    // Set from the URL: the URL already carries its own host/db.
    if (route.params.clustername && String(route.params.clustername) === newCluster) {
      if (!route.query.host || !route.query.db) pushToUrl()
      return
    }

    const cluster = clusterStore.clusterList?.find((c) => c.name === newCluster)
    if (!cluster) return

    isSyncing.value = true
    selectedHost.value = defaultHost(cluster)
    selectedDb.value = defaultDb(cluster)
    pushToUrl(true)
    // Keeps isSyncing=true past the watcher flush: the [selectedHost, selectedDb]
    // watcher would otherwise call pushToUrl() without clearExtras and re-add schema/table.
    nextTick(() => {
      isSyncing.value = false
    })
  })

  watch([selectedHost, selectedDb], () => {
    if (!initialized.value || isSyncing.value) return
    if (!selectedCluster.value) return
    pushToUrl()
  })

  return {
    loading,
    selectedCluster,
    selectedHost,
    selectedDb,
    clusterNames,
    hostOptions,
    dbOptions,
  }
}
