import { defineStore } from 'pinia'

export type QueryScope = 'database' | 'instance'

// pg_stat_statements is per-database while its contents are instance-wide, so both
// readings are legitimate.
export const useQueryScopeStore = defineStore('queryScope', {
  state: () => ({
    byCluster: {} as Record<string, QueryScope>,
  }),
  actions: {
    getScope(cluster: string): QueryScope {
      return this.byCluster[cluster] ?? 'database'
    },
    setScope(cluster: string, scope: QueryScope) {
      this.byCluster[cluster] = scope
    },
  },
  persist: {
    storage: localStorage,
  },
})
