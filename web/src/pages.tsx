import { useState, type FormEvent } from 'react'
import { api, usePoll, type Alert, type Audit as AuditRow, type Gateway, type List, type Me, type Provider, type ProviderEvent, type Req, type Second, type Team, type Unknown } from './api'
import { ago, parseUsd, time, usd } from './format'
import { Traffic } from './Traffic'
import { BudgetBar, Button, cell, Field, Legend, Notice, num, requestTone, row, Section, Status, Table } from './ui'

type Open = (id: string) => void

export function Overview({ me, onOpen }: { me: Me; onOpen: Open }) {
  const teams = usePoll<List<Team>>('/admin/teams', 1000)
  const traffic = usePoll<List<Second>>('/admin/traffic', 1000)
  const requests = usePoll<List<Req>>('/admin/requests', 2000)
  const alerts = usePoll<List<Alert>>('/admin/alerts', 5000)
  return (
    <>
      <Section title="Team budgets" note="The mark is the hard limit. Nothing new is sent when a request's maximum cost would cross it." action={<Legend />}>
        {teams.error && <Notice tone="bad">{teams.error}</Notice>}
        {teams.data?.data.length === 0 && <Notice>No teams yet. Create one with the admin API, then set its budget here.</Notice>}
        <ul className="space-y-9 pt-2">
          {teams.data?.data.map((t) => <TeamRow key={t.id} team={t} me={me} reload={teams.reload} />)}
        </ul>
      </Section>
      {alerts.data && alerts.data.data.length > 0 && (
        <Section title="Alerts" note="A provider billed more than was reserved. The full amount is recorded, and the team is blocked while over its limit.">
          <ul className="space-y-1 text-sm">
            {alerts.data.data.slice(0, 5).map((a) => (
              <li key={a.id}><Status tone="bad">{time(a.created_at)}, {a.team}: charged {usd(a.detail.charged_micro)} against {usd(a.detail.held_micro)} held</Status></li>
            ))}
          </ul>
        </Section>
      )}
      <Section title="Live traffic" note="Requests started in each of the last 60 seconds.">
        {traffic.data ? <Traffic seconds={traffic.data.data} /> : <div className="h-44" />}
      </Section>
      <Section title="Latest requests" action={<a href="#requests" className="text-sm text-accent underline-offset-4 hover:underline">See all requests</a>}>
        <RequestTable list={requests.data?.data.slice(0, 8)} onOpen={onOpen} />
      </Section>
    </>
  )
}

function TeamRow({ team, me, reload }: { team: Team; me: Me; reload: () => void }) {
  const [editing, setEditing] = useState(false)
  const left = team.limit_micro - team.spent_micro - team.reserved_micro - team.unknown_micro
  return (
    <li>
      <div className="mb-2.5 flex flex-wrap items-baseline gap-x-4 gap-y-1">
        <h3 className="text-lg font-semibold">{team.org} / {team.name}</h3>
        <p className={left < 0 ? 'text-bad' : 'text-muted'}>{left < 0 ? `${usd(-left)} over a limit of` : `${usd(left)} left of`} {usd(team.limit_micro)}</p>
        <div className="ml-auto flex gap-2">
          {me.demo && <Burst team={team} />}
          <Button onClick={() => setEditing(!editing)} aria-expanded={editing}>{editing ? 'Cancel' : 'Change limit'}</Button>
        </div>
      </div>
      <BudgetBar team={team} large />
      <p className="mt-2 text-sm text-muted">
        <span className="text-ink">{usd(team.spent_micro)}</span> spent, <span className="text-ink">{usd(team.reserved_micro)}</span> reserved, <span className="text-ink">{usd(team.unknown_micro)}</span> unknown
      </p>
      {editing && <EditBudget team={team} done={() => { setEditing(false); reload() }} />}
    </li>
  )
}

function EditBudget({ team, done }: { team: Team; done: () => void }) {
  const [text, setText] = useState(usd(team.limit_micro))
  const [error, setError] = useState('')
  const micro = parseUsd(text)
  const used = team.spent_micro + team.reserved_micro + team.unknown_micro
  const save = async (e: FormEvent) => {
    e.preventDefault()
    if (micro === null) return setError('Enter dollars with up to six decimals, such as 25.00.')
    try {
      await api('PUT', `/admin/teams/${team.id}/budget`, { limit_micro: micro })
      done()
    } catch (err) {
      setError((err as Error).message)
    }
  }
  return (
    <form onSubmit={save} className="mt-4 max-w-md space-y-3">
      <Field label="New hard limit in dollars" value={text} onChange={(e) => setText(e.target.value)} autoFocus inputMode="decimal"
        hint={micro !== null && micro < used ? 'This is below current use. Running requests finish; new ones are rejected.' : undefined} />
      {error && <Notice tone="bad">{error}</Notice>}
      <Button type="submit" kind="primary">Save limit</Button>
    </form>
  )
}

