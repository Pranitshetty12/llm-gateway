import { useState } from 'react'
import type { Second } from './api'

const W = 60
const H = 100
const series = [
  ['ok', 'Completed', 'var(--spent)'],
  ['open', 'Running', 'var(--reserved)'],
  ['rejected', 'Rejected', 'var(--muted)'],
  ['failed', 'Failed', 'var(--bad)'],
] as const

// Traffic is one column per second, stacked by result.
export function Traffic({ seconds }: { seconds: Second[] }) {
  const [at, setAt] = useState<number>()
  const total = (s: Second) => s.ok + s.open + s.rejected + s.failed
  const top = Math.max(4, ...seconds.map(total))
  const sum = (k: (typeof series)[number][0]) => seconds.reduce((n, s) => n + s[k], 0)
  const hover = at === undefined ? undefined : seconds[at]
  return (
    <figure>
      <div className="relative">
        <span className="absolute top-0 left-0 text-xs text-muted">{top} per second</span>
        <svg viewBox={`0 0 ${W} ${H}`} preserveAspectRatio="none" className="h-44 w-full border-b border-line" role="img"
          aria-label={`Requests in the last minute: ${series.map(([k, name]) => `${sum(k)} ${name.toLowerCase()}`).join(', ')}`}
          onPointerMove={(e) => {
            const r = e.currentTarget.getBoundingClientRect()
            setAt(Math.min(seconds.length - 1, Math.max(0, Math.floor(((e.clientX - r.left) / r.width) * W))))
          }}
          onPointerLeave={() => setAt(undefined)}>
          {at !== undefined && <rect x={at} y={0} width={1} height={H} fill="var(--sunken)" />}
          {seconds.map((s, i) => {
            let y = H
            return series.map(([k, , fill]) => {
              const h = (s[k] / top) * (H - 16)
              y -= h
              return h > 0 ? <rect key={`${s.t}${k}`} x={i + 0.12} y={y} width={0.76} height={Math.max(h - 0.6, 0.6)} fill={fill} /> : null
            })
          })}
        </svg>
        {hover && at !== undefined && (
          <div className="pointer-events-none absolute top-2 rounded-md bg-ink px-3 py-2 text-xs whitespace-nowrap text-bg" style={at < W / 2 ? { left: `calc(${((at + 1) / W) * 100}% + 8px)` } : { right: `calc(${((W - at) / W) * 100}% + 8px)` }}>
            <div>{new Date(hover.t * 1000).toLocaleTimeString([], { hour12: false })}</div>
            {series.map(([k, name]) => hover[k] > 0 && <div key={k}>{hover[k]} {name.toLowerCase()}</div>)}
            {total(hover) === 0 && <div>no requests</div>}
          </div>
        )}
      </div>
      <figcaption>
        <ul className="mt-3 flex flex-wrap gap-x-5 gap-y-1 text-sm text-muted">
          {series.map(([k, name, fill]) => (
            <li key={k} className="flex items-center gap-2"><span aria-hidden className="inline-block h-3 w-3 rounded-[2px]" style={{ background: fill }} />{name} <span className="text-ink">{sum(k)}</span></li>
          ))}
        </ul>
      </figcaption>
    </figure>
  )
}
