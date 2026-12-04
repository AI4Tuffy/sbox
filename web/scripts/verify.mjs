import assert from 'node:assert/strict'
import { mkdir, writeFile } from 'node:fs/promises'
import { resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { chromium, expect } from '@playwright/test'
import { serveFixture } from './fixture.mjs'

const web = fileURLToPath(new URL('../', import.meta.url))
const output = resolve(process.env.SBOX_EVIDENCE_DIR || resolve(web, 'evidence'))
const executablePath = process.env.SBOX_CHROMIUM || undefined
const viewport = { width: 1440, height: 900 }
await mkdir(output, { recursive: true })
const fixture = await serveFixture(resolve(process.env.SBOX_VERIFY_DIST || resolve(web, 'dist')))
let browser
const errors = []

try {
  browser = await chromium.launch({
    executablePath,
    headless: true,
    args: ['--no-sandbox', '--disable-dev-shm-usage', '--use-gl=angle', '--use-angle=swiftshader', '--enable-unsafe-swiftshader'],
  })
  const page = await browser.newPage({ viewport, deviceScaleFactor: 1 })
  page.on('pageerror', (error) => errors.push(error.message))
  const capture = (name) => page.screenshot({ path: resolve(output, `${name}.png`) })
  const sessionTab = page.getByRole('tab', { name: 'Session' })
  const terminalTab = page.getByRole('tab', { name: 'Terminal' })
  const timelineTab = page.getByRole('tab', { name: 'Timeline' })
  const composer = page.getByRole('textbox', { name: 'Message agent' })
  const execRow = page.getByRole('button', { name: /sbx exec worker-a.*make -j8/ }).first()
  const interrupt = page.getByRole('button', { name: /^Interrupt Esc$/ })

  await page.goto(fixture.url)
  await expect(page.getByRole('heading', { name: 'Connect to SBOX' })).toBeVisible()
  await page.getByLabel('Access token').fill('fixture-token')
  await page.getByRole('button', { name: 'Connect', exact: true }).click()
  await expect(page.getByRole('heading', { name: 'Create a task' })).toBeVisible()
  await capture('00-cold-start')
  await page.locator('main').getByRole('button', { name: 'New task' }).click()
  await page.getByLabel('Task name').fill('active-env')
  await expect(page.getByLabel('Token limit', { exact: true })).toHaveValue('1000000')
  await expect(page.getByLabel('Budget limit (USD)', { exact: true })).toHaveValue('')
  await expect(page.getByLabel('Node 1 level')).toHaveValue('L2')
  await page.getByRole('checkbox', { name: 'Read-only source for node 1' }).check()
  await page.getByRole('button', { name: 'Add node' }).click()
  await page.getByLabel('Node 2 name').fill('worker-b')
  await page.getByLabel('Node 2 level').selectOption('L2')
  await page.getByLabel('Token limit', { exact: true }).fill('200000')
  await page.getByLabel('Budget limit (USD)', { exact: true }).fill('2.00')
  await page.getByRole('button', { name: 'Create task', exact: true }).click()
  await expect(composer).toBeVisible()
  fixture.initialize()
  await expect(execRow).toBeVisible()
  await expect(page.getByRole('meter', { name: 'CPU' })).toHaveAttribute('aria-valuenow', '34')
  const readOnlyNode = page.getByRole('button', { name: /worker-a L2.*43 MB/ })
  await expect(readOnlyNode).toBeVisible()
  await expect(readOnlyNode.getByLabel('Read-only source')).toBeVisible()
  await expect(page.getByRole('button', { name: /worker-b L2 —/ })).toBeVisible()
  await page.evaluate(() => document.fonts.ready)
  assert.equal(await page.getByRole('navigation', { name: 'Projects and compute' }).evaluate((el) => el.getBoundingClientRect().width), 240)
  assert.equal(await page.getByRole('complementary', { name: 'Resources and configuration' }).evaluate((el) => el.getBoundingClientRect().width), 280)
  await expect.poll(() => page.locator('.budget-editor').evaluateAll((forms) => forms.every((form) => form.scrollWidth <= form.clientWidth))).toBe(true)
  await capture('01-initial')

  await composer.fill('Build the active workspace.')
  await page.keyboard.press('Control+Enter')
  await expect(interrupt).toBeEnabled()
  const stopInitial = fixture.startLoad()
  await expect(page.getByText(/token-1\b/).first()).toBeVisible()
  await page.waitForTimeout(380)
  await capture('02-streaming')
  stopInitial()
  await execRow.click()
  await expect(page.getByText('[info] building targets…', { exact: false })).toBeVisible()
  await page.getByRole('button', { name: 'Full log' }).first().click()
  await expect(page.getByText('line 0000 task output for byte range verification')).toBeVisible()
  await page.getByRole('button', { name: 'Next', exact: true }).first().click()
  await expect(page.getByText('Byte 8,192')).toBeVisible()
  assert.deepEqual(fixture.counts.log.slice(0, 2), [{ offset: 0, limit: 8192 }, { offset: 8192, limit: 8192 }])
  await page.getByRole('button', { name: 'Full log' }).first().click()
  await page.waitForTimeout(180)
  await capture('03-exec-expanded')

  await terminalTab.click()
  await expect(page.locator('.terminal-status')).toHaveText('Connected')
  await expect(page.locator('.terminal-view')).toHaveAttribute('data-renderer', 'WebGL')
  await page.locator('.xterm-helper-textarea').focus()
  await page.keyboard.type('terminal-binary')
  await expect.poll(() => fixture.counts.terminal).toBe(1)
  await capture('04-terminal-webgl')
  await page.keyboard.press('Alt+1')
  await expect(sessionTab).toHaveAttribute('aria-selected', 'true')
  await page.keyboard.press('Alt+2')
  await expect(terminalTab).toHaveAttribute('aria-selected', 'true')
  assert.equal(fixture.counts.terminal, 1, 'the original terminal WebSocket survives tab switches')
  await page.getByRole('button', { name: 'Serial Console' }).click()
  await expect.poll(() => fixture.counts.terminal).toBe(2)
  await expect(page.locator('.terminal-status')).toHaveText('Connected')

  await page.getByRole('button', { name: 'Interactive Shell' }).click()
  await expect(page.locator('.terminal-status')).toHaveText('Connected')
  assert.equal(fixture.counts.terminal, 2, 'switching back reuses the open PTY')
  fixture.state('IDLE')
  for (const tag of ['baseline', 'after-build']) {
    await page.getByRole('button', { name: 'Snapshot', exact: true }).click()
    await page.getByLabel('Tag', { exact: true }).fill(tag)
    await page.getByRole('button', { name: 'Create snapshot', exact: true }).click()
    await expect(page.getByRole('dialog')).toHaveCount(0)
  }
  await timelineTab.click()
  await page.getByRole("button",{name:"Select after-build"}).click()
  assert.equal(fixture.counts.restore,0)
  page.once("dialog", dialog=>dialog.dismiss())
  await page.getByRole("button",{name:"Restore after-build"}).click()
  assert.equal(fixture.counts.restore,0)
  page.once("dialog", dialog => dialog.accept())
  await page.getByRole('button', { name: 'Restore after-build' }).click()
  await expect(page.getByText('Restored after-build', { exact: true })).toBeVisible()
  assert.equal(fixture.counts.restore, 1)
  await capture('05-timeline-restore')
  await sessionTab.click()
  await page.getByRole('button', { name: 'Follow-up', exact: true }).click()
  await composer.fill('Inspect the restored workspace.')
  await page.keyboard.press('Control+Enter')
  await expect(interrupt).toBeEnabled()
  await composer.focus()
  await page.keyboard.press('Escape')
  await expect(interrupt).toBeEnabled()
  await interrupt.focus()
  await page.keyboard.press('Escape')
  await expect(page.getByText('Interrupt sent', { exact: true })).toBeVisible()
  assert.equal(fixture.counts.interrupt, 1)
  await capture('06-interrupt')
  fixture.exhaustion()
  const replenish = page.getByRole('button', { name: '+$1.00' })
  await expect(replenish).toBeVisible()
  await capture('07-budget-cap')
  await replenish.click()
  await expect(replenish).toHaveCount(0)
  await expect(page.getByLabel('Budget limit in USD')).toHaveValue('3.00')
  await expect(composer).toHaveValue('Inspect the restored workspace.')

  await page.getByRole('button', { name: 'audited', exact: true }).click()
  await expect(page.getByRole('button', { name: 'audited', exact: true })).toHaveAttribute('aria-pressed', 'true')
  await page.getByRole('button', { name: 'Claude', exact: true }).click()
  await expect(page.getByText('Agent Claude', { exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Claude', exact: true })).toHaveAttribute('aria-pressed', 'true')
  await expect(page.getByRole('button', { name: 'Snapshot', exact: true })).toBeDisabled()
  await expect(page.getByRole('button', { name: 'Restore', exact: true })).toBeDisabled()
  await capture('08-configuration')
  await expect(page.getByLabel('Task token limit')).toHaveValue('200000')
  await page.getByLabel('Task token limit').fill('300000')
  await page.getByRole('button', { name: 'Apply tokens' }).click()
  await expect(page.getByLabel('Task token limit')).toHaveValue('300000')
  await expect.poll(() => fixture.counts.patch).toBe(4)
  await page.getByRole('button', { name: 'Manage templates' }).click()
  await page.getByRole('textbox', { name: 'Template name' }).fill('Review')
  await page.getByRole('textbox', { name: 'Template prompt' }).fill('Review the latest changes.')
  await page.getByRole('button', { name: 'Save template' }).click()
  await page.locator('.template-list').getByRole('button', { name: 'Review' }).click()
  await expect(composer).toHaveValue('Review the latest changes.')
  await page.keyboard.press('Control+k')
  await page.getByRole('textbox', { name: 'Search commands' }).fill('toggle projects')
  await page.keyboard.press('Enter')
  await expect(page.getByRole('button', { name: 'Toggle projects' })).toHaveAttribute('aria-pressed', 'false')
  await page.keyboard.press('Control+b')
  await expect(page.getByRole('button', { name: 'Toggle projects' })).toHaveAttribute('aria-pressed', 'true')

  await page.evaluate(() => {
    const nativeFrame = window.requestAnimationFrame.bind(window)
    const hold = performance.now() + 500
    window.requestAnimationFrame = (callback) => nativeFrame((time) => {
      if (time >= hold) callback(time)
      else setTimeout(() => callback(performance.now()), hold - time)
    })
    setTimeout(() => { window.requestAnimationFrame = nativeFrame }, 500)
  })
  const backlog = fixture.backlog(2400)
  await expect(page.getByText('Replay message 2400', { exact: true })).toBeVisible({ timeout: 12_000 })
  assert.equal(fixture.counts.saturated, 1, 'the connected stream exercised its staging limit')
  assert.deepEqual(fixture.counts.replay, [backlog.start + 2048, backlog.start + 2176, backlog.start + 2304])
  await expect(page.locator('.connection')).toHaveText('Live')
  fixture.event('message', { text: 'Stream resumed' })
  await expect(page.getByText('Stream resumed', { exact: true })).toBeVisible()
  console.log('PASS disconnected full staging buffer resumed with contiguous 128-event REST pages')
  assert.ok(await page.locator('.event-slot').count() < 110, 'long session replays into a bounded DOM window')
  await page.locator('.session-scroll').hover()
  await page.mouse.wheel(0, -1200)
  await expect(page.getByRole('button', { name: 'Latest' })).toBeVisible()
  await page.getByRole('button', { name: 'Latest' }).click()
  await expect(page.getByText('Replay message 2400', { exact: true })).toBeVisible()
  assert.equal(errors.length, 0, errors.join('\n'))
  console.log('PASS Chromium 1440×900 visual states 8/8, cold-start, keyboard, log byte ranges, persistent terminal, virtualization, and scroll latch')

  await page.waitForTimeout(700)
  await page.evaluate(() => {
    const measurements = { times: [], tasks: [], shifts: [], shiftSources: [], slowRendering: [], interactions: [], running: true }
    const tasks = new PerformanceObserver((list) => { measurements.tasks.push(...list.getEntries().map(({ duration }) => duration)) })
    const shifts = new PerformanceObserver((list) => {
      for (const shift of list.getEntries().filter(({ hadRecentInput }) => !hadRecentInput)) {
        measurements.shifts.push(shift.value)
        measurements.shiftSources.push({ time: shift.startTime, value: shift.value, sources: shift.sources.map(({ node, previousRect, currentRect }) => ({
          selector: (node instanceof Element ? node : node?.parentElement)?.closest('[class]')?.className,
          text: node?.textContent?.slice(0, 80), previous: previousRect.toJSON(), current: currentRect.toJSON(),
        })) })
      }
    })
    const rendering = new PerformanceObserver((list) => {
      for (const frame of list.getEntries()) measurements.slowRendering.push({ time: frame.startTime, duration: frame.duration, blocking: frame.blockingDuration, scripts: frame.scripts.map(({ invoker, duration }) => ({ invoker, duration })) })
    })
    tasks.observe({ type: 'longtask' })
    shifts.observe({ type: 'layout-shift' })
    if (PerformanceObserver.supportedEntryTypes.includes('long-animation-frame')) rendering.observe({ type: 'long-animation-frame' })
    const tick = (time) => { if (measurements.running) { measurements.times.push(time); requestAnimationFrame(tick) } }
    for (const type of ['click', 'keydown', 'wheel']) window.addEventListener(type, (event) => {
      if (measurements.running) measurements.interactions.push({ time: event.timeStamp, type, key: event.key })
    }, { capture: true, passive: true })
    requestAnimationFrame(tick)
    window.sboxMeasurements = { measurements, tasks, shifts, rendering }
  })
  const stopLoad = fixture.startLoad()
  const observeMilliseconds = 7000
  const waiting = page.waitForTimeout(observeMilliseconds)
  await page.waitForTimeout(700)
  await page.getByRole('button', { name: /sbx exec worker-a.*make -j8/ }).last().click()
  const scroll = page.locator('.session-scroll')
  await scroll.hover()
  await page.mouse.wheel(0, -500)
  await expect(page.getByRole('button', { name: 'Latest' })).toBeVisible()
  await page.getByRole('button', { name: 'Latest' }).click()
  await page.keyboard.press('Alt+2')
  await expect(terminalTab).toHaveAttribute('aria-selected', 'true')
  await page.waitForTimeout(350)
  await page.keyboard.press('Alt+3')
  await expect(timelineTab).toHaveAttribute('aria-selected', 'true')
  await page.waitForTimeout(350)
  await page.keyboard.press('Alt+1')
  await expect(sessionTab).toHaveAttribute('aria-selected', 'true')
  await waiting
  const workload = stopLoad()
  const measurements = await page.evaluate(() => {
    const { measurements, tasks, shifts, rendering } = window.sboxMeasurements
    measurements.running = false
    measurements.tasks.push(...tasks.takeRecords().map(({ duration }) => duration))
    measurements.shifts.push(...shifts.takeRecords().filter(({ hadRecentInput }) => !hadRecentInput).map(({ value }) => value))
    tasks.disconnect()
    shifts.disconnect()
    rendering.disconnect()
    return measurements
  })
  const { times, tasks, shifts } = measurements
  const gaps = times.slice(1).map((duration, index) => duration - times[index]).sort((a, b) => a - b)
  const fps = gaps.length * 1000 / (times.at(-1) - times[0])
  const cls = shifts.reduce((sum, value) => sum + value, 0)
  const interruptedFrames = times.flatMap((current, index) => {
    const previous = times[index - 1]
    return current - previous > 25 ? [{ atMs: previous - times[0], gapMs: current - previous }] : []
  })
  const results = {
    browser: browser.version(), viewport, workload,
    frames: times.length, fps, frameP95Ms: gaps[Math.ceil(gaps.length * 0.95) - 1], maxFrameMs: gaps.at(-1), interruptedFrames,
    interactions: measurements.interactions.map(({ time, ...details }) => ({ atMs: time - times[0], ...details })),
    longTaskCount: tasks.length, maxLongTaskMs: Math.max(0, ...tasks), cls,
    shiftSources: measurements.shiftSources.map(({ time, ...details }) => ({ atMs: time - times[0], ...details })),
    slowRendering: measurements.slowRendering.map(({ time, ...details }) => ({ atMs: time - times[0], ...details })),
    observedRates: { logLinesPerSecond: workload.logLines * 1000 / workload.elapsedMs, tokensPerSecond: workload.tokens * 1000 / workload.elapsedMs, telemetryPerSecond: workload.telemetry * 1000 / workload.elapsedMs },
    gates: { fps: fps >= 60, longTasks: tasks.every((ms) => ms <= 50), cls: cls === 0 },
    screenshots: ['01-initial', '02-streaming', '03-exec-expanded', '04-terminal-webgl', '05-timeline-restore', '06-interrupt', '07-budget-cap', '08-configuration'],
  }
  console.log(JSON.stringify(results, null, 2))
  await writeFile(resolve(output, 'measurements.json'), `${JSON.stringify(results, null, 2)}\n`)
  assert.equal(errors.length, 0, errors.join('\n'))
  assert.equal(fixture.counts.liveLog.length, 0, 'the existing synthesized load uses no live-log sockets')
  const runningLog = fixture.startLiveLog()
  const liveToggle = page.getByRole('button', { name: /sbx exec worker-a.*log-tail/ })
  const liveCard = page.locator('.exec-block').filter({ has: liveToggle })
  await expect(liveToggle).toBeVisible()
  assert.equal(runningLog.active(), 0, 'collapsed commands do not subscribe')
  await liveToggle.click()
  await expect.poll(runningLog.active).toBe(1)
  runningLog.append('first 你好\n')
  await expect(liveCard.getByLabel('Live command output')).toContainText('first 你好')
  await page.evaluate(() => {
    Object.defineProperty(document, 'visibilityState', { configurable: true, value: 'hidden' })
    document.dispatchEvent(new Event('visibilitychange'))
  })
  await expect.poll(runningLog.active).toBe(0)
  runningLog.append('hidden append\n')
  await page.evaluate(() => {
    Reflect.deleteProperty(document, 'visibilityState')
    document.dispatchEvent(new Event('visibilitychange'))
  })
  await expect(liveCard.getByLabel('Live command output')).toContainText('hidden append')
  assert.equal(fixture.counts.liveLog.at(-1).requested, Buffer.byteLength('first 你好\n'))
  runningLog.drop()
  await expect.poll(() => fixture.counts.liveLog.length).toBe(3)
  runningLog.append('resumed output\n')
  await expect(liveCard.getByLabel('Live command output')).toContainText('resumed output')
  await terminalTab.click()
  await expect.poll(runningLog.active).toBe(0)
  await sessionTab.click()
  await expect.poll(runningLog.active).toBe(1)
  await liveToggle.click()
  await expect.poll(runningLog.active).toBe(0)
  await liveToggle.click()
  await expect.poll(runningLog.active).toBe(1)
  runningLog.finish()
  await expect.poll(runningLog.active).toBe(0)
  await expect(liveCard.getByLabel('Command output')).toContainText('resumed output')

  console.log('PASS live command log follows growth, visibility, reconnection and completion')
  const fallback = await browser.newPage({ viewport })
  await fallback.addInitScript(() => {
    const getContext = HTMLCanvasElement.prototype.getContext
    HTMLCanvasElement.prototype.getContext = function (type, ...options) {
      return type === 'webgl2' || type === 'webgl' ? null : getContext.call(this, type, ...options)
    }
  })
  await fallback.goto(fixture.url)
  await fallback.getByLabel('Access token').fill('fixture-token')
  await fallback.getByRole('button', { name: 'Connect', exact: true }).click()
  await fallback.getByRole('tab', { name: 'Terminal' }).click()
  await expect(fallback.locator('.terminal-view')).toHaveAttribute('data-renderer', 'Canvas')
  await expect(fallback.locator('.terminal-status')).toHaveText('Connected')
  await fallback.close()
  console.log('PASS xterm Canvas fallback with WebGL disabled')
  fixture.useUnpricedModel()
  await page.reload()
  await expect(page.getByLabel('Budget limit in USD')).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Remove USD limit' })).toBeVisible()
  await page.getByRole('button', { name: 'New task', exact: true }).first().click()
  await expect(page.getByLabel('Budget limit (USD)', {exact:true})).toHaveCount(0)
  await page.getByLabel('Task name').fill('token-only')
  await page.getByRole('button', { name: 'Create task', exact: true }).click()
  await expect(page.getByRole('button', { name: /^token-only / })).toBeVisible()
  fixture.exhaustion('tokens')
  const addTokens = page.getByRole('button', { name: '+100,000 tokens', exact: true })
  await expect(addTokens).toBeVisible()
  await expect(page.getByRole('button', { name: '+$1.00', exact: true })).toHaveCount(0)
  await expect(page.getByText('993,000 confirmed · 7,000 estimated', { exact: true })).toBeVisible()
  await addTokens.click()
  await expect(page.getByLabel('Task token limit')).toHaveValue('1100000')
  await expect(addTokens).toHaveCount(0)
  await expect(page.getByText('993,000 confirmed · 7,000 estimated', { exact: true })).toBeVisible()
  fixture.blocked(32000, 31000)
  await expect(page.getByText('Request needs 32,000 tokens', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: '+1,000 tokens', exact: true }).click()
  fixture.blocked(32000, 40000)
  await expect(page.getByRole('button', { name: 'Resume', exact: true })).toBeVisible()
  await page.getByRole('button', { name: 'Resume', exact: true }).click()
  await expect(page.getByRole('button', { name: 'Resume', exact: true })).toHaveCount(0)
  console.log('PASS token-only quota, confirmed and estimated usage, and quota replenishment')
  if (Object.values(results.gates).some((pass) => !pass)) process.exitCode = 1
} finally {
  await browser?.close()
  await fixture.close()
}

await import('./markdown-verify.mjs')