// Burst sends demo traffic with a key minted for this click and revoked after.
function Burst({ team }: { team: Team }) {
  const [state, setState] = useState('')
  const send = async () => {
    setState('Sending')
    try {
      const key = await api<{ id: string; key: string }>('POST', `/admin/teams/${team.id}/keys?label=dashboard-demo`)
      const codes: Record<string, number> = {}
      await Promise.all(Array.from({ length: 50 }, async () => {
        const code = await api('POST', '/v1/chat/completions', { model: 'demo-chat', max_tokens: 200, messages: [{ role: 'user', content: 'hello' }] }, key.key).then(() => 'ok', (e) => e.code)
        codes[code] = (codes[code] ?? 0) + 1
      }))
      await api('DELETE', `/admin/keys/${key.id}`)
      setState(Object.entries(codes).map(([c, n]) => `${n} ${c.replaceAll('_', ' ')}`).join(', '))
    } catch (e) {
      setState((e as Error).message)
    }
  }
  return (
    <span className="flex items-center gap-3">
      <span role="status" className="text-sm text-muted">{state}</span>
      <Button onClick={send} disabled={state === 'Sending'}>Send 50 requests</Button>
    </span>
  )
}

function RequestTable({ list, onOpen }: { list?: Req[]; onOpen: Open }) {
  if (!list) return null
  return (
    <Table label="Requests" head={['Started', 'Result', 'Team', 'Model', 'Attempts', 'Charged', 'Took', 'Gateway']} empty="No requests yet. Send one to /v1/chat/completions and it appears here.">
      {list.map((r) => (
        <tr key={r.id} className={row}>
          <td className={cell}><button type="button" onClick={() => onOpen(r.id)} className="text-accent underline-offset-4 hover:underline" aria-label={`Open request started ${time(r.created_at)}`}>{time(r.created_at)}</button></td>
          <td className={cell}><Status tone={requestTone(r.status)}>{r.error_code ? r.error_code.replaceAll('_', ' ') : r.status.toLowerCase().replace('_', ' ')}</Status></td>
          <td className={cell}>{r.team}</td>
          <td className={cell}>{r.model}{r.stream && <span className="text-muted"> streaming</span>}</td>
          <td className={num}>{r.attempts}</td>
          <td className={num}>{usd(r.charged_micro)}</td>
          <td className={num}>{r.ms === null ? 'running' : ago(r.ms)}</td>
          <td className={cell}>{r.gateway}</td>
        </tr>
      ))}
    </Table>
  )
}

export function Requests({ onOpen }: { onOpen: Open }) {
  const { data, error } = usePoll<List<Req>>('/admin/requests', 2000)
  const [only, setOnly] = useState('all')
  const list = data?.data.filter((r) => only === 'all' || (only === 'failed' ? r.status !== 'COMPLETED' && r.status !== 'IN_PROGRESS' : r.attempts > 1))
  return (
    <Section title="Requests" note="The latest 60. Prompts and responses are not stored." action={
      <label className="text-sm text-muted">Show{' '}
        <select value={only} onChange={(e) => setOnly(e.target.value)} className="ml-1 h-9 rounded-md border border-line bg-bg px-2 text-ink">
          <option value="all">all</option>
          <option value="failed">not completed</option>
          <option value="failover">more than one attempt</option>
        </select>
      </label>
    }>
      {error && <Notice tone="bad">{error}</Notice>}
      <RequestTable list={list} onOpen={onOpen} />
    </Section>
  )
}

const modes: [string, object][] = [
  ['Healthy', { mode: 'ok', chunks: 8 }],
  ['Slow (2 s)', { mode: 'ok', chunks: 8, latency_ms: 2000 }],
  ['Return 500', { mode: 'status', status: 500 }],
  ['Return 429', { mode: 'status', status: 429 }],
  ['Cut the connection', { mode: 'disconnect', chunks: 8 }],
  ['Omit usage', { mode: 'no_usage', chunks: 8 }],
  ['Bill 10 times the limit', { mode: 'overbill', chunks: 8 }],
]
const breaker: Record<string, ['good' | 'warn' | 'bad', string]> = { closed: ['good', 'healthy'], half_open: ['warn', 'ready for a probe'], open: ['bad', 'circuit open'] }

