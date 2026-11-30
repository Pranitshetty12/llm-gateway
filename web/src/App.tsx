import { Component, useEffect, useState, type FormEvent, type ReactNode } from 'react'
import { api, ApiError, session, usePoll, type Me } from './api'
import { Audit, Held, Overview, Providers, Requests } from './pages'
import { RequestDrawer } from './RequestDrawer'
import { Button, Field, Notice, Status } from './ui'

const pages = { overview: 'Overview', requests: 'Requests', providers: 'Providers', held: 'Held money', audit: 'Audit log' }
export type Page = keyof typeof pages

function initialTheme() {
  try {
    const saved = localStorage.getItem('theme')
    if (saved === 'dark' || saved === 'light') return saved
  } catch {
    /* storage may be blocked */
  }
  return matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light'
}

export function App() {
  const [me, setMe] = useState<Me>()
  const [checking, setChecking] = useState(session.get() !== '')
  const [theme, setTheme] = useState(initialTheme)
  useEffect(() => {
    document.documentElement.dataset.theme = theme
    try {
      localStorage.setItem('theme', theme)
    } catch {
      /* storage may be blocked */
    }
  }, [theme])
  useEffect(() => {
    if (!session.get()) return
    api<Me>('GET', '/admin/me').then(setMe, (e) => (e.status === 401 || e.status === 403) && session.clear()).finally(() => setChecking(false))
  }, [])
  if (checking) return null
  if (!me) return <SignIn onDone={setMe} />
  return <Shell me={me} theme={theme} onTheme={() => setTheme(theme === 'dark' ? 'light' : 'dark')} onSignOut={() => { session.clear(); setMe(undefined) }} />
}

function SignIn({ onDone }: { onDone: (m: Me) => void }) {
  const [key, setKey] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const submit = async (e: FormEvent) => {
    e.preventDefault()
    setBusy(true)
    try {
      const me = await api<Me>('GET', '/admin/me', undefined, key.trim())
      session.set(key.trim())
      onDone(me)
    } catch (err) {
      const status = err instanceof ApiError ? err.status : 0
      setError(status === 401 ? 'That key is not valid. Check that you copied all of it.' : status === 403 ? 'That key belongs to an app. Sign in with an admin key.' : (err as Error).message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <main className="mx-auto flex min-h-dvh max-w-sm flex-col justify-center px-5">
      <div aria-hidden className="mb-8 flex h-10 gap-[2px]">
        <div className="fill-spent w-3/5 rounded-l-sm" />
        <div className="fill-reserved w-1/5" />
        <div className="fill-unknown w-[8%]" />
      </div>
      <h1 className="text-3xl font-semibold tracking-tight">LLM Gateway</h1>
      <p className="mt-2 mb-7 text-muted">See what every team has spent, what is on hold, and what each provider is doing.</p>
      <form onSubmit={submit} className="space-y-4">
        <Field label="Admin key" type="password" autoComplete="off" required autoFocus value={key} onChange={(e) => setKey(e.target.value)} hint="Kept in this browser tab only." />
        {error && <Notice tone="bad">{error}</Notice>}
        <Button type="submit" kind="primary" className="w-full" disabled={busy}>{busy ? 'Signing in' : 'Sign in'}</Button>
      </form>
    </main>
  )
}

function Shell({ me, theme, onTheme, onSignOut }: { me: Me; theme: string; onTheme: () => void; onSignOut: () => void }) {
  const platform = me.role === 'platform_admin'
  const read = () => (location.hash.slice(1) in pages ? (location.hash.slice(1) as Page) : 'overview')
  const [page, setPage] = useState<Page>(read)
  const [open, setOpen] = useState<string>()
  useEffect(() => {
    const on = () => setPage(read())
    addEventListener('hashchange', on)
    return () => removeEventListener('hashchange', on)
  }, [])
  const tabs = (Object.keys(pages) as Page[]).filter((p) => platform || p !== 'providers')
  return (
    <div className="mx-auto max-w-6xl px-4 sm:px-8">
      <a href="#main" onClick={(e) => { e.preventDefault(); document.getElementById('main')?.focus() }} className="sr-only focus:not-sr-only">Skip to content</a>
      <header className="flex flex-wrap items-center gap-x-8 gap-y-3 pt-6">
        <p className="text-lg font-semibold tracking-tight">LLM Gateway</p>
        {platform && <Books />}
        <div className="ml-auto flex gap-2">
          <Button onClick={onTheme} aria-label={`Use ${theme === 'dark' ? 'light' : 'dark'} theme`}>{theme === 'dark' ? 'Light' : 'Dark'}</Button>
          <Button onClick={onSignOut}>Sign out</Button>
        </div>
      </header>
      <nav aria-label="Sections" className="-mx-4 mt-5 overflow-x-auto border-b border-line px-4 sm:mx-0 sm:px-0">
        <ul className="flex gap-6">
          {tabs.map((p) => (
            <li key={p}>
              <a href={`#${p}`} aria-current={p === page ? 'page' : undefined} className={`block border-b-2 py-2.5 whitespace-nowrap ${p === page ? 'border-ink font-medium' : 'border-transparent text-muted hover:text-ink'}`}>{pages[p]}</a>
            </li>
          ))}
        </ul>
      </nav>
      <main id="main" tabIndex={-1} className="py-8 outline-none sm:py-10">
        <Boundary key={page}>
        {page === 'overview' && <Overview me={me} onOpen={setOpen} />}
        {page === 'requests' && <Requests onOpen={setOpen} />}
        {page === 'providers' && platform && <Providers me={me} onOpen={setOpen} />}
        {page === 'held' && <Held me={me} onOpen={setOpen} />}
        {page === 'audit' && <Audit />}
        </Boundary>
      </main>
      {open && <RequestDrawer id={open} onClose={() => setOpen(undefined)} />}
    </div>
  )
}

// Boundary keeps navigation usable if one section fails to render.
class Boundary extends Component<{ children: ReactNode }, { failed: boolean }> {
  state = { failed: false }
  static getDerivedStateFromError() {
    return { failed: true }
  }
  render() {
    if (!this.state.failed) return this.props.children
    return <Notice tone="bad">This section could not be shown. Open another section, or reload the page.</Notice>
  }
}

// Books reports the server-side check of every ledger invariant.
function Books() {
  const { data, error } = usePoll<{ violations: string[]; pending?: boolean }>('/admin/verify', 5000)
  if (error) return <span className="text-sm"><Status tone="bad">Gateway not answering</Status></span>
  if (!data || data.pending) return null
  const n = data.violations.length
  return (
    <span className="text-sm" title={n ? data.violations.join('\n') : 'Every ledger invariant holds'}>
      {n ? <Status tone="bad">{n} ledger violations</Status> : <Status tone="good">Books balance</Status>}
    </span>
  )
}
