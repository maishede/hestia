// Package index 维护媒体库内存索引：库/文件夹/媒体项、分页排序、搜索与探测缓存。
package index

import (
	"cmp"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"
)

type Kind int

const (
	KindVideo Kind = iota
	KindImage
)

const CardCoverWidth = 480

func (k Kind) String() string {
	if k == KindVideo {
		return "video"
	}
	return "image"
}

type Media struct {
	ID        string
	FolderID  string
	LibraryID string
	RelPath   string
	Name      string
	Ext       string
	Kind      Kind
	Size      int64
	Mtime     time.Time

	// 外挂字幕（同目录同名或同名.语言.srt/ass）
	SubIDs []string

	// 拼音搜索键
	PyFull string
	PyInit string

	// 探测信息（ffprobe 懒加载）
	Probed       bool
	Duration     float64
	VCodec       string
	ACodec       string
	Width        int
	Height       int
	EmbeddedSubs []SubStream

	CardCoverID string // 同名封面图（视频卡片用）
	CoverOf     string // 反向标记：该图片已并入某视频卡片做海报（列表/搜索不再单独显示）
}

// Subtitle 外挂字幕文件（不进浏览网格，仅随视频提供）。
type Subtitle struct {
	ID        string
	FolderID  string
	LibraryID string
	RelPath   string
	Name      string
	Ext       string
	Size      int64
	Mtime     time.Time
}

// SubStream 内嵌字幕轨（ffprobe 探测）。
type SubStream struct {
	Index int    `json:"index"`
	Codec string `json:"codec"`
	Title string `json:"title,omitempty"`
	Lang  string `json:"lang,omitempty"`
}

type Folder struct {
	ID         string
	LibraryID  string
	ParentID   string
	RelPath    string
	Name       string
	PyFull     string
	PyInit     string
	Mtime      time.Time
	CoverID    string
	VideoCount int
	ImageCount int
	SubVideos  int // 含子层视频总数
	SubImages  int // 含子层图片总数
}

// treeEmpty 报告文件夹整棵子树是否既无视频也无图片。
func (f *Folder) treeEmpty() bool { return f.SubVideos == 0 && f.SubImages == 0 }

type LibraryState struct {
	ID       string    `json:"id"`
	Path     string    `json:"path"`
	Label    string    `json:"label"`
	Enabled  bool      `json:"enabled"`
	Scanning bool      `json:"scanning"`
	LastScan time.Time `json:"lastScan"`
	LastErr  string    `json:"lastErr,omitempty"`
	Files    int       `json:"files"`
	Dirs     int       `json:"dirs"`
}

type ProbeInfo struct {
	Size     int64
	Mtime    int64
	Duration float64
	VCodec   string
	ACodec   string
	Width    int
	Height   int
	Subs     []SubStream
}

// NewID 基于库根路径 + 相对路径生成稳定 ID（不泄露物理路径，配置不变则持久稳定）。
func NewID(root, rel string) string {
	h := sha1.Sum([]byte(root + "\x00" + filepath.ToSlash(rel)))
	return base64.RawURLEncoding.EncodeToString(h[:9])
}

type Store struct {
	mu      sync.RWMutex
	dataDir string
	added   map[string]int64

	libs    map[string]*LibraryState
	folders map[string]*Folder
	media   map[string]*Media
	subs    map[string]*Subtitle

	childFolders map[string][]string // parentID -> folder ids（自然序）
	childMedia   map[string][]string // folderID -> media ids（自然序）
	actorVideos  map[string][]string // 主演 -> 视频 ID（自然序）

	probeMu    sync.Mutex
	probeCache map[string]*ProbeInfo
	probeDirty bool
	probeStop  chan struct{}
	probeWG    sync.WaitGroup
	scanMu     sync.Mutex // 串行化扫描和删除
	libraryMu  sync.Mutex // 文件变更期间保持媒体库配置稳定
}

func New(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		dataDir:      dataDir,
		libs:         map[string]*LibraryState{},
		folders:      map[string]*Folder{},
		media:        map[string]*Media{},
		subs:         map[string]*Subtitle{},
		childFolders: map[string][]string{},
		childMedia:   map[string][]string{},
		probeCache:   map[string]*ProbeInfo{},
		probeStop:    make(chan struct{}),
	}
	raw, _ := os.ReadFile(filepath.Join(dataDir, "added.json"))
	_ = json.Unmarshal(raw, &s.added)
	if s.added == nil {
		s.added = map[string]int64{}
	}
	s.loadProbeCache()
	s.probeWG.Add(1)
	go s.probeSaver()
	return s, nil
}

