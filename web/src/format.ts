// Money arrives as integer micro-dollars and is formatted without floating point.
export function usd(micro: number): string {
  const neg = micro < 0
  const n = Math.abs(micro)
  const whole = Math.trunc(n / 1_000_000)
  const frac = String(n % 1_000_000).padStart(6, '0')
  const cut = frac.slice(0, 2) + frac.slice(2).replace(/0+$/, '')
  return `${neg ? '-' : ''}$${whole.toLocaleString('en-US')}.${cut}`
}

// parseUsd reads dollars with up to six decimals into micro-dollars.
export function parseUsd(text: string): number | null {
  const m = /^\$?(\d{1,9})(?:\.(\d{1,6}))?$/.exec(text.trim().replaceAll(',', ''))
  return m ? Number(m[1]) * 1_000_000 + Number((m[2] ?? '').padEnd(6, '0')) : null
}

export function time(iso: string): string {
  return new Date(iso).toLocaleTimeString([], { hour12: false })
}

export function ago(ms: number): string {
  if (ms < 1000) return `${ms} ms`
  if (ms < 90_000) return `${Math.round(ms / 1000)} s`
  return `${Math.round(ms / 60_000)} min`
}

// segments returns bar widths in percent. Use above the limit is never clipped
// away: the scale grows so the limit mark stays visible inside the bar.
export function segments(b: { limit_micro: number; spent_micro: number; reserved_micro: number; unknown_micro: number }) {
  const used = b.spent_micro + b.reserved_micro + b.unknown_micro
  const scale = Math.max(b.limit_micro, used, 1)
  const pct = (n: number) => (n / scale) * 100
  return { spent: pct(b.spent_micro), reserved: pct(b.reserved_micro), unknown: pct(b.unknown_micro), limit: pct(b.limit_micro), over: used > b.limit_micro }
}
