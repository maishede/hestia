// 播放器页：手势 + 倍速 + 断点续播 + 转码兜底
import { language, t } from '../i18n.js'
import { api, post } from '../api.js'
import { mountFolderDelete } from '../delete-dialog.js'
import { returnHomeHref, withHome } from '../navigation.js'
import { icon, fmtDur, fmtSize, toast, clamp, esc } from '../util.js'

const isIOS = /iPad|iPhone|iPod/.test(navigator.userAgent) ||
  (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1)

// The bundled xgplayer includes Chinese and English. Add the Japanese labels used by its controls.
const xgJapanese = {
  LANG: 'ja',
  TEXT: {
    PLAY_TIPS: '再生', PAUSE_TIPS: '一時停止', PLAYNEXT_TIPS: '次へ',
    FULLSCREEN_TIPS: '全画面表示', EXITFULLSCREEN_TIPS: '全画面表示を終了',
    CSSFULLSCREEN_TIPS: 'ブラウザー内で全画面表示',
    EXITCSSFULLSCREEN_TIPS: 'ブラウザー内の全画面表示を終了',
    PIP: 'ピクチャーインピクチャー', MINISCREEN: 'ミニプレーヤー',
    MINI_DRAG: '押したままドラッグ', REPLAY: 'もう一度再生',
    TEXTTRACK: '字幕', TEXTTRACK_OFF: 'オフ',
    RELOAD_TIPS: '再読み込み', REFRESH: '更新', REFRESH_TIPS: 'もう一度お試しください',
  },
}

let xgLoader = null
function ensurePlayer() {
  if (window.Player) return Promise.resolve(window.Player)
  if (!xgLoader) xgLoader = new Promise((resolve, reject) => {
    const script = document.createElement('script')
    script.src = '/assets/js/vendor/xgplayer.min.js'
    script.onload = () => window.Player ? resolve(window.Player) : reject(new Error(t('playerFailed')))
    script.onerror = () => reject(new Error(t('playerFailed')))
    document.head.appendChild(script)
  }).catch(error => { xgLoader = null; throw error })
  return xgLoader
}

let hlsLoader = null
function ensureHls() {
  if (window.Hls) return Promise.resolve(window.Hls)
  if (!hlsLoader) hlsLoader = new Promise((resolve, reject) => {
    const script = document.createElement('script')
    script.src = '/assets/js/vendor/hls.min.js'
    script.onload = () => window.Hls ? resolve(window.Hls) : reject(new Error(t('hlsFailed')))
    script.onerror = () => { script.remove(); reject(new Error(t('hlsFailed'))) }
    document.head.appendChild(script)
  }).catch(error => { hlsLoader = null; throw error })
  return hlsLoader
}

function resumeTime(at, position) {
  return Number.isFinite(at) && at > 0 && Number.isFinite(position) && position >= 0 ? at : 0
}

// 先选最近的操作，再由提示逻辑判断时长。同一毫秒内清空优先，其次服务端。
function chooseResume(local, server) {
  const localAt = resumeTime(local?.at, local?.t)
  const serverAt = resumeTime(server?.updatedAt, server?.position)
  const clearedAt = Number.isFinite(server?.clearedAt) ? server.clearedAt : 0
  if (Math.max(localAt, serverAt) <= Math.max(0, clearedAt)) return 0
  return serverAt >= localAt ? server.position : local.t
}

