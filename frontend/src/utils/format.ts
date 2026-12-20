import { useLocaleStore } from '@/stores/locale'
import { usePrefsStore } from '@/stores/prefs'
import { isValidTimeZone, tzSuffix, zoneOffsetMs } from '@/constants/timezones'

export function fmtLag(seconds: number | null | undefined): string {
  if (seconds == null || seconds === 0) return '0 s'
  if (seconds < 1) return `${Math.round(seconds * 1000)} ms`
  if (seconds < 60) return `${seconds.toFixed(1)} s`
  return `${Math.floor(seconds / 60)}m ${Math.round(seconds % 60)} s`
}

export function fmtBytes(bytes: number | null | undefined): string {
  if (bytes == null) return '—'
  if (bytes >= 1073741824) return (bytes / 1073741824).toFixed(1) + ' GB'
  if (bytes >= 1048576) return (bytes / 1048576).toFixed(1) + ' MB'
  if (bytes >= 1024) return (bytes / 1024).toFixed(1) + ' KB'
  return bytes + ' B'
}

type TFunc = (key: string) => string

export function fmtMs(ms: number | null | undefined, t: TFunc): string {
  if (ms == null) return '—'
  if (Math.abs(ms) >= 3600000) {
    const h = Math.floor(Math.abs(ms) / 3600000)
    const m = Math.floor((Math.abs(ms) % 3600000) / 60000)
    const sign = ms < 0 ? '-' : ''
    return m > 0 ? `${sign}${h} ${t('time.h')} ${m} ${t('time.min')}` : `${sign}${h} ${t('time.h')}`
  }
  if (Math.abs(ms) >= 60000) {
    const m = Math.floor(Math.abs(ms) / 60000)
    const s = Math.floor((Math.abs(ms) % 60000) / 1000)
    const sign = ms < 0 ? '-' : ''
    return s > 0
      ? `${sign}${m} ${t('time.min')} ${s} ${t('time.sec')}`
      : `${sign}${m} ${t('time.min')}`
  }
  if (Math.abs(ms) >= 1000) return `${(ms / 1000).toFixed(1)} ${t('time.sec')}`
  if (Math.abs(ms) >= 1) return `${ms.toFixed(1)} ${t('time.ms')}`
  if (Math.abs(ms) >= 0.001) return `${(ms * 1000).toFixed(1)} ${t('time.us')}`
  return `0 ${t('time.ms')}`
}

export interface TimeScale {
  divisor: number
  unit: string
}

export function pickTimeScale(maxMs: number): TimeScale {
  const abs = Math.abs(maxMs || 0)
  if (abs >= 3600000) return { divisor: 3600000, unit: 'h' }
  if (abs >= 60000) return { divisor: 60000, unit: 'min' }
  if (abs >= 1000) return { divisor: 1000, unit: 'sec' }
  if (abs > 0 && abs < 1) return { divisor: 0.001, unit: 'us' }
  return { divisor: 1, unit: 'ms' }
}

export function fmtScaled(ms: number, scale: TimeScale): string {
  const v = ms / scale.divisor
  if (Number.isInteger(v)) return String(v)
  return v.toFixed(1)
}

export function fmtPct(v: number | null | undefined, decimals = 1): string {
  if (v == null) return '—'
  return v.toFixed(decimals) + '%'
}

// Fixed decimals in the language the user picked: 10,43 in ru and de, 10.43 in en.
export function fmtDecimal(v: number, decimals: number): string {
  const locale = useLocaleStore().currentLocale().replace('_', '-')
  return v.toLocaleString(locale, {
    minimumFractionDigits: decimals,
    maximumFractionDigits: decimals,
  })
}

export function fmtInt(v: number | null | undefined): string {
  if (v == null) return '—'
  return v.toLocaleString()
}

// k/M/B suffixes, locale-independent; values below 10k stay exact.
export function fmtCompact(v: number | null | undefined): string {
  if (v == null) return '—'
  const abs = Math.abs(v)
  if (abs >= 1e9) return trimZero((v / 1e9).toFixed(1)) + 'B'
  if (abs >= 1e6) return trimZero((v / 1e6).toFixed(1)) + 'M'
  if (abs >= 1e4) return trimZero((v / 1e3).toFixed(1)) + 'k'
  return fmtInt(v)
}

// Compact form for fractional values: k/M/B from 1000 up, at most one decimal.
// fmtCompact's locale path renders 2312.393 as "2 312,393", which reads as millions.
export function fmtCompactFloat(v: number | null | undefined): string {
  if (v == null) return '—'
  const abs = Math.abs(v)
  if (abs >= 1e9) return trimZero((v / 1e9).toFixed(1)) + 'B'
  if (abs >= 1e6) return trimZero((v / 1e6).toFixed(1)) + 'M'
  if (abs >= 1e3) return trimZero((v / 1e3).toFixed(1)) + 'k'
  if (abs >= 10) return String(Math.round(v))
  return trimZero(v.toFixed(1))
}

function trimZero(s: string): string {
  return s.endsWith('.0') ? s.slice(0, -2) : s
}

// The persisted zone, or 'local' when it is unset or no longer valid, so Intl
// never throws.
function activeZone(): string {
  const tz = usePrefsStore().timezone

  return tz !== 'local' && isValidTimeZone(tz) ? tz : 'local'
}

