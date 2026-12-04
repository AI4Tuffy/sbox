import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { readFile } from 'node:fs/promises'
import http from 'node:http'
import path from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'
import { chromium } from '@playwright/test'

const model = process.env.SBOX_QUALIFY_PROVIDER_MODEL
assert.ok(model, 'select an authorized provider model')
const base = new URL(process.env.SBOX_URL || 'http://127.0.0.1:8173')
assert.equal(base.hostname, '127.0.0.1')
const data = process.env.SBOX_DATA || '/var/lib/sbox'
const token = process.env.SBOX_ADMIN_TOKEN || (await readFile(path.join(data, 'admin-token'), 'utf8')).trim()
async function api(route, body) {
  const res = await fetch(new URL('/api/v1/' + route, base), {
    method: body === undefined ? 'GET' : 'POST', signal: AbortSignal.timeout(30000),
    headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' }, body: JSON.stringify(body),
  })
  assert.ok(res.ok, route + ' HTTP ' + res.status)
  return res.status === 204 ? undefined : res.json()
}
assert.equal((await api('capabilities')).model, model)
const task = await api('tasks', { name: 'Live rendering ' + randomUUID(), engine: 'pi', network: 'offline', token_limit: 30000,
  nodes: [{ name: 'worker', level: 'L2' }] })
const route = 'tasks/' + task.id
const guest = argv => new Promise((resolve, reject) => {
  const req = http.request({ socketPath: path.join(data, 'tasks', task.id, 'control.sock'), path: '/exec', method: 'POST',
    headers: { 'Content-Type': 'application/json' }, signal: AbortSignal.timeout(105000) }, res => {
    const chunks = []
    res.on('data', chunk => chunks.push(chunk))
    res.on('error', reject)
    res.on('end', () => {
      try {
        assert.equal(res.statusCode, 200)
        const result = JSON.parse(Buffer.concat(chunks))
        assert.equal(result.exit_code, 0, result.tail || result.head)
        resolve(result)
      } catch (err) { reject(err) }
    })
  })
  req.on('error', reject)
  req.end(JSON.stringify({ node: 'worker', argv, timeout_ms: 100000 }))
})
const producer = `import time
from pathlib import Path
start = time.monotonic()
for i in range(27000):
    print("provider-browser-log", i, "x"*96, flush=True)
    if i%25 == 0 and Path("out/provider-render-stop").exists(): break
    time.sleep(max(0, start+(i+1)/300-time.monotonic()))`
