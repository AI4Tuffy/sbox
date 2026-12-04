import { createServer } from 'node:http'
import { createReadStream } from 'node:fs'
import { stat } from 'node:fs/promises'
import { extname, resolve, sep } from 'node:path'
import { WebSocketServer } from 'ws'

// Test-only HTTP/WebSocket fixture. It does not invoke a shell or any sandbox adapter.
export async function serveFixture(dist) {
  const mime = { '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css', '.woff2': 'font/woff2' }
  const globalStream=new WebSocketServer({ noServer:true })
  const sockets = new Set()
  const stream = new WebSocketServer({ noServer: true })
  const terminal = new WebSocketServer({ noServer: true })
  const liveLog = new WebSocketServer({ noServer: true })
  const liveLogs = new Map()
  const events = []
  const snapshots = []
  const log = Buffer.from(Array.from({ length: 1200 }, (_, index) => `line ${String(index).padStart(4, '0')} task output for byte range verification\n`).join(''))
  let priced = true
  const counts = { terminal: 0, interrupt: 0, restore: 0, patch: 0, log: [], liveLog: [], sent: 0, saturated: 0, replay: [], replayPages: [] }
  let task
  let tasksCreated = 0
  let loadTimer
  let sequence = 0
  let activeExec = false
  let activeMessage = false
  let loadNumber = 0
  let rejectStream = false
  let bytePaging = false
  const batchSockets = new WeakMap()
  function flushSocket(socket, batch) {
    if (!batch.text.length) return
    if (socket.readyState === 1) socket.send(batch.text.length === 1 ? batch.text[0] : '[' + batch.text.join(',') + ']')
    batch.text.length = 0
    batch.bytes = 0
  }
  const send = (socket, value) => {
    if (socket.readyState !== 1) return
    const text = JSON.stringify(value)
    const batch = batchSockets.get(socket)
    if (!batch) { socket.send(text); return }
    const size = Buffer.byteLength(text)
    if (batch.text.length === 128 || (batch.bytes && batch.bytes + size > 512 * 1024)) flushSocket(socket, batch)
    if (!batch.text.length) queueMicrotask(() => flushSocket(socket, batch))
    batch.text.push(text)
    batch.bytes += size
  }
  const event = (kind, data) => {
    const envelope = { seq: ++sequence, task_id: task.id, kind, at: new Date().toISOString(), data }
    events.push(envelope)
    if(["task.created","task.updated","task.state","task.deleted","board.updated","master.unread"].includes(kind))for(const client of globalStream.clients) {if(client.readyState===1)client.send(JSON.stringify([envelope]))}
    for (const socket of sockets) send(socket, envelope)
  }
  const state = (value) => {
    task = { ...task, state: value }
    event('task.state', task)
  }
  const json = (response, status, payload, headers) => {
    response.writeHead(status, { 'Content-Type': 'application/json', ...headers })
    response.end(JSON.stringify(payload))
  }
  const body = async (request) => {
    const source = []
    for await (const chunk of request) source.push(chunk)
    return source.length ? JSON.parse(Buffer.concat(source).toString()) : {}
  }
  const authenticated = (request) => request.headers.cookie?.split('; ').includes('sbox_fixture=ok')
  const server = createServer(async (request, response) => {
    try {
      const url = new URL(request.url, 'http://127.0.0.1')
      const path = url.pathname
      if (!path.startsWith('/api/v1/')) {
        const file = resolve(dist, path === '/' ? 'index.html' : `.${path}`)
        if (!file.startsWith(`${dist}${sep}`) || !(await stat(file)).isFile()) { response.writeHead(404).end(); return }
        response.writeHead(200, { 'Content-Type': mime[extname(file)] || 'application/octet-stream' })
        createReadStream(file).pipe(response)
        return
      }
      if (path === '/api/v1/login') {
        if ((await body(request)).token !== 'fixture-token') { json(response, 401, { error: 'Invalid token' }); return }
        json(response, 200, {}, { 'Set-Cookie': 'sbox_fixture=ok; HttpOnly; SameSite=Strict; Path=/' })
        return
      }
      if (!authenticated(request)) { json(response, 401, { error: 'Authentication required' }); return }
      if (path === '/api/v1/logout') { json(response, 200, {}, { 'Set-Cookie': 'sbox_fixture=; Max-Age=0; Path=/' }); return }
      if(path==='/api/v1/models'){json(response,200,[]);return}
      if(path==='/api/v1/workbench'){json(response,200,{seq:sequence,boards:{},unread:0,kernel_profiles:[],mesh_ips:Array.from({length:64},(_,i)=>'10.82.0.'+(i+2))});return}
      if (path === '/api/v1/tasks') {
        if (request.method === 'POST') {
          const config = await body(request)
          const id = ++tasksCreated === 1 ? 'verification-task' : `verification-task-${tasksCreated}`
          task = { ...config, id, state: 'IDLE', spent_usd: 0, nodes: config.nodes.map((node) => ({ ...node, state: 'READY', pss_bytes: 42 * 1024 ** 2 })) }
          event('task.created', task)
          json(response, 201, task)
        } else json(response, 200, task ? [task] : [], { 'X-Sbox-USD-Budget': priced ? 'configured' : 'unpriced' })
        return
      }
      const prefix = `/api/v1/tasks/${task?.id}`
      if (!task || !path.startsWith(prefix)) { json(response, 404, { error: 'Task not found' }); return }
      const resource = path.slice(prefix.length)
      if (resource === '') {
        if (request.method === 'PATCH') {
          counts.patch++
          const update = await body(request)
          task = { ...task, ...update }
          const funded = (!task.budget_usd || task.budget_usd > task.spent_usd) &&
            (!task.token_limit || task.token_limit > (task.used_tokens ?? 0) + (task.estimated_tokens ?? 0))
          if (task.state === 'PAUSED' && funded) task = { ...task, state: 'IDLE', blocked_reservation: undefined }
          event('task.updated', task)
        }
        json(response, 200, task)
        return
      }
      if (resource === '/events') {
        const cursor = Number(url.searchParams.get('since_seq'))
        counts.replay.push(cursor)
        const remaining = events.filter(({ seq }) => seq > cursor)
        if (!bytePaging) {
          json(response, 200, remaining.slice(0, 128))
          return
        }
        const entries = []
        let size = 2
        for (const entry of remaining.slice(0, 128)) {
          const addition = Buffer.byteLength(JSON.stringify(entry)) + (entries.length ? 1 : 0)
          if (entries.length && size + addition > 512 * 1024) break
          size += addition
          entries.push(entry)
        }
        const hasMore = remaining.length > entries.length
        counts.replayPages.push({ cursor, count: entries.length, bytes: size, hasMore })
        json(response, 200, entries, { 'X-Sbox-Has-More': String(hasMore) })
        return
      }
      if (resource === '/terminal') { json(response, 409, { error: 'Terminal requires a WebSocket connection' }); return }
      if (['/prompt', '/steer', '/follow-up'].includes(resource)) {
        if (resource !== '/prompt' && task.state !== 'RUNNING') { json(response, 409, { error: 'steering requires a running turn' }); return }
        counts.sent++
        event(`user.${resource.slice(1)}`, await body(request))
        state('RUNNING')
        json(response, 202, {})
        return
      }
      if (resource === '/interrupt') {
        counts.interrupt++
        state('INTERRUPTING')
        json(response, 202, {})
        setTimeout(() => { if (task.state === 'INTERRUPTING') state('IDLE') }, 300)
        return
      }
      if (resource === '/session-tree') { json(response, 200, { entries: [] }); return }
      if (resource === '/snapshots') {
        if (request.method === 'POST') {
          const { tag } = await body(request)
          const previous = snapshots.at(-1)
          const snapshot = { id: `snapshot-${snapshots.length + 1}`, tag, at: new Date().toISOString(), parent_id: previous?.id, session_node_id: `branch-${snapshots.length + 1}` }
          snapshots.push(snapshot)
          event('snapshot.created', snapshot)
          event('session.branch', { session_node_id: snapshot.session_node_id, parent_id: previous?.session_node_id, snapshot_id: snapshot.id, label: snapshot.tag })
          json(response, 201, snapshot)
        } else json(response, 200, snapshots)
        return
      }
      if (/^\/snapshots\/[^/]+\/restore$/.test(resource)) {
        const snapshot = snapshots.find(({ id }) => resource === `/snapshots/${id}/restore`)
        if (!snapshot) { json(response, 404, { error: 'Snapshot not found' }); return }
        counts.restore++
        event('snapshot.restored', snapshot)
        json(response, 200, snapshot)
        return
      }
      if (resource.startsWith('/logs/')) {
        const offset = Number(url.searchParams.get('offset'))
        const limit = Number(url.searchParams.get('limit'))
        counts.log.push({ offset, limit })
        const end = Math.min(log.length, offset + limit)
        response.writeHead(206, { 'Content-Type': 'application/octet-stream', 'Content-Range': `bytes ${offset}-${end - 1}/${log.length}` })
        response.end(log.subarray(offset, end))
        return
      }
      json(response, 404, { error: 'Unknown fixture endpoint' })
    } catch (error) {
      json(response, 500, { error: error.message })
    }
  })
  server.on('upgrade', (request, socket, head) => {
    const url = new URL(request.url, 'http://127.0.0.1')
    if(authenticated(request)&&url.pathname==='/api/v1/events/global'){globalStream.handleUpgrade(request,socket,head,channel=>{
      const cursor=Number(url.searchParams.get('since_seq'));const replay=events.filter(e=>e.seq>cursor && e.kind.startsWith('task.'));if(replay.length)channel.send(JSON.stringify(replay))
    });return}
    if (!authenticated(request) || !task) { socket.destroy(); return }
    if (url.pathname === `/api/v1/tasks/${task.id}/stream`) {
      if (rejectStream) { rejectStream = false; socket.destroy(); return }
      stream.handleUpgrade(request, socket, head, (channel) => {
        if (url.searchParams.get('format') === 'batch-v1') batchSockets.set(channel, { text: [], bytes: 0 })
        sockets.add(channel)
        channel.once('close', (_code, reason) => {
          sockets.delete(channel)
          if (reason.toString() === 'replay after backpressure') counts.saturated++
        })
        for (const item of events) if (item.seq > Number(url.searchParams.get('since_seq'))) send(channel, item)
      })
    }
    else if (url.pathname === `/api/v1/tasks/${task.id}/terminal`) terminal.handleUpgrade(request, socket, head, (channel) => {
      counts.terminal++
      const serial = url.searchParams.get('mode') === 'serial'
      channel.send(Buffer.from(serial ? '[sbox fixture] serial console connected\r\n' : '\x1b[32mworker-a\x1b[0m\r\n$ '))
      if (!serial) channel.on('message', (bytes) => channel.send(bytes, { binary: true }))
    })
    else {
      const entry = liveLogs.get(url.pathname)
      if (!entry) { socket.destroy(); return }
      liveLog.handleUpgrade(request, socket, head, (channel) => {
        const requested = Number(url.searchParams.get('offset'))
        const offset = Math.max(0, entry.bytes.length - 32768, Math.min(requested, entry.bytes.length))
        counts.liveLog.push({ requested, offset })
        entry.channels.add(channel)
        channel.once('close', () => entry.channels.delete(channel))
        channel.send(JSON.stringify({ offset }))
        for (let cursor = offset; cursor < entry.bytes.length; cursor += 8192) channel.send(entry.bytes.subarray(cursor, cursor + 8192))
      })
    }
  })
  await new Promise((ready) => server.listen(0, '127.0.0.1', ready))
  return {
    url: `http://127.0.0.1:${server.address().port}`,
    counts,
    event,
    state,
    blocked(reservation, available) {
      task = { ...task, state: 'PAUSED', used_tokens: task.token_limit - available, estimated_tokens: 0, reserved_tokens: 0, blocked_reservation: { tokens: reservation } }
      event('task.updated', task)
    },
    exhaustion(quota = 'usd') {
      task = quota === 'tokens'
        ? { ...task, used_tokens: task.token_limit - 7000, estimated_tokens: 7000, state: 'PAUSED' }
        : { ...task, spent_usd: task.budget_usd, state: 'PAUSED' }
      event('task.state', task)
      event('budget.exceeded', { spent_usd: task.spent_usd, text: quota === 'tokens' ? 'Token limit reached' : 'Budget limit reached' })
    },
    useUnpricedModel() { priced = false },
    initialize() {
      event('telemetry', { cpu_percent: 34, ram_bytes: 1.8 * 1024 ** 3, ram_limit: 48 * 1024 ** 3, quota_bytes: 1.2 * 1024 ** 3, quota_limit: 4 * 1024 ** 3, node_pss_bytes: { 'worker-a': 43 * 1024 ** 2, 'worker-b': null } })
      event('exec.started', { exec_id: 'build-1', argv: ['sbx', 'exec', 'worker-a', '--', 'make', '-j8'], node: 'worker-a' })
      event('exec.finished', { exec_id: 'build-1', argv: ['sbx', 'exec', 'worker-a', '--', 'make', '-j8'], node: 'worker-a', exit_code: 0, duration_ms: 1428, output: '[info] building targets…\n\nCompiling packages\nLinking executable\nWriting build manifest\nBuild completed successfully.' })
    },
    startLiveLog() {
      const id = 'visible-live-log'
      const entry = { bytes: Buffer.alloc(0), channels: new Set() }
      liveLogs.set(`/api/v1/tasks/${task.id}/logs/${id}/stream`, entry)
      event('exec.started', { exec_id: id, argv: ['sbx', 'exec', 'worker-a', '--', 'log-tail'], node: 'worker-a', live_log: true })
      return {
        active: () => entry.channels.size,
        append(text) {
          const bytes = Buffer.from(text)
          entry.bytes = Buffer.concat([entry.bytes, bytes])
          for (const channel of entry.channels) if (channel.readyState === 1) channel.send(bytes)
        },
        drop() { for (const channel of entry.channels) channel.terminate() },
        finish() {
          event('exec.finished', { exec_id: id, exit_code: 0, duration_ms: 100, output: entry.bytes.toString() })
          for (const channel of entry.channels) channel.close(1000)
        },
      }
    },
    backlog(count) {
      const start = sequence
      rejectStream = true
      for (let index = 0; index < count; index++) event('message', { role: index % 2 ? 'user' : 'assistant', text: `Replay message ${index + 1}` })
      return { start, end: sequence }
    },
    byteBacklog() {
      const start = sequence
      bytePaging = true
      rejectStream = true
      for (let index = 0; index < 26; index++) {
        event('message', { text: 'Byte replay entry ' + index, padding: index % 2 ? '界'.repeat(66_000) : '🧪'.repeat(49_500) })
      }
      event('message', { text: 'Oversize replay entry', padding: 'x'.repeat(4_500_000) })
      for (let index = 0; index < 128; index++) event('message', { text: 'Replay tail entry ' + index })
      return { start, end: sequence }
    },
    startLoad() {
      const execId = `continuous-output-${++loadNumber}`
      const results = { logLines: 0, tokens: 0, telemetry: 0 }
      const startedAt = performance.now()
      let tick = 0
      const produce = () => {
        if (!activeExec) {
          activeExec = true
          event('exec.started', { exec_id: execId, argv: ['sbx', 'exec', 'worker-a', '--', 'make', '-j8'] })
        }
        if (!activeMessage) activeMessage = true
        for (let i = 0; i < 20; i++) event('exec.output', { exec_id: execId, delta: `compiling target ${++results.logLines}\n` })
        for (let i = 0; i < 8; i++) {
          ++results.tokens
          event('agent.raw', { type: 'message_update', assistantMessageEvent: { type: 'text_delta', delta: ` token-${results.tokens}${results.tokens % 24 === 0 ? '\n\n' : ''}` } })
        }
        if (++tick % 10 === 1) {
          results.telemetry++
          event('telemetry', { cpu_percent: 35 + tick % 20, ram_bytes: 2 * 1024 ** 3, ram_limit: 48 * 1024 ** 3, quota_bytes: 1.2 * 1024 ** 3, quota_limit: 4 * 1024 ** 3 })
        }
        loadTimer = setTimeout(produce, Math.max(0, startedAt + tick * 100 - performance.now()))
      }
      produce()
      return () => {
        clearTimeout(loadTimer)
        if (activeMessage) event('agent.raw', { type: 'message_end' })
        if (activeExec) event('exec.finished', { exec_id: execId, exit_code: 0, duration_ms: performance.now() - startedAt })
        activeMessage = false
        activeExec = false
        return { ...results, elapsedMs: performance.now() - startedAt }
      }
    },
    async close() {
      clearTimeout(loadTimer)
      for (const channel of [...globalStream.clients,...stream.clients, ...terminal.clients, ...liveLog.clients]) channel.terminate()
      globalStream.close()
      stream.close()
      terminal.close()
      liveLog.close()
      await new Promise((done) => server.close(done))
    },
  }
}
