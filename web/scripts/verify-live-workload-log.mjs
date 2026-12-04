import assert from 'node:assert/strict'
import { once } from 'node:events'
import { writeFile } from 'node:fs/promises'
import WebSocket from 'ws'
import { chromium } from '@playwright/test'

const input = []
for await (const chunk of process.stdin) input.push(chunk)
const { base, token, task, execution, benchmark } = JSON.parse(Buffer.concat(input))
const control = new URL(base)
assert.equal(control.hostname, '127.0.0.1')
assert.match(task, /^[0-9a-f]{24}$/)
const login = await fetch(new URL('/api/v1/login', control), {
  method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ token }), signal: AbortSignal.timeout(3000),
})
assert.equal(login.status, 204)
const cookie = login.headers.get('set-cookie')?.split(';', 1)[0]
assert.match(cookie ?? '', /^sbox_session=/)

function preview(resource, after, anchor, expected, release) {
  const url = new URL(resource.href + '/stream')
  url.protocol = 'ws:'
  if (after !== undefined) url.searchParams.set('offset', after)
  const socket = new WebSocket(url, { headers: { Cookie: cookie }, maxPayload: 8192, handshakeTimeout: 3000 })
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => finish(new Error('live workload log timed out')), 5000)
    const output = Buffer.alloc(expected.length)
    let offset = 0
    let anchored = false
    function finish(error) {
      clearTimeout(timer)
      if (error) {
        socket.terminate()
        reject(error)
      } else resolve()
    }
    socket.on('error', finish)
    socket.on('message', (payload, binary) => {
      try {
        if (!anchored) {
          assert.equal(binary, false)
          assert.deepEqual(JSON.parse(payload), { offset: anchor })
          anchored = true
          if (release) writeFile('out/live-log-release', '', { flag: 'wx' }).catch(finish)
          return
        }
        assert.equal(binary, true)
        assert.ok(payload.length > 0 && offset + payload.length <= expected.length)
        payload.copy(output, offset)
        offset += payload.length
        if (!release && offset === expected.length) socket.close(1000)
      } catch (error) {
        finish(error)
      }
    })
    socket.once('close', (code, reason) => {
      try {
        assert.ok(anchored)
        assert.equal(offset, expected.length)
        assert.deepEqual(output, expected)
        assert.equal(code, 1000)
        if (release) assert.equal(reason.toString(), 'command finished')
        finish()
      } catch (error) {
        finish(error)
      }
    })
  })
}

async function verifyWorkloadLog() {
  assert.match(execution, /^[0-9a-f]{24}$/)
  const prefix = Buffer.from('live-log begin\n' + '0123456789'.repeat(4096) + '\n')
  const suffix = Buffer.from('live-log end 界\n')
  const combined = Buffer.concat([prefix, suffix])
  const resource = new URL(`/api/v1/tasks/${task}/logs/${execution}`, control)
  const clipped = prefix.length - 32768
  await preview(resource, undefined, clipped, prefix.subarray(clipped), false)
  await preview(resource, prefix.length, prefix.length, suffix, true)
  for (const [offset, limit] of [[0, 32], [prefix.length - 3, 3 + suffix.length]]) {
    const url = new URL(resource)
    url.searchParams.set('offset', offset)
    url.searchParams.set('limit', limit)
    const response = await fetch(url, { headers: { Cookie: cookie }, signal: AbortSignal.timeout(3000) })
    assert.equal(response.status, 206)
    assert.equal(response.headers.get('Content-Range'), `bytes ${offset}-${offset + limit - 1}/${combined.length}`)
    assert.deepEqual(Buffer.from(await response.arrayBuffer()), combined.subarray(offset, offset + limit))
  }
  console.log(`PASS production crun Guest live-log tail and resume offsets ${clipped}/${prefix.length}, ${combined.length} stored bytes, natural close and complete REST ranges`)
}

async function shell(step) {
  const url = new URL(`/api/v1/tasks/${task}/terminal?node=worker&mode=shell`, control)
  url.protocol = 'ws:'
  const socket = new WebSocket(url, { headers: { Cookie: cookie }, maxPayload: 32768, handshakeTimeout: 10000 })
  try {
    await once(socket, 'open', { signal: AbortSignal.timeout(11000) })
    await new Promise((resolve, reject) => {
      const timer = setTimeout(() => finish(new Error(`guest shell ${step} did not execute the command`)), 3000)
      let output = ''
      function finish(error) {
        clearTimeout(timer)
        socket.off('message', read)
        socket.off('error', finish)
        socket.off('close', closed)
        if (error) reject(error)
        else resolve()
      }
      function closed() { finish(new Error(`guest shell ${step} closed before executing the command`)) }
      function read(payload, binary) {
        try {
          assert.equal(binary, true)
          output += payload.toString()
          assert.ok(output.length <= 16384, 'guest shell produced unexpected output')
          // PTY echo splits these words. Only execution joins them.
          if (output.includes(`SBOX_TERMINAL_${step}`)) finish()
        } catch (error) {
          finish(error)
        }
      }
      socket.on('message', read)
      socket.once('error', finish)
      socket.once('close', closed)
      socket.send(Buffer.from(`printf '%s%s\\n' SBOX_TERMINAL_ ${step}\r`), (error) => { if (error) finish(error) })
    })
    return socket
  } catch (error) {
    socket.terminate()
    throw error
  }
}

