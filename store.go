package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Item 是一条共享条目。三种形态：
//   - kind=file：只登记本机文件路径，不复制文件内容
//   - kind=text：一条纯文本
//   - kind=link：一个可点击的网址（v1.1.0 新增），标题放 Name，网址放 URL
type Item struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Path      string `json:"path,omitempty"`
	Size      int64  `json:"size"`
	Mime      string `json:"mime,omitempty"`
	Source    string `json:"source"`
	Text      string `json:"text,omitempty"`
	URL       string `json:"url,omitempty"`
	CreatedAt int64  `json:"createdAt"`
	// Pin 是置顶序号：0 表示不置顶，1~10 表示置顶并在前台排第几位。
	// 之所以存「序号」而不是存一个「是否置顶」的布尔值，是因为要支持上移/下移：
	// 交换两条的 Pin 就能换位置，不用再维护一个独立的顺序数组。
	// 老版本数据里没有这个字段，读到 0 就是普通条目。
	Pin int `json:"pin,omitempty"`
	// ClientOS / ClientIP 记录「这条是谁传上来的」，只对 source=client 有意义。
	// 只存粗粒度系统名（如 "Android 6.0.1"、"Windows"）与来源 IP，
	// 不存完整 User-Agent：列表页只需要能区分来源，整串 UA 会让数据文件变得难读。
	// 老版本数据里没有这两个字段，读到空值时管理端不显示对应标签。
	ClientOS string `json:"clientOs,omitempty"`
	ClientIP string `json:"clientIp,omitempty"`
}

// PublicItem 是发给客户端的裁剪版，不暴露本机磁盘路径。
type PublicItem struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	Source    string `json:"source"`
	Text      string `json:"text,omitempty"`
	URL       string `json:"url,omitempty"`
	Pin       int    `json:"pin,omitempty"`
	Exists    bool   `json:"exists"`
	CreatedAt int64  `json:"createdAt"`
}

func (i Item) toPublic() PublicItem {
	exists := true
	if i.Kind == "file" {
		exists = fileExists(i.Path)
	}
	return PublicItem{
		ID:        i.ID,
		Kind:      i.Kind,
		Name:      i.Name,
		Size:      i.Size,
		Source:    i.Source,
		Text:      i.Text,
		URL:       i.URL,
		Pin:       i.Pin,
		Exists:    exists,
		CreatedAt: i.CreatedAt,
	}
}

// Store 是带磁盘持久化的共享列表，读写都由一把互斥锁保护。
type Store struct {
	mu    sync.Mutex
	path  string
	items []Item
}

func NewStore(path string) *Store {
	return &Store{path: path, items: []Item{}}
}

func (s *Store) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(data) == 0 {
		return nil
	}

	var items []Item
	if err := json.Unmarshal(data, &items); err != nil {
		// 文件坏掉时不要静默清空，改名留档后再从空列表开始
		_ = os.Rename(s.path, s.path+".broken-"+time.Now().Format("20060102-150405"))
		return fmt.Errorf("共享列表文件无法解析，已备份为 .broken 文件: %w", err)
	}
	if items != nil {
		s.items = items
	}
	// 老数据（v1.0.x 及更早）里可能缺少 kind 或 pin 这些后加的字段，
	// 读完顺手补齐并落盘一次，之后各处就不用再考虑空值分支。
	kindFixed := s.migrateLocked()
	pinFixed := s.normalizePinsLocked()
	if kindFixed || pinFixed {
		if err := s.save(); err != nil {
			return err
		}
	}
	return nil
}

// migrateLocked 补齐缺失或非法的 Kind。有 Path 的当作文件，否则当作文本。
// 必须在持有锁的情况下调用。
func (s *Store) migrateLocked() bool {
	changed := false
	for i := range s.items {
		switch s.items[i].Kind {
		case "file", "text", "link":
		default:
			if s.items[i].Path != "" {
				s.items[i].Kind = "file"
			} else {
				s.items[i].Kind = "text"
			}
			changed = true
		}
	}
	return changed
}

// normalizePinsLocked 把置顶序号压紧成连续的 1..n，并丢掉超额的部分。
// 手改过 items.json、或两条置顶序号撞车时，展示顺序才不会乱。
// 必须在持有锁的情况下调用。
func (s *Store) normalizePinsLocked() bool {
	type pinnedRef struct {
		idx int
		pin int
	}
	var refs []pinnedRef
	for i := range s.items {
		if s.items[i].Pin > 0 {
			refs = append(refs, pinnedRef{idx: i, pin: s.items[i].Pin})
		}
	}
	if len(refs) == 0 {
		return false
	}
	sort.SliceStable(refs, func(i, j int) bool { return refs[i].pin < refs[j].pin })

	changed := false
	for pos, ref := range refs {
		want := pos + 1
		if want > maxPinned {
			want = 0
		}
		if s.items[ref.idx].Pin != want {
			s.items[ref.idx].Pin = want
			changed = true
		}
	}
	return changed
}