func (s *Store) Close() {
	close(s.probeStop)
	s.probeWG.Wait()
	s.SaveProbeCache()
}

// ---------- 库管理 ----------

func (s *Store) LibID(path string) string { return NewID(path, "") }

// AddLibrary 注册媒体库（不触发扫描）。
func (s *Store) AddLibrary(path, label string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("路径不可访问: %v", err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("不是文件夹: %s", path)
	}
	return s.RegisterLibrary(path, label, true), nil
}

// RegisterLibrary registers configured paths without waiting for disk access.
// The background scan reports paths that cannot be read.
func (s *Store) RegisterLibrary(path, label string, enabled bool) string {
	id := s.LibID(path)
	s.libraryMu.Lock()
	defer s.libraryMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.libs[id]; ok {
		return id
	}
	if label == "" {
		label = filepath.Base(path)
	}
	s.libs[id] = &LibraryState{ID: id, Path: path, Label: label, Enabled: enabled}
	return id
}

func (s *Store) RemoveLibrary(id string) {
	s.libraryMu.Lock()
	defer s.libraryMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.libs, id)
	s.dropLibraryLocked(id)
	s.rebuildLocked()
}

func (s *Store) dropLibraryLocked(libID string) {
	for fid, f := range s.folders {
		if f.LibraryID == libID {
			delete(s.folders, fid)
		}
	}
	for mid, m := range s.media {
		if m.LibraryID == libID {
			delete(s.media, mid)
		}
	}
	for sid, sub := range s.subs {
		if sub.LibraryID == libID {
			delete(s.subs, sid)
		}
	}
}

func (s *Store) SetLibraryEnabled(id string, en bool) {
	s.libraryMu.Lock()
	defer s.libraryMu.Unlock()
	s.mu.Lock()
	if lib, ok := s.libs[id]; ok {
		lib.Enabled = en
		if !en {
			s.dropLibraryLocked(id)
			lib.Files, lib.Dirs = 0, 0
			s.rebuildLocked()
		}
	}
	s.mu.Unlock()
}

func (s *Store) SetLibraryLabel(id, label string) {
	s.mu.Lock()
	if lib, ok := s.libs[id]; ok && label != "" {
		lib.Label = label
	}
	s.mu.Unlock()
}

func (s *Store) Libraries() []LibraryState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]LibraryState, 0, len(s.libs))
	for _, l := range s.libs {
		out = append(out, *l)
	}
	sort.Slice(out, func(i, j int) bool { return NaturalLess(out[i].Label, out[j].Label) })
	return out
}

func (s *Store) GetLibrary(id string) (LibraryState, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if l, ok := s.libs[id]; ok {
		return *l, true
	}
	return LibraryState{}, false
}

// AnyScanning 报告是否有库正在扫描（管理页轮询用）。
func (s *Store) AnyScanning() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, l := range s.libs {
		if l.Scanning {
			return true
		}
	}
	return false
}

func (s *Store) Counts() (folders, media int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.folders), len(s.media)
}

// CoverMediaIDs snapshots the media used by the enabled libraries' cards and
// folders. When an enabled library is still being scanned, ready is false.
func (s *Store) CoverMediaIDs() (ids []string, ready bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, lib := range s.libs {
		if lib.Enabled && lib.Scanning {
			return nil, false
		}
	}

	enabled := func(id string) bool {
		lib := s.libs[id]
		return lib != nil && lib.Enabled
	}
	for id, m := range s.media {
		if enabled(m.LibraryID) && (m.Kind == KindImage || m.CardCoverID == "") {
			ids = append(ids, id)
		}
	}
	// A folder fallback can refer to a video that otherwise has its own poster.
	fallbacks := map[string]bool{}
	for _, f := range s.folders {
		if f.CoverID != "" || f.SubVideos == 0 || !enabled(f.LibraryID) {
			continue
		}
		id, ok := s.firstVideoLocked(f.ID, 0)
		if ok && s.media[id].CardCoverID != "" && !fallbacks[id] {
			ids = append(ids, id)
			fallbacks[id] = true
		}
	}
	return ids, true
}

// ---------- 查询 ----------

var newWithin = 14 * 24 * time.Hour