export function Providers({ me, onOpen }: { me: Me; onOpen: Open }) {
  const providers = usePoll<List<Provider>>('/admin/providers', 3000)
  const health = usePoll<List<Gateway>>('/admin/health', 2000)
  const events = usePoll<List<ProviderEvent>>('/admin/events', 2000)
  const [note, setNote] = useState('')
  const gateways = health.data?.data ?? []
  const run = (what: string, p: Promise<unknown>) => p.then(() => setNote(what), (e) => setNote(e.message)).finally(providers.reload)
  return (
    <>
      <Section title="Providers" note="Each gateway keeps its own circuit breaker, so they can disagree for a moment.">
        {providers.error && <Notice tone="bad">{providers.error}</Notice>}
        <Table label="Providers" head={['Provider', 'Protocol', 'Address', ...gateways.map((g) => `Seen by ${g.name}`), 'State', ...(me.demo ? ['Simulate'] : [])]} empty="No providers configured.">
          {(providers.data?.data ?? []).map((p) => (
            <tr key={p.id} className={row}>
              <td className={`${cell} font-medium`}>{p.name}</td>
              <td className={cell}>{p.kind}</td>
              <td className={`${cell} text-muted`}>{p.base_url}</td>
              {gateways.map((g) => {
                const h = g.health[p.id]
                return <td key={g.id} className={cell}>{h ? <Status tone={breaker[h.state][0]}>{breaker[h.state][1]}{h.latency_ms > 0 && `, ${h.latency_ms} ms`}</Status> : <span className="text-muted">not used yet</span>}</td>
              })}
              <td className={cell}><Button onClick={() => run(`${p.name} ${p.enabled ? 'disabled' : 'enabled'}.`, api('PATCH', `/admin/providers/${p.id}`, { enabled: !p.enabled }))}>{p.enabled ? 'Disable' : 'Enable'}</Button></td>
              {me.demo && (
                <td className={cell}>
                  {p.base_url.startsWith('http:') && (
                    <select aria-label={`Simulate on ${p.name}`} defaultValue="" onChange={(e) => e.target.value && run(`${p.name}: ${modes[+e.target.value][0].toLowerCase()}.`, api('PUT', `/admin/demo/providers/${p.id}`, modes[+e.target.value][1]))} className="h-9 rounded-md border border-line bg-bg px-2">
                      <option value="" disabled>Choose</option>
                      {modes.map(([name], i) => <option key={name} value={i}>{name}</option>)}
                    </select>
                  )}
                </td>
              )}
            </tr>
          ))}
        </Table>
        <p role="status" className="mt-3 min-h-6 text-sm text-muted">{note}</p>
      </Section>
      <Section title="Gateways" note="A gateway that stops sending heartbeats has its unsent money released and its sent money held." action={me.demo && <Button kind="danger" onClick={() => confirm('Crash the gateway that answers this click? Its requests in progress are cut off.') && run('Crashed one gateway. It restarts by itself.', api('POST', '/admin/demo/crash'))}>Crash a gateway</Button>}>
        <Table label="Gateways" head={['Gateway', 'State', 'Last heartbeat', 'Requests in flight']} empty="No gateway has registered.">
          {gateways.map((g) => (
            <tr key={g.id} className={row}>
              <td className={`${cell} font-medium`}>{g.name}</td>
              <td className={cell}>{g.stopped ? <Status tone="wait">stopped</Status> : g.heartbeat_ms > 15_000 ? <Status tone="bad">lost</Status> : <Status tone="good">running</Status>}</td>
              <td className={cell}>{ago(g.heartbeat_ms)} ago</td>
              <td className={num}>{g.in_flight}</td>
            </tr>
          ))}
        </Table>
      </Section>
      <Section title="Failover events">
        <Table label="Failover events" head={['Time', 'Provider', 'Event', 'Detail', 'Gateway', 'Request']} empty="Nothing has failed. Failed attempts and breaker changes appear here.">
          {(events.data?.data ?? []).slice(0, 25).map((e) => (
            <tr key={e.id} className={row}>
              <td className={cell}>{time(e.created_at)}</td>
              <td className={cell}>{e.provider}</td>
              <td className={cell}><Status tone={e.kind === 'breaker_closed' ? 'good' : e.kind === 'breaker_opened' ? 'bad' : 'warn'}>{e.kind.replaceAll('_', ' ')}</Status></td>
              <td className={`${cell} text-muted`}>{e.detail}</td>
              <td className={cell}>{e.gateway}</td>
              <td className={cell}>{e.request_id && <button type="button" className="text-accent underline-offset-4 hover:underline" onClick={() => onOpen(e.request_id!)}>Open</button>}</td>
            </tr>
          ))}
        </Table>
      </Section>
    </>
  )
}

