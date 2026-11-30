import { readFileSync } from 'node:fs'
import { expect, test } from 'vitest'

// Every list endpoint the dashboard polls must answer {"data": [...]}. The Go
// side builds that in rows(); this catches a handler that wraps it again.
test('list handlers return rows() directly', () => {
  const go = readFileSync('../internal/httpapi/admin.go', 'utf8') + readFileSync('../internal/httpapi/ops.go', 'utf8')
  const lines = go.split(String.fromCharCode(10))
  const paths = readFileSync('src/pages.tsx', 'utf8').split('usePoll<List<').slice(1).map((s) => s.split("'")[1])
  expect(paths.length).toBeGreaterThan(8)
  for (const path of new Set(paths)) {
    const route = lines.find((l) => l.includes(`"GET ${path}"`)) ?? ''
    const handler = route.split('s.').pop()!.split(')')[0]
    const start = lines.findIndex((l) => l.startsWith(`func (s *Server) ${handler}(`))
    expect(start, path).toBeGreaterThan(-1)
    const end = lines.findIndex((l, i) => i > start && l === '}')
    expect(lines.slice(start, end).join(' '), path).toContain('return rows(ctx, tx,')
  }
})
