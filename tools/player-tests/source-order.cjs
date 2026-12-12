const assert = require('node:assert/strict')
const { test, before, after } = require('node:test')
const { chromium } = require('playwright-core')

const base = process.env.HESTIA_TEST_BASE || 'http://127.0.0.1:18100'
const executablePath = process.env.HESTIA_TEST_CHROME || 'C:/Program Files/Google/Chrome/Application/chrome.exe'
let browser, id, media, copy

before(async () => {
  const { items } = await (await fetch(`${base}/api/search?q=direct`)).json()
  id = items.find(item => item.name === 'direct' && item.kind === 'video')?.id
  assert.ok(id, 'missing direct fixture')
  media = `/api/media/${id}`
  copy = `${media}/compatible/0123456789abcdef`
  browser = await chromium.launch({ executablePath, args: ['--autoplay-policy=no-user-gesture-required'] })
})
after(async () => browser?.close())

async function setup(t, { original = false, repairAudio = false, compatible = true,
  expired = false, tools = true, rejectRemux = false } = {}) {
  const page = await browser.newPage()
  page.setDefaultTimeout(15000)
  t.after(() => page.close())
  const order = []
  page.on('request', req => {
    const path = new URL(req.url()).pathname
    if (req.method() === 'POST' && [media + '/transcode/reserve', media + '/remux', media + '/transcode'].includes(path)) {
      order.push(path.split('/').pop())
    }
    // Range reads for the same resource are a single playback attempt.
    const kind = path === media + '/stream' ? 'original' : path === copy ? 'copy' : null
    if (kind && order.at(-1) !== kind) order.push(kind)
  })
  await page.route(base + media, async route => {
    const meta = await (await route.fetch()).json()
    meta.stream = compatible ? copy : meta.originalStream
    Object.assign(meta.playback, { compatible, repairAudio, remuxAvailable: tools, transcodeAvailable: tools })
    await route.fulfill({ json: meta })
  })
  if (!original) await page.route(url => url.pathname === media + '/stream', route => route.fulfill({ status: 415 }))
  await page.route(url => url.pathname === copy, route => expired
    ? route.fulfill({ status: 404 })
    : route.continue({ url: base + media + '/stream' }))
  if (rejectRemux) await page.route(base + media + '/remux', route => route.fulfill({ status: 415 }))
  await page.route('**/api/progress**', route => route.fulfill({ json: { position: 0, updatedAt: 0, items: [] } }))
  return { page, order, open: () => page.goto(`${base}/#/play/${id}`) }
}

for (const [name, options, expected] of [
  ['playable original needs no fallback', { original: true }, ['original']],
  ['original failure uses copy immediately', {}, ['original', 'copy']],
  ['audio repair uses copy immediately', { original: true, repairAudio: true }, ['original', 'copy']],
  ['copy works without FFmpeg', { tools: false }, ['original', 'copy']],
  ['audio repair works with copy alone', { original: true, repairAudio: true, tools: false }, ['original', 'copy']],
  ['expired copy falls through to remux', { expired: true }, ['original', 'copy', 'reserve', 'remux']],
  ['expired copy and failed remux reach HLS once', { expired: true, rejectRemux: true },
    ['original', 'copy', 'reserve', 'remux', 'reserve', 'transcode']],
  ['missing copy keeps remux fallback', { compatible: false, rejectRemux: true },
    ['original', 'reserve', 'remux', 'reserve', 'transcode']],
]) {
  test(name, async t => {
    const { page, order, open } = await setup(t, options)
    await open()
    await page.waitForFunction(() => document.querySelector('video')?.currentTime > 0.3)
    assert.deepEqual(order, expected)
    const src = await page.locator('video').evaluate(v => v.currentSrc)
    if (expected.at(-1) === 'copy') assert.equal(new URL(src).pathname, copy)
    await page.evaluate(() => { location.hash = '#/' })
    await page.waitForSelector('.player', { state: 'detached' })
  })
}

test('no usable fallback shows an error without a session', async t => {
  const { page, order, open } = await setup(t, { expired: true, tools: false })
  await open()
  await page.waitForSelector('.player.error #err-text')
  assert.ok(await page.locator('#err-text').textContent())
  assert.deepEqual(order, ['original', 'copy'])
})

test('paused decode failure keeps position and pause on the copy', async t => {
  const { page, order, open } = await setup(t, { original: true })
  await open()
  await page.waitForFunction(() => document.querySelector('video')?.currentTime > 0.2)
  await page.locator('video').evaluate(async v => {
    const paused = new Promise(resolve => v.addEventListener('pause', resolve, { once: true }))
    v.pause()
    await paused
    const sought = new Promise(resolve => v.addEventListener('seeked', resolve, { once: true }))
    v.currentTime = 18
    await sought
    Object.defineProperty(v, 'error', { configurable: true, value: { code: 3 } })
    v.dispatchEvent(new Event('error'))
    delete v.error
  })
  await page.waitForFunction(() => {
    const v = document.querySelector('video')
    return v.readyState >= 2 && !v.seeking && Math.abs(v.currentTime - 18) < 2
  })
  assert.deepEqual(order, ['original', 'copy'])
  assert.ok(await page.locator('video').evaluate(v => v.paused))
})

test('leaving during copy load prevents a late fallback', async t => {
  const { page, order, open } = await setup(t)
  let release
  const gate = new Promise(resolve => { release = resolve })
  t.after(() => release())
  await page.route(url => url.pathname === copy, async route => {
    await gate
    await route.fulfill({ status: 404 })
  })
  const next = page.waitForRequest(r => [copy, media + '/transcode/reserve'].includes(new URL(r.url()).pathname))
  await open()
  assert.equal(new URL((await next).url()).pathname, copy)
  await page.evaluate(() => { location.hash = '#/' })
  await page.waitForSelector('.player', { state: 'detached' })
  release()
  await page.unrouteAll({ behavior: 'wait' })
  assert.deepEqual(order, ['original', 'copy'])
})
