// 搜索页：合集和媒体独立分页
import { t } from '../i18n.js'
import { api } from '../api.js'
import { actorFilterMarkup, bindActorFilter } from '../actor-filter.js'
import { folderCard, mediaCard } from '../cards.js'
import { returnHomeHref, routeQuery, searchHref } from '../navigation.js'
import { pageSize, pager } from '../pagination.js'
import { skeleton, emptyHTML, sortBarEl } from '../util.js'

export function SearchView(app, viewState) {
  const input = document.getElementById('searchInput')
  let home = returnHomeHref()
  let q
  let actor = ''
  let sort = viewState?.sort ?? { key: 'relevance', order: 'desc' }
  let activePage = viewState?.page ?? 1
  let activeFolderPage = viewState?.folderPage ?? 1
  let inputTimer
  let request

  app.innerHTML = `<div class="page">
    <div class="library-layout">
      ${actorFilterMarkup()}
      <div class="library-content">
        <div class="page-head">
          <h2 id="qtitle"></h2>
          <span class="spacer"></span>
          <span id="sortSlot"></span>
        </div>
        <section id="foldersWrap" hidden>
          <h3 class="section-title" id="folderCount"></h3>
          <div id="fgrid" class="grid"></div>
        </section>
        <section>
          <h3 class="section-title" id="mediaTitle" hidden>${t('media')} <span class="count" id="count"></span></h3>
          <div id="grid" class="grid"></div>
        </section>
      </div>
    </div>
  </div>`

  const root = app.firstElementChild
  const $ = sel => root.querySelector(sel)
  const grid = $('#grid')
  const actors = bindActorFilter(root, {
    onSelect: selectActor, allLabel: t('allSearchResults'), alwaysVisible: true, initial: viewState,
  })
  actors.render([], routeQuery().get('actor') || '')
  const folders = $('#fgrid')
  const folderPages = pager(next => load(activePage, next), t('collectionPagination'))
  folders.after(folderPages.nav)
  const pages = pager(next => load(next, activeFolderPage), t('searchPagination'))
  grid.after(pages.nav)

  async function load(page = 1, folderPage = 1) {
    activePage = page
    activeFolderPage = folderPage
    request?.abort()
    const controller = new AbortController()
    request = controller
    $('#qtitle').textContent = t('queryTitle', { query: q })
    $('#foldersWrap').hidden = true
    $('#mediaTitle').hidden = true
    pages.nav.hidden = true
    folders.replaceChildren()
    grid.classList.remove('list-empty')
    const query = new URLSearchParams({ q, page, folderPage, size: pageSize, sort: sort.key, order: sort.order })
    if (actor) query.set('actor', actor)
    grid.innerHTML = skeleton(8, true)
    try {
      const data = await api(`/api/search?${query}`, { signal: controller.signal })
      if (controller.signal.aborted) return
      const collections = data.collections
      const matches = collections?.folders ?? []
      const validPage = data.items.length ? page : Math.max(1, Math.min(page, Math.ceil(data.total / pageSize)))
      const validFolderPage = matches.length ? folderPage :
        Math.max(1, Math.min(folderPage, Math.ceil((collections?.total ?? 0) / pageSize)))
      if (validPage !== page || validFolderPage !== folderPage) return load(validPage, validFolderPage)
      const matchingActors = data.actors ?? []
      actors.render(matchingActors, actor, matchingActors.length ? '' : t('noSearchActors'))
      if (matches.length) {
        $('#folderCount').textContent = t('collectionCount', { count: collections.total })
        folders.innerHTML = matches.map(folder => folderCard(folder, { newTab: true })).join('')
        folderPages.update(collections.page, collections.total, collections.size)
        $('#foldersWrap').hidden = false
      }
      $('#mediaTitle').hidden = !data.items.length
      $('#count').textContent = t('resultCount', { count: data.total })
      const empty = !matches.length && !data.items.length
      grid.classList.toggle('list-empty', empty)
      grid.innerHTML = empty ? emptyHTML(t('noResults'), t('tryKeyword'), 'search')
        : data.items.map(item => mediaCard(item, { newTab: true })).join('')
      pages.update(data.page, data.total, data.size)
    } catch (error) {
      if (controller.signal.aborted) return
      grid.classList.add('list-empty')
      grid.innerHTML = emptyHTML(t('loadFailed'), error.message, 'search')
    }
  }

  $('#sortSlot').appendChild(sortBarEl(sort, [
    { key: 'relevance', label: t('sortRelevance') },
    { key: 'mtime', label: t('sortDate') },
  ], v => { sort = v; load() }))
  function selectActor(name) {
    if (name === actor) return
    clearTimeout(inputTimer)
    location.hash = searchHref(input.value.trim() || q, name, home)
  }

  function onInput() {
    clearTimeout(inputTimer)
    inputTimer = setTimeout(() => {
      const nextQuery = input.value.trim()
      if (!nextQuery) {
        request?.abort()
        input.value = ''
        location.replace(home)
        return
      }
      history.replaceState(null, '', searchHref(nextQuery, actor, home))
      updateRoute()
    }, 350)
  }

  function updateRoute(first = false) {
    clearTimeout(inputTimer)
    home = returnHomeHref()
    const params = routeQuery()
    const nextQuery = (params.get('q') || '').trim()
    const nextActor = params.get('actor') || ''
    if (!nextQuery) {
      input.value = ''
      location.replace(home)
      return
    }
    if (q === nextQuery && actor === nextActor) return
    q = nextQuery
    actor = nextActor
    input.value = first ? viewState?.draft ?? q : q
    actors.select(actor)
    load(first ? activePage : 1, first ? activeFolderPage : 1)
  }

  input.addEventListener('input', onInput)
  updateRoute(true)
  if (q && input.value.trim() !== q) onInput()
  return {
    updateRoute,
    cancelPendingSearch() { clearTimeout(inputTimer) },
    saveViewState() { return { ...actors.saveState(), draft: input.value, sort, page: activePage, folderPage: activeFolderPage } },
    destroy() {
      clearTimeout(inputTimer)
      request?.abort()
      input.removeEventListener('input', onInput)
    },
  }
}