import { playerOptions } from '../options.js'
export async function PlayerView(app, id, isCurrent = () => true) {
  const mediaURL = `/api/media/${id}`
  const attempt = Array.from(crypto.getRandomValues(new Uint8Array(8)), b => b.toString(16).padStart(2, '0')).join('')
  const playbackHeaders = { 'X-Hestia-Playback': attempt }
  app.innerHTML = `<div class="empty-state"><p>${esc(t('videoLoading'))}</p></div>`
  const [meta, XGPlayer] = await Promise.all([
    api(mediaURL, { headers: playbackHeaders }).catch(e => { throw new Error(e.message || t('videoUnavailable')) }),
    ensurePlayer(),
  ])
  if (!isCurrent()) return null
  if (!meta || !meta.stream) throw new Error(t('videoMetadataFailed'))
  const originalURL = new URL(meta.originalStream || meta.stream, location.href)
  originalURL.searchParams.set('attempt', attempt)
  const compatibleURL = meta.playback.compatible ? new URL(meta.stream, location.href) : null
  compatibleURL?.searchParams.set('attempt', attempt)

  // 字幕轨道清单（外挂 + 内嵌文本轨）
  const subExt = (meta.subtitles && meta.subtitles.external) || []
  const subEmb = (meta.subtitles && meta.subtitles.embedded) || []
  const ccTracks = [
    ...subExt.map(s => ({ kind: 'ext', id: s.id, label: s.name, el: null })),
    ...subEmb.map(s => ({ kind: 'emb', index: s.index, label: s.title || s.lang || t('track', { index: s.index }), el: null })),
  ]
  let activeCC = subExt.length ? 0 : -1

  // 设备标识（多设备进度同步）
  let device = localStorage.getItem('hestia.device')
  if (!device) {
    device = (crypto.randomUUID ? crypto.randomUUID() : 'dev-' + Date.now()).slice(0, 24)
    localStorage.setItem('hestia.device', device)
  }

  const root = document.createElement('div')
  root.className = 'player controls-on loading'
  root.innerHTML = `
    <div id="xg-player"></div>
    <div id="gesture"></div>
    <div class="hud" id="hud"><span id="hud-ico"></span><span class="hud-text" id="hud-text"></span><div class="hud-bar" id="hud-bar" style="display:none"><i id="hud-bar-i"></i></div></div>
    <div class="p-top">
      <button class="pbtn" id="btn-back" title="${esc(t('back'))}" aria-label="${esc(t('back'))}">${icon('back', 21)}</button>
      <div class="p-title">${esc(meta.name)}${meta.folderName ? ` <span style="opacity:.55;font-weight:400">· ${esc(meta.folderName)}</span>` : ''}</div>
      <span class="tc-chip" id="tc-chip" hidden>${esc(t('transcode'))}</span>
    </div>
    <div class="p-bottom">
      <div class="progress-row">
        <span class="time" id="t-cur">0:00</span>
        <div class="track" id="track">
          <div class="rail"><div class="buf" id="buf"></div><div class="played" id="played"></div></div>
          <div class="knob" id="knob" style="left:0%"></div>
          <input type="range" id="seek" min="0" max="1000" value="0" step="1" aria-label="${esc(t('progress'))}">
        </div>
        <span class="time" id="t-dur">--:--</span>
      </div>
    </div>
    <div class="sub-menu" id="cc-menu" hidden></div>
    <div class="resume-tip" id="resume-tip" hidden>
      <span id="resume-text"></span>
      <button class="btn-sm" id="resume-go">${esc(t('continuePlaying'))}</button>
      <button class="btn-sm ghost" id="resume-no">${esc(t('startOver'))}</button>
    </div>
    <div class="center-note spinner-note"><div class="spinner"></div><div id="spin-text">${esc(t('loading'))}</div></div>
    <div class="center-note error-note">
      ${icon('x', 40)}
      <div id="err-text">${esc(t('playbackFailed'))}</div>
      <button class="btn" id="err-retry">${esc(t('retryTranscode'))}</button>
    </div>`
  const detail = document.createElement('section')
  detail.className = 'media-detail'
  const home = returnHomeHref()
  const folder = meta.folderId ? withHome(`#/folder/${meta.folderId}`, home) : ''
  const properties = [fmtDur(meta.duration), fmtSize(meta.size)].filter(Boolean).join(' · ')
  detail.innerHTML = `
    <div class="detail-header">
      <a class="btn ghost sm" href="${esc(home)}">${esc(t('backHome'))}</a>
      ${folder ? `<a class="btn ghost sm" href="${esc(folder)}">${esc(t('backFolder'))}</a>` : ''}
      <div class="detail-title">
        <h1>${esc(meta.name)}</h1>
        <p>${esc([meta.folderName, properties].filter(Boolean).join(' · '))}</p>
      </div>
      ${meta.canDelete || meta.deleteCodeRequired ? `<button type="button" class="btn danger sm" id="detail-delete">${esc(t('deleteFolderMedia'))}</button>` : ''}
    </div>`
  detail.appendChild(root)
  app.replaceChildren(detail)

  const $ = s => root.querySelector(s)
  const savedVolume = Number.parseFloat(localStorage.getItem('hestia.volume') ?? '1')
  const canFullscreenPlayer = (document.fullscreenEnabled && typeof root.requestFullscreen === 'function') ||
    (document.webkitFullscreenEnabled && typeof root.webkitRequestFullscreen === 'function')
  let transcodeFullscreen = false
  // A video-only fullscreen surface sees only the HLS segments available so far.
  const useWebFullscreen = () => transcodeFullscreen && !canFullscreenPlayer && !$('video')?.webkitDisplayingFullscreen
  const player = new XGPlayer({
    el: $('#xg-player'), url: originalURL.href, width: '100%', height: '100%',
    videoInit: false, autoplay: false, playsinline: true,
    lang: language.toLowerCase(), i18n: [xgJapanese],
    ignores: ['mobile', 'pc', 'keyboard', 'progress', 'time', 'start', 'loading', 'error', 'replay', 'miniprogress', ...(isIOS ? ['volume'] : [])],
    controls: { autoHide: false, initShow: true },
    playbackRate: { list: [2, 1.5, 1, 0.5], toggleMode: 'click' },
    // Both fullscreen modes need to include Hestia's gesture and progress overlays.
    fullscreenTarget: root,
    fullscreen: { useCssFullscreen: useWebFullscreen, useScreenOrientation: true, lockOrientationType: 'landscape' },
    volume: Number.isFinite(savedVolume) ? clamp(savedVolume, 0, 1) : 1,
  })
  // Hestia owns source switching so xgplayer never overwrites the HLS MediaSource.
  player.handleSource = false
  await player.start()
  if (!isCurrent()) { player.destroy(); detail.remove(); return null }
  const leftGrid = $('xg-left-grid'), rightGrid = $('xg-right-grid')
  if (meta.prev) leftGrid.insertAdjacentHTML('afterbegin', `<button class="pbtn" id="btn-prev" title="${esc(t('previousVideo'))}" aria-label="${esc(t('previousVideo'))}">${icon('back', 17)}</button>`)
  if (meta.next) leftGrid.insertAdjacentHTML('beforeend', `<button class="pbtn" id="btn-next" title="${esc(t('nextVideo'))}" aria-label="${esc(t('nextVideo'))}">${icon('fwd', 17)}</button>`)
  rightGrid.insertAdjacentHTML('beforeend', `<button class="pbtn ${ccTracks.length ? '' : 'hide'}" id="btn-cc" title="${esc(t('subtitles'))}" aria-label="${esc(t('subtitles'))}">${icon('cc', 20)}</button>`)
  const vid = player.media, gesture = $('#gesture'), hud = $('#hud')
  const hudIco = $('#hud-ico'), hudText = $('#hud-text'), hudBar = $('#hud-bar'), hudBarI = $('#hud-bar-i')
  const seek = $('#seek'), playedEl = $('#played'), bufEl = $('#buf'), knob = $('#knob')
  const tCur = $('#t-cur'), tDur = $('#t-dur')
  const chip = $('#tc-chip')
  const spinText = $('#spin-text'), errText = $('#err-text')
  const resumeTip = $('#resume-tip'), resumeText = $('#resume-text')

  let mode = 'direct'          // direct | hls
  let directSource = 'original'
  let remuxPending = null
  let hls = null
  let nativeSource = null
  let session = null
  let hardwarePlaylist = null
  let hardwarePosition = 0
  let forceCPU = false
  let hardwareCheck = null
  let activeEncoder = ''
  let advance = 0
  let offset = 0
  let lpPrevRate = 1
  let brightness = clamp(parseFloat(localStorage.getItem('hestia.brightness') || '1') || 1, 0.2, 1)
  let directStartAt = 0
  let seeking = false
  let resumeState = 'reading'
  let resumeTarget = null
  let resumeTimer
  const resumeRequest = new AbortController()
  let lastSave = 0
  let destroyed = false
  let playbackStopped = false
  let pageHidden = false
  let sourceGeneration = 0
  let pendingHlsSeek = null // 原视频时间与播放意图，不受切源时 video 清零/暂停影响
  let sourceChanging = false
  let playIntent = false
  let hlsSeekTimer = null
  let transcodeWatch = null
  const loggedPlaybackEvents = new Map()

  function reportPlayback(event, code = 0, detail = '') {
    const token = `${event}:${code}:${detail}`
    if (loggedPlaybackEvents.get(token) === sourceGeneration) return
    loggedPlaybackEvents.set(token, sourceGeneration)
    fetch(`${mediaURL}/playback-event?attempt=${attempt}`, {
      method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ event, code, detail, source: sourceGeneration }),
      keepalive: true, priority: 'low',
    }).catch(() => {})
  }

  function clearTranscodeWatch() {
    clearTimeout(transcodeWatch)
    transcodeWatch = null
  }

  // ---------- 基础 ----------
  const totalDur = () => mode === 'direct' && !remuxPending ? (vid.duration || 0) : (meta.duration > 0 ? meta.duration : offset + (vid.duration || 0))
  const curTime = () => remuxPending?.target ?? pendingHlsSeek?.target ?? (mode === 'direct' ? vid.currentTime : offset + vid.currentTime)

  function applyBrightness() { vid.style.filter = `brightness(${brightness})` }
  applyBrightness()

  function tryPlay() {
    const generation = sourceGeneration
    const result = player.play()
    result?.catch(error => {
      if (!destroyed && generation === sourceGeneration && error?.name !== 'AbortError') {
        reportPlayback('play_rejected', 0, error?.name || 'Error')
      }
      showControls()
    })
  }

  function togglePlay() {
    if (remuxPending) {
      remuxPending.shouldPlay = !remuxPending.shouldPlay
      return
    }
    if (pendingHlsSeek) {
      pendingHlsSeek.shouldPlay = !pendingHlsSeek.shouldPlay
      if (!sourceChanging) pendingHlsSeek.shouldPlay ? tryPlay() : vid.pause()
      return
    }
    vid.paused ? tryPlay() : vid.pause()
  }

  // ---------- HUD ----------
  let hudTimer = null
  function showHUD(ico, text, pct) {
    hudIco.innerHTML = icon(ico, 26)
    hudText.textContent = text
    if (pct != null) { hudBar.style.display = ''; hudBarI.style.width = clamp(pct, 0, 100) + '%' }
    else hudBar.style.display = 'none'
    hud.classList.add('show')
    clearTimeout(hudTimer)
  }
  function hideHUD(ms = 500) {
    clearTimeout(hudTimer)
    hudTimer = setTimeout(() => hud.classList.remove('show'), ms)
  }

  // ---------- 控制栏显隐 ----------
  let controlsTimer = null
  function closeSpeedMenu() {
    const speed = player.getPlugin('playbackRate')
    if (speed && speed.isActive) speed.toggle(false)
  }
  function showControls() {
    root.classList.remove('controls-hidden')
    clearTimeout(controlsTimer)
    controlsTimer = setTimeout(() => {
      if (!vid.paused && ccMenu.hidden && resumeTip.hidden) {
        if (root.querySelector('.xg-options-list.active')) showControls()
        else root.classList.add('controls-hidden')
      }
    }, 3000)
  }
  function toggleControls() {
    closeSpeedMenu()
    if (root.classList.contains('controls-hidden')) showControls()
    else { root.classList.add('controls-hidden'); ccMenu.hidden = true }
  }

  // ---------- 播放源 ----------
  function deleteSession(sid) {
    if (sid) fetch(`/api/transcode/${sid}`, { method: 'DELETE', keepalive: true }).catch(() => {})
  }
  function stopSession() {
    nativeSource = null
    hardwarePlaylist = null
    clearTimeout(hardwareCheck)
    hardwareCheck = null
    if (session) {
      const sid = session
      session = null
      deleteSession(sid)
    }
  }
  function destroyHLS() { if (hls) { try { hls.destroy() } catch {} hls = null } }
  function cancelHlsSeek() { clearTimeout(hlsSeekTimer); hlsSeekTimer = null }

  async function startHLS(startAt, shouldPlay = true, recoverMissingSession = true) {
    if (playbackStopped || destroyed) return
    if (!meta.playback.transcodeAvailable) throw new Error(t('ffmpegMissing'))
    transcodeFullscreen = true
    remuxPending = null
    cancelHlsSeek()
    const generation = ++sourceGeneration
    clearTranscodeWatch()
    let stage = 'hls_script'
    transcodeWatch = setTimeout(() => {
      if (generation === sourceGeneration && !destroyed) reportPlayback('transcode_wait', 0, stage)
    }, 15000)
    const target = Math.max(0, startAt || 0)
    const pending = pendingHlsSeek && pendingHlsSeek.target === target
      ? pendingHlsSeek : { target, shouldPlay }
    pendingHlsSeek = pending
    sourceChanging = true
    destroyHLS()
    stopSession()
    if (destroyed) return
    root.classList.remove('error')
    root.classList.add('loading')
    spinText.textContent = t('transcodeStarting')
    chip.hidden = false
    chip.textContent = t('transcoding')
    let r
    let reservedId = null
    let Hls = null
    let useMSE = false
    try {
      // Prepare the playback path before starting the server's transcode.
      // Prefer MSE when Chromium advertises native HLS but cannot demux TS.
      const nativeHls = vid.canPlayType('application/vnd.apple.mpegurl')
      try { Hls = await ensureHls() } catch (error) {
        if (!nativeHls) throw error
      }
      if (destroyed || generation !== sourceGeneration) return
      useMSE = Hls && Hls.isSupported()
      if (!useMSE && !nativeHls) throw new Error(t('hlsUnsupported'))
      stage = 'reserve'
      const reservation = await post(`${mediaURL}/transcode/reserve`, undefined, playbackHeaders)
      reservedId = reservation.sessionId
      if (!reservedId) throw new Error(t('transcodeReservationFailed'))
      if (destroyed || generation !== sourceGeneration) { deleteSession(reservedId); return }
      // Record the ID before starting FFmpeg, so pagehide can cancel either
      // the reservation or the session even when the start response is pending.
      session = reservedId
      stage = 'ffmpeg_start'
      r = await post(`${mediaURL}/transcode`, { start: target, sessionId: reservedId, forceCPU, ...extra.options }, playbackHeaders)
      if (r.sessionId !== reservedId) {
        deleteSession(r.sessionId)
        throw new Error(t('transcodeMismatch'))
      }
    } catch (error) {
      if (session === reservedId) stopSession()
      else deleteSession(reservedId)
      if (destroyed || generation !== sourceGeneration) return
      clearTranscodeWatch()
      reportPlayback('transcode_request_error', error.status || 0, stage)
      sourceChanging = false
      throw error
    }
    if (destroyed || generation !== sourceGeneration) {
      if (session === reservedId) session = null
      deleteSession(reservedId)
      return
    }
    offset = r.start
    mode = 'hls'
    activeEncoder = r.encoder || ''
    if (r.cpuFallback) forceCPU = true
    if (r.encoder && r.encoder !== 'libx264') {
      hardwarePlaylist = r.url
      hardwarePosition = r.start
    }
    stage = useMSE ? 'hls_js_playback' : 'native_hls_playback'
    try {
      if (useMSE) {
        const instance = new Hls({ maxBufferLength: 30 })
        hls = instance
        instance.on(Hls.Events.ERROR, (_, data) => {
          if (hls !== instance || generation !== sourceGeneration) return
          if (data.response?.code === 410 && restartOnCPU()) return
          if (!data.fatal) return
          reportPlayback('hls_error', data.response?.code || 0, data.details || 'unknown')
          const missing = data.type === Hls.ErrorTypes.NETWORK_ERROR && data.response?.code === 404
          if (missing && recoverMissingSession) {
            startHLS(curTime() || 0, playIntent, false).catch(error => showError(error.message))
            return
          }
          instance.stopLoad()
          failTranscode(missing ? t('transcodeEnded') : undefined)
        })
        instance.loadSource(r.url)
        instance.attachMedia(vid)
      } else {
        nativeSource = { url: r.url, generation, recoverMissingSession }
        vid.src = r.url
      }
      // hls.js clears existing text-track cues when attaching media. Recreate
      // the selected track after attachment, using this session's time origin.
      refreshCC(true)
      playIntent = pending.shouldPlay
      pendingHlsSeek = null
      sourceChanging = false
      if (playIntent) tryPlay()
      else { vid.pause(); root.classList.remove('loading') }
    } catch (error) {
      if (destroyed || generation !== sourceGeneration) return
      clearTranscodeWatch()
      reportPlayback('transcode_request_error', error.status || 0, stage)
      sourceChanging = false
      stopSession()
      throw error
    }
  }

  function startDirect(startAt, url = originalURL, kind = 'original', sid = null, shouldPlay = true) {
    transcodeFullscreen = false
    cancelHlsSeek()
    clearTranscodeWatch()
    ++sourceGeneration
    pendingHlsSeek = null
    remuxPending = null
    sourceChanging = false
    destroyHLS()
    stopSession()
    session = sid
    mode = 'direct'
    directSource = kind
    offset = 0
    playIntent = shouldPlay
    directStartAt = Math.max(0, startAt || 0)
    root.classList.remove('error')
    spinText.textContent = t('buffering')
    chip.hidden = true
    refreshCC()
    vid.src = url.href
    if (kind === 'remux' && shouldPlay) {
      const generation = sourceGeneration
      transcodeWatch = setTimeout(() => {
        if (generation !== sourceGeneration || destroyed || pageHidden || playbackStopped || vid.readyState >= HTMLMediaElement.HAVE_FUTURE_DATA) return
        reportPlayback('direct_error', 2, 'remux')
        fallbackAfterRemux(directStartAt || curTime() || 0, playIntent)
      }, 20000)
    }
    if (shouldPlay) tryPlay()
  }

  function fallbackFromOriginal(target, shouldPlay) {
    if (compatibleURL) {
      startDirect(target, compatibleURL, 'compatible', null, shouldPlay)
      return
    }
    startRemux(target, shouldPlay)
  }

  function fallbackAfterRemux(target, shouldPlay) {
    if (!meta.playback.transcodeAvailable) { showError(t('cannotPlayNoFfmpeg')); return }
    toast(t('transcodeFallback'))
    startHLS(target, shouldPlay).catch(error => showError(error.message))
  }

  async function startRemux(target, shouldPlay) {
    if (destroyed || playbackStopped || pageHidden) return
    if (!meta.playback.remuxAvailable) { fallbackAfterRemux(target, shouldPlay); return }
    const generation = ++sourceGeneration
    const pending = { target, shouldPlay }
    remuxPending = pending
    sourceChanging = true
    stopSession()
    vid.pause()
    root.classList.add('loading')
    spinText.textContent = t('remuxStarting')
    let sid = null
    try {
      const reservation = await post(`${mediaURL}/transcode/reserve`, undefined, playbackHeaders)
      sid = reservation.sessionId
      if (!sid) throw new Error(t('transcodeReservationFailed'))
      if (generation !== sourceGeneration) { deleteSession(sid); return }
      session = sid
      const result = await post(`${mediaURL}/remux`, { sessionId: sid }, playbackHeaders)
      if (generation !== sourceGeneration) { deleteSession(sid); return }
      if (result.sessionId !== sid) throw new Error(t('transcodeMismatch'))
      const url = new URL(result.url, location.href)
      url.searchParams.set('attempt', attempt)
      // The prepared file belongs to the source about to be attached.
      session = null
      startDirect(pending.target, url, 'remux', sid, pending.shouldPlay)
    } catch {
      if (session === sid) stopSession()
      else deleteSession(sid)
      if (generation !== sourceGeneration) return
      sourceChanging = false
      remuxPending = null
      fallbackAfterRemux(pending.target, pending.shouldPlay)
    }
  }

  function showError(msg) {
    root.classList.remove('loading')
    root.classList.add('error')
    errText.textContent = msg
  }

  function failTranscode(message = t('transcodeFailed')) {
    clearTranscodeWatch()
    stopSession()
    vid.pause()
    showError(message)
  }

  function restartOnCPU() {
    if (!hardwarePlaylist || forceCPU || pendingHlsSeek || pageHidden || destroyed || playbackStopped) return false
    forceCPU = true
    startHLS(Math.max(curTime() || 0, hardwarePosition), playIntent, false).catch(error => showError(error.message))
    return true
  }

  async function playlistStatus(url) {
    const controller = new AbortController()
    const deadline = setTimeout(() => controller.abort(), 3000)
    try { return (await fetch(url, { method: 'HEAD', cache: 'no-store', signal: controller.signal })).status }
    catch { return 0 }
    finally { clearTimeout(deadline) }
  }

  // Safari's native HLS player can keep retrying a stalled playlist without an error event.
  function checkStalledHardware() {
    if (!hardwarePlaylist || hardwareCheck !== null || pageHidden || destroyed || playbackStopped || pendingHlsSeek) return
    const url = hardwarePlaylist, generation = sourceGeneration
    hardwareCheck = setTimeout(async () => {
      const status = await playlistStatus(url)
      if (generation !== sourceGeneration || hardwarePlaylist !== url) return
      hardwareCheck = null
      if (status === 410 && restartOnCPU()) return
      if (!vid.paused && vid.readyState < HTMLMediaElement.HAVE_FUTURE_DATA) checkStalledHardware()
    }, 2500)
  }

  async function handleNativeHlsError() {
    const source = nativeSource
    nativeSource = null
    const target = curTime() || 0
    const shouldPlay = playIntent
    let status
    if (source.recoverMissingSession || hardwarePlaylist) {
      // Native media errors do not expose the HTTP status of the playlist.
      status = await playlistStatus(source.url)
    }
    if (source.generation !== sourceGeneration || !session) return
    if (status === 410 && restartOnCPU()) return
    if (status === 404 && source.recoverMissingSession) {
      startHLS(target, shouldPlay, false).catch(error => showError(error.message))
      return
    }
    failTranscode()
  }

  // ---------- 进度 ----------
  function updateProgressUI(cur, frac) {
    const f = clamp(frac, 0, 1)
    playedEl.style.width = f * 100 + '%'
    knob.style.left = f * 100 + '%'
    tCur.textContent = fmtDur(cur) || '0:00'
  }

  function seekTo(t) {
    finishResume()
    const total = totalDur()
    t = clamp(t, 0, Math.max(0, total - 0.5))
    if (remuxPending) {
      remuxPending.target = t
      updateProgressUI(t, total ? t / total : 0)
      return
    }
    if (mode === 'direct') {
      vid.currentTime = t
      updateProgressUI(t, total ? t / total : 0)
    } else {
      updateProgressUI(t, total ? t / total : 0)
      const shouldPlay = pendingHlsSeek ? pendingHlsSeek.shouldPlay : !vid.paused
      ++sourceGeneration // 立即使进行中的旧请求失效，不等防抖计时结束
      pendingHlsSeek = { target: t, shouldPlay }
      debouncedHlsSeek(t, shouldPlay)
    }
  }
  function debouncedHlsSeek(t, shouldPlay) {
    cancelHlsSeek()
    hlsSeekTimer = setTimeout(() => {
      hlsSeekTimer = null
      if (!destroyed) startHLS(t, shouldPlay).catch(e => showError(e.message))
    }, 700)
  }

  seek.addEventListener('input', () => {
    finishResume()
    seeking = true
    const total = totalDur()
    const frac = seek.value / 1000
    updateProgressUI(frac * total, frac)
  })
  seek.addEventListener('change', () => {
    seeking = false
    seekTo(seek.value / 1000 * totalDur())
  })

  // ---------- 断点续播 ----------
  const pKey = `hestia.progress.${id}`
  const getSaved = () => { try { return JSON.parse(localStorage.getItem(pKey)) } catch { return null } }
  let clearedAt = meta.progressClearedAt ?? 0
  let lastSnapshot = null
  function saveProgress(useBeacon = false) {
    if (resumeState !== 'decided') return
    const t = curTime()
    if (!Number.isFinite(t) || t < 5 || (vid.ended && !pendingHlsSeek)) return
    // Leaving a paused page is not a new viewing action. Retry unconfirmed
    // snapshots without changing their local timestamp or clear boundary.
    if (lastSnapshot?.t !== t) {
      lastSnapshot = { t, d: totalDur(), at: Date.now(), clearedAt }
      try { localStorage.setItem(pKey, JSON.stringify(lastSnapshot)) } catch {}
    }
    const snapshot = lastSnapshot
    if (snapshot.done) return
    const body = JSON.stringify({ mediaId: id, position: t, duration: snapshot.d, clearedAt: snapshot.clearedAt, device, name: meta.name, folder: meta.folderName })
    if (useBeacon) {
      try {
        if (navigator.sendBeacon('/api/progress', new Blob([body], { type: 'application/json' }))) return
      } catch {}
    }
    // 多设备同步：服务端保存（最后写入优先）
    fetch('/api/progress', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body,
      keepalive: true,
    }).then(async response => {
      if (response.ok) snapshot.done = true
      if (response.status !== 409) return
      const state = await response.json()
      if (!Number.isSafeInteger(state.clearedAt)) return
      snapshot.done = true
      clearedAt = Math.max(clearedAt, state.clearedAt)
      const saved = getSaved()
      if (saved?.clearedAt === snapshot.clearedAt && saved.at === snapshot.at && saved.t === t) {
        localStorage.removeItem(pKey)
      }
    }).catch(() => {})
  }
  // 合并本地与服务端断点（较新者胜）
  async function mergedResume() {
    let sv = null
    const timeout = setTimeout(() => resumeRequest.abort(), 3000)
    try { sv = await api(`/api/progress/${id}`, { signal: resumeRequest.signal }) } catch {}
    finally { clearTimeout(timeout) }
    if (Number.isSafeInteger(sv?.clearedAt)) clearedAt = Math.max(clearedAt, sv.clearedAt)
    let lc = getSaved()
    if (lc && clearedAt > 0 && (lc.clearedAt != null ? lc.clearedAt < clearedAt : clearedAt >= resumeTime(lc.at, lc.t))) {
      try { localStorage.removeItem(pKey) } catch {}
      lc = null
    }
    return chooseResume(lc, sv)
  }
  function hideResume() {
    clearTimeout(resumeTimer)
    resumeTip.hidden = true
  }
  function finishResume() {
    if (resumeState === 'decided') return
    resumeState = 'decided'
    resumeRequest.abort()
    hideResume()
  }
  function maybeResumeTip() {
    if (destroyed || playbackStopped || resumeState === 'decided' || resumeTarget === null) return
    if (pageHidden || document.hidden) { hideResume(); return }
    if (!resumeTip.hidden) return
    if (!(resumeTarget > 30)) { finishResume(); return }
    const total = totalDur()
    if (!Number.isFinite(total) || total <= 0) return
    if (total - resumeTarget <= 30) { finishResume(); return }
    resumeState = 'waiting'
    resumeText.textContent = t('resumeFrom', { time: fmtDur(resumeTarget) })
    resumeTip.hidden = false
    showControls()
    resumeTimer = setTimeout(finishResume, 10000)
  }
  $('#resume-go').addEventListener('click', () => seekTo(resumeTarget))
  $('#resume-no').addEventListener('click', () => seekTo(0))
  document.addEventListener('visibilitychange', maybeResumeTip)
  vid.addEventListener('durationchange', maybeResumeTip)

  // ---------- video 事件 ----------
  vid.addEventListener('loadedmetadata', () => {
    if (mode === 'direct' && directSource === 'original' && meta.playback.repairAudio &&
        (compatibleURL || meta.playback.remuxAvailable) && !sourceChanging && !pageHidden && !destroyed && !playbackStopped) {
      reportPlayback('direct_error', 3, 'original')
      fallbackFromOriginal(directStartAt || curTime() || 0, playIntent)
      return
    }
    tDur.textContent = fmtDur(totalDur()) || '--:--'
    if (mode === 'direct' && directStartAt > 0) {
      vid.currentTime = Math.min(directStartAt, Math.max(0, (vid.duration || 0) - 0.25))
      directStartAt = 0
    }
    maybeResumeTip()
  })
  vid.addEventListener('timeupdate', () => {
    if (hardwarePlaylist && !sourceChanging && Number.isFinite(vid.currentTime)) {
      hardwarePosition = Math.max(hardwarePosition, offset + vid.currentTime)
    }
    if (!seeking) {
      const total = totalDur()
      updateProgressUI(curTime(), total ? curTime() / total : 0)
      seek.value = total ? Math.round(curTime() / total * 1000) : 0
    }
    const n = Date.now()
    if (n - lastSave > 5000) { lastSave = n; saveProgress() }
  })
  vid.addEventListener('progress', () => {
    try {
      if (vid.buffered.length && totalDur() > 0) {
        const end = vid.buffered.end(vid.buffered.length - 1)
        const abs = mode === 'direct' ? end : offset + end
        bufEl.style.width = clamp(abs / totalDur(), 0, 1) * 100 + '%'
      }
    } catch {}
  })
  vid.addEventListener('waiting', () => {
    if (root.classList.contains('error')) return
    checkStalledHardware()
    root.classList.add('loading')
    spinText.textContent = t('buffering')
  })
  vid.addEventListener('playing', () => {
    root.classList.remove('loading', 'error')
    chip.textContent = t('transcode')
    if (!sourceChanging && !pageHidden && !playbackStopped) {
      clearTranscodeWatch()
      reportPlayback('playing', 0, directSource === 'remux' && mode === 'direct' ? 'remux' : mode)
    }
    showControls()
  })
  vid.addEventListener('canplay', () => {
    root.classList.remove('loading')
    if (!sourceChanging && !pageHidden && !playbackStopped) {
      clearTranscodeWatch()
      reportPlayback('media_ready', 0, directSource === 'remux' && mode === 'direct' ? 'remux' : mode)
    }
  })
  vid.addEventListener('play', () => {
    if (!sourceChanging && !pageHidden && !vid.paused) {
      playIntent = true
      if (pendingHlsSeek) pendingHlsSeek.shouldPlay = true
    }
    showControls()
  })
  vid.addEventListener('pause', () => {
    // A failed media request can pause the element while playback is still wanted.
    if (!sourceChanging && !pageHidden && vid.paused && !vid.error && !vid.ended) {
      playIntent = false
      if (pendingHlsSeek) pendingHlsSeek.shouldPlay = false
    }
    showControls()
    if (!playbackStopped) saveProgress()
  })
  vid.addEventListener('ended', async () => {
    if (hardwarePlaylist && totalDur() - curTime() > 4) {
      const generation = sourceGeneration
      const status = await playlistStatus(hardwarePlaylist)
      if (generation !== sourceGeneration) return
      if (status === 410 && restartOnCPU()) return
    }
    finishResume()
    localStorage.removeItem(pKey)
    fetch(`/api/progress/${id}`, { method: 'DELETE', keepalive: true }).catch(() => {})
    if (extra.ended() && meta.next && !destroyed) { $('#btn-next').click(); return }
    if (meta.next) toast(t('finishedNext', { name: meta.next.name }))
  })
  vid.addEventListener('error', () => {
    if (!vid.error || sourceChanging || destroyed || playbackStopped || pageHidden) return
    if (mode === 'hls') {
      // MSE errors are handled by hls.js. Native HLS reports errors here.
      if (nativeSource && !pendingHlsSeek) {
        reportPlayback('native_hls_error', vid.error.code)
        handleNativeHlsError()
      }
      return
    }
    reportPlayback('direct_error', vid.error.code, directSource)
    const target = directStartAt || curTime() || 0
    if (directSource === 'original') fallbackFromOriginal(target, playIntent)
    else if (directSource === 'compatible') startRemux(target, playIntent)
    else fallbackAfterRemux(target, playIntent)
  })

  // ---------- 控件 ----------
  $('#btn-back').addEventListener('click', () => {
    if (history.length > 1) history.back()
    else location.hash = folder || home
  })
  if (meta.prev) $('#btn-prev').addEventListener('click', () => { location.hash = withHome(`#/play/${meta.prev.id}`, home) })
  if (meta.next) $('#btn-next').addEventListener('click', () => { location.hash = withHome(`#/play/${meta.next.id}`, home) })
  function toggleFS() {
    if (useWebFullscreen()) {
      if (player.isCssfullScreen) player.exitCssFullscreen()
      else player.getCssFullscreen()
      return
    }
    if (document.fullscreenElement) document.exitFullscreen().catch(() => {})
    else {
      root.requestFullscreen?.().then(() => {
        screen.orientation?.lock?.('landscape').catch(() => {})
      }).catch(() => {})
    }
  }

  $('#err-retry').addEventListener('click', () => {
    if (playbackStopped) window.location.reload()
    else startHLS(curTime() || 0).catch(e => showError(e.message))
  })
  // 点击字幕菜单以外的任意位置时收起。
  root.addEventListener('click', e => {
    if (!e.target.closest('.xgplayer-playbackrate, .xg-options-list')) closeSpeedMenu()
    if (!ccMenu.hidden && !e.target.closest('#cc-menu, #btn-cc')) {
      ccMenu.hidden = true
      showControls()
    }
  }, true)

  // ---------- 字幕（外挂默认开启；内嵌按需提取） ----------
  const ccMenu = root.querySelector('#cc-menu')
  const btnCC = root.querySelector('#btn-cc')
  function subtitleURL(trk) {
    const base = trk.kind === 'ext' ? `/api/subtitle/${trk.id}` : `/api/media/${id}/embeddedsub/${trk.index}`
    const params = new URLSearchParams()
    if (mode === 'hls' && offset > 0) params.set('offset', offset)
    if (advance) params.set('advance', advance)
    return params.size ? base + '?' + params : base
  }
  function ensureTrackEl(trk) {
    if (trk.el) return trk.el
    const t = document.createElement('track')
    t.kind = 'captions'
    t.label = trk.label
    t.srclang = 'zh'
    t.addEventListener('load', () => {
      // Keep auto-positioned native captions above our custom control bar.
      for (const cue of t.track.cues || []) if (cue.line === 'auto') cue.line = -6
    })
    t.src = subtitleURL(trk)
    vid.appendChild(t)
    trk.el = t
    return t
  }
  function refreshCC(recreate = false) {
    for (const trk of ccTracks) {
      if (!trk.el) continue
      if (recreate) {
        trk.el.remove()
        trk.el = null
        continue
      }
      const url = subtitleURL(trk)
      if (trk.el.getAttribute('src') !== url) {
        trk.el.track.mode = 'disabled'
        trk.el.src = url
      }
    }
    setCC(activeCC)
  }
  function setCC(idx) {
    activeCC = idx
    for (let i = 0; i < vid.textTracks.length; i++) vid.textTracks[i].mode = 'disabled'
    if (idx >= 0) {
      const el = ensureTrackEl(ccTracks[idx])
      if (el.track) el.track.mode = 'showing'
      btnCC.classList.remove('dim')
    } else {
      btnCC.classList.add('dim')
    }
    renderCCMenu()
  }
  function renderCCMenu() {
    if (!ccTracks.length) return
    const items = [`<button data-i="-1" class="${activeCC < 0 ? 'active' : ''}">${esc(t('subtitlesOff'))}</button>`]
      .concat(ccTracks.map((t, i) => `<button data-i="${i}" class="${i === activeCC ? 'active' : ''}">${esc(t.label)}</button>`))
      .join('')
    ccMenu.innerHTML = `<div style="font-size:11px;color:var(--muted);padding:2px 10px 8px">${esc(t('subtitles'))}</div>${items}`
  }
  renderCCMenu()
  if (ccTracks.length) {
    if (activeCC < 0) btnCC.classList.add('dim')
    btnCC.addEventListener('click', e => {
      e.stopPropagation()
      ccMenu.hidden = !ccMenu.hidden
      showControls()
    })
    ccMenu.addEventListener('click', e => {
      const b = e.target.closest('button[data-i]')
      if (!b) return
      setCC(parseInt(b.dataset.i, 10))
      ccMenu.hidden = true
      showControls()
    })
  }

  // 音量（桌面 / 非iOS）
  if (!isIOS) {
    vid.addEventListener('volumechange', () => localStorage.setItem('hestia.volume', String(vid.volume)))
  } else if (!localStorage.getItem('hestia.ioshint')) {
    localStorage.setItem('hestia.ioshint', '1')
    setTimeout(() => toast(t('iosHint'), 4200), 800)
  }

  // ---------- 手势 ----------
  let ptr = null
  let tapInfo = null

  gesture.addEventListener('pointerdown', e => {
    if (e.pointerType === 'mouse' && e.button !== 0) return
    try { gesture.setPointerCapture(e.pointerId) } catch {}
    ptr = {
      id: e.pointerId, x0: e.clientX, y0: e.clientY,
      mode: null, vh: null, moved: false, lp: false,
      startCur: curTime() || 0,
      startVol: vid.volume, startBr: brightness, seekTarget: 0,
      lpTimer: setTimeout(() => {
        if (!ptr || ptr.moved) return
        ptr.lp = true
        lpPrevRate = vid.playbackRate
        vid.playbackRate = 2
        showHUD('play', t('fastForward'), null)
      }, 500),
    }
  })

  gesture.addEventListener('pointermove', e => {
    const g = ptr
    if (!g || e.pointerId !== g.id) return
    const dx = e.clientX - g.x0, dy = e.clientY - g.y0
    const adx = Math.abs(dx), ady = Math.abs(dy)
    if (!g.moved && (adx > 10 || ady > 10)) {
      g.moved = true
      if (!g.lp) clearTimeout(g.lpTimer)
    }
    if (g.lp) return
    if (!g.mode) {
      if (ady > 12 && ady > adx * 1.2) {
        g.mode = e.clientX - root.getBoundingClientRect().left < root.clientWidth / 2 ? 'bright' : (isIOS ? 'vseek' : 'vol')
      } else if (adx > 18 && adx > ady * 1.2) {
        g.mode = 'seek'
        g.vh = 'h'
      }
    }
    if (!g.mode) return
    const H = root.clientHeight
    if (g.mode === 'bright') {
      brightness = clamp(g.startBr - dy / (H * 0.6), 0.2, 1)
      applyBrightness()
      showHUD('sun', Math.round(brightness * 100) + '%', (brightness - 0.2) / 0.8 * 100)
    } else if (g.mode === 'vol') {
      vid.volume = clamp(g.startVol - dy / (H * 0.6), 0, 1)
      vid.muted = false
      showHUD(vid.volume === 0 ? 'volMute' : 'vol', Math.round(vid.volume * 100) + '%', vid.volume * 100)
    } else if (g.mode === 'seek' || g.mode === 'vseek') {
      const d = g.vh === 'h' ? dx * 0.25 : -dy * 0.12
      g.seekTarget = clamp(g.startCur + d, 0, Math.max(0, totalDur() - 0.5))
      const delta = g.seekTarget - g.startCur
      const sign = delta >= 0 ? '+' : ''
      showHUD(delta >= 0 ? 'fwd' : 'back', `${sign}${Math.round(delta)}s → ${fmtDur(g.seekTarget) || '0:00'}`, null)
    }
  })

  function endPointer(e, canceled) {
    const g = ptr
    if (!g || e.pointerId !== g.id) return
    ptr = null
    clearTimeout(g.lpTimer)
    if (g.lp) {
      vid.playbackRate = lpPrevRate
      hideHUD(400)
      return
    }
    if (g.mode === 'seek' || g.mode === 'vseek') {
      if (g.seekTarget) seekTo(g.seekTarget)
      hideHUD(700)
    } else if (g.mode === 'bright') {
      localStorage.setItem('hestia.brightness', String(brightness))
      hideHUD(700)
    } else if (g.mode === 'vol') {
      hideHUD(700)
    } else if (!g.moved && !canceled) {
      if (e.pointerType === 'mouse') {
        togglePlay()
        showControls()
      }
      else handleTap(e.clientX - root.getBoundingClientRect().left)
    }
  }
  gesture.addEventListener('pointerup', e => endPointer(e, false))
  gesture.addEventListener('pointercancel', e => endPointer(e, true))
  gesture.addEventListener('contextmenu', e => e.preventDefault())

  function handleTap(x) {
    const now = performance.now()
    if (tapInfo && now - tapInfo.t < 300 && Math.abs(x - tapInfo.x) < 70) {
      clearTimeout(tapInfo.timer)
      tapInfo = null
      const w = root.clientWidth
      if (x < w / 3) { seekTo(curTime() - 10); showHUD('back', '-10s', null); hideHUD(700) }
      else if (x > w * 2 / 3) { seekTo(curTime() + 10); showHUD('fwd', '+10s', null); hideHUD(700) }
      else togglePlay()
      return
    }
    if (tapInfo) clearTimeout(tapInfo.timer)
    tapInfo = {
      t: now, x,
      timer: setTimeout(() => { toggleControls(); tapInfo = null }, 260),
    }
  }

  // 鼠标移动唤出控制栏
  root.addEventListener('pointermove', e => {
    if (e.pointerType === 'mouse' && e.target.closest('.p-top, .p-bottom, .xgplayer-controls, .sub-menu') === null) showControls()
  })

  // ---------- 键盘 ----------
  const onKey = e => {
    if (playbackStopped || e.target?.closest?.('input, textarea, select, dialog')) return
    switch (e.key) {
      case ' ': case 'k': e.preventDefault(); togglePlay(); break
      case 'ArrowLeft': seekTo(curTime() - 5); break
      case 'ArrowRight': seekTo(curTime() + 5); break
      case 'j': seekTo(curTime() - 10); break
      case 'l': seekTo(curTime() + 10); break
      case 'ArrowUp': if (!isIOS) { vid.volume = clamp(vid.volume + 0.05, 0, 1); showHUD('vol', Math.round(vid.volume * 100) + '%', vid.volume * 100); hideHUD(700) } e.preventDefault(); break
      case 'ArrowDown': if (!isIOS) { vid.volume = clamp(vid.volume - 0.05, 0, 1); showHUD('vol', Math.round(vid.volume * 100) + '%', vid.volume * 100); hideHUD(700) } e.preventDefault(); break
      case 'f': toggleFS(); break
      case 'Escape':
        ccMenu.hidden = true
        closeSpeedMenu()
        if (player.isCssfullScreen) player.exitCssFullscreen()
        break
    }
  }
  document.addEventListener('keydown', onKey)

  // ---------- 生命周期 ----------
  const onPageHide = () => {
    pageHidden = true
    hideResume()
    ++sourceGeneration
    cancelHlsSeek()
    clearTranscodeWatch()
    stopSession()
    if (!playbackStopped) saveProgress(true)
  }
  const onPageShow = e => {
    if (!e.persisted || !pageHidden || destroyed || playbackStopped) return
    pageHidden = false
    maybeResumeTip()
    if (remuxPending) {
      startRemux(remuxPending.target, remuxPending.shouldPlay)
    } else if (mode === 'direct' && directSource === 'remux') {
      startRemux(curTime() || 0, playIntent)
    } else if (mode === 'hls' || sourceChanging) {
      const shouldPlay = pendingHlsSeek ? pendingHlsSeek.shouldPlay : !vid.paused
      startHLS(curTime() || 0, shouldPlay).catch(error => showError(error.message))
    }
  }
  window.addEventListener('pagehide', onPageHide)
  window.addEventListener('pageshow', onPageShow)

  function releasePlayback() {
    if (playbackStopped) return
    playbackStopped = true
    ++sourceGeneration
    cancelHlsSeek()
    clearTranscodeWatch()
    saveProgress()
    resumeRequest.abort()
    hideResume()
    document.removeEventListener('visibilitychange', maybeResumeTip)
    destroyHLS()
    stopSession()
    vid.pause()
    vid.removeAttribute('src')
    vid.load()
  }

  const deleteButton = detail.querySelector('#detail-delete')
  const disposeDelete = deleteButton && mountFolderDelete(detail, deleteButton, meta.folderId, () => {
    releasePlayback()
    root.classList.remove('loading')
    showError(t('playbackStopped'))
    $('#err-retry').textContent = t('reopenVideo')
  }, meta.deleteCodeRequired)

  // ---------- 启动 ----------
  mergedResume().then(target => {
    if (resumeState !== 'reading' || destroyed || playbackStopped) return
    resumeTarget = target
    maybeResumeTip()
  })
  const extra = playerOptions({
    root, vid, id, seek, duration: totalDur, available: meta.playback.transcodeAvailable,
    holding: () => ptr?.lp || sourceChanging,
    diagnostics: () => mode === 'direct' ? directSource : 'HLS ' + activeEncoder,
    subtitles: value => { advance = value; refreshCC(true) },
    change: () => {
      const at = curTime() || 0
      if (extra.options.height || extra.options.audio) startHLS(at, !vid.paused).catch(e => showError(e.message))
      else startDirect(at, originalURL, 'original', null, !vid.paused)
    },
  })
  if (extra.options.height) startHLS(0).catch(() => {
    if (!destroyed && !playbackStopped) {
      extra.options.height = 0
      startDirect(0)
    }
  })
  else startDirect(0)

  return {
    destroy() {
      extra.destroy()
      destroyed = true
      releasePlayback()
      document.removeEventListener('keydown', onKey)
      window.removeEventListener('pagehide', onPageHide)
      window.removeEventListener('pageshow', onPageShow)
      disposeDelete?.()
      player.destroy()
      if (document.fullscreenElement === root) document.exitFullscreen().catch(() => {})
      clearTimeout(controlsTimer)
      clearTimeout(hudTimer)
      clearTimeout(ptr?.lpTimer)
      clearTimeout(tapInfo?.timer)
      detail.remove()
    },
  }
}
