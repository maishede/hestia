// Playback button changes made while an HLS seek is debouncing must survive the switch.
const assert = require('node:assert/strict')
const { chromium } = require('playwright-core')
const base = process.env.HESTIA_TEST_BASE || 'http://127.0.0.1:18100'
const executablePath = process.env.HESTIA_TEST_CHROME || 'C:/Program Files/Google/Chrome/Application/chrome.exe'
async function main() {
  const result = await (await fetch(`${base}/api/search?q=transcode`)).json()
  const id = result.items.find(item => item.name === 'transcode' && item.kind === 'video').id
  const browser = await chromium.launch({ executablePath, headless: true, args: ['--autoplay-policy=no-user-gesture-required'] })
  const context = await browser.newContext()
  const page = await context.newPage()
  try {
    await require('./force-hls.cjs')(page, id)
    await page.goto(`${base}/#/play/${id}`)
    await page.waitForFunction(() => document.querySelector('video')?.currentTime > 1, null, { timeout: 45000 })
    async function seekAndToggle(value, playing, useKeyboard = false) {
      await page.locator('.player').evaluate(el => el.classList.remove('controls-hidden'))
      const oldSrc = await page.locator('video').evaluate(v => v.src)
      const response = page.waitForResponse(r => r.url().endsWith(`/api/media/${id}/transcode`) && r.request().method() === 'POST')
      // One browser task guarantees the action occurs inside the 700ms
      // debounce, even when the automation host is busy.
      const immediatePlaying = await page.locator('#seek').evaluate((el, { value, useKeyboard }) => {
        el.value = String(value)
        el.dispatchEvent(new Event('input'))
        el.dispatchEvent(new Event('change'))
        if (useKeyboard) document.body.dispatchEvent(new KeyboardEvent('keydown', { key: 'k', bubbles: true }))
        else document.querySelector('.xgplayer-play').click()
        return !document.querySelector('video').paused
      }, { value, useKeyboard })
      await response
      assert.equal(immediatePlaying, playing, 'control immediately changes the current playback state')
      await page.waitForFunction(src => {
        const v = document.querySelector('video')
        return v?.src.startsWith('blob:') && v.src !== src && v.readyState >= 2
      }, oldSrc, { timeout: 30000 })
      assert.equal(await page.locator('video').evaluate(v => !v.paused), playing, 'the latest user playback choice survived the source switch')
    }
    await seekAndToggle(300, false)
    await seekAndToggle(400, true)
    await seekAndToggle(500, false, true)
    await seekAndToggle(600, true, true)
    // Hold a real request open so a real keyboard event lands during the
    // source switch. Pausing here must survive attachment of the new source.
    const path = `**/api/media/${id}/transcode`
    const old = await page.locator('video').evaluate(v => v.src)
    let release
    const gate = new Promise(resolve => { release = resolve })
    await page.route(path, async route => { await gate; await route.continue() }, { times: 1 })
    const pending = page.waitForRequest(path)
    try {
      await page.locator('#seek').evaluate(el => { el.value = '250'; el.dispatchEvent(new Event('change')) })
      await pending
      await page.keyboard.press('k')
    } finally { release() }
    await page.waitForFunction(src => {
      const v = document.querySelector('video')
      return v?.src.startsWith('blob:') && v.src !== src && v.readyState >= 2
    }, old, { timeout: 30000 })
    assert.ok(await page.locator('video').evaluate(v => v.paused), 'pause during a pending request survives the switch')
    console.log('PASS player buttons and keyboard play/pause during HLS seek debounce')
  } finally { await context.close(); await browser.close() }
}
main().catch(error => { console.error(error); process.exitCode = 1 })
