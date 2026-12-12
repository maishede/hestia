import { language } from './i18n.js'
import { post } from './api.js'
import { toast } from './util.js'
import { mediaCard } from './cards.js'
import { pager } from './pagination.js'

export const label = (zh, en, ja) => ({ 'zh-CN': zh, en, ja })[language]
const modes = {
  root: ['根目录','Root files','直下のファイル'],
  latest: ['最近添加','Recent files','最近の追加'],
  favorite: ['收藏','Favorites','お気に入り'],
  later: ['稍后观看','Watch later','あとで見る'],
  history: ['观看历史','History','視聴履歴'],
  watched: ['已观看','Watched','視聴済み'],
  random: ['随机播放','Shuffle','ランダム再生'],
}
export function shortcuts(active) {
  return '<nav class="shelf">' + Object.entries(modes).map(([key, names]) =>
    `<a class="btn sm ${active === key ? '' : 'ghost'}" href="#/discover?mode=${key}">${label(...names)}</a>`).join('') + '</nav>'
}

const key = 'hestia.collection.v1'
function read() {
  try { return JSON.parse(localStorage.getItem(key)) || {} } catch { return {} }
}
function save(data) {
  try { localStorage.setItem(key, JSON.stringify(data)) }
  catch { toast(label('无法保存到此设备','Cannot save on device','保存できません')) }
}
export function update(id, changes) {
  const data = read()
  data[id] = { ...data[id], ...changes }
  save(data)
}
export function personal(id, box) {
  const data = read()[id] || {}
  for (const name of ['favorite','later','watched']) {
    const el = document.createElement('label')
    el.innerHTML = `<input type="checkbox" ${data[name] ? 'checked' : ''}> ${label(...modes[name])}`
    el.onchange = e => update(id, { [name]: e.target.checked })
    box.append(el)
  }
  const tags = document.createElement('input')
  tags.placeholder = label('标签，用逗号分隔','Tags, comma separated','タグ（カンマ区切り）')
  tags.maxLength = 180
  tags.value = data.tags || ''
  tags.onchange = () => update(id, { tags: tags.value.trim() })
  box.append(tags)
}

export function Discover(app) {
  const params = new URLSearchParams(location.hash.split('?')[1])
  const mode = params.get('mode') || 'latest'
  const opt = (value, ...names) => `<option value="${value}">${label(...names)}</option>`
  app.innerHTML = `<section class="page">${shortcuts(mode)}
  <form class="shelf filters">
    <input name="query" placeholder="${label('文件名或路径','Name or path','名前・パス')}">
    <input name="tag" placeholder="${label('标签','Tag','タグ')}">
    <select name="kind">${opt('','全部类型','All types','すべて')}${opt('video','视频','Videos','動画')}${opt('image','图片','Images','画像')}</select>
    <select name="sort">${opt('','默认排序','Default order','標準順')}${opt('size','大小 ↓','Size ↓','サイズ ↓')}${opt('name','名称','Name','名前')}</select>
    <input name="minMB" type="number" min="0" placeholder="${label('最小 MB','Min MB','最小 MB')}">
    <label><input type="checkbox" name="subtitles"> CC</label>
    <label><input type="checkbox" name="unseen"> ${label('未观看','Unwatched','未視聴')}</label>
    <button class="btn">${label('筛选','Filter','絞り込む')}</button>
    ${mode === 'history' ? `<button type="button" class="btn ghost">${label('清空本机历史','Clear device history','履歴を消去')}</button>` : ''}
  </form>
  <p class="shelf-note"></p><div class="grid"></div></section>`
  const root = app.firstElementChild
  const form = root.querySelector('form')
  const grid = root.querySelector('.grid')
  const note = root.querySelector('p')
  const pages = pager(load, label(...(Object.hasOwn(modes,mode) ? modes[mode] : modes.latest)))
  root.append(pages.nav)
  let seq = 0
  async function load(page) {
    const request = ++seq
    const data = read()
    const all = Object.keys(data)
    const tag = form.elements.tag.value.trim().toLowerCase()
    const ids = tag || ['favorite','later','history','watched'].includes(mode)
      ? all.filter(id => (!tag || data[id].tags?.toLowerCase().includes(tag)) &&
        (!['favorite','later','history','watched'].includes(mode) || data[id][mode]))
        .sort((a,b) => (data[b].history || 0) - (data[a].history || 0)) : undefined
    const exclude = form.elements.unseen.checked ? all.filter(id => data[id].watched) : []
    try {
      const result = await post('/api/catalog', { ...Object.fromEntries(new FormData(form)), page, mode, ids, exclude,
        minMB: +form.elements.minMB.value, subtitles: form.elements.subtitles.checked })
      if (seq !== request || !root.isConnected) return
      if (mode === 'random' && result.items.length) {
        location.replace('#/play/' + result.items[0].id)
        return
      }
      note.textContent = result.total + ' · ' + (mode === 'latest'
        ? (form.elements.sort.value ? label('筛选结果','Results','検索結果') : label('按首次入库时间','By date added','追加日時順'))
        : label('收藏、标签和历史保存在本机','Lists, tags and history are local','リスト・タグ・履歴は端末に保存'))
      grid.innerHTML = result.items.map(m => {
        const item = data[m.id]
        const date = mode === 'history' ? item?.history : mode === 'latest' ? m.added : 0
        const where = [item?.watched && '✓', item?.favorite && '★', item?.tags,
          date && new Date(date).toLocaleDateString(language), m.where].filter(Boolean).join(' · ')
        return mediaCard({ ...m, where })
      }).join('')
      pages.update(page, result.total)
      window.scrollTo(0,0)
    } catch (e) { note.textContent = e.message }
  }
  form.onsubmit = e => { e.preventDefault(); load(1) }
  const clear = form.querySelector('[type=button]')
  if (clear) clear.onclick = () => {
    if (!confirm(clear.textContent + '?')) return
    const data = read()
    for (const item of Object.values(data)) delete item.history
    save(data)
    load(1)
  }
  load(1)
}
