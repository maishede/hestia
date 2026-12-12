const assert = require('node:assert/strict')
const { test } = require('node:test')
const { setTimeout: delay } = require('node:timers/promises')
const { chromium } = require('playwright-core')

const base = process.env.HESTIA_TEST_BASE || 'http://127.0.0.1:18100'
const executablePath = process.env.HESTIA_TEST_CHROME || 'C:/Program Files/Google/Chrome/Application/chrome.exe'

async function directPage(t, name = 'direct') {
  const { items } = await (await fetch(`${base}/api/search?q=${name}`)).json()
  const id = items.find(item => item.name === name && item.kind === 'video')?.id
  assert.ok(id, `missing ${name} fixture`)
  const browser = await chromium.launch({ executablePath, args: ['--autoplay-policy=no-user-gesture-required'] })
  const context = await browser.newContext()
  t.after(async () => {
    await browser.close()
    await fetch(`${base}/api/progress/${id}`, { method: 'DELETE' })
  })
  return { page: await context.newPage(), id }
}

async function resumePage(t) {
  const { page, id } = await directPage(t, 'resume-long')
  const res = await fetch(`${base}/api/progress`, {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ mediaId: id, position: 75, duration: 120 }),
  })
  assert.equal(res.status, 204)
  await page.goto(`${base}/#/play/${id}`)
  await page.waitForSelector('#resume-tip', { timeout: 10000 })
  return { page, id }
}

test('resume keeps the displayed target after six seconds', async t => {
  const { page, id } = await resumePage(t)
  await page.waitForFunction(() => document.querySelector('video').currentTime >= 6)
  await page.locator('video').evaluate(v => v.pause())
  await page.waitForFunction(() => document.querySelector('video').paused)
  const saved = await (await fetch(`${base}/api/progress/${id}`)).json()
  assert.equal(saved.position, 75)
  assert.equal(await page.evaluate(id => localStorage.getItem(`hestia.progress.${id}`), id), null)
  await page.click('#resume-go')
  await page.waitForFunction(() => {
    const v = document.querySelector('video')
    return !v.seeking && v.currentTime >= 74 && v.currentTime <= 78
  }, null, { timeout: 5000 })
})

test('pending choice survives pagehide and pageshow, start over seeks to zero', async t => {
  const { page, id } = await resumePage(t)
  await page.locator('video').evaluate(v => { v.pause(); v.currentTime = 8 })
  await page.evaluate(() => window.dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true })))
  assert.equal(await page.evaluate(id => localStorage.getItem(`hestia.progress.${id}`), id), null)
  await page.evaluate(() => window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true })))
  await page.click('#resume-no')
  await page.waitForFunction(() => document.querySelector('video').currentTime < 1, null, { timeout: 3000 })
})

test('manual seek dismisses the choice', async t => {
  const { page } = await resumePage(t)
  await page.locator('#seek').evaluate(el => {
    el.value = '500'
    el.dispatchEvent(new Event('input'))
    el.dispatchEvent(new Event('change'))
  })
  assert.equal(await page.isVisible('#resume-tip'), false)
  assert.ok(await page.locator('video').evaluate(v => Math.abs(v.currentTime - 60) < 2))
})

test('unanswered prompt expires and normal saving resumes', async t => {
  const { page, id } = await resumePage(t)
  await page.waitForSelector('#resume-tip', { state: 'hidden', timeout: 14000 })
  await page.locator('video').evaluate(v => v.pause())
  await page.waitForFunction(id => JSON.parse(localStorage.getItem(`hestia.progress.${id}`))?.t >= 5, id)
})

