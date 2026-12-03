import assert from 'node:assert/strict'
import { writeFile } from 'node:fs/promises'
import WebSocket from 'ws'

const input = []
for await (const chunk of process.stdin) input.push(chunk)
const { base, token, task, execution } = JSON.parse(Buffer.concat(input))
const control = new URL(base)
assert.equal(control.hostname, '127.0.0.1')
assert.match(task, /^[0-9a-f]{24}$/)
assert.match(execution, /^[0-9a-f]{24}$/)
const prefix = Buffer.from('live-log begin\n' + '0123456789'.repeat(4096) + '\n')
const suffix = Buffer.from('live-log end 界\n')
const combined = Buffer.concat([prefix, suffix])
const resource = new URL(`/api/v1/tasks/${task}/logs/${execution}`, control)
const login = await fetch(new URL('/api/v1/login', control), {
  method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ token }), signal: AbortSignal.timeout(3000),
})
assert.equal(login.status, 204)
const cookie = login.headers.getSetCookie()[0]?.split(';', 1)[0]
assert.match(cookie ?? '', /^sbox_session=/)

function preview(after, anchor, expected, release) {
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

const clipped = prefix.length - 32768
await preview(undefined, clipped, prefix.subarray(clipped), false)
await preview(prefix.length, prefix.length, suffix, true)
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