async function verifyTerminal() {
  const first = await shell('COLD_READY')
  const disconnected = once(first, 'close', { signal: AbortSignal.timeout(3000) })
  first.close(1000)
  await disconnected
  const second = await shell('RECONNECTED_READY')
  const revoked = once(second, 'close', { signal: AbortSignal.timeout(3000) })
  const [logout] = await Promise.all([fetch(new URL('/api/v1/logout', control), {
    method: 'POST', headers: { Cookie: cookie }, signal: AbortSignal.timeout(3000),
  }), revoked])
  assert.equal(logout.status, 204)
  const stale = await fetch(new URL(`/api/v1/tasks/${task}`, control), {
    headers: { Cookie: cookie }, signal: AbortSignal.timeout(3000),
  })
  assert.equal(stale.status, 401)
}

async function measureBrowserLog() {
  const browser = await chromium.launch({ executablePath: process.env.SBOX_CHROMIUM || undefined })
  try {
    const page = await browser.newPage({ viewport: { width: 1440, height: 900 } })
    await page.context().addCookies([{ name: 'sbox_session', value: cookie.slice('sbox_session='.length), url: control.origin, httpOnly: true }])
    let frames = 0
    let receivedLines = 0
    const subscribed = page.waitForEvent('websocket', ws => ws.url().includes('/logs/') && ws.url().includes('/stream'))
    await page.goto(control.origin + '/?task=' + task)
    await page.locator('.block-toggle').filter({ hasText: 'browser-log-start' }).last().click({timeout: 12000})
    const ws = await subscribed
    ws.on('framereceived', ({payload}) => {
      if (Buffer.isBuffer(payload)) {
        frames++
        for (const byte of payload) if (byte === 10) receivedLines++
      }
    })
    await page.evaluate(() => {
      window.logSample = { times: [], longTasks: 0, cls: 0, shifts: [], active: true }
      const sample = window.logSample
      new PerformanceObserver(list => { if (sample.active) sample.longTasks += list.getEntries().length }).observe({type:'longtask'})
      new PerformanceObserver(list => {
        if (!sample.active) return
        for (const item of list.getEntries()) {
          if (item.hadRecentInput) continue
          sample.cls += item.value
          if (sample.shifts.length < 10) sample.shifts.push(item.sources.map(({node, previousRect, currentRect}) => ({
            element: node?.parentElement?.className, target: node?.className ?? node?.nodeName,
            from: [previousRect.x, previousRect.y, previousRect.width, previousRect.height],
            to: [currentRect.x, currentRect.y, currentRect.width, currentRect.height],
          })))
        }
      }).observe({type:'layout-shift'})
      function tick(t) { if (sample.active) { sample.times.push(t); requestAnimationFrame(tick) } }
      requestAnimationFrame(tick)
    })
    const captureStart = performance.now()
    await writeFile('out/browser-log-start', '', { flag: 'wx' })
    await page.getByLabel('Live command output').waitFor({state:'visible', timeout: 8000})
    await new Promise(resolve => setTimeout(resolve, 2500))
    const receivedSeconds = (performance.now() - captureStart) / 1000
    const linesPerSecond = receivedLines / receivedSeconds
    const result = await page.evaluate(() => {
      const s = window.logSample
      s.active = false
      const durationMs = s.times.at(-1) - s.times[0]
      return { frames: s.times.length, durationMs, fps: (s.times.length-1)*1000/durationMs, longTasks: s.longTasks, cls: s.cls, shifts: s.shifts }
    })
    console.log('MEASURE Chromium production live_log', JSON.stringify({ ...result, websocketFrames: frames, receivedLines, receivedSeconds, linesPerSecond }))
    assert.ok(frames > 1 && result.durationMs >= 2000 && linesPerSecond >= 200, 'real browser must receive 200 log lines/s')
    assert.ok(result.fps >= 60 && result.longTasks === 0 && result.cls === 0, 'production live-log browser target')
  } finally { await browser.close() }
}

if (benchmark) await measureBrowserLog()
else if (execution === undefined) await verifyTerminal()
else await verifyWorkloadLog()
