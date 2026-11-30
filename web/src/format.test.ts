import { expect, test } from 'vitest'
import { parseUsd, segments, usd } from './format'

test('money is exact', () => {
  expect(usd(0)).toBe('$0.00')
  expect(usd(678)).toBe('$0.000678')
  expect(usd(1_500_000)).toBe('$1.50')
  expect(usd(-20)).toBe('-$0.00002')
  expect(usd(1234567890123)).toBe('$1,234,567.890123')
})

test('money round-trips', () => {
  for (const n of [0, 1, 678, 999_999, 1_000_000, 100_000_001]) expect(parseUsd(usd(n))).toBe(n)
  for (const bad of ['', 'abc', '1.1234567', '-1', '1e9']) expect(parseUsd(bad)).toBeNull()
})

test('an overrun stays visible', () => {
  const s = segments({ limit_micro: 100, spent_micro: 150, reserved_micro: 25, unknown_micro: 25 })
  expect(s.over).toBe(true)
  expect(s.spent + s.reserved + s.unknown).toBeCloseTo(100)
  expect(s.limit).toBe(50)
})
