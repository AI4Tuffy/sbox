import assert from 'node:assert/strict'
import { mkdir } from 'node:fs/promises'
import { resolve } from 'node:path'
import { chromium, expect } from '@playwright/test'

const { SBOX_URL: url, SBOX_TOKEN: token, SBOX_CHROMIUM: executablePath, SBOX_EVIDENCE_DIR: evidence,
  SBOX_PI_BROWSER_CHECKPOINT: piCheckpoint } = process.env
if (!url || !token) throw new Error('Set SBOX_URL and SBOX_TOKEN for a disposable daemon instance.')
assert.equal(new URL(url).hostname, '127.0.0.1')

async function screenshot(page, name) {
  if (!evidence) return
  await mkdir(evidence, { recursive: true })
  await page.screenshot({ path: resolve(evidence, name) })
}

async function login(page) {
  await expect(page.getByRole('heading', { name: 'Connect to SBOX' })).toBeVisible()
  await page.getByLabel('Access token').fill(token)
  await page.getByRole('button', { name: 'Connect', exact: true }).click()
  await expect(page.locator('.brand')).toHaveText('SBOX')
  assert.ok((await page.context().cookies()).some((cookie) => cookie.httpOnly))
}

async function coldTask(page, runtimeReady = false) {
  const task = `workbench-smoke-${Date.now()}`
  await page.getByRole('navigation').getByRole('button', { name: 'New task' }).click()
  await page.getByLabel('Task name').fill(task)
  await page.getByLabel('Node 1 level').selectOption('L1')
  await page.getByLabel('Read-only source for node 1').check()
  await page.getByRole('button', { name: 'Create task', exact: true }).click()
  await expect(page.locator('.breadcrumb strong')).toHaveText(task)
  await expect(page.locator('.connection')).toHaveText('Live')
  await expect(page.getByRole('textbox', { name: 'Message agent' })).toBeVisible()
  await page.reload()
  await expect(page.locator('.breadcrumb strong')).toHaveText(task)
  await expect(page.locator('.connection')).toHaveText('Live')
  await screenshot(page, '09-daemon-cold-start.png')

  const id = new URL(page.url()).searchParams.get('task')
  assert.match(id ?? '', /^[a-f0-9]{24}$/)
  const resource = `/api/v1/tasks/${id}`
  const inspector = page.getByRole('complementary', { name: 'Resources and configuration' })
  const engine = inspector.getByRole('group', { name: 'Engine' })
  const network = inspector.getByRole('group', { name: 'Network policy' })
  const tokens = inspector.getByLabel('Task token limit')
  await expect(tokens).toHaveValue('1000000')
  await engine.getByRole('button', { name: 'Claude' }).click()
  await expect(engine.getByRole('button', { name: 'Claude' })).toHaveAttribute('aria-pressed', 'true')
  await tokens.fill('1250000')
  const quotaChange = page.waitForResponse((response) => new URL(response.url()).pathname === resource && response.request().method() === 'PATCH')
  await inspector.getByRole('button', { name: 'Apply tokens' }).click()
  assert.equal((await quotaChange).status(), 200)
  const networkChange = page.waitForResponse((response) => new URL(response.url()).pathname === resource && response.request().method() === 'PATCH')
  await network.getByRole('button', { name: 'lab-mesh' }).click()
  assert.equal((await networkChange).status(), runtimeReady ? 200 : 503)
  if (!runtimeReady) await expect(page.getByRole('alert')).toHaveText(/lab-mesh network adapter unavailable/)
  await page.reload()
  await expect(engine.getByRole('button', { name: 'Claude' })).toHaveAttribute('aria-pressed', 'true')
  await expect(tokens).toHaveValue('1250000')
  await expect(network.getByRole('button', { name: runtimeReady ? 'lab-mesh' : 'offline' })).toHaveAttribute('aria-pressed', 'true')
  const configured = await (await page.request.get(resource)).json()
  assert.equal(configured.state, 'IDLE')
  assert.equal(configured.used_tokens, 0)
  assert.equal(configured.reserved_tokens ?? 0, 0)
  assert.deepEqual(configured.nodes, [{ name: 'worker-a', level: 'L1', state: 'STOPPED', source_read_only: true }])
  await screenshot(page, runtimeReady ? '14-daemon-lab-mesh-config.png' : '10-daemon-config.png')

  const terminal = page.locator('.terminal-status')
  const sockets = []
  let output = ''
  page.on('websocket', (socket) => {
    if (new URL(socket.url()).pathname !== resource + '/terminal') return
    sockets.push(socket)
    socket.on('framereceived', ({ payload }) => { output = (output + payload.toString()).slice(-16384) })
  })
  await page.getByRole('tab', { name: 'Terminal' }).click()
  if (runtimeReady) {
    async function shell(mark) {
      await expect(terminal).toHaveText('Connected')
      await page.locator('.xterm-helper-textarea').focus()
      await page.keyboard.type(`printf '%s%s\\n' SBOX_CHROMIUM_ ${mark}`)
      await page.keyboard.press('Enter')
      // The command echo contains a space. The guest's printf joins the two words.
      await expect.poll(() => output).toContain(`SBOX_CHROMIUM_${mark}`)
    }
    await shell('COLD_CONNECTED')
    await page.getByRole('tab', { name: 'Session' }).click()
    await page.getByRole('tab', { name: 'Terminal' }).click()
    assert.equal(sockets.length, 1, 'view switches must keep the live terminal')
    await page.getByRole('button', { name: 'Reconnect terminal' }).click()
    await expect.poll(() => sockets.length).toBe(2)
    await shell('RECONNECTED')
    const running = await (await page.request.get(resource)).json()
    assert.equal(running.state, 'IDLE')
    assert.equal(running.nodes[0].state, 'READY')
    assert.equal(running.used_tokens, 0)
    assert.equal(running.reserved_tokens ?? 0, 0)
    await screenshot(page, '15-daemon-live-crun-terminal.png')
    console.log('PASS actual daemon/Chromium applied lab-mesh without a model turn and executed guest shell commands after a cold connection and reconnect at zero token usage')
    return
  }

  const failedStartup = /sandbox prerequisite unavailable.*missing-crun/i
  await expect(terminal).toHaveText(failedStartup)
  await expect(page.getByLabel('Terminal node')).toHaveValue('worker-a')
  await page.getByRole('button', { name: 'Reconnect terminal' }).click()
  await expect.poll(() => sockets.length).toBe(2)
  await expect(terminal).toHaveText(failedStartup)
  await page.getByRole('group', { name: 'Terminal mode' }).getByRole('button', { name: 'Serial Console' }).click()
  await expect.poll(() => sockets.length).toBe(3)
  await expect(terminal).toHaveText(failedStartup)
  assert.deepEqual(sockets.map((socket) => new URL(socket.url()).searchParams.get('mode')), ['shell', 'shell', 'serial'])
  await screenshot(page, '11-daemon-terminal-error.png')
  await page.getByRole('tab', { name: 'Timeline' }).click()
  await expect(page.getByRole('heading', { name: 'No history or snapshots' })).toBeVisible()
  await page.getByRole('tab', { name: 'Terminal' }).click()
  await expect(terminal).toHaveText(failedStartup)
  assert.equal(sockets.length, 3, 'switching views must not reopen a terminal')
  console.log('PASS actual daemon/Chromium cold configuration, unsupported network denial, terminal diagnosis, retry, serial and tab retention')
}

