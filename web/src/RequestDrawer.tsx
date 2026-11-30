import { useEffect, useRef } from 'react'
import { usePoll, type Timeline } from './api'
import { time, usd } from './format'
import { Button, Notice, requestTone, Status } from './ui'

const story: Record<string, string> = {
  RESERVE: 'Reserved the maximum cost',
  SEND: 'Recorded as sent, before any network traffic',
  SETTLE: 'Charged reported usage, released the rest',
  RELEASE: 'Released: nothing was billed',
  UNKNOWN: 'Outcome uncertain, money stays held',
}

// RequestDrawer is a native modal dialog, so focus is trapped and restored and
// Escape closes it.
export function RequestDrawer({ id, onClose }: { id: string; onClose: () => void }) {
  const ref = useRef<HTMLDialogElement>(null)
  useEffect(() => {
    ref.current?.showModal()
  }, [])
  const { data, error } = usePoll<Timeline>(`/admin/requests/${id}`, 1500)
  const r = data?.request[0]
  return (
    <dialog ref={ref} onClose={onClose} onClick={(e) => e.target === ref.current && ref.current.close()} aria-label="Request timeline"
      className="drawer m-0 ml-auto h-dvh max-h-none w-full max-w-lg bg-bg text-ink shadow-2xl backdrop:bg-black/30">
      <div className="min-h-full p-6">
        <div className="flex items-start justify-between gap-4">
          <h2 className="text-xl font-semibold tracking-tight">Request timeline</h2>
          <Button onClick={() => ref.current?.close()}>Close</Button>
        </div>
        <p className="mt-1 text-sm break-all text-muted">{id}</p>
        {error && <div className="mt-4"><Notice tone="bad">{error}</Notice></div>}
        {r && (
          <dl className="mt-6 grid grid-cols-[auto_1fr] gap-x-6 gap-y-1 text-sm">
            <dt className="text-muted">Result</dt>
            <dd><Status tone={requestTone(r.status)}>{r.status.toLowerCase().replace('_', ' ')}{r.error_code ? ` (${r.error_code})` : ''}</Status></dd>
            <dt className="text-muted">Team</dt><dd>{r.team}</dd>
            <dt className="text-muted">Model</dt><dd>{r.model}{r.stream ? ', streaming' : ''}</dd>
            <dt className="text-muted">Gateway</dt><dd>{r.gateway}</dd>
          </dl>
        )}
        {data?.attempts.length === 0 && <div className="mt-6"><Notice>No provider was called, so nothing was reserved.</Notice></div>}
        {data?.attempts.map((a) => (
          <section key={a.id} className="mt-8">
            <h3 className="font-semibold">Attempt {a.seq}, {a.provider}</h3>
            <p className="text-sm text-muted">
              {a.upstream_model}, {usd(a.reserved_micro)} reserved
              {a.charged_micro !== null && `, ${usd(a.charged_micro)} charged`}
              {a.input_tokens ? `, ${a.input_tokens} tokens in and ${a.output_tokens} out` : ''}
            </p>
            <ol className="mt-3 space-y-3 border-l-2 border-line pl-5">
              {data.ledger.filter((e) => e.seq === a.seq).map((e, i) => (
                <li key={i} className="relative text-sm">
                  <span aria-hidden className={`absolute top-1.5 -left-[26px] h-2.5 w-2.5 rounded-full ring-4 ring-bg ${e.kind === 'SETTLE' ? 'bg-spent' : e.kind === 'UNKNOWN' ? 'bg-unknown' : e.kind === 'RELEASE' ? 'bg-muted' : 'bg-reserved'}`} />
                  <span className="flex justify-between gap-4"><span>{story[e.kind] ?? e.kind}</span><time className="shrink-0 text-muted">{time(e.created_at)}</time></span>
                  {e.reason && e.kind !== 'SETTLE' && <span className="text-muted">{e.reason}</span>}
                </li>
              ))}
            </ol>
          </section>
        ))}
        {data && data.events.length > 0 && (
          <section className="mt-8">
            <h3 className="font-semibold">Provider events</h3>
            <ul className="mt-2 space-y-1 text-sm">
              {data.events.map((e, i) => <li key={i}>{time(e.created_at)}, {e.provider}: {e.kind.replaceAll('_', ' ')}{e.detail && <span className="text-muted"> ({e.detail})</span>}</li>)}
            </ul>
          </section>
        )}
      </div>
    </dialog>
  )
}
