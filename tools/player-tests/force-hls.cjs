// Exercise real HLS regardless of the browser's HEVC support. Keep automatic
// source selection tests separate (source-order.cjs).
module.exports = async function forceHLS(page, id, overrides = {}) {
  const path = '/api/media/' + id
  await page.route(url => url.pathname === path + '/stream', route => route.fulfill({ status: 415 }))
  await page.route(url => url.pathname === path, async route => {
    const response = await route.fetch()
    const meta = await response.json()
    await route.fulfill({ response, json: {
      ...meta, ...overrides, stream: meta.originalStream || meta.stream,
      playback: { ...meta.playback, remuxAvailable: false, compatible: false },
    } })
  })
}
