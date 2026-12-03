import assert from 'node:assert/strict'
import { mkdir, writeFile } from 'node:fs/promises'
import { resolve } from 'node:path'
import { chromium, expect } from '@playwright/test'
import { serveFixture } from './fixture.mjs'

const dist = process.env.SBOX_VERIFY_DIST
const output = process.env.SBOX_REPLAY_OUTPUT
if (!dist || !output) throw new Error('Set SBOX_VERIFY_DIST and SBOX_REPLAY_OUTPUT to isolated test paths.')
const fixture = await serveFixture(resolve(dist))
let browser
try {
  browser = await chromium.launch({ executablePath: process.env.SBOX_CHROMIUM, headless: true, args: ['--no-sandbox', '--disable-dev-shm-usage'] })
  const page = await browser.newPage({ viewport: { width: 1440, height: 900 } })
  const errors = []
  page.on('pageerror', (error) => errors.push(error.message))
  await page.goto(fixture.url)
  await page.getByLabel('Access token').fill('fixture-token')
  await page.getByRole('button', { name: 'Connect' }).click()
  await page.getByRole('navigation').getByRole('button', { name: 'New task' }).click()
  await page.getByLabel('Task name').fill('Byte replay')
  await page.getByRole('button', { name: 'Create task' }).click()
  await expect(page.locator('.connection')).toHaveText('Live')
  await page.evaluate(() => {
    const frame = window.requestAnimationFrame.bind(window)
    const until = performance.now() + 800
    window.requestAnimationFrame = (callback) => frame((time) => {
      if (time >= until) callback(time)
      else setTimeout(() => callback(performance.now()), until - time)
    })
    setTimeout(() => { window.requestAnimationFrame = frame }, 800)
  })
  const backlog = fixture.byteBacklog()
  await expect(page.getByText('Replay tail entry 127', { exact: true })).toBeVisible({ timeout: 12_000 })
  await expect(page.locator('.connection')).toHaveText('Live')
  fixture.event('message', { text: 'Byte replay live again' })
  await expect(page.getByText('Byte replay live again', { exact: true })).toBeVisible()
  assert.equal(fixture.counts.saturated, 1)
  assert.deepEqual(fixture.counts.replay, [21, 23, 25, 26, 27].map((offset) => backlog.start + offset))
  assert.deepEqual(fixture.counts.replayPages.map(({ count, hasMore }) => [count, hasMore]), [[2, true], [2, true], [1, true], [1, true], [128, false]])
  const oversized = fixture.counts.replayPages[3]
  assert.ok(oversized.bytes > 4 * 1024 * 1024)
  assert.deepEqual(errors, [])
  const results = { browser: browser.version(), backlog, saturated: fixture.counts.saturated, pages: fixture.counts.replayPages }
  await mkdir(output, { recursive: true })
  await writeFile(resolve(output, 'byte-replay.json'), `${JSON.stringify(results, null, 2)}\n`)
  console.log('PASS 4 MiB UTF-8 staging cap, short pages with Has-More, lone oversized record, and exact terminal page')
  console.log(JSON.stringify(results, null, 2))
} finally {
  await browser?.close()
  await fixture.close()
}
