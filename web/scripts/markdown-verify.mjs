import assert from 'node:assert/strict'
import { resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { chromium, expect } from '@playwright/test'
import { serveFixture } from './fixture.mjs'

const web = fileURLToPath(new URL('../', import.meta.url))
const fixture = await serveFixture(resolve(process.env.SBOX_VERIFY_DIST || resolve(web, 'dist')))
let browser
try {
  browser = await chromium.launch({ headless: true, executablePath: process.env.SBOX_CHROMIUM, args: ['--no-sandbox', '--disable-dev-shm-usage'] })
  const page = await browser.newPage()
  await page.addInitScript(() => {
    window.sboxMarkdownInputs = []
    const original = DOMParser.prototype.parseFromString
    DOMParser.prototype.parseFromString = function (input, type) {
      if (String(input).includes('SBOX-LONG-PARAGRAPH')) window.sboxMarkdownInputs.push(String(input).length)
      return original.call(this, input, type)
    }
  })
  await page.goto(fixture.url)
  await page.getByLabel('Access token').fill('fixture-token')
  await page.getByRole('button', { name: 'Connect', exact: true }).click()
  await page.locator('main').getByRole('button', { name: 'New task' }).click()
  await page.getByLabel('Task name').fill('long-markdown')
  await page.getByRole('button', { name: 'Create task', exact: true }).click()
  await expect(page.locator('.connection')).toHaveText('Live')

  const article = page.locator('.message-block .markdown')
  const send = (delta) => fixture.event('agent.raw', { type: 'message_update', assistantMessageEvent: { type: 'text_delta', delta } })
  send('**SBOX-LONG-PARAGRAPH** ')
  await expect(article.locator('strong')).toHaveText('SBOX-LONG-PARAGRAPH')
  const chunks = Array.from({ length: 12 }, (_, index) => 'generated text '.repeat(530) + `draft-${index} `)
  for (const [index, chunk] of chunks.entries()) {
    send(chunk)
    await expect(article).toContainText(`draft-${index}`)
  }
  const liveInputs = await page.evaluate(() => window.sboxMarkdownInputs)
  const largestLiveInput = Math.max(0, ...liveInputs)
  console.log(`MEASURE live Markdown sanitization: ${liveInputs.length} calls, largest input ${largestLiveInput} UTF-16 code units, ${chunks.join('').length} streamed`)
  assert.ok(largestLiveInput <= 16448, 'a long unfinished paragraph must never reach the Markdown sanitizer on every frame')
  fixture.event('agent.raw', { type: 'message_end' })
  await expect(article.locator('strong')).toHaveText('SBOX-LONG-PARAGRAPH')
  assert.equal((await article.textContent()).trimEnd(), `SBOX-LONG-PARAGRAPH ${chunks.join('')}`.trimEnd())

  const source = 'if left < right { emit(left & right) }\n'.repeat(800)
  send('```go\n' + source)
  const code = page.locator('.message-block .markdown pre code')
  await expect.poll(() => code.textContent()).toBe(source)
  send('```\n')
  fixture.event('agent.raw', { type: 'message_end' })
  await expect(page.locator('.stream-cursor')).toHaveCount(0)
  assert.equal(await code.textContent(), source)
  console.log('PASS bounded live Markdown parsing with all paragraph text, final emphasis and literal fenced code intact')
} finally {
  await browser?.close()
  await fixture.close()
}
