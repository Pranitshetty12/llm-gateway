// k6 load. TARGET=direct|naive|full only labels the run; URLS and KEY select it.
import http from 'k6/http'
import { check } from 'k6'

const urls = __ENV.URLS.split(',')
const warm = Number(__ENV.WARMUP || 5)
const dur = Number(__ENV.DURATION || 20)
const scenario = __ENV.RATE
  ? { executor: 'constant-arrival-rate', rate: Number(__ENV.RATE), timeUnit: '1s', preAllocatedVUs: 100, maxVUs: 400 }
  : { executor: 'constant-vus', vus: Number(__ENV.VUS) }
export const options = {
  scenarios: {
    warmup: { ...scenario, duration: `${warm}s`, tags: { phase: 'warmup' } },
    main: { ...scenario, duration: `${dur}s`, startTime: `${warm + 1}s`, tags: { phase: 'main' } },
  },
  thresholds: { 'http_req_duration{phase:main}': ['max>=0'], 'http_reqs{phase:main}': ['count>=0'], 'http_req_failed{phase:main}': ['rate>=0'], 'dropped_iterations{phase:main}': ['count>=0'] },
  summaryTrendStats: ['avg', 'min', 'med', 'p(95)', 'p(99)', 'max'],
}
const body = JSON.stringify({ model: __ENV.MODEL || 'demo-chat', max_completion_tokens: 64, messages: [{ role: 'user', content: 'benchmark request' }] })
const params = { headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${__ENV.KEY || 'none'}` } }
export default function () {
  const r = http.post(urls[__ITER % urls.length] + '/v1/chat/completions', body, params)
  check(r, { ok: (x) => x.status === 200 })
}
export function handleSummary(data) {
  const m = data.metrics
  const d = m['http_req_duration{phase:main}'].values
  return { stdout: JSON.stringify({
    p50_ms: d.med, p95_ms: d['p(95)'], p99_ms: d['p(99)'], max_ms: d.max, avg_ms: d.avg,
    requests: m['http_reqs{phase:main}'].values.count, rps: m['http_reqs{phase:main}'].values.count / dur,
    failed_rate: m['http_req_failed{phase:main}'].values.rate,
    dropped: m['dropped_iterations{phase:main}'] ? m['dropped_iterations{phase:main}'].values.count : 0,
  }) }
}
