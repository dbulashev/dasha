import { inject, ref, type InjectionKey, type Ref } from 'vue'
import { ApiError, instanceUnavailableReason } from '@/utils/api'

export interface GlobalError {
  // null: not an HTTP failure, so no status is shown.
  code: number | null
  message: string
  reason?: string | null
}

export const errorKey = Symbol('viewError') as InjectionKey<Ref<GlobalError | null>>

export function useViewError() {
  const globalError = inject(errorKey, ref<GlobalError | null>(null))

  function onError(msg: string, err?: unknown) {
    const code = err instanceof ApiError ? err.status : 500
    globalError.value = { code, message: msg, reason: instanceUnavailableReason(err) }
  }

  function onNotice(msg: string) {
    globalError.value = { code: null, message: msg }
  }

  function clearError() {
    globalError.value = null
  }

  return { onError, onNotice, clearError }
}
