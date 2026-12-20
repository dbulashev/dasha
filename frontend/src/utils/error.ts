import type { InstanceUnavailableReason } from '@/api/models/index'
import { ApiError, instanceUnavailableReason } from '@/utils/api'

export function getErrorMessage(err: unknown): string {
  if (err instanceof Error) return err.message
  if (typeof err === 'string') return err
  return String(err)
}

// Stalled-query statuses have an actionable explanation, so the localized text
// beats the server message.
const statusMessages: Record<number, string> = {
  423: 'errorObjectLocked',
  504: 'errorQueryTimeout',
}

// A 503 without a reason (the fleet overview) keeps the server's own message.
const unavailableMessages: Record<InstanceUnavailableReason, string> = {
  starting_up: 'errorInstanceStartingUp',
  too_many_connections: 'errorInstanceNoConnections',
  not_responding: 'errorInstanceNotResponding',
}

export function statusMessageKey(code: number, reason?: string | null): string | undefined {
  if (code === 503)
    return reason ? unavailableMessages[reason as InstanceUnavailableReason] : undefined
  return statusMessages[code]
}

export function apiErrorText(err: unknown, t: (key: string) => string): string {
  const key =
    err instanceof ApiError
      ? statusMessageKey(err.status, instanceUnavailableReason(err))
      : undefined
  return key ? t(key) : getErrorMessage(err)
}