// save 必须在持有锁的情况下调用。
func (s *Store) save() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s.items, "", "  ")
	if err != nil {
		return err
	}

	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// orderedLocked 返回按展示顺序排好的副本：置顶条目按 Pin 升序排在最前，
// 其余保持入库顺序（也就是上传/添加的先后）。
// 用稳定排序且普通条目一律返回 false，所以非置顶部分的相对顺序绝对不会被打乱。
func (s *Store) orderedLocked() []Item {
	out := make([]Item, len(s.items))
	copy(out, s.items)
	sort.SliceStable(out, func(i, j int) bool {
		pi, pj := out[i].Pin, out[j].Pin
		if (pi > 0) != (pj > 0) {
			return pi > 0
		}
		if pi > 0 && pj > 0 {
			return pi < pj
		}
		return false
	})
	return out
}

func (s *Store) List() []Item {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.orderedLocked()
}

func (s *Store) Get(id string) (Item, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, it := range s.items {
		if it.ID == id {
			return it, true
		}
	}
	return Item{}, false
}

// Add 补全 ID 与创建时间后入库，并把入库后的完整条目回传，
// 这样调用方能拿到真实的 ID。
func (s *Store) Add(items ...Item) ([]Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	filled := make([]Item, 0, len(items))
	for _, it := range items {
		if it.ID == "" {
			it.ID = newID()
		}
		if it.CreatedAt == 0 {
			it.CreatedAt = time.Now().Unix()
		}
		filled = append(filled, it)
	}
	s.items = append(s.items, filled...)

	return filled, s.save()
}

func (s *Store) Remove(id string) (Item, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for idx, it := range s.items {
		if it.ID != id {
			continue
		}
		s.items = append(s.items[:idx], s.items[idx+1:]...)
		// 删掉的如果正好是置顶条目，序号会留个空档，顺手压紧
		s.normalizePinsLocked()
		return it, true, s.save()
	}
	return Item{}, false, nil
}

// RemoveByPath 用于避免同一条本机路径被重复登记。
func (s *Store) RemoveByPath(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	kept := s.items[:0]
	for _, it := range s.items {
		if it.Kind == "file" && strings.EqualFold(it.Path, path) {
			continue
		}
		kept = append(kept, it)
	}
	s.items = kept
	s.normalizePinsLocked()
	return s.save()
}

