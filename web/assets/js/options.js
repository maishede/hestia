import { label as l, personal, update } from './collection.js'
import { toast, fmtDur } from './util.js'

export function playerOptions({ root, vid, id, seek, duration, diagnostics, change, subtitles, holding, available }) {
  let prefs = {}
  try { prefs = JSON.parse(localStorage.getItem('hestia.player.v1') || '{}') || {} } catch {}
  if (![480,720,1080].includes(prefs.height)) prefs.height = 0
  if (![0.5,1,1.5,2].includes(prefs.rate)) prefs.rate = 1
  const save = () => localStorage.setItem('hestia.player.v1', JSON.stringify(prefs))
  const button = document.createElement('button')
  button.className = 'pbtn'
  button.id = 'player-options'
  button.textContent = '•••'
  button.title = l('收藏与播放设置','Lists & playback','リストと再生設定')
  root.querySelector('.p-top').append(button)
  const dialog = document.createElement('dialog')
  dialog.className = 'watch-options'
  dialog.innerHTML = `<form method="dialog">
    <header><strong>${button.title}</strong><button class="btn sm" value="close">×</button></header>
    <div class="shelf"></div>
    <label>${l('自动连播','Autoplay next','連続再生')}<input type="checkbox" name="next"></label>
    <label>${l('睡眠定时','Sleep timer','スリープタイマー')}<select name="sleep"><option value="0">—</option>${[15,30,45,60,90].map(n => '<option value="'+n+'">'+n+' min</option>').join('')}</select></label>
    <label>${l('本机清晰度上限','Device resolution cap','解像度上限')}<select name="height"><option value="0">Auto</option>${[480,720,1080].map(n => '<option value="'+n+'">'+n+'p</option>').join('')}</select></label>
    <label>${l('音轨','Audio track','音声')}<select name="audio"><option value="0">1</option></select></label>
    <label>${l('字幕大小','Subtitle size','字幕サイズ')}<select name="size"><option>100%</option><option>125%</option><option>150%</option><option>80%</option></select></label>
    <label>${l('字幕提前 (秒)','Subtitle advance (s)','字幕を早める（秒）')}<input name="advance" type="number" min="-30" max="30" step="0.1" value="0"></label>
    <button class="btn ghost" type="button" id="pip">${l('画中画','Picture in picture','ピクチャーインピクチャー')}</button>
    <output></output></form>`
  root.append(dialog)
  const f = dialog.querySelector('form').elements
  const personalBox = dialog.querySelector('.shelf')
  let timer, previewTimer, infoTimer, loaded = false
  const options = { height: available ? prefs.height || 0 : 0, audio: 0 }
  f.height.disabled = f.audio.disabled = !available
  f.height.value = options.height
  f.next.checked = !!prefs.next
  f.next.onchange = () => { prefs.next = f.next.checked; save() }
  f.height.onchange = f.audio.onchange = () => {
    options.audio = +f.audio.value
    prefs.height = options.height = +f.height.value
    save()
    change()
  }
  function setSize() {
    if (prefs.size) root.style.setProperty('--cue', (parseInt(prefs.size) * 0.04) + 'vmin')
  }
  f.size.value = prefs.size || '100%'
  setSize()
  f.size.onchange = () => { prefs.size = f.size.value; save(); setSize() }
  f.advance.onchange = () => { if (f.advance.checkValidity()) subtitles(+f.advance.value) }
  const alarmKey = 'hestia.sleep'
  function arm() {
    clearTimeout(timer)
    const remaining = +sessionStorage.getItem(alarmKey) - Date.now()
    if (remaining > 0 && !+f.sleep.value) {
      f.sleep.add(new Option('☾ '+Math.ceil(remaining/60000)+' min','active'))
      f.sleep.value = 'active'
    }
    if (remaining > 0) timer = setTimeout(() => {
      sessionStorage.removeItem(alarmKey)
      f.sleep.value = '0'
      vid.pause()
    }, remaining)
  }
  arm()
  f.sleep.onchange = () => {
    f.sleep.querySelector('[value="active"]')?.remove()
    sessionStorage.setItem(alarmKey, Date.now() + +f.sleep.value * 60000)
    arm()
  }
  f.pip.hidden = !document.pictureInPictureEnabled && !vid.webkitSupportsPresentationMode
  f.pip.onclick = async () => {
    try {
      dialog.close()
      if (document.pictureInPictureElement) await document.exitPictureInPicture()
      else if (vid.requestPictureInPicture) await vid.requestPictureInPicture()
      else vid.webkitSetPresentationMode('picture-in-picture')
    } catch (e) { toast(e.message) }
  }
  button.onclick = async () => {
    personalBox.replaceChildren()
    personal(id, personalBox)
    dialog.showModal()
    const refresh = () => {
      const stats = vid.getVideoPlaybackQuality?.()
      const buffered = vid.buffered.length ? Math.max(0, vid.buffered.end(vid.buffered.length-1)-vid.currentTime) : 0
      const left = Math.ceil((+sessionStorage.getItem(alarmKey)-Date.now())/60000)
      dialog.querySelector('output').textContent = [diagnostics(), vid.videoWidth+'×'+vid.videoHeight,
        vid.playbackRate+'×', l('缓冲','Buffer','バッファ')+' '+buffered.toFixed(1)+'s', l('丢帧','Dropped','ドロップ')+' '+(stats?.droppedVideoFrames || 0),
        left > 0 ? '☾ '+left+' min' : ''].filter(Boolean).join(' · ')
    }
    refresh()
    infoTimer = setInterval(refresh, 1000)
    if (!available || loaded) return
    try {
      const response = await fetch('/api/inspect/'+id+'/audio')
      const tracks = await response.json()
      if (!tracks?.length) return
      const previous = f.audio.value
      f.audio.replaceChildren(...tracks.slice(0,128).map((a,i) => new Option([i+1,a.Language,a.Title,a.Codec+' '+a.Channels+'ch'].filter(Boolean).join(' · '), i)))
      f.audio.value = previous
      loaded = true
    } catch {}
  }
  dialog.onclose = () => clearInterval(infoTimer)
  vid.addEventListener('playing', () => update(id, { history: Date.now() }), { once:true })
  vid.addEventListener('loadedmetadata', () => { if (prefs.rate) vid.playbackRate = prefs.rate })
  vid.addEventListener('ratechange', () => {
    if (!holding() && vid.readyState) { prefs.rate = vid.playbackRate; save() }
  })
  const preview = document.createElement('figure')
  preview.className = 'seek-preview'
  preview.hidden = true
  preview.innerHTML = '<img alt=""><figcaption></figcaption>'
  seek.parentElement.append(preview)
  const img = preview.firstChild
  img.onerror = () => { img.hidden = true }
  img.onload = () => { img.hidden = false }
  function hide() { clearTimeout(previewTimer); preview.hidden = true }
  seek.addEventListener('pointermove', e => {
    const rect = seek.getBoundingClientRect()
    const x = Math.max(0, Math.min(rect.width, e.clientX - rect.left))
    const time = x / rect.width * duration()
    if (!Number.isFinite(time)) return
    preview.hidden = false
    preview.style.left = 'clamp(74px, '+x+'px, 100% - 74px)'
    preview.lastChild.textContent = fmtDur(time)
    clearTimeout(previewTimer)
    if (available) previewTimer = setTimeout(() => {
      img.src = '/api/inspect/'+id+'/preview?at='+Math.floor(time/10)*10
    }, 200)
  })
  for (const event of ['pointerleave','pointerup','pointercancel']) seek.addEventListener(event, hide)
  return { options, ended() {
    update(id, { watched:true, later:false })
    return prefs.next
  }, destroy() { clearTimeout(timer); clearInterval(infoTimer); hide(); dialog.close() } }
}
