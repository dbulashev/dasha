import { useAuthStore } from '@/stores/auth'
import { appURL } from '@/basePath'

/**
 * Fetch wrapper for orval clients. A non-JSON response (e.g. an nginx HTML error
 * page) becomes a `{ message }` payload instead of a SyntaxError, so `assertOk`
 * raises an ApiError with the real HTTP status.
 */
export const customFetch = async <T>(url: string, options?: RequestInit): Promise<T> => {
  const res = await fetch(appURL(url), options)
  if (res.status === 401) useAuthStore().handleUnauthorized()

  const body = [204, 205, 304].includes(res.status) ? null : await res.text()

  let data: unknown = {}
  if (body) {
    const contentType = res.headers.get('content-type') || ''
    if (contentType.includes('application/json')) {
      try {
        data = JSON.parse(body)
      } catch {
        data = { message: `Invalid JSON response (HTTP ${res.status})` }
      }
    } else {
      data = { message: `HTTP ${res.status}` }
    }
  }

  return { data, status: res.status, headers: res.headers } as T
}
