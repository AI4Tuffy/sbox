import assert from 'node:assert/strict'
import { mkdir, writeFile } from 'node:fs/promises'
import { resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { chromium, expect } from '@playwright/test'
import { serveFixture } from './fixture.mjs'

const web = fileURLToPath(new URL('../', import.meta.url))
const outputDirectory = process.env.SBOX_HISTORY_OUTPUT
if (!outputDirectory) throw new Error('Set SBOX_HISTORY_OUTPUT to an isolated test output directory.')
const baseline = process.env.SBOX_HISTORY_BASELINE === '1'
const count = 8192
const pageSize = 128
const fixture = await serveFixture(resolve(process.env.SBOX_HISTORY_DIST || resolve(web, 'dist')))
let browser
try {
  browser = await chromium.launch({ executablePath: process.env.SBOX_CHROMIUM, headless: true, args: ['--no-sandbox', '--disable-dev-shm-usage'] })
  const page = await browser.newPage({ viewport: { width: 1440, height: 900 } })
  const errors = []
  page.on('pageerror', (error) => errors.push(error.message))
  const taskRecord = (id, name) => ({ id, name, state: 'IDLE', engine: 'pi', network: 'offline', spent_usd: 0, budget_usd: 1, nodes: [{ name: 'worker-a', level: 'L2', state: 'READY' }] })
  const tasks = [taskRecord('task-a', 'History A'), taskRecord('task-b', 'History B')]
  const entries = Array.from({ length: count }, (_, index) => ({ id: `event-${index}`, parent: index ? `event-${index - 1}` : undefined, label: `Native entry ${index}`, at: new Date(Date.UTC(2026, 0, 1) + index * 1000).toISOString() }))
  const snapshots = entries.flatMap((entry, index) => (index + 1) % 16 === 0 ? [{ id: `snapshot-${index}`, session_node_id: entry.id, at: entry.at, tag: `Checkpoint ${index}` }] : [])
  const last = snapshots.at(-1)
  const cursors = []
  const calls = { taskBHistory: 0, restores: 0 }
  let failPage = false
  let postponeA
  let postponeRestore
  let didSettleRestore = false
  await page.route('**/api/v1/tasks**', async (route) => {
    const url = new URL(route.request().url())
    if (url.pathname === '/api/v1/tasks') { await route.fulfill({ json: tasks }); return }
    const [, , , , id, resource] = url.pathname.split('/')
    if (resource === 'session-tree') {
      if (id === 'task-b') {
        calls.taskBHistory++
        await route.fulfill({ json: { entries: [{ id: 'b-entry', label: 'History B entry', at: entries[0].at }] } })
        return
      }
      const offset = Number(url.searchParams.get('offset') || 0)
      cursors.push(offset)
      if (failPage && offset === pageSize) {
        failPage = false
        await route.fulfill({ status: 503, json: { error: 'Temporary history outage' } })
        return
      }
      if (postponeA) await postponeA.promise
      await route.fulfill({ json: { entries: entries.slice(offset, offset + pageSize), next: offset + pageSize < count ? `file=history.jsonl&offset=${offset + pageSize}` : undefined } }).catch(() => {})
      return
    }
    if (resource === 'snapshots' && route.request().method() === 'POST') {
      calls.restores++
      if (postponeRestore) await postponeRestore.promise
      await route.fulfill({ status: 204 }).catch(() => {})
      didSettleRestore = true
      return
    }
    if (resource === 'snapshots') { await route.fulfill({ json: id === 'task-a' ? snapshots : [] }); return }
    if (resource === 'events') { await route.fulfill({ json: [] }); return }
    await route.fallback()
  })
  const tab = (name) => page.getByRole('tab', { name, exact: true })
  const list = page.locator('.timeline-scroll')
  const more = page.getByRole('button', { name: 'Load more entries', exact: true })
  const mountedRows = () => page.locator('.timeline-row').count()
  const height = () => list.evaluate((element) => element.scrollHeight)
  const settlePage = async (previous) => {
    await expect.poll(height).toBeGreaterThan(previous)
    return height()
  }
  const login=await page.request.post(fixture.url+"/api/v1/login",{data:{token:"fixture-token"}})
  assert.ok(login.ok())
  await page.goto(fixture.url)
  await tab('Timeline').click()
  await expect(page.getByText('Native entry 0', { exact: true })).toBeVisible()
  await expect(more).toBeEnabled()
  await expect.poll(height).toBeGreaterThan(pageSize * 40)
  let latestHeight = await height()
  let maximumRows = await mountedRows()
  const pageTimes = []
  if (!baseline) {
    failPage = true
    await more.click()
    await expect(page.getByRole('alert')).toContainText('Temporary history outage')
    assert.equal(await height(), latestHeight)
    await page.getByRole('button', { name: 'Retry history' }).click()
    latestHeight = await settlePage(latestHeight)
    assert.deepEqual(cursors.slice(0, 3), [0, 128, 128])
    await expect(more).toBeEnabled()
  }
  for (let offset = baseline ? pageSize : 2 * pageSize; offset < count; offset += pageSize) {
    const before = performance.now()
    await more.click()
    latestHeight = await settlePage(latestHeight)
    pageTimes.push(performance.now() - before)
    maximumRows = Math.max(maximumRows, await mountedRows())
  }
  assert.equal(cursors.at(-1), count - pageSize)
  const finalMounted = await mountedRows()
  let sessionResult
  if (baseline) assert.equal(finalMounted, count)
  else {
    assert.ok(maximumRows <= 40, `${maximumRows} timeline rows mounted`)
    assert.equal(await height(), count * 40)
    for (const ratio of [0.25, 0.5, 0.75]) {
      await list.evaluate((element, fraction) => { element.scrollTop = element.scrollHeight * fraction }, ratio)
      await expect.poll(async () => Number(await list.locator('[data-history-index]').first().getAttribute('data-history-index'))).toBeGreaterThan(count * ratio - 20)
      maximumRows = Math.max(maximumRows, await mountedRows())
    }
    assert.ok(maximumRows <= 40, `${maximumRows} timeline rows mounted while scrolling`)
    await list.focus()
    await page.keyboard.press('End')
    const endRestore = page.getByRole('button', { name: `Restore ${last.tag}` })
    await expect(page.getByRole("button",{name:`Select ${last.tag}`})).toBeFocused()
    await page.keyboard.press('ArrowUp')
    await expect(page.getByText(`Native entry ${count - 2}`, { exact: true }).locator('..').locator('..')).toBeFocused()
    await expect(page.getByText(`Native entry ${count - 2}`, { exact: true }).locator('..')).toHaveAttribute('title', 'No checkpoint was captured for this entry')
    const beforeTabs = await list.evaluate((element) => element.scrollTop)
    const fetched = cursors.length
    await tab('Session').click()
    await tab('Timeline').click()
    assert.equal(cursors.length, fetched, 'tab switching retains loaded native history')
    assert.equal(await list.evaluate((element) => element.scrollTop), beforeTabs)
    const permalink = page.getByRole('link', { name: `Link to ${last.tag}` })
    const link = await permalink.getAttribute('href')
    assert.ok(link?.includes(`snapshot=${last.id}`))
    await permalink.click()
    await expect(permalink).toHaveAttribute('aria-current', 'location')
    await tab('Session').click()
    await page.goBack()
    await expect(tab('Timeline')).toHaveAttribute('aria-selected', 'true')
    await expect(permalink).toHaveAttribute('aria-current', 'location')
    await page.reload()
    await expect(tab('Timeline')).toHaveAttribute('aria-selected', 'true')
    await expect(permalink).toBeVisible()
    assert.equal(calls.restores, 0, 'opening a checkpoint link does not restore it')

    await page.getByRole('button', { name: 'Restore', exact: true }).click()
    const picker = page.getByRole('region', { name: 'Available snapshots' })
    assert.ok(await picker.getByRole('listitem').count() <= 31, 'the restore dialog virtualizes snapshots')
    await picker.focus()
    await page.keyboard.press('End')
    await expect(picker.getByRole('button', { name: new RegExp(last.tag) })).toBeFocused()
    await page.keyboard.press('Escape')

    let releaseRestore
    postponeRestore = { promise: new Promise((done) => { releaseRestore = done }) }
    page.once("dialog", dialog => dialog.accept())
    await endRestore.click()
    await expect.poll(() => calls.restores).toBe(1)
    let releaseA
    postponeA = { promise: new Promise((done) => { releaseA = done }) }
    await more.click()
    await expect.poll(() => cursors.at(-1)).toBe(pageSize)
    await page.getByRole('button', { name: /^History B/ }).click()
    await tab('Timeline').click()
    await expect(page.getByText('History B entry', { exact: true })).toBeVisible()
    await page.getByRole('button', { name: 'Snapshot', exact: true }).click()
    releaseA()
    releaseRestore()
    await expect.poll(() => didSettleRestore).toBe(true)
    await expect(page.getByRole('dialog', { name: 'Create snapshot' })).toBeVisible()
    await expect(page.getByText('Native entry 128', { exact: true })).toHaveCount(0)
    assert.equal(calls.taskBHistory, 1)
    await page.goto(`${fixture.url}/?task=unknown&view=timeline&snapshot=bogus`)
    await expect(page.getByRole('heading', { name: 'Task unavailable' })).toBeVisible()
    assert.equal(calls.restores, 1)

    let sendTail
    let nextMessage = count + 1
    await page.routeWebSocket(/\/api\/v1\/tasks\/task-a\/stream\?/, (socket) => {
      let sequence = Number(new URL(socket.url()).searchParams.get('since_seq'))
      const send = (seq, text) => socket.send(JSON.stringify({ seq, task_id: 'task-a', kind: 'message', at: entries[0].at, data: { text } }))
      const timer = setInterval(() => {
        const end = Math.min(sequence + 128, count)
        while (sequence < end) { sequence++; send(sequence, `Session message ${sequence}`) }
        if (sequence >= count) clearInterval(timer)
      }, 16)
      sendTail = (text) => send(nextMessage++, text)
      socket.onClose(() => clearInterval(timer))
    })
    const replayStart = performance.now()
    await page.goto(`${fixture.url}/?task=task-a`)
    const session = page.getByRole('region', { name: 'Session events' })
    await expect(page.getByText(`Session message ${count}`, { exact: true })).toBeVisible({ timeout: 15_000 })
    const replayElapsedMs = performance.now() - replayStart
    const mountedAtTail = await session.locator('.event-slot').count()
    await expect.poll(() => session.evaluate((element) => element.scrollHeight - element.clientHeight - element.scrollTop)).toBeLessThanOrEqual(24)
    await session.focus()
    await session.evaluate((element) => document.addEventListener('keydown', (event) => {
      // A scroll-bottom notification can arrive after the key handler releases
      // the latch but before Chromium changes the offset for its native Home scroll.
      if (event.target === element && event.key === 'Home') element.dispatchEvent(new Event('scroll'))
    }, { once: true }))
    await page.keyboard.press('Home')
    sendTail('Message received during Home scrolling')
    await expect(page.getByText('Session message 1', { exact: true })).toBeInViewport()
    const mountedAtHead = await session.locator('.event-slot').count()
    const latest = page.getByRole('button', { name: 'Latest', exact: true })
    await expect(latest).toBeVisible()
    await tab('Timeline').click()
    sendTail('Message received while Timeline was visible')
    await tab('Session').click()
    await expect(page.getByText('Session message 1', { exact: true })).toBeInViewport()
    await latest.click()
    await expect(session).toBeFocused()
    await expect(page.getByText('Message received while Timeline was visible')).toBeVisible()
    assert.ok(Math.max(mountedAtTail, mountedAtHead) <= 60)
    sessionResult = { entries: count, replayElapsedMs, mountedAtHead, mountedAtTail }
  }
  assert.deepEqual(errors, [])
  const orderedTimes = pageTimes.toSorted((a, b) => a - b)
  const result = {
    browser: browser.version(), viewport: page.viewportSize(), nativeEntries: count, snapshots: snapshots.length, pages: count / pageSize,
    finalMounted, maximumRows, scrollHeight: latestHeight, measuredPageActions: pageTimes.length, session: sessionResult,
    medianPageActionMs: orderedTimes[Math.floor(orderedTimes.length / 2)], p95PageActionMs: orderedTimes[Math.ceil(orderedTimes.length * 0.95) - 1],
    checks: baseline ? ['baseline DOM size'] : ['retry cursor', 'DOM bound', 'keyboard focus', 'tab retention', 'deep link', 'back navigation', 'reload restoration', 'bounded snapshot picker', 'stale request isolation', 'unknown task', 'Session scroll latch with a queued notification and incoming messages'],
  }
  await mkdir(outputDirectory, { recursive: true })
  await writeFile(resolve(outputDirectory, baseline ? 'history-baseline.json' : 'history-updated.json'), `${JSON.stringify(result, null, 2)}\n`)
  console.log(JSON.stringify(result, null, 2))
} finally {
  await browser?.close()
  await fixture.close()
}