func isNew(mtime time.Time) bool { return time.Since(mtime) < newWithin }

type FolderSummary struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Cover      string    `json:"cover"`
	VideoCount int       `json:"videoCount"`
	ImageCount int       `json:"imageCount"`
	SubVideos  int       `json:"subVideos"`
	Mtime      time.Time `json:"mtime"`
	IsNew      bool      `json:"isNew,omitempty"`
}

// 有海报时直接请求缩略图，视频封面由服务端抽帧。
func (s *Store) folderSummary(f *Folder) FolderSummary {
	sum := FolderSummary{
		ID: f.ID, Name: f.Name, VideoCount: f.VideoCount, ImageCount: f.ImageCount,
		SubVideos: f.SubVideos, Mtime: f.Mtime, IsNew: isNew(f.Mtime),
	}
	if f.CoverID != "" {
		sum.Cover = cardCoverImage(f.CoverID)
	} else if f.SubVideos > 0 {
		sum.Cover = fmt.Sprintf("/api/folders/%s/cover?w=%d", f.ID, CardCoverWidth)
	}
	return sum
}

func cardCoverImage(id string) string {
	return fmt.Sprintf("/api/media/%s/image?w=%d", id, CardCoverWidth)
}

type FolderPage struct {
	Folders []FolderSummary `json:"folders"`
	Total   int             `json:"total"`
	Page    int             `json:"page"`
	Size    int             `json:"size"`
}

// Roots 返回各库第一层的非空文件夹，按页构造卡片。
func (s *Store) Roots(page, size int, sortKey, order string) FolderPage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.folderPageLocked("", page, size, sortKey, order)
}

func (s *Store) GetFolder(id string) (Folder, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if f, ok := s.folders[id]; ok {
		return *f, true
	}
	return Folder{}, false
}

func (s *Store) GetMedia(id string) (Media, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if m, ok := s.media[id]; ok {
		return *m, true
	}
	return Media{}, false
}

// ResolveMedia 返回媒体文件的绝对路径（ID → 路径映射仅存在于内存，接口不暴露路径）。
func (s *Store) ResolveMedia(id string) (string, Media, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.media[id]
	if !ok {
		return "", Media{}, fmt.Errorf("媒体不存在")
	}
	lib, ok := s.libs[m.LibraryID]
	if !ok {
		return "", Media{}, fmt.Errorf("所属媒体库已移除")
	}
	return filepath.Join(lib.Path, filepath.FromSlash(m.RelPath)), *m, nil
}

// GetSubtitle / ResolveSubtitle 外挂字幕查询。
func (s *Store) GetSubtitle(id string) (Subtitle, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if sub, ok := s.subs[id]; ok {
		return *sub, true
	}
	return Subtitle{}, false
}

func (s *Store) ResolveSubtitle(id string) (string, Subtitle, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sub, ok := s.subs[id]
	if !ok {
		return "", Subtitle{}, fmt.Errorf("字幕不存在")
	}
	lib, ok := s.libs[sub.LibraryID]
	if !ok {
		return "", Subtitle{}, fmt.Errorf("所属媒体库已移除")
	}
	return filepath.Join(lib.Path, filepath.FromSlash(sub.RelPath)), *sub, nil
}

// FirstVideoInTree 返回文件夹（含子层，自然序）中第一个视频，供封面抽帧。
func (s *Store) FirstVideoInTree(folderID string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.firstVideoLocked(folderID, 0)
}

func (s *Store) firstVideoLocked(folderID string, depth int) (string, bool) {
	if depth > 8 {
		return "", false
	}
	if ids, ok := s.childMedia[folderID]; ok {
		for _, id := range ids {
			if m, ok := s.media[id]; ok && m.Kind == KindVideo {
				return id, true
			}
		}
	}
	for _, fid := range s.childFolders[folderID] {
		if id, ok := s.firstVideoLocked(fid, depth+1); ok {
			return id, true
		}
	}
	return "", false
}

// SubtitlesOfMedia 返回视频的外挂字幕列表。
func (s *Store) SubtitlesOfMedia(m *Media) []Subtitle {
	out := make([]Subtitle, 0, len(m.SubIDs))
	s.mu.RLock()
	for _, id := range m.SubIDs {
		if sub, ok := s.subs[id]; ok {
			out = append(out, *sub)
		}
	}
	s.mu.RUnlock()
	return out
}

