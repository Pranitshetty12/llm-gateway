import type { ButtonHTMLAttributes, InputHTMLAttributes, ReactNode } from 'react'
import { segments, usd } from './format'
import type { Team } from './api'

export function Button({ kind = 'plain', className = '', ...p }: ButtonHTMLAttributes<HTMLButtonElement> & { kind?: 'plain' | 'primary' | 'danger' }) {
  const look = {
    plain: 'border border-line hover:bg-sunken',
    primary: 'bg-ink text-bg hover:opacity-85',
    danger: 'border border-bad text-bad hover:bg-sunken',
  }[kind]
  return <button type="button" className={`h-9 rounded-md px-3.5 text-sm font-medium transition-colors ${look} ${className}`} {...p} />
}

export function Field({ label, hint, ...p }: InputHTMLAttributes<HTMLInputElement> & { label: string; hint?: string }) {
  return (
    <label className="block text-sm">
      <span className="text-muted">{label}</span>
      <input className="mt-1 block h-9 w-full rounded-md border border-line bg-bg px-3 text-ink" {...p} />
      {hint && <span className="mt-1 block text-xs text-muted">{hint}</span>}
    </label>
  )
}

export function Section({ title, note, action, children }: { title: string; note?: string; action?: ReactNode; children: ReactNode }) {
  return (
    <section className="mt-12 first:mt-0">
      <div className="mb-4 flex flex-wrap items-end justify-between gap-x-6 gap-y-2">
        <div>
          <h2 className="text-xl font-semibold tracking-tight">{title}</h2>
          {note && <p className="mt-0.5 max-w-prose text-sm text-muted">{note}</p>}
        </div>
        {action}
      </div>
      {children}
    </section>
  )
}

export function Notice({ tone = 'muted', children }: { tone?: 'muted' | 'bad'; children: ReactNode }) {
  return (
    <p role={tone === 'bad' ? 'alert' : undefined} className={`rounded-md bg-sunken px-4 py-3 text-sm ${tone === 'bad' ? 'text-bad' : 'text-muted'}`}>
      {children}
    </p>
  )
}

const shapes: Record<string, [string, string]> = {
  // state -> [color class, symbol]; the symbol carries meaning without color
  good: ['text-good', '●'],
  wait: ['text-muted', '○'],
  warn: ['text-unknown', '◆'],
  bad: ['text-bad', '▲'],
}
export function Status({ tone, children }: { tone: 'good' | 'wait' | 'warn' | 'bad'; children: ReactNode }) {
  const [color, mark] = shapes[tone]
  return (
    <span className="inline-flex items-center gap-1.5 whitespace-nowrap">
      <span aria-hidden className={`text-[0.8em] leading-none ${color}`}>{mark}</span>
      {children}
    </span>
  )
}

export function requestTone(status: string) {
  return status === 'COMPLETED' ? 'good' : status === 'IN_PROGRESS' ? 'wait' : status === 'REJECTED' || status === 'CANCELLED' ? 'warn' : 'bad'
}

export function Table({ head, children, empty, label }: { head: string[]; children: ReactNode[]; empty: string; label: string }) {
  if (children.length === 0) return <Notice>{empty}</Notice>
  return (
    <div className="-mx-4 overflow-x-auto px-4" tabIndex={0} role="region" aria-label={label}>
      <table className="w-full text-left text-sm">
        <thead>
          <tr className="border-b border-line text-muted">
            {head.map((h) => (
              <th key={h} scope="col" className={`py-2 pr-6 font-normal whitespace-nowrap last:pr-0 ${numeric.has(h) ? 'text-right' : ''}`}>{h}</th>
            ))}
          </tr>
        </thead>
        <tbody>{children}</tbody>
      </table>
    </div>
  )
}
const numeric = new Set(['Attempts', 'Charged', 'Took', 'Requests in flight'])
export const num = 'py-2 pr-6 text-right align-top whitespace-nowrap last:pr-0'
export const cell = 'py-2 pr-6 align-top whitespace-nowrap last:pr-0'
export const row = 'border-b border-line last:border-0'

const parts = [
  ['spent', 'Spent', 'charged from reported usage'],
  ['reserved', 'Reserved', 'held for requests in progress'],
  ['unknown', 'Unknown', 'held because the outcome is uncertain'],
] as const

// BudgetBar is the one loud element of the interface. Texture encodes certainty:
// solid money is gone, hatched money is in flight, dotted money is undecided.
export function BudgetBar({ team, large = false }: { team: Team; large?: boolean }) {
  const s = segments(team)
  const value = { spent: team.spent_micro, reserved: team.reserved_micro, unknown: team.unknown_micro }
  const text = parts.map(([k, name]) => `${name} ${usd(value[k])}`).join(', ')
  return (
    <div role="img" aria-label={`${team.name}: ${text}, limit ${usd(team.limit_micro)}`} className={`relative flex gap-[2px] overflow-visible rounded-sm bg-sunken ${large ? 'h-14' : 'h-8'}`}>
      {parts.map(([k, name, meaning]) =>
        s[k] > 0 ? <div key={k} title={`${name} ${usd(value[k])}, ${meaning}`} style={{ width: `${s[k]}%` }} className={`fill-${k} min-w-[3px] first:rounded-l-sm transition-[width] duration-300`} /> : null,
      )}
      <div aria-hidden style={{ left: `calc(${s.limit}% - 2px)` }} className={`absolute -top-1.5 -bottom-1.5 w-[2px] ${s.over ? 'bg-bad' : 'bg-ink'}`} />
    </div>
  )
}

export function Legend() {
  return (
    <ul className="flex flex-wrap gap-x-5 gap-y-1 text-sm text-muted">
      {parts.map(([k, name, meaning]) => (
        <li key={k} className="flex items-center gap-2">
          <span aria-hidden className={`fill-${k} inline-block h-3 w-5 rounded-[2px]`} />
          <span><span className="text-ink">{name}</span>, {meaning}</span>
        </li>
      ))}
    </ul>
  )
}
