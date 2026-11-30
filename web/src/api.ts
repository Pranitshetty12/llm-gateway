import { useCallback, useEffect, useRef, useState } from 'react'

const KEY = 'gateway-admin-key'

// The key lives in this tab only and is sent only to this origin.
export const session = {
  get: () => sessionStorage.getItem(KEY) ?? '',
  set: (k: string) => sessionStorage.setItem(KEY, k),
  clear: () => sessionStorage.removeItem(KEY),
}

export class ApiError extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
  ) {
    super(message)
  }
}

export async function api<T>(method: string, path: string, body?: unknown, key = session.get()): Promise<T> {
  let r: Response
  try {
    r = await fetch(path, {
      method,
      headers: { Authorization: `Bearer ${key}` },
      body: body === undefined ? undefined : JSON.stringify(body),
      signal: AbortSignal.timeout(15_000),
    })
  } catch {
    throw new ApiError(0, 'unreachable', 'The gateway did not answer. Check that it is running.')
  }
  const data = await r.json().catch(() => null)
  if (!r.ok) throw new ApiError(r.status, data?.error?.code ?? 'error', data?.error?.message ?? `The gateway answered with HTTP ${r.status}.`)
  return data as T
}

export interface Polled<T> {
  data?: T
  error?: string
  reload: () => void
}

// usePoll keeps the last good data on screen while a refresh fails.
export function usePoll<T>(path: string | null, ms = 2000): Polled<T> {
  const [data, setData] = useState<T>()
  const [error, setError] = useState<string>()
  const [tick, setTick] = useState(0)
  const reload = useCallback(() => setTick((t) => t + 1), [])
  const last = useRef(path)
  useEffect(() => {
    if (last.current !== path) {
      last.current = path
      setData(undefined)
    }
    if (!path) return
    let live = true
    let timer: ReturnType<typeof setTimeout>
    const run = async () => {
      try {
        const d = await api<T>('GET', path)
        if (live) {
          setData(d)
          setError(undefined)
        }
      } catch (e) {
        if (live) setError((e as Error).message)
      }
      if (live) timer = setTimeout(run, document.hidden ? ms * 5 : ms)
    }
    run()
    return () => {
      live = false
      clearTimeout(timer)
    }
  }, [path, ms, tick])
  return { data, error, reload }
}

export interface List<T> {
  data: T[]
}
export interface Me {
  role: 'org_admin' | 'platform_admin'
  demo: boolean
  instance: string
}
export interface Team {
  id: string
  org_id: string
  org: string
  name: string
  rpm_limit: number
  tpm_limit: number
  route_policy: string
  cache_enabled: boolean
  limit_micro: number
  spent_micro: number
  reserved_micro: number
  unknown_micro: number
}
export interface Second {
  t: number
  ok: number
  rejected: number
  failed: number
  open: number
}
export interface Req {
  id: string
  team: string
  model: string
  stream: boolean
  status: string
  error_code: string | null
  created_at: string
  ms: number | null
  gateway: string
  attempts: number
  charged_micro: number
}
export interface Timeline {
  request: (Req & { finished_at: string | null })[]
  attempts: { id: string; seq: number; state: string; reserved_micro: number; charged_micro: number | null; input_tokens: number | null; output_tokens: number | null; reason: string; provider: string; upstream_model: string }[]
  ledger: { kind: string; seq: number; d_spent: number; d_reserved: number; d_unknown: number; reason: string; created_at: string }[]
  events: { kind: string; detail: string; provider: string; created_at: string }[]
}
export interface Gateway {
  id: string
  name: string
  in_flight: number
  health: Record<string, { state: string; latency_ms: number }>
  heartbeat_ms: number
  stopped: boolean
}
export interface Provider {
  id: string
  name: string
  kind: string
  base_url: string
  enabled: boolean
}
export interface ProviderEvent {
  id: number
  kind: string
  detail: string
  created_at: string
  request_id: string | null
  provider: string
  gateway: string | null
}
export interface Unknown {
  id: string
  request_id: string
  team: string
  provider: string
  upstream_model: string
  reserved_micro: number
  sent_at: string
  reason: string
  releasable: boolean
}
export interface Audit {
  id: number
  action: string
  target: string
  actor_key_id: string
  created_at: string
}
export interface Alert {
  id: number
  kind: string
  team: string
  detail: { held_micro: number; charged_micro: number }
  created_at: string
}
