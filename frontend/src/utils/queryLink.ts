import type { RouteLocationRaw } from 'vue-router'
import type { QueryScope } from '@/stores/queryScope'

export function queryReportLink(
  cluster: string,
  host: string | null,
  queryid: string,
  scope?: QueryScope,
): RouteLocationRaw {
  return {
    name: 'query-report',
    params: { clustername: cluster },
    query: {
      ...(host ? { host } : {}),
      queryid,
      ...(scope ? { scope } : {}),
    },
  }
}