async function persistedHistory(page, task) {
  await page.getByRole('navigation').getByRole('button').filter({ has: page.getByText(task, { exact: true }) }).click()
  await page.getByRole('tab', { name: 'Timeline' }).click()
  const timeline = page.getByRole('region', { name: 'Snapshot timeline' })
  async function lastPage() {
    await expect(page.getByText('user · Browser entry 0', { exact: true })).toBeVisible()
    await page.getByRole('button', { name: 'Load more entries' }).click()
    await expect(page.getByRole('button', { name: 'Refresh entries' })).toBeEnabled()
    await timeline.focus()
    await page.keyboard.press('End')
    await expect(page.getByText('user · Browser entry 128', { exact: true })).toBeVisible()
    await expect(page.getByRole('button', { name: 'Load more entries' })).toHaveCount(0)
  }
  await lastPage()
  const refreshed = page.waitForResponse((response) => new URL(response.url()).pathname.endsWith('/session-tree') && new URL(response.url()).searchParams.has('offset'))
  await page.getByRole('button', { name: 'Refresh entries' }).click()
  assert.equal((await refreshed).status(), 200)
  await expect(page.getByText('user · Browser entry 128', { exact: true })).toBeVisible()
  await screenshot(page, '12-daemon-history.png')
  await page.reload()
  await expect(page.getByRole('tab', { name: 'Timeline' })).toHaveAttribute('aria-selected', 'true')
  await lastPage()
  console.log('PASS actual daemon/Chromium traversed 129 persisted Pi-format entries across two pages and retained the task and history view after reload')
}

