import assert from 'node:assert/strict'
import { mkdir } from 'node:fs/promises'
import { resolve } from 'node:path'
import { chromium, expect } from '@playwright/test'

const { SBOX_URL: url, SBOX_TOKEN: token, SBOX_CHROMIUM: executablePath, SBOX_EVIDENCE_DIR: evidence } = process.env
if (!url || !token) throw new Error('Set SBOX_URL and SBOX_TOKEN for a disposable daemon instance.')
const browser = await chromium.launch({ headless: true, executablePath, args: ['--no-sandbox', '--disable-dev-shm-usage', '--use-gl=angle', '--use-angle=swiftshader', '--enable-unsafe-swiftshader'] })
try {
  const page = await browser.newPage({ viewport: { width: 1440, height: 900 } })
  const failures = []
  page.on('pageerror', (error) => failures.push(error.message))
  await page.goto(url)
  await expect(page.getByRole('heading', { name: 'Connect to SBOX' })).toBeVisible()
  await page.getByLabel('Access token').fill(token)
  await page.getByRole('button', { name: 'Connect', exact: true }).click()
  await expect(page.locator('.brand')).toHaveText('SBOX')
  assert.ok((await page.context().cookies()).some((cookie) => cookie.httpOnly))
  const task = `workbench-smoke-${Date.now()}`
  await page.getByRole('navigation').getByRole('button', { name: 'New task' }).click()
  await page.getByLabel('Task name').fill(task)
  await page.getByRole('button', { name: 'Create task', exact: true }).click()
  await expect(page.locator('.breadcrumb strong')).toHaveText(task)
  await expect(page.locator('.connection')).toHaveText('Live')
  await expect(page.getByRole('textbox', { name: 'Message agent' })).toBeVisible()
  await page.reload()
  await expect(page.locator('.breadcrumb strong')).toHaveText(task)
  await expect(page.locator('.connection')).toHaveText('Live')
  if (evidence) {
    await mkdir(evidence, { recursive: true })
    await page.screenshot({ path: resolve(evidence, '09-daemon-cold-start.png') })
  }
  await page.getByRole('tab', { name: 'Terminal' }).click()
  await expect(page.locator('.terminal-status')).toHaveText(/unavailable|not ready|not running|not active|unprovisioned|not configured|cannot/i)
  if (process.env.SBOX_TIMELINE_FIXTURE) {
    await page.getByRole('navigation').getByRole('button', { name: new RegExp(process.env.SBOX_TIMELINE_FIXTURE) }).click()
    await page.getByRole('tab', { name: 'Timeline' }).click()
    await expect(page.getByText('user · Browser entry 0', { exact: true })).toBeVisible()
    await page.getByRole('button', { name: 'Load more entries' }).click()
    await expect(page.getByRole('button', { name: 'Refresh entries' })).toBeEnabled()
    await page.getByRole('region', { name: 'Snapshot timeline' }).focus()
    await page.keyboard.press('End')
    await expect(page.getByText('user · Browser entry 128', { exact: true })).toBeVisible()
    await expect(page.getByRole('button', { name: 'Load more entries' })).toHaveCount(0)
    console.log('PASS real daemon and Chromium traversed 129 persisted Pi-format entries across two pages')
  }
  await page.getByRole('button', { name: 'Sign out' }).click()
  await expect(page.getByRole('heading', { name: 'Connect to SBOX' })).toBeVisible()
  await page.reload()
  await expect(page.getByRole('heading', { name: 'Connect to SBOX' })).toBeVisible()
  assert.equal(failures.length, 0, failures.join('\n'))
  console.log('PASS embedded workbench, HttpOnly login/logout, task creation, persisted selection, live replay, and fail-closed terminal')
} finally {
  await browser.close()
}
