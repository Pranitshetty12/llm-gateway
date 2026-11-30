import { readFileSync } from 'node:fs'
import { expect, test } from 'vitest'

// Every list endpoint the dashboard polls must answer {"data": [...]}. The
// Go side builds that in rows(); this catches a handler that wraps it again.
test('list handlers return rows() directly', () => {
  const go = readFileSync('../internal/httpapi/admin.go', 'utf8') + readFileSync('../internal/httpapi/ops.go', 'utf8')
  const pages = readFileSync('src/pages.tsx', 'utf8')
  const polled = [...pages.matchAll(/usePoll<List<\w+>>\('(\/admin\/[\w/]+)'/g)].map((m) => m[1])
  expect(polled.length).toBeGreaterThan(8)
  for (const path of new Set(polled)) {
    const line = go.split('
').find((l) => l.includes(`"GET ${path}"`)) ?? ''
    const handler = line.split('s.').pop()!.replace(/\W+$/, '')
    expect(handler, path).not.toBe('')
    const body = go.split(`func (s *Server) ${handler}(`)[1]?.split('
}')[0] ?? ''
    expect(body, path).toContain('return rows(ctx, tx,')
  }
})