func (s *Store) ResolveFolder(id string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	f, ok := s.folders[id]
	if !ok {
		return "", fmt.Errorf("文件夹不存在")
	}
	lib, ok := s.libs[f.LibraryID]
	if !ok {
		return "", fmt.Errorf("所属媒体库已移除")
	}
	return filepath.Join(lib.Path, filepath.FromSlash(f.RelPath)), nil
}

type Crumb struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Breadcrumb 返回 文件夹链（首项为库标签，仅名称不含物理路径）。
func (s *Store) Breadcrumb(folderID string) []Crumb {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var chain []Crumb
	cur, ok := s.folders[folderID]
	for ok {
		chain = append(chain, Crumb{ID: cur.ID, Name: cur.Name})
		if cur.ParentID == "" {
			if lib, ok := s.libs[cur.LibraryID]; ok {
				chain = append(chain, Crumb{ID: "", Name: lib.Label})
			}
			break
		}
		cur, ok = s.folders[cur.ParentID]
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain
}

type MediaSummary struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Name      string    `json:"name"`
	Size      int64     `json:"size"`
	Mtime     time.Time `json:"mtime"`
	Duration  float64   `json:"duration,omitempty"`
	CardCover string    `json:"cardCover,omitempty"`
	IsNew     bool      `json:"isNew,omitempty"`
	Subs      int       `json:"subs,omitempty"`
}

func mediaSummary(m *Media) MediaSummary {
	sum := MediaSummary{ID: m.ID, Kind: m.Kind.String(), Name: m.Name, Size: m.Size, Mtime: m.Mtime, IsNew: isNew(m.Mtime), Subs: len(m.SubIDs)}
	switch {
	case m.CardCoverID != "":
		sum.CardCover = cardCoverImage(m.CardCoverID)
	case m.Kind == KindImage:
		// 图片卡片直接用自身做封面
		sum.CardCover = cardCoverImage(m.ID)
	default:
		// 视频没有同名封面图时回退到 ffmpeg 抽帧缩略图（服务端无 ffmpeg 时返回 404，前端显示占位图标）
		// v= 修改时间用于文件更换后失效缓存
		sum.CardCover = "/api/media/" + m.ID + "/thumb?v=" + strconv.FormatInt(m.Mtime.Unix(), 10)
	}
	if m.Kind == KindVideo {
		sum.Duration = m.Duration
	}
	return sum
}

type ChildrenResult struct {
	Breadcrumb   []Crumb         `json:"breadcrumb"`
	Folders      []FolderSummary `json:"folders"`
	FoldersPage  int             `json:"foldersPage"`
	FoldersTotal int             `json:"foldersTotal"`
	CanDelete    bool            `json:"canDelete"`
	Media        MediaPage       `json:"media"`
}

type MediaPage struct {
	Page  int            `json:"page"`
	Size  int            `json:"size"`
	Total int            `json:"total"`
	Items []MediaSummary `json:"items"`
}

func (s *Store) Children(folderID string, folderPage, page, size int, sortKey, order string) (ChildrenResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, ok := s.folders[folderID]; !ok {
		return ChildrenResult{}, fmt.Errorf("文件夹不存在")
	}
	folders := s.folderPageLocked(folderID, folderPage, size, sortKey, order)
	mediaIDs := s.childMedia[folderID]
	visible := make([]string, 0, len(mediaIDs))
	for _, id := range mediaIDs {
		m := s.media[id]
		if m.Kind != KindImage || m.CoverOf == "" {
			visible = append(visible, id)
		}
	}
	return ChildrenResult{
		Breadcrumb: s.breadcrumbLocked(folderID), Folders: folders.Folders, FoldersPage: folders.Page, FoldersTotal: folders.Total,
		Media: s.mediaPageLocked(visible, page, size, sortKey, order),
	}, nil
}