for (const slow of [false, true]) {
  test(`local resume on ${slow ? 'timeout' : 'read failure'}`, async t => {
    const { page, id } = await directPage(t, 'resume-long')
    await page.addInitScript(id => localStorage.setItem(`hestia.progress.${id}`, JSON.stringify({ t: 65, at: Date.now() })), id)
    await page.route(`**/api/progress/${id}`, route => slow ? undefined : route.abort())
    await page.goto(`${base}/#/play/${id}`)
    await page.waitForSelector('#resume-tip', { timeout: 6000 })
    await page.click('#resume-go')
    await page.waitForFunction(() => document.querySelector('video').currentTime >= 64, null, { timeout: 2500 })
  })
}

async function openForResume(page, id) {
  const read = page.waitForResponse(`${base}/api/progress/${id}`)
  await page.goto(`${base}/#/play/${id}`)
  await (await read).finished()
  await page.waitForFunction(() => document.querySelector('video')?.currentTime > 0.25, null, { timeout: 10000 })
  await page.locator('video').evaluate(v => v.pause())
}

test('resume ordering handles legacy responses, short positions and clear ties', async t => {
  const { page, id } = await directPage(t, 'resume-long')
  // Keep the detail clock consistent with the synthetic progress responses.
  await page.route(`**/api/media/${id}`, async route => {
    const meta = await (await route.fetch()).json()
    await route.fulfill({ json: { ...meta, progressClearedAt: 0 } })
  })
  const key = `hestia.progress.${id}`
  const cases = [
    [100, { position: 10, updatedAt: 200 }, 0],
    [100, { position: 0, updatedAt: 0, clearedAt: 200 }, 0],
    [300, { position: 40, updatedAt: 250, clearedAt: 200 }, 75],
    [100, { position: 60, updatedAt: 100 }, 60],
    [100, { position: 60, updatedAt: 100, clearedAt: 100 }, 0],
    [100, { position: -1, updatedAt: 200 }, 75],
    [100, { position: 60, updatedAt: 300, clearedAt: 200 }, 60],
  ]
  await page.goto(base)
  for (const [at, server, expected] of cases) {
    await page.evaluate(({ key, at }) => localStorage.setItem(key, JSON.stringify({ t: 75, at })), { key, at })
    await page.route(`**/api/progress/${id}`, route => route.fulfill({ json: server }), { times: 1 })
    await openForResume(page, id)
    assert.equal(await page.isVisible('#resume-tip'), expected > 0, JSON.stringify(server))
    if (server.clearedAt >= at) assert.equal(await page.evaluate(k => localStorage.getItem(k), key), null)
    if (expected) {
      await page.click('#resume-go')
      await page.waitForFunction(pos => Math.abs(document.querySelector('video').currentTime - pos) < 1, expected, { timeout: 3000 })
    }
    await page.goto(base)
    await page.waitForSelector('.player', { state: 'detached' })
  }
})

// Only run the real clear-all request against an explicitly disposable test server.
test('a paused device leaving after another device clears cannot restore progress',
  { skip: process.env.HESTIA_TEST_ALLOW_CLEAR !== '1' }, async t => {
    const { page, id } = await directPage(t, 'resume-long')
    const other = await page.context().browser().newPage()
    await openForResume(page, id)
    const write = page.waitForResponse(r => r.url() === base + '/api/progress' && r.request().method() === 'POST')
    await page.locator('video').evaluate(async v => {
      v.currentTime = 60
      await v.play()
      v.pause()
    })
    assert.equal((await write).status(), 204)
    await other.goto(base)
    other.on('dialog', d => d.accept())
    await other.click('#btn-clear-recent')
    await other.waitForSelector('#btn-clear-recent', { state: 'detached' })
    const writes = []
    page.on('request', r => {
      if (r.url() === base + '/api/progress' && r.method() === 'POST') writes.push(r)
    })
    await page.evaluate(() => {
      window.dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true }))
      location.hash = '#/'
    })
    await page.waitForSelector('.player', { state: 'detached' })
    assert.equal(writes.length, 0)
    assert.equal((await (await fetch(base + '/api/progress/' + id)).json()).position, 0)
    await openForResume(page, id)
    assert.equal(await page.isVisible('#resume-tip'), false)
  })

