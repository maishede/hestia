// Run against tools/devserver with the direct.mp4 fixture.
const { chromium } = require('playwright-core')
const assert = require('node:assert/strict')
const base = process.env.HESTIA_TEST_BASE || 'http://127.0.0.1:18100'

async function check() {
  const browser = await chromium.launch({ executablePath: process.env.HESTIA_TEST_CHROME,
    args:['--autoplay-policy=no-user-gesture-required'] })
  try {
    const page = await browser.newPage({ viewport:{ width:390,height:844 } })
    page.setDefaultTimeout(8000)
    const errors = []
    page.on('pageerror', err => { errors.push(err.message); console.error(err.message) })
    await page.goto(base + '/#/discover?mode=latest')
    await page.locator('.grid a').filter({ hasText:'direct' }).first().click()
    await page.waitForFunction(() => document.querySelector('video')?.currentTime > 0)
    const id = page.url().split('/play/')[1].split('?')[0]
    const preview = await page.request.get(base+'/api/inspect/'+id+'/preview?at=0')
    assert.equal(preview.headers()['content-type'], 'image/jpeg')
    await page.locator('#player-options').click()
    const panel = page.locator('.watch-options')
    await panel.locator('.shelf input').first().check()
    await panel.locator('.shelf input').last().fill('cinema')
    await panel.locator('select[name=size]').selectOption('125%')
    await panel.locator('select[name=height]').selectOption('480')
    await panel.locator('header button').click()
    await page.waitForFunction(() => {
      const v = document.querySelector('video')
      return v.currentSrc.startsWith('blob:') && v.videoHeight > 0 && v.videoHeight <= 480 && !v.paused
    }, null, { timeout:30000 })
    await page.goto(base + '/#/discover?mode=favorite')
    await page.locator('.grid a').first().waitFor()
    await page.fill('[name=tag]','unknown')
    await page.locator('.filters button').click()
    await page.waitForFunction(() => !document.querySelector('.grid a'))
    await page.fill('[name=tag]','cinema')
    await page.locator('.filters button').click()
    await page.locator('.grid a').first().waitFor()
    assert.equal(await page.locator('.grid a').count(),1)
    assert.deepEqual(errors,[])
    console.log('PASS mobile collection, tags, preview and 480p HLS')
  } finally { await browser.close() }
}
check().catch(e => { console.error(e); process.exitCode=1 })