function dateIntl(): { locale: string; options: Intl.DateTimeFormatOptions } {
  const locale = useLocaleStore().currentLocale().replace('_', '-') // ru_RU -> ru-RU
  const options: Intl.DateTimeFormatOptions = {}
  const tz = activeZone()

  if (tz !== 'local') {
    options.timeZone = tz
  }

  return { locale, options }
}

// Only a fixed zone is labelled; an unlabelled time already means local.
function zoneSuffix(): string {
  const tz = activeZone()

  return tz === 'local' ? '' : tzSuffix(tz)
}

/** Suffix a form label with the display zone: "From (GMT+3)". */
export function withZoneLabel(label: string): string {
  const zone = zoneSuffix().trim()

  return zone ? `${label} (${zone})` : label
}

// 'local' is the browser's own offset.
function zoneOffsetAt(at: Date): number {
  const tz = activeZone()

  return tz === 'local' ? -at.getTimezoneOffset() * 60000 : zoneOffsetMs(tz, at)
}

/**
 * Wall clock of an instant in the display zone, as the `YYYY-MM-DDTHH:mm:ss`
 * value a `date`/`datetime-local` input takes. Native inputs only speak the
 * browser's zone.
 */
export function toDateTimeInput(at: Date): string {
  return new Date(at.getTime() + zoneOffsetAt(at)).toISOString().slice(0, 19)
}

/** Inverse of toDateTimeInput; null for an unparsable or empty value. */
export function fromDateTimeInput(value: string): Date | null {
  const wall = Date.parse(`${value}Z`)
  if (isNaN(wall)) return null

  // The offset that applies is the one in effect at the resulting instant, not
  // at the naive guess — across a DST change the two differ.
  const guess = wall - zoneOffsetAt(new Date(wall))

  return new Date(wall - zoneOffsetAt(new Date(guess)))
}

function parseDate(iso: string | null | undefined): Date | null {
  if (!iso) return null
  const d = new Date(iso)
  // Pre-2000 dates are epoch-zero placeholders PostgreSQL reports as "never".
  if (isNaN(d.getTime()) || d.getFullYear() < 2000) return null
  return d
}

/** Returns `empty` for missing/unparsable values and epoch-zero placeholders. */
export function fmtDateTime(iso: string | null | undefined, empty = '—'): string {
  const d = parseDate(iso)
  if (!d) return empty
  const { locale, options } = dateIntl()
  return d.toLocaleString(locale, options) + zoneSuffix()
}

export function fmtDate(iso: string | null | undefined, empty = '—'): string {
  const d = parseDate(iso)
  if (!d) return empty
  const { locale, options } = dateIntl()
  return d.toLocaleDateString(locale, options) + zoneSuffix()
}

/** `withDate` adds day/month for spans longer than a day. */
export function fmtChartTime(value: string | number | Date, withDate: boolean): string {
  const d = value instanceof Date ? value : new Date(value)
  if (isNaN(d.getTime())) return ''
  const { locale, options } = dateIntl()

  const time: Intl.DateTimeFormatOptions = { ...options, hour: '2-digit', minute: '2-digit' }
  if (!withDate) return d.toLocaleTimeString(locale, time)

  return d.toLocaleString(locale, { ...time, month: '2-digit', day: '2-digit' })
}

/** Length of a window ("2 дн 3 ч 10 мин"), never the age of the snapshot itself. */
export function fmtWindow(
  from: string | null | undefined,
  to: string | null | undefined,
  t: TFunc,
  unknownLabel = '?',
): string {
  if (!from || !to) return unknownLabel
  const fromMs = new Date(from).getTime()
  const toMs = new Date(to).getTime()
  if (!Number.isFinite(fromMs) || !Number.isFinite(toMs)) return unknownLabel
  const diff = toMs - fromMs
  if (diff < 0) return '—'
  let remaining = Math.floor(diff / 1000)
  const days = Math.floor(remaining / 86400)
  remaining %= 86400
  const hrs = Math.floor(remaining / 3600)
  remaining %= 3600
  const min = Math.floor(remaining / 60)
  const sec = remaining % 60
  const parts: string[] = []
  if (days > 0) parts.push(`${days} ${t('time.d')}`)
  if (hrs > 0) parts.push(`${hrs} ${t('time.h')}`)
  if (min > 0) parts.push(`${min} ${t('time.min')}`)
  if (sec > 0 || parts.length === 0) parts.push(`${sec} ${t('time.sec')}`)
  return parts.join(' ')
}

/**
 * Rounds to at most `decimals` places, dropping trailing zeros (90.2249 → 90.22).
 * Non-finite and non-number values pass through, so it is safe to map over mixed objects.
 */
export function fmtNum(value: unknown, decimals = 2): unknown {
  if (typeof value !== 'number' || !Number.isFinite(value)) return value
  if (Number.isInteger(value)) return value
  return Number(value.toFixed(decimals))
}

export function fmtRowCount(n: number): string {
  if (n >= 1_000_000_000) return parseFloat((n / 1_000_000_000).toFixed(1)) + 'B'
  if (n >= 1_000_000) return parseFloat((n / 1_000_000).toFixed(1)) + 'M'
  if (n >= 1_000) return parseFloat((n / 1_000).toFixed(1)) + 'K'
  return n.toLocaleString()
}

/** Axis label with seconds. */
export function fmtClockTime(value: number): string {
  const d = new Date(value)
  if (isNaN(d.getTime())) return ''
  const { locale, options } = dateIntl()
  return d.toLocaleTimeString(locale, {
    ...options,
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  })
}