async function restorePiCheckpoint(page, point) {
  for (const id of [point.task, point.snapshot]) assert.match(id, /^[a-f0-9]{24}$/)
  const location = new URL(url)
  location.search = new URLSearchParams({ task: point.task, view: 'timeline', snapshot: point.snapshot }).toString()
  const resource = `/api/v1/tasks/${point.task}`
  await page.goto(location.href)
  await login(page)
  const selected = page.getByRole('link', { name: `Link to ${point.tag}`, exact: true }).and(page.locator('[aria-current="location"]'))
  const row = page.getByRole('listitem').filter({ has: selected })
  const restore = row.getByRole('button', { name: `Restore ${point.tag}`, exact: true })
  await expect(restore).toBeEnabled()
  await page.reload()
  await expect(restore).toBeEnabled()
  const before = await page.request.get(resource + '/artifacts/out/qualification.txt')
  assert.equal(await before.text(), 'changed', 'loading or refreshing a checkpoint link must not restore it')
  const restored = page.waitForResponse((response) => new URL(response.url()).pathname === resource + `/snapshots/${point.snapshot}/restore`
    && response.request().method() === 'POST', { timeout: 25000 })
    page.once("dialog", dialog => dialog.accept())
  await restore.click()
  const response = await restored
  if (response.status() !== 204) assert.fail(`Restore returned HTTP ${response.status()}: ${await response.text()}`)
  await expect(page.getByText(`Restored ${point.tag}`, { exact: true })).toBeVisible()
  const output = await page.request.get(resource + '/artifacts/out/qualification.txt')
  assert.equal(await output.text(), 'original')
  await screenshot(page, '13-daemon-real-pi-restore.png')
  console.log('PASS actual daemon/Chromium opened and refreshed a native Pi checkpoint link and explicitly restored the selected real L2 workspace')
}

const browser = await chromium.launch({ headless: true, executablePath, args: ['--no-sandbox', '--disable-dev-shm-usage', '--use-gl=angle', '--use-angle=swiftshader', '--enable-unsafe-swiftshader'] })
try {
  const page = await browser.newPage({ baseURL: url, viewport: { width: 1440, height: 900 } })
  const failures = []
  page.on('pageerror', (error) => failures.push(error.message))
  if (piCheckpoint) {
    await restorePiCheckpoint(page, JSON.parse(piCheckpoint))
    await coldTask(page, true)
  } else {
    await page.goto(url)
    await login(page)
    await coldTask(page)
    if (process.env.SBOX_TIMELINE_FIXTURE) await persistedHistory(page, process.env.SBOX_TIMELINE_FIXTURE)
  }
  const session = (await page.context().cookies()).find(({ name }) => name === 'sbox_session')
  assert.ok(session?.httpOnly)
  await page.getByRole('button', { name: 'Sign out' }).click()
  await expect(page.getByRole('heading', { name: 'Connect to SBOX' })).toBeVisible()
  await page.reload()
  await expect(page.getByRole('heading', { name: 'Connect to SBOX' })).toBeVisible()
  const revoked = await page.request.get('/api/v1/tasks', { headers: { Cookie: `${session.name}=${session.value}` } })
  assert.equal(revoked.status(), 401)
  assert.equal(failures.length, 0, failures.join('\n'))
  console.log('PASS embedded workbench HttpOnly login, durable cookie revocation and sign-in screen after reload')
} finally {
  await browser.close()
}
