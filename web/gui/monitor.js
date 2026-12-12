(() => {
  const dialog = $('monitorDialog')
  const report = $('spaceReport')
  const size = bytes => bytes >= 2 ** 30 ? (bytes / 2 ** 30).toFixed(2) + ' GiB' : (bytes / 2 ** 20).toFixed(2) + ' MiB'
  let controller, timer, last
  function showError(err) { if (err.name !== 'AbortError') toast(err.message, true) }
  async function refresh(signal) {
    try {
      const { devices, jobs, load } = await (await guiRequest('monitor', {}, signal)).json()
      if (signal.aborted) return
      const now = performance.now()
      $('loadStats').textContent = 'CPU ' + (load.cpu ?? '…') + '%   ·   ' + t('memoryLoad') + ' ' + (load.memory ?? '…') + '%'
      const rows = Object.entries(devices).map(([ip, bytes]) => {
        const rate = last ? Math.max(0, bytes - (last.devices[ip] ?? bytes)) * 8 / (now-last.time) / 1000 : 0
        return ip + '   ·   ' + rate.toFixed(2) + ' Mbps'
      })
      last = { devices, time: now }
      $('deviceStats').innerText = rows.join('\n') || '—'
      const list = $('sessionStats')
      const ids = Object.keys(jobs)
      if (list.dataset.jobs !== JSON.stringify(jobs)) {
        list.dataset.jobs = JSON.stringify(jobs)
        list.textContent = ids.length ? '' : '—'
        for (const id of ids) {
          const row = document.createElement('div')
          row.textContent = jobs[id] + ' '
          const stop = document.createElement('button')
          stop.className = 'btn border'
          stop.textContent = t('halt')
          stop.onclick = async () => {
            if (confirm(t('halt') + ' · ' + jobs[id] + '?')) await api('jobs/stop', { id }).catch(showError)
          }
          row.append(stop)
          list.append(row)
        }
      }
    } catch (e) { if (!signal.aborted) $('loadStats').textContent = e.message }
    if (!signal.aborted) timer = setTimeout(() => refresh(signal), 2000)
  }
  async function storage(check, signal) {
    if (check) {
      $('duplicates').disabled = true
      report.textContent = t('hashing')
    }
    try {
      const data = await (await guiRequest('storage', { check }, signal)).json()
      $('spaceStats').innerText = Object.entries(data.Libraries).map(([name,n]) => name+'   ·   '+size(n)).join('\n') || '—'
      if (check) {
        const groups = data.Duplicates || []
        report.textContent = [t('duplicatesResult', { n: groups.length, skip: data.Skipped }), ...groups.map(g => g.join('\n'))].join('\n\n')
      }
    } catch (e) { showError(e); if (check) report.textContent = '' }
    finally { if (check) $('duplicates').disabled = false }
  }
  $('btnMonitor').onclick = () => {
    dialog.showModal()
    last = null
    controller = new AbortController()
    refresh(controller.signal)
    storage(false, controller.signal)
  }
  dialog.onclose = () => { clearTimeout(timer); controller?.abort() }
  $('duplicates').onclick = () => storage(true, controller.signal)
  for (const [key, kind] of [['cleanCache','cache'],['cleanCompat','compat']]) {
    $(key).onclick = async () => {
      $(key).disabled = true
      try {
        const scan = await api('cleanup',{ kind })
        if (!dialog.open) return
        const message = t(key) + ' · ' + scan.Count + ' · ' + size(scan.Bytes)
        report.textContent = [message, ...(scan.Files || [])].join('\n')
        if (!scan.Count || !confirm(message + '?\n' + (scan.Files || []).slice(0,6).join('\n'))) return
        const result = await api('cleanup',{ kind, token:scan.Token })
        report.textContent = result.Token === scan.Token
          ? t('removedCount',{ n:result.Removed, failed:result.Failed }) : t('reviewAgain')
      } catch (e) { showError(e) }
      finally { $(key).disabled = false }
    }
  }
})()