func (s *Store) mediaPageLocked(ids []string, page, size int, sortKey, order string) MediaPage {
	sortKey, order = normSort(sortKey, order)
	if sortKey != "name" {
		ids = slices.Clone(ids)
		slices.SortFunc(ids, func(a, b string) int {
			left, right := s.media[a], s.media[b]
			comparison := cmp.Compare(left.Size, right.Size)
			if sortKey == "mtime" {
				comparison = left.Mtime.Compare(right.Mtime)
			}
			return compareSort(comparison, order, left.Name, right.Name, a, b)
		})
	}
	page, size = normalizePage(page, size)
	start, end := pageBounds(len(ids), page, size)
	reverse := sortKey == "name" && order == "desc"
	if reverse {
		start, end = len(ids)-end, len(ids)-start
	}
	items := make([]MediaSummary, 0, end-start)
	for _, id := range ids[start:end] {
		items = append(items, mediaSummary(s.media[id]))
	}
	if reverse {
		slices.Reverse(items)
	}
	return MediaPage{Page: page, Size: size, Total: len(ids), Items: items}
}

func (s *Store) folderPageLocked(parentID string, page, size int, sortKey, order string) FolderPage {
	ids := s.childFolders[parentID]
	sortKey, order = normSort(sortKey, order)
	if sortKey == "mtime" {
		ids = slices.Clone(ids)
		slices.SortFunc(ids, func(a, b string) int {
			left, right := s.folders[a], s.folders[b]
			return compareSort(left.Mtime.Compare(right.Mtime), order, left.Name, right.Name, a, b)
		})
	} else if order == "desc" {
		ids = slices.Clone(ids)
		slices.Reverse(ids)
	}
	page, size = normalizePage(page, size)
	start, end := pageBounds(len(ids), page, size)
	items := make([]FolderSummary, 0, end-start)
	for _, id := range ids[start:end] {
		items = append(items, s.folderSummary(s.folders[id]))
	}
	return FolderPage{Folders: items, Total: len(ids), Page: page, Size: size}
}

// RecentCard reads cached metadata without probing media or calculating siblings.
func (s *Store) RecentCard(id string) (MediaSummary, string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := s.media[id]
	if m == nil || m.Kind != KindVideo {
		return MediaSummary{}, "", false
	}
	name := ""
	if f := s.folders[m.FolderID]; f != nil {
		name = f.Name
	}
	return mediaSummary(m), name, true
}

func normalizePage(page, size int) (int, int) {
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 100 {
		size = 20
	}
	return page, size
}

func pageBounds(total, page, size int) (int, int) {
	if page-1 > total/size {
		return total, total
	}
	start := (page - 1) * size
	return start, start + min(size, total-start)
}

func (s *Store) breadcrumbLocked(folderID string) []Crumb {
	var chain []Crumb
	cur, ok := s.folders[folderID]
	for ok {
		chain = append(chain, Crumb{ID: cur.ID, Name: cur.Name})
		if cur.ParentID == "" {
			if lib, ok := s.libs[cur.LibraryID]; ok {
				chain = append(chain, Crumb{ID: "", Name: lib.Label})
			}
			break
		}
		cur, ok = s.folders[cur.ParentID]
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain
}

type Sibling struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Siblings 返回同文件夹内同类型媒体的前后项。
func (s *Store) Siblings(mediaID string) (prev, next *Sibling) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.media[mediaID]
	if !ok {
		return nil, nil
	}
	var same []string
	for _, id := range s.childMedia[m.FolderID] {
		if other := s.media[id]; other.Kind == m.Kind && other.LibraryID == m.LibraryID {
			same = append(same, id)
		}
	}
	for i, id := range same {
		if id != mediaID {
			continue
		}
		if i > 0 {
			prev = &Sibling{ID: same[i-1], Name: s.media[same[i-1]].Name}
		}
		if i+1 < len(same) {
			next = &Sibling{ID: same[i+1], Name: s.media[same[i+1]].Name}
		}
		return prev, next
	}
	return nil, nil
}

// ---------- 排序 ----------

func normSort(sortKey, order string) (string, string) {
	switch sortKey {
	case "mtime", "size":
	default:
		sortKey = "name"
	}
	if order != "desc" {
		order = "asc"
	}
	return sortKey, order
}

func compareSort(comparison int, order, nameA, nameB, idA, idB string) int {
	if comparison != 0 {
		if order == "desc" {
			return -comparison
		}
		return comparison
	}
	if comparison := naturalCompare(nameA, nameB); comparison != 0 {
		return comparison
	}
	return cmp.Compare(idA, idB)
}

// ---------- 探测缓存 ----------

func (s *Store) probeKey(libPath, rel string) string {
	return libPath + "\x00" + rel
}

func (s *Store) loadProbeCache() {
	raw, err := os.ReadFile(filepath.Join(s.dataDir, "probe-cache.json"))
	if err != nil {
		return
	}
	var m map[string]*ProbeInfo
	if json.Unmarshal(raw, &m) == nil && m != nil {
		s.probeCache = m
	}
}

