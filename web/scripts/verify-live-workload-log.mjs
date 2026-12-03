import assert from 'node:assert/strict'
import { once } from 'node:events'
import { writeFile } from 'node:fs/promises'
import WebSocket from 'ws'

const input = []
for await (const chunk of process.stdin) input.push(chunk)
const { base, token, task, execution } = JSON.parse(Buffer.concat(input))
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

if (execution === undefined) await verifyTerminal()
else await verifyWorkloadLog()
