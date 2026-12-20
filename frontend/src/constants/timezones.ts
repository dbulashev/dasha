/**
 * UTC plus the IANA zones covering Russia's eleven offsets (UTC+2..UTC+12).
 *
 * Listed by IANA id, as PostgreSQL (timezone GUC, AT TIME ZONE) and the server
 * logs name them. Offsets come from the runtime's tz database, not hardcoded.
 */
export const TIME_ZONES = [
  'UTC',
  'Europe/Kaliningrad', // MSK−1
  'Europe/Moscow', // MSK
  'Europe/Samara', // MSK+1
  'Asia/Yekaterinburg', // MSK+2
  'Asia/Omsk', // MSK+3
  'Asia/Novosibirsk', // MSK+4
  'Asia/Krasnoyarsk', // MSK+4
  'Asia/Irkutsk', // MSK+5
  'Asia/Yakutsk', // MSK+6
  'Asia/Vladivostok', // MSK+7
  'Asia/Magadan', // MSK+8
  'Asia/Kamchatka', // MSK+9
]

const validity = new Map<string, boolean>()

/**
 * The setting is persisted in localStorage and can outlive this list, and an
 * unknown zone makes Intl throw RangeError. Callers check first and fall back to
 * local time. Cached: this runs on each formatted cell.
 */
export function isValidTimeZone(timeZone: string): boolean {
  const cached = validity.get(timeZone)
  if (cached !== undefined) return cached

  let ok = true
  try {
    new Intl.DateTimeFormat('en-US', { timeZone })
  } catch {
    ok = false
  }

  validity.set(timeZone, ok)

  return ok
}

const wallClockFormats = new Map<string, Intl.DateTimeFormat | null>()

function wallClockFormat(timeZone: string): Intl.DateTimeFormat | null {
  const cached = wallClockFormats.get(timeZone)
  if (cached !== undefined) return cached

  let fmt: Intl.DateTimeFormat | null = null
  try {
    fmt = new Intl.DateTimeFormat('en-US', {
      timeZone,
      hourCycle: 'h23',
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
    })
  } catch {
    fmt = null
  }

  wallClockFormats.set(timeZone, fmt)

  return fmt
}

/**
 * Offset from UTC at the given instant, in milliseconds (Europe/Moscow →
 * +10800000). An unknown zone gives 0 instead of throwing.
 */
export function zoneOffsetMs(timeZone: string, at: Date): number {
  const fmt = wallClockFormat(timeZone)
  if (!fmt) return 0

  const parts = fmt.formatToParts(at)
  const num = (type: string) => Number(parts.find((p) => p.type === type)?.value)
  const wall = Date.UTC(
    num('year'),
    num('month') - 1,
    num('day'),
    num('hour'),
    num('minute'),
    num('second'),
  )
  if (isNaN(wall)) return 0

  // formatToParts carries no milliseconds — compare against the whole second.
  return wall - Math.floor(at.getTime() / 1000) * 1000
}

/**
 * Short offset label ("GMT+3"). Empty for an unknown zone, so a caller can fall
 * back to the bare id.
 */
export function tzOffsetLabel(timeZone: string, at: Date = new Date()): string {
  try {
    const parts = new Intl.DateTimeFormat('en-US', {
      timeZone,
      timeZoneName: 'shortOffset',
    }).formatToParts(at)

    return parts.find((p) => p.type === 'timeZoneName')?.value ?? ''
  } catch {
    return ''
  }
}

/** "Europe/Moscow (GMT+3)" */
export function tzTitle(timeZone: string): string {
  const offset = tzOffsetLabel(timeZone)

  return offset ? `${timeZone} (${offset})` : timeZone
}

/**
 * UTC keeps its own name; other zones show the offset, which is less ambiguous
 * than an abbreviation (MSK vs MSD).
 */
export function tzSuffix(timeZone: string): string {
  if (timeZone === 'UTC') return ' UTC'

  const offset = tzOffsetLabel(timeZone)

  return offset ? ` ${offset}` : ''
}
