// One load test. tests/load/run.py sets everything through the environment.
//   MODE=rate:    RATE requests/s for SECONDS, started on time even if the target is slow
//   MODE=rise:    RATE requests/s at first, then more, up to TO after SECONDS
//   MODE=clients: CLIENTS at the same time, each sends its next request after the last one
import http from 'k6/http'
import { Counter, Trend } from 'k6/metrics'

const e = __ENV
const seconds = Number(e.SECONDS)
const shape = {
  rate: { executor: 'constant-arrival-rate', rate: Number(e.RATE), timeUnit: '1s', duration: `${seconds}s` },
  rise: { executor: 'ramping-arrival-rate', startRate: Number(e.RATE), timeUnit: '1s', stages: [{ target: Number(e.TO), duration: `${seconds}s` }] },
  clients: { executor: 'constant-vus', vus: Number(e.CLIENTS), duration: `${seconds}s` },
}[e.MODE]
if (e.MODE !== 'clients') Object.assign(shape, { preAllocatedVUs: Number(e.VUS || 200), maxVUs: Number(e.VUS || 200) })

// The summary shows only the values that have a threshold. Anything else is counted as "other".
const known = ['ok', 'no answer', '429 rate_limited', '429 concurrency_limited', '502 provider_error', '502 provider_outcome_unknown', '502',
  '503 no_healthy_deployment', '503 admission_unavailable', '503 policy_expired', '504 deadline_exceeded',
  'stream stream_interrupted', 'stream provider_outcome_unknown', 'stream no_healthy_deployment', 'stream cut', 'other']

export const options = {
  thresholds: Object.fromEntries(known.map(result => [`results{result:${result}}`, ['count>=0']])),
  scenarios: { load: Object.assign({ gracefulStop: '90s' }, shape) },
  summaryTrendStats: ['min', 'med', 'p(90)', 'p(95)', 'p(99)', 'p(99.9)', 'max', 'count'],
  discardResponseBodies: false,
}

const targets = e.TARGETS.split(',')
const text = e.SCRIPT || 'x'.repeat(Number(e.BYTES || 100))
const stream = e.STREAM === '1'
const body = JSON.stringify({ model: e.MODEL, stream, messages: [{ role: 'user', content: text }] })
const params = { headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${e.KEY}` }, timeout: e.TIMEOUT || '60s' }

const ok = new Trend('ok_ms', true)
const first = new Trend('first_byte_ms', true)
const results = new Counter('results')

function judge(answer) {
  if (answer.status === 0) return 'no answer'
  if (answer.status !== 200) {
    try { return `${answer.status} ${JSON.parse(answer.body).error.code}` } catch { return `${answer.status}` }
  }
  if (!stream) return 'ok'
  if (answer.body.trimEnd().endsWith('data: [DONE]')) return 'ok'
  const code = /"code":"(\w+)"/.exec(answer.body.slice(-600))
  return code ? `stream ${code[1]}` : 'stream cut'
}

export default function () {
  const answer = http.post(`${targets[__ITER % targets.length]}/v1/chat/completions`, body, params)
  const result = judge(answer)
  results.add(1, { result: known.includes(result) ? result : 'other' })
  if (result === 'ok') {
    ok.add(answer.timings.duration)
    first.add(answer.timings.waiting)
  }
}

export function handleSummary(data) {
  const values = name => data.metrics[name]?.values
  const seen = Object.fromEntries(known.map(r => [r, values(`results{result:${r}}`)?.count || 0]).filter(([, count]) => count > 0))
  return { stdout: JSON.stringify({ ok_ms: values('ok_ms'), first_byte_ms: values('first_byte_ms'), results: seen,
    started_per_s: values('iterations')?.rate, dropped: values('dropped_iterations')?.count || 0, most_clients: values('vus_max')?.max }) + '\n' }
}