test('two devices clear and resume again', { skip: process.env.HESTIA_TEST_ALLOW_CLEAR !== '1' }, async t => {
  const { page, id } = await directPage(t, 'resume-long')
  const other = await page.context().browser().newContext()
  const home = await other.newPage()
  const key = `hestia.progress.${id}`
  async function watchAndLeave() {
    const saved = page.waitForResponse(r => r.url() === `${base}/api/progress` && r.request().method() === 'POST')
    await page.locator('#seek').evaluate(el => {
      el.value = '500'
      el.dispatchEvent(new Event('change'))
    })
    await page.evaluate(() => { location.hash = '#/' })
    await page.waitForSelector('.player', { state: 'detached' })
    assert.equal((await saved).status(), 204)
    assert.ok(await page.evaluate(k => JSON.parse(localStorage.getItem(k)).t > 50, key))
  }
  await openForResume(page, id)
  await watchAndLeave()
  await home.goto(base)
  await home.waitForSelector('#btn-clear-recent')
  home.on('dialog', dialog => dialog.accept())
  const prefs = { 'hestia.device': 'test', 'hestia.volume': '0.4', 'hestia.language': 'en', unrelated: 'ok' }
  const seeded = { ...prefs, [key]: 'old', 'hestia.progress.other': 'old' }
  await home.evaluate(data => Object.assign(localStorage, data), seeded)
  const values = () => home.evaluate(keys => Object.fromEntries(keys.filter(k => localStorage.getItem(k) !== null)
    .map(k => [k, localStorage.getItem(k)])), Object.keys(seeded))
  await home.route('**/api/progress', route => route.fulfill({ status: 500 }), { times: 1 })
  await home.click('#btn-clear-recent')
  await home.waitForSelector('#toasts > *')
  assert.deepEqual(await values(), seeded)
  await home.click('#btn-clear-recent')
  await home.waitForSelector('#btn-clear-recent', { state: 'detached', timeout: 5000 })
  await openForResume(page, id)
  assert.equal(await page.isVisible('#resume-tip'), false)
  assert.equal(await page.evaluate(k => localStorage.getItem(k), key), null)
  assert.deepEqual(await values(), prefs)
  await watchAndLeave()
  await openForResume(page, id)
  assert.equal(await page.isVisible('#resume-tip'), true)
})

test('closing before five seconds preserves the existing resume position', async t => {
  const { page, id } = await directPage(t)
  const previous = await fetch(`${base}/api/progress`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ mediaId: id, position: 35, duration: 45, device: 'previous-device' }),
  })
  assert.equal(previous.status, 204)
  await page.goto(`${base}/#/play/${id}`)
  await page.locator('video').evaluate(v => v.pause())
  assert.ok(await page.locator('video').evaluate(v => v.currentTime < 5))
  await page.close({ runBeforeUnload: true })
  await delay(500)
  const progress = await (await fetch(`${base}/api/progress/${id}`)).json()
  assert.equal(progress.position, 35)
  assert.equal(progress.device, 'previous-device')
})

test('leaving a finished video keeps its local and server progress cleared', async t => {
  const { page, id } = await directPage(t)
  await page.goto(`${base}/#/play/${id}`)
  await page.waitForFunction(() => Number.isFinite(document.querySelector('video')?.duration), null, { timeout: 15000 })
  const cleared = page.waitForResponse(r => r.url().endsWith(`/api/progress/${id}`) && r.request().method() === 'DELETE')
  await page.locator('video').evaluate(v => { v.currentTime = v.duration - 0.15 })
  await cleared
  await page.evaluate(() => { location.hash = '#/' })
  await page.waitForSelector('.player', { state: 'detached' })
  assert.equal(await page.evaluate(id => localStorage.getItem(`hestia.progress.${id}`), id), null)
  const progress = await (await fetch(`${base}/api/progress/${id}`)).json()
  assert.equal(progress.position, 0)
})