export function Held({ me, onOpen }: { me: Me; onOpen: Open }) {
  const { data, error, reload } = usePoll<List<Unknown>>('/admin/attempts/unknown', 3000)
  const [active, setActive] = useState<string>()
  return (
    <Section title="Held money" note="These attempts may have been billed, so their money stays held until someone records evidence from the provider. Waiting never releases it.">
      {error && <Notice tone="bad">{error}</Notice>}
      {data?.data.length === 0 && <Notice>Nothing is held. Attempts with an uncertain outcome appear here.</Notice>}
      <ul>
        {data?.data.map((a) => (
          <li key={a.id} className="border-b border-line py-4 last:border-0">
            <div className="flex flex-wrap items-baseline gap-x-5 gap-y-1">
              <span className="text-lg font-semibold">{usd(a.reserved_micro)}</span>
              <span>{a.team}, {a.provider}</span>
              <span className="text-sm text-muted">{time(a.sent_at)}, {a.reason}</span>
              <span className="ml-auto flex gap-2">
                <Button onClick={() => onOpen(a.request_id)}>Timeline</Button>
                {me.role === 'platform_admin' && <Button onClick={() => setActive(active === a.id ? undefined : a.id)} aria-expanded={active === a.id}>{active === a.id ? 'Cancel' : 'Resolve'}</Button>}
              </span>
            </div>
            {active === a.id && <Resolve attempt={a} done={() => { setActive(undefined); reload() }} />}
          </li>
        ))}
      </ul>
    </Section>
  )
}

function Resolve({ attempt, done }: { attempt: Unknown; done: () => void }) {
  const [evidence, setEvidence] = useState('')
  const [tokens, setTokens] = useState({ in: '', cached: '', write: '', out: '' })
  const [error, setError] = useState('')
  const send = (body: object) => api('POST', `/admin/attempts/${attempt.id}/reconcile`, { evidence, ...body }).then(done, (e) => setError(e.message))
  return (
    <div className="mt-4 max-w-xl space-y-4">
      <p className="text-sm break-all text-muted">Look up client request ID {attempt.id} at the provider.</p>
      <Field label="Evidence" value={evidence} onChange={(e) => setEvidence(e.target.value)} placeholder="Usage export of 30 Nov, line 42" hint="Recorded in the ledger. At least 10 characters." />
      <div className="flex flex-wrap items-end gap-3">
        <div className="w-28"><Field label="Uncached in" inputMode="numeric" value={tokens.in} onChange={(e) => setTokens({ ...tokens, in: e.target.value })} /></div>
        <div className="w-28"><Field label="Cached in" inputMode="numeric" placeholder="0" value={tokens.cached} onChange={(e) => setTokens({ ...tokens, cached: e.target.value })} /></div>
        <div className="w-28"><Field label="Cache write" inputMode="numeric" placeholder="0" value={tokens.write} onChange={(e) => setTokens({ ...tokens, write: e.target.value })} /></div>
        <div className="w-28"><Field label="Tokens out" inputMode="numeric" value={tokens.out} onChange={(e) => setTokens({ ...tokens, out: e.target.value })} /></div>
        <Button kind="primary" disabled={!/^\d+$/.test(tokens.in) || !/^\d+$/.test(tokens.out)} onClick={() => send({ action: 'settle', input_tokens: Number(tokens.in), cached_tokens: Number(tokens.cached), cache_write_tokens: Number(tokens.write), output_tokens: Number(tokens.out) })}>Charge this usage</Button>
      </div>
      <div className="flex items-center gap-3">
        <Button kind="danger" disabled={!attempt.releasable} onClick={() => send({ action: 'release' })}>Release, not billed</Button>
        {!attempt.releasable && <span className="text-sm text-muted">Too recent: the provider could still be processing it.</span>}
      </div>
      {error && <Notice tone="bad">{error}</Notice>}
    </div>
  )
}

export function Audit() {
  const { data, error } = usePoll<List<AuditRow>>('/admin/audit', 5000)
  return (
    <Section title="Audit log" note="Every admin change, written in the same transaction as the change itself. Entries cannot be edited.">
      {error && <Notice tone="bad">{error}</Notice>}
      {data && (
        <Table label="Audit log" head={['Time', 'Action', 'Target', 'Admin key']} empty="No admin changes yet.">
          {data.data.map((a) => (
            <tr key={a.id} className={row}>
              <td className={cell}>{new Date(a.created_at).toLocaleString([], { hour12: false })}</td>
              <td className={cell}>{a.action.replace('.', ' ').replace('_', ' ')}</td>
              <td className={`${cell} text-muted`}>{a.target}</td>
              <td className={`${cell} text-muted`}>{a.actor_key_id?.slice(0, 8)}</td>
            </tr>
          ))}
        </Table>
      )}
    </Section>
  )
}
