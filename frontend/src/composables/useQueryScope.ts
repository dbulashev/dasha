import { computed } from 'vue'
import { useClusterInfo } from '@/composables/useClusterInfo'
import { useQueryScopeStore, type QueryScope } from '@/stores/queryScope'

export function useQueryScope() {
  const { clusterName, currentCluster } = useClusterInfo()
  const store = useQueryScopeStore()

  // With one database the switch is hidden and the stored choice ignored, or a
  // cluster left on "instance" would stay there with no control to leave it.
  const hasScopeChoice = computed(() => (currentCluster.value?.databases?.length ?? 0) > 1)

  const scope = computed<QueryScope>({
    get: () =>
      hasScopeChoice.value && clusterName.value ? store.getScope(clusterName.value) : 'database',
    set: (value) => {
      if (clusterName.value) store.setScope(clusterName.value, value)
    },
  })

  const isInstanceScope = computed(() => scope.value === 'instance')

  return { scope, isInstanceScope, hasScopeChoice }
}