let browser, job
try {
  browser = await chromium.launch({ executablePath: process.env.SBOX_CHROMIUM || undefined })
  const page = await browser.newPage({ viewport: { width: 1440, height: 900 } })
  const login = await page.request.post(base.origin + '/api/v1/login', { data: { token } })
  assert.equal(login.status(), 204)
  let lines = 0, telemetry = 0, deltas = 0, started = 0, firstLines = 0, firstTelemetry = 0, finished
  let armed = false
  page.on('websocket', ws => ws.on('framereceived', ({ payload }) => {
    if (ws.url().includes('/logs/')) {
      if (Buffer.isBuffer(payload)) for (const byte of payload) if (byte === 10) lines++
      return
    }
    if (typeof payload !== 'string' || !ws.url().includes('/' + route + '/stream')) return
    const frame = JSON.parse(payload)
    for (const { kind, data: event } of Array.isArray(frame) ? frame : [frame]) {
      if (kind === 'telemetry') telemetry++
      if (!armed || kind !== 'agent.raw' || !event) continue
      if (event.type === 'tool_execution_end' && !started) {
        started = performance.now()
        firstLines = lines
        firstTelemetry = telemetry
      }
      if (!started || finished) continue
      if (event.type === 'message_update' && event.assistantMessageEvent?.type === 'text_delta') deltas++
      if (event.type === 'message_end' && event.message?.role === 'assistant') {
        finished = { at: performance.now(), lines, telemetry, deltas, message: event.message }
      }
    }
  }))
  await page.goto(base.origin + '/?task=' + task.id)
  const prompt = 'First run exactly one bash tool: sbx exec worker -- sh -c "while [ ! -e out/provider-render-ready ]; do sleep 0.1; done". ' +
    'After that command exits, write 32 numbered practical notes about editing and reviewing technical documentation. Use a full sentence of at least 14 words for each note. Do not call other tools.'
  await api(route + '/prompt', { text: prompt })
  job = guest(['python3', '-c', producer])
  job.catch(() => {}) // The finally block joins this owned guest command.
  await page.locator('.block-toggle').filter({ hasText: 'provider-browser-log' }).last().click({timeout: 15000})
  await page.getByLabel('Live command output').waitFor({ timeout: 10000 })
  await page.locator('.block-toggle').filter({hasText:'provider-render-ready'}).first().waitFor({timeout:30000})
  await page.evaluate(() => {
    const start = performance.now(), times = [], tasks = [], shifts = []
    const observe = (type, target) => {
      const observer = new PerformanceObserver(list => target.push(...list.getEntries()))
      observer.observe({type})
      return observer
    }
    const taskObserver = observe('longtask', tasks), shiftObserver = observe('layout-shift', shifts)
    let handle
    const frame = t => { times.push(t); handle = requestAnimationFrame(frame) }
    handle = requestAnimationFrame(frame)
    window.providerRendering = () => {
      cancelAnimationFrame(handle)
      tasks.push(...taskObserver.takeRecords()); shifts.push(...shiftObserver.takeRecords())
      taskObserver.disconnect(); shiftObserver.disconnect()
      return { durationMs: performance.now()-start, frames: times.length,
        fps: (times.length-1)*1000/(times.at(-1)-times[0]), longTasks: tasks.length,
        cls: shifts.filter(item => !item.hadRecentInput).reduce((sum, item) => sum + item.value, 0),
        shifts: shifts.filter(item => !item.hadRecentInput).slice(0, 12).map(item => ({
          at: item.startTime - start, value: item.value, sources: item.sources.map(({node, previousRect, currentRect}) => ({
            element: node?.parentElement?.className, target: node?.className ?? node?.nodeName,
            from: [previousRect.x, previousRect.y, previousRect.width, previousRect.height],
            to: [currentRect.x, currentRect.y, currentRect.width, currentRect.height],
          })),
        })) }
    }
  })
  armed = true
  await guest(['touch', 'out/provider-render-ready'])
  const deadline = performance.now() + 75000
  while (!finished && performance.now() < deadline) await delay(20)
  assert.ok(finished, 'Chromium must receive the completed provider response after the real guest barrier')
  const ui = await page.evaluate(() => window.providerRendering())
  const message = finished.message
  assert.equal(message.model, model)
  assert.equal(message.stopReason, 'stop')
  const seconds = (finished.at-started)/1000
  const output = message.usage.output
  const metrics = { task: task.id, model, seconds, outputTokens: output, textDeltaEvents: finished.deltas,
    tokensPerSecond: output/seconds, logLines: finished.lines-firstLines, logLinesPerSecond: (finished.lines-firstLines)/seconds,
    telemetryEvents: finished.telemetry-firstTelemetry, ...ui }
  console.log('MEASURE concurrent provider, guest log and browser', JSON.stringify(metrics))
  assert.ok(seconds >= 2 && metrics.textDeltaEvents > 1 && metrics.telemetryEvents > 0)
  assert.ok(metrics.tokensPerSecond >= 96 && metrics.logLinesPerSecond >= 240,
    'concurrent production input must sustain 120% of 80 tokens/s and 200 lines/s')
  assert.ok(ui.fps >= 60 && ui.longTasks === 0 && ui.cls === 0)
} finally {
  try {
    if (job) {
      try {
        await guest(['touch', 'out/provider-render-stop'])
        await job
      } finally {
        await api(route + '/interrupt', {})
      }
    }
  } finally {
    try { await api(route + '/release', {}) } finally { await browser?.close() }
  }
}