func (s *Store) SaveProbeCache() {
	s.probeMu.Lock()
	if !s.probeDirty {
		s.probeMu.Unlock()
		return
	}
	raw, err := json.Marshal(s.probeCache)
	s.probeDirty = false
	s.probeMu.Unlock()
	if err != nil {
		return
	}
	tmp := filepath.Join(s.dataDir, "probe-cache.json.tmp")
	if os.WriteFile(tmp, raw, 0o644) == nil {
		_ = os.Rename(tmp, filepath.Join(s.dataDir, "probe-cache.json"))
	}
}

func (s *Store) probeSaver() {
	defer s.probeWG.Done()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.probeStop:
			return
		case <-t.C:
			s.SaveProbeCache()
		}
	}
}

// LookupProbeCache 命中（size+mtime 校验）则填充探测信息，返回是否命中。
func (s *Store) LookupProbeCache(libPath string, m *Media) bool {
	s.probeMu.Lock()
	p, ok := s.probeCache[s.probeKey(libPath, m.RelPath)]
	s.probeMu.Unlock()
	if !ok || p == nil || p.Size != m.Size || p.Mtime != m.Mtime.Unix() {
		return false
	}
	m.Duration, m.VCodec, m.ACodec = p.Duration, p.VCodec, p.ACodec
	m.Width, m.Height, m.Probed = p.Width, p.Height, true
	if len(p.Subs) > 0 {
		m.EmbeddedSubs = append([]SubStream(nil), p.Subs...)
	}
	return true
}

// SetProbeResult 写入探测结果并更新缓存。
func (s *Store) SetProbeResult(libPath string, m *Media, info *ProbeInfo) {
	m.Duration, m.VCodec, m.ACodec = info.Duration, info.VCodec, info.ACodec
	m.Width, m.Height, m.Probed = info.Width, info.Height, true
	if len(info.Subs) > 0 {
		m.EmbeddedSubs = append([]SubStream(nil), info.Subs...)
	}
	s.mu.Lock()
	if cur, ok := s.media[m.ID]; ok {
		cur.Duration, cur.VCodec, cur.ACodec = info.Duration, info.VCodec, info.ACodec
		cur.Width, cur.Height, cur.Probed = info.Width, info.Height, true
		if len(info.Subs) > 0 {
			cur.EmbeddedSubs = append([]SubStream(nil), info.Subs...)
		}
	}
	s.mu.Unlock()
	s.probeMu.Lock()
	s.probeCache[s.probeKey(libPath, m.RelPath)] = &ProbeInfo{
		Size: m.Size, Mtime: m.Mtime.Unix(),
		Duration: info.Duration, VCodec: info.VCodec, ACodec: info.ACodec,
		Width: info.Width, Height: info.Height, Subs: info.Subs,
	}
	s.probeDirty = true
	s.probeMu.Unlock()
}

// ---------- 内部 ----------

func (s *Store) rebuildLocked() {
	s.childFolders = map[string][]string{}
	s.childMedia = map[string][]string{}
	s.actorVideos = map[string][]string{}
	for id, f := range s.folders {
		if !f.treeEmpty() {
			s.childFolders[f.ParentID] = append(s.childFolders[f.ParentID], id)
		}
	}
	for id, m := range s.media {
		s.childMedia[m.FolderID] = append(s.childMedia[m.FolderID], id)
		if m.Kind == KindVideo {
			if actor := actorFromName(m.Name); actor != "" {
				s.actorVideos[actor] = append(s.actorVideos[actor], id)
			}
		}
	}
	for _, ids := range s.childFolders {
		sortIDsByName(ids, s.foldersIDName)
	}
	for _, ids := range s.childMedia {
		sortIDsByName(ids, s.mediaIDName)
	}
	for _, ids := range s.actorVideos {
		sortIDsByName(ids, s.mediaIDName)
	}
}

type nameGetter func(id string) string

func (s *Store) foldersIDName(id string) string { return s.folders[id].Name }
func (s *Store) mediaIDName(id string) string   { return s.media[id].Name }

func sortIDsByName(ids []string, name nameGetter) {
	slices.SortFunc(ids, func(a, b string) int {
		return compareSort(0, "", name(a), name(b), a, b)
	})
}
