import { computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useClusterInfo } from '@/composables/useClusterInfo'
import { useQueryScopeStore, type QueryScope } from '@/stores/queryScope'

export function useQueryScope() {
  const { clusterName, currentCluster } = useClusterInfo()
  const store = useQueryScopeStore()
  const route = useRoute()
  const router = useRouter()

  // With one database the switch is hidden and the stored choice ignored, or a
  // cluster left on "instance" would stay there with no control to leave it.
  const hasScopeChoice = computed(() => (currentCluster.value?.databases?.length ?? 0) > 1)

  // A scope in the link holds for the page alone and leaves the stored choice be.
  const linkedScope = computed<QueryScope | null>(() => {
    const value = route.query.scope
    return value === 'instance' || value === 'database' ? value : null
  })

  const scope = computed<QueryScope>({
    get: () =>
      hasScopeChoice.value && clusterName.value
        ? (linkedScope.value ?? store.getScope(clusterName.value))
        : 'database',
    set: (value) => {
      if (clusterName.value) store.setScope(clusterName.value, value)
      if (linkedScope.value) {
        const { scope: _scope, ...query } = route.query
        router.replace({ query })
      }
    },
  })

  const isInstanceScope = computed(() => scope.value === 'instance')

  return { scope, isInstanceScope, hasScopeChoice }
}
