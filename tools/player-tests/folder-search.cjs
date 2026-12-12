const assert = require('node:assert/strict')
const { readFile } = require('node:fs/promises')
const path = require('node:path')
const { test } = require('node:test')
const { chromium } = require('playwright-core')

const web = path.resolve(__dirname, '../../web')
const executablePath = process.env.HESTIA_TEST_CHROME || 'C:/Program Files/Google/Chrome/Application/chrome.exe'
const types = { '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css', '.png': 'image/png' }

for (const width of [1120, 390]) {
  test(`folder and media search at ${width}px`, async t => {
    const browser = await chromium.launch({ executablePath })
    t.after(() => browser.close())
    const page = await browser.newPage({ viewport: { width, height: 844 } })
    page.setDefaultTimeout(15000)
    const requests = []
    let release
    const slow = new Promise(resolve => { release = resolve })
    await page.route('http://hestia.test/**', async route => {
      const { pathname, searchParams } = new URL(route.request().url())
      if (pathname === '/api/search') {
        const { q, actor, page: p, folderPage: f = '1' } = Object.fromEntries(searchParams)
        requests.push([q, p, f])
        if (q === 'slow') await slow
        const items = ['folders', 'empty'].includes(q) ? [] :
          [{ id: 'v', name: q + '-video-' + p, kind: 'video', mtime: 1700000000 }]
        const folders = ['media', 'empty'].includes(q) ? [] :
          [{ id: 'dir', name: q + '-folder-' + f, videoCount: 1, imageCount: 0, mtime: 1700000000 }]
        const json = { items, page: +p, size: 20, total: items.length * 21, actors: [{ name: 'Alice', count: 21 }] }
        if (!actor && q !== 'legacy') json.collections = { folders, page: +f, size: 20, total: folders.length * 22 }
        return route.fulfill({ json })
      }
      if (pathname.startsWith('/api/')) return route.fulfill({ json: { actors: [], folders: [], items: [], total: 0, page: 1, size: 20 } })
      const file = pathname === '/' ? 'index.html' : pathname.slice(1)
      return route.fulfill({ body: await readFile(path.join(web, file)), contentType: types[path.extname(file)] })
    })
    const search = query => page.evaluate(q => { location.hash = '#/search?q=' + q }, query)
    const visible = name => page.getByText(name, { exact: true }).waitFor()
    await page.goto('http://hestia.test/#/search?q=both')
    await visible('both-folder-1')
    await visible('both-video-1')
    await visible('22 个合集')
    await visible('21 个结果')
    assert.deepEqual(await page.locator('.card-title').allTextContents(), ['both-folder-1', 'both-video-1'])
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), width)
    const next = page.locator('.pagination button:last-child')
    await next.first().click()
    await visible('both-folder-2')
    await next.last().click()
    await visible('both-video-2')
    await visible('both-folder-2')
    await page.locator('#languageSelect').selectOption('en')
    await visible('22 collections')
    assert.deepEqual(requests.at(-1), ['both', '2', '2'])
    await page.selectOption('#sortSlot select', 'mtime')
    await visible('both-folder-1')
    await visible('both-video-1')
    await next.first().click()
    await visible('both-folder-2')
    await search('both&actor=Alice')
    await visible('both-video-1')
    assert.deepEqual(requests.at(-1), ['both', '1', '1'])
    assert.equal(await page.locator('#fgrid .card-title').count(), 0)
    await next.last().click()
    await visible('both-video-2')
    await search('folders')
    await visible('folders-folder-1')
    assert.deepEqual(requests.at(-1), ['folders', '1', '1'])
    assert.equal(await page.getByText('No matching results').count(), 0)
    for (const q of ['media', 'legacy']) {
      await search(q)
      await visible(q + '-video-1')
      assert.equal(await page.locator('.card-title').count(), 1)
    }
    await search('empty')
    await visible('No matching results')
    const started = page.waitForRequest(req => req.url().includes('q=slow'))
    await search('slow')
    await started
    await search('fast')
    await visible('fast-folder-1')
    release()
    await page.waitForLoadState('networkidle')
    assert.deepEqual(await page.locator('.card-title').allTextContents(), ['fast-folder-1', 'fast-video-1'])
    await page.click('#clearSearch')
    await page.waitForURL('http://hestia.test/#/')
  })
}
