const assert = require('node:assert/strict')
const { test } = require('node:test')
const { chromium, devices } = require('playwright-core')

const base = process.env.HESTIA_TEST_BASE || 'http://127.0.0.1:18100'
const executablePath = process.env.HESTIA_TEST_CHROME || 'C:/Program Files/Google/Chrome/Application/chrome.exe'

async function openVideo(t, options = {}, setup) {
  const { items } = await (await fetch(`${base}/api/search?q=direct`)).json()
  const id = items.find(item => item.kind === 'video' && item.name === 'direct')?.id
  assert.ok(id, 'missing direct fixture')
  const browser = await chromium.launch({ executablePath, headless: true, args: ['--autoplay-policy=no-user-gesture-required'] })
  t.after(() => browser.close())
  const page = await browser.newPage({ viewport: { width: 1120, height: 800 }, ...options })
  await setup?.(page, id)
  await page.goto(`${base}/#/play/${id}`)
  await page.waitForFunction(() => document.querySelector('video')?.currentTime > 0)
  return page
}

test('a playable original skips the compatible copy and transcoding', async t => {
  const sources = []
  let transcodes = 0
  await openVideo(t, {}, async (page, id) => {
    const mediaPath = `/api/media/${id}`
    const copy = mediaPath + '/compatible/test'
    await page.route(url => url.pathname === mediaPath, async route => {
      const response = await route.fetch()
      const media = await response.json()
      await route.fulfill({ response, json: {
        ...media, originalStream: media.stream, stream: copy,
        playback: { ...media.playback, compatible: true },
      } })
    })
    await page.route(url => url.pathname === copy, route => {
      sources.push('compatible')
      return route.fulfill({ status: 404 })
    })
    await page.route(url => url.pathname === mediaPath + '/stream', route => {
      if (!sources.includes('original')) sources.push('original')
      return route.continue()
    })
    page.on('request', r => { if (r.method() === 'POST' && r.url().endsWith('/transcode')) transcodes++ })
  })
  assert.deepEqual(sources, ['original'])
  assert.equal(transcodes, 0)
})

test('iPhone fullscreen keeps the full Hestia timeline for a transcoded video', async t => {
  let mediaID
  const page = await openVideo(t, devices['iPhone 15'], async (page, id) => {
    mediaID = id
    await page.addInitScript(() => {
      // iPhone exposes fullscreen for the video, but not for its HTML container.
      for (const name of ['requestFullscreen', 'webkitRequestFullscreen']) {
        Object.defineProperty(Element.prototype, name, { configurable: true, value: undefined })
      }
      Object.defineProperty(Document.prototype, 'fullscreenEnabled', { configurable: true, get: () => false })
      Object.defineProperty(HTMLVideoElement.prototype, 'webkitSupportsFullscreen', { configurable: true, get: () => true })
      window.nativeVideoFullscreen = 0
      HTMLVideoElement.prototype.webkitEnterFullscreen = () => { window.nativeVideoFullscreen++ }
      HTMLVideoElement.prototype.webkitExitFullscreen = () => {}
    })
    await require('./force-hls.cjs')(page, id, { duration: 4312.42 })
  })

  assert.equal(await page.locator('#t-dur').textContent(), '1:11:52')
  assert.ok(await page.locator('video').evaluate(v => Number.isFinite(v.duration) && v.duration < 60),
    'the HLS element exposes only the short fixture')
  const fullscreen = page.locator('.xgplayer-fullscreen')
  await fullscreen.tap()
  assert.equal(await page.evaluate(() => window.nativeVideoFullscreen), 0, 'the video-only player must stay closed')
  const expanded = await page.locator('.player').boundingBox()
  assert.equal(expanded.height, page.viewportSize().height, 'the HTML player fills the phone viewport')
  assert.equal(await page.locator('#t-dur').textContent(), '1:11:52')

  await fullscreen.tap()
  assert.ok((await page.locator('.player').boundingBox()).height < expanded.height, 'fullscreen can be exited')
  await fullscreen.tap()
  const seekRequest = page.waitForRequest(r => r.method() === 'POST' &&
    r.url().endsWith(`/api/media/${mediaID}/transcode`), { timeout: 8000 })
  await page.locator('#seek').evaluate(el => {
    el.value = '500'
    el.dispatchEvent(new Event('change'))
  })
  assert.equal((await seekRequest).postDataJSON().start, 2156.21, 'seeking halfway uses the original duration')
})

test('a desktop click on the video pauses and the next click resumes', async t => {
  const page = await openVideo(t)
  const picture = page.locator('#gesture')
  const video = page.locator('video')
  await picture.click()
  assert.equal(await video.evaluate(v => v.paused), true, 'one click should pause')
  await picture.click()
  await page.waitForFunction(() => !document.querySelector('video').paused)
})

test('the left fullscreen button fills the web viewport and restores the small player', async t => {
  const page = await openVideo(t)
  const player = page.locator('.player')
  const initial = await player.boundingBox()
  assert.ok(initial.height < 800, 'the video opens in a small player')
  const webFullscreen = page.locator('.xgplayer-cssfullscreen')
  const fullscreen = page.locator('.xgplayer-fullscreen')
  await webFullscreen.click()
  assert.deepEqual(await player.boundingBox(), { x: 0, y: 0, width: 1120, height: 800 })
  assert.equal(await page.evaluate(() => document.fullscreenElement), null, 'web fullscreen keeps the browser chrome')
  await page.locator('#gesture').click()
  assert.equal(await page.locator('video').evaluate(v => v.paused), true, 'the video remains clickable in web fullscreen')

  await fullscreen.click()
  await page.waitForFunction(() => document.fullscreenElement === document.querySelector('.player'))
  await fullscreen.click()
  await page.waitForFunction(() => !document.fullscreenElement)
  assert.deepEqual(await player.boundingBox(), initial, 'leaving native fullscreen restores the small player')

  await webFullscreen.click()
  await webFullscreen.click()
  assert.deepEqual(await player.boundingBox(), initial, 'the left button also exits web fullscreen')
  await webFullscreen.click()
  await page.keyboard.press('Escape')
  assert.deepEqual(await player.boundingBox(), initial, 'Escape exits web fullscreen')
})

test('a mobile tap toggles controls and a double tap in the center pauses', async t => {
  const page = await openVideo(t, { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true })
  const picture = page.locator('#gesture')
  const video = page.locator('video')
  await picture.tap()
  await page.locator('.player.controls-hidden').waitFor()
  assert.equal(await video.evaluate(v => v.paused), false, 'one touch keeps playing')
  const { x, y, width, height } = await picture.boundingBox()
  await page.touchscreen.tap(x + width / 2, y + height / 2)
  await page.touchscreen.tap(x + width / 2, y + height / 2)
  assert.equal(await video.evaluate(v => v.paused), true)
})