func (s *Store) HasPath(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, it := range s.items {
		if it.Kind == "file" && strings.EqualFold(it.Path, path) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- 置顶

// maxPinned 是置顶条数的上限。10 条刚好铺满老安卓平板的一屏，
// 再多就失去「置顶」的意义了（本项目不提供任意拖动排序）。
const maxPinned = 10

var (
	errItemNotFound = errors.New("条目不存在")
	errPinFull      = fmt.Errorf("置顶最多 %d 条，请先取消一条再置顶", maxPinned)
)

// Pin 调整置顶状态。op 取值：
//   - "pin"   加入置顶，排在现有置顶之后
//   - "unpin" 取消置顶，回到普通列表的上传顺序
//   - "up"    与上一条置顶交换位置
//   - "down"  与下一条置顶交换位置
//
// 每次改完都压紧序号，保证前台拿到的永远是连续的 1..n，中间不会留空。
func (s *Store) Pin(id, op string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := -1
	for i := range s.items {
		if s.items[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errItemNotFound
	}

	// 先把当前置顶条目按序号排出来，上移/下移都是在这一串里换位置
	var pinned []int
	for i := range s.items {
		if s.items[i].Pin > 0 {
			pinned = append(pinned, i)
		}
	}
	sort.SliceStable(pinned, func(i, j int) bool {
		return s.items[pinned[i]].Pin < s.items[pinned[j]].Pin
	})

	switch op {
	case "pin":
		if s.items[idx].Pin > 0 {
			return nil
		}
		if len(pinned) >= maxPinned {
			return errPinFull
		}
		s.items[idx].Pin = s.nextPinLocked()
	case "unpin":
		if s.items[idx].Pin == 0 {
			return nil
		}
		s.items[idx].Pin = 0
	case "up", "down":
		pos := -1
		for i, at := range pinned {
			if at == idx {
				pos = i
				break
			}
		}
		if pos < 0 {
			return nil // 普通条目没有位置可换
		}
		target := pos - 1
		if op == "down" {
			target = pos + 1
		}
		if target < 0 || target >= len(pinned) {
			return nil // 已经在最前/最后，按钮点了也不报错
		}
		a, b := pinned[pos], pinned[target]
		s.items[a].Pin, s.items[b].Pin = s.items[b].Pin, s.items[a].Pin
	default:
		return fmt.Errorf("不支持的置顶操作: %s", op)
	}

	s.normalizePinsLocked()
	return s.save()
}

func (s *Store) nextPinLocked() int {
	max := 0
	for i := range s.items {
		if s.items[i].Pin > max {
			max = s.items[i].Pin
		}
	}
	return max + 1
}

func newID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// sanitizeFilename 处理各端上传时各种奇怪的文件名写法。
// 老安卓浏览器常见两种问题：把整个路径当文件名传、以及把中文做 URL 编码。
func sanitizeFilename(raw string) string {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "upload.bin"
	}

	name = stripPath(name)

	// 老安卓可能发来 percent-encoded 的 UTF-8 文件名
	if strings.Contains(name, "%") {
		if decoded, err := decodePercent(name); err == nil && decoded != name && utf8.ValidString(decoded) {
			name = stripPath(strings.TrimSpace(decoded))
		}
	}

	name = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, name)

	name = strings.Trim(name, " .")
	if name == "" {
		return "upload.bin"
	}
	return truncateName(name, 180)
}

func stripPath(name string) string {
	if idx := strings.LastIndexAny(name, `/\`); idx >= 0 {
		name = name[idx+1:]
	}
	return name
}

func decodePercent(value string) (string, error) {
	var b strings.Builder
	b.Grow(len(value))

	for i := 0; i < len(value); i++ {
		if value[i] != '%' {
			b.WriteByte(value[i])
			continue
		}
		if i+2 >= len(value) {
			return "", fmt.Errorf("bad escape")
		}
		hi, ok1 := hexVal(value[i+1])
		lo, ok2 := hexVal(value[i+2])
		if !ok1 || !ok2 {
			return "", fmt.Errorf("bad escape")
		}
		b.WriteByte(hi<<4 | lo)
		i += 2
	}
	return b.String(), nil
}

func hexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

func truncateName(name string, limit int) string {
	if len(name) <= limit {
		return name
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	keep := limit - len(ext)
	if keep < 1 {
		keep = 1
	}
	for keep > 0 && !utf8.RuneStart(base[keep-1]) {
		keep--
	}
	if keep < 1 {
		keep = 1
	}
	return base[:keep] + ext
}

// uniquePath 在 dir 下为 name 找一个不冲突的落盘路径，重名追加 " (1)" " (2)"。
func uniquePath(dir, name string) string {
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)

	candidate := filepath.Join(dir, name)
	for i := 1; i <= 9999; i++ {
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			return candidate
		}
		candidate = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
	}
	return filepath.Join(dir, fmt.Sprintf("%s-%d%s", base, time.Now().UnixNano(), ext))
}

func textItem(text string) Item {
	trimmed := strings.TrimSpace(text)
	preview := strings.Join(strings.Fields(trimmed), " ")
	if runes := []rune(preview); len(runes) > 40 {
		preview = string(runes[:40]) + "..."
	}

	return Item{
		Kind:      "text",
		Name:      preview,
		Text:      trimmed,
		Size:      int64(len(trimmed)),
		Source:    "client",
		CreatedAt: time.Now().Unix(),
	}
}

// linkItem 构造一条链接条目。标题留空时用「域名/路径」兜底，
// 保证列表里不会出现一条没有名字的链接。
//
// 只放行 http / https：这条链接会原样渲染成 <a href>，
// 如果允许 javascript: 之类的伪协议，管理端就等于给了自己一个 XSS 口子。
func linkItem(title, rawURL string) (Item, error) {
	value := strings.TrimSpace(rawURL)
	if value == "" {
		return Item{}, errors.New("网址不能为空")
	}
	// 用户经常只贴 example.com，补一个默认协议，省一次报错
	if !strings.Contains(value, "://") {
		value = "http://" + value
	}

	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" {
		return Item{}, fmt.Errorf("网址格式不正确: %s", rawURL)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return Item{}, fmt.Errorf("只支持 http / https 链接，当前是 %s", parsed.Scheme)
	}
	value = parsed.String()

	name := strings.TrimSpace(title)
	if name == "" {
		name = parsed.Host
		if path := strings.Trim(parsed.Path, "/"); path != "" {
			name = parsed.Host + "/" + path
		}
	}
	if runes := []rune(name); len(runes) > 120 {
		name = string(runes[:120]) + "..."
	}

	return Item{
		Kind:      "link",
		Name:      name,
		URL:       value,
		Size:      int64(len(value)),
		CreatedAt: time.Now().Unix(),
	}, nil
}
