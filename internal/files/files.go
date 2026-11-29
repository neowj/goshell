// Package files 提供本地文件的读取与写回，供内置编辑器使用。
//
// 这里刻意只做"有限信任"的读写：只有经过打开动作（原生对话框选中）的文件
// 才能被写回。编辑器是界面的一部分，不该变成任意路径的写入口——
// 一个前端 bug 或注入就能用它覆盖 ~/.zshrc 之类的文件。
package files

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrConflict 表示磁盘上的文件在打开之后被别人改过。
var ErrConflict = errors.New("文件已被外部修改")

// ErrStale 表示保存请求基于一次旧的打开（代次不匹配）。
var ErrStale = errors.New("这份内容是旧版本，请重新打开文件后再保存")

// MaxSize 是允许编辑的单文件上限。超过这个体量，语法高亮和
// 全量重绘都会明显卡顿，不如直接拒绝并说明原因。
const MaxSize = 8 << 20 // 8 MB

// Doc 是一次读取的结果。
type Doc struct {
	Path    string `json:"path"`
	Name    string `json:"name"`
	Dir     string `json:"dir"`
	Lang    string `json:"lang"`
	Content string `json:"content"`
	// ModTime 是读取时的修改时间（毫秒），写回时用来发现"被外部改过"。
	//
	// 刻意用毫秒而不是纳秒：纳秒时间戳是 1.7e18 量级，超过 JavaScript
	// Number 的 2^53 安全整数范围，JSON 传过去会被截断，于是每次保存
	// 都会因为"时间对不上"被误判成外部修改。
	ModTime int64 `json:"modTime"`
	Size    int64 `json:"size"`
	// DocID 是这一份"打开代次"的凭据。保存时必须带回来，
	// 否则一个停在旧内容上的编辑器会把别人刚写的改动覆盖掉。
	DocID string `json:"docId"`
}

// Service 记住哪些文件被用户打开过，并据此限制写回范围。
type Service struct {
	mu      sync.Mutex
	allowed map[string]bool
	// roots 是通过"打开目录"授权过的根目录。文件树只允许在这些目录里浏览，
	// 否则一个前端 bug 就能把整块磁盘的目录结构列出来。
	roots []string
	// docs 记录每个路径当前的打开代次。保存时比对，防止旧内容覆盖新内容。
	docs map[string]string
	// hist 是版本历史库。为 nil 时（单测里常见）不记录历史，保存行为不变。
	hist *History
}

func NewService() *Service {
	return &Service{allowed: map[string]bool{}, docs: map[string]string{}}
}

// SetHistory 注入历史库。由上层在知道数据目录之后调用。
func (s *Service) SetHistory(h *History) { s.hist = h }

// History 返回历史库（可能为 nil）。
func (s *Service) History() *History { return s.hist }

// Allow 把一个路径标记为可信。
//
// 只应该在"用户通过系统面板明确选了它"之后调用（打开文件对话框）。
// 不需要授权就能读任意路径的话，file.read 就变成了任意文件读取接口——
// 一个 XSS 或者一次误发的 RPC 就能把 ~/.ssh/id_rsa 读出来。
func (s *Service) Allow(path string) {
	path = filepath.Clean(path)
	s.mu.Lock()
	s.allowed[path] = true
	s.mu.Unlock()
}

// authorized 判断路径是否在允许读取的范围内。
func (s *Service) authorized(path string) bool {
	s.mu.Lock()
	ok := s.allowed[path]
	s.mu.Unlock()
	if ok {
		return true
	}
	return s.inRoot(path)
}

// Authorized 是 authorized 的导出版本，供 RPC 层在分发预览、
// 系统打开、Finder 显示之前做同一道边界检查。
// 这些入口不查的话，一次误发的 RPC 就能把任意路径交给预览器或系统应用。
func (s *Service) Authorized(path string) bool {
	return s.authorized(filepath.Clean(path))
}

// Entry 是文件树里的一个节点。
type Entry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"isDir"`
	Size  int64  `json:"size"`
	// Lang 供前端决定点开之后用什么编辑器。
	Lang string `json:"lang,omitempty"`
}

// AddRoot 授权一个目录，并把它记成文件树的根。
func (s *Service) AddRoot(dir string) {
	dir = filepath.Clean(dir)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.roots {
		if r == dir {
			return
		}
	}
	s.roots = append(s.roots, dir)
}

// inRoot 判断路径是否落在某个已授权的根目录之内。
func (s *Service) inRoot(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inRootLocked(path)
}

// inRootLocked 是 inRoot 的无锁版本，供已经持有 s.mu 的调用方使用。
func (s *Service) inRootLocked(path string) bool {
	for _, r := range s.roots {
		if path == r || strings.HasPrefix(path, r+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// List 列出目录下的直接子项：目录在前，各自按名字排序。
// 隐藏文件（以 . 开头）也照常返回，前端的显示/隐藏由折叠状态决定。
func (s *Service) List(dir string) ([]Entry, error) {
	dir = filepath.Clean(dir)
	if !s.inRoot(dir) {
		return nil, errors.New("该目录尚未通过\"打开目录\"授权")
	}

	items, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("读取目录失败：%w", err)
	}

	out := make([]Entry, 0, len(items))
	for _, it := range items {
		info, err := it.Info()
		if err != nil {
			continue
		}
		entry := Entry{
			Name:  it.Name(),
			Path:  filepath.Join(dir, it.Name()),
			IsDir: it.IsDir(),
			Size:  info.Size(),
		}
		if !it.IsDir() {
			entry.Lang = DetectLang(entry.Path)
		}
		out = append(out, entry)
	}

	// 目录优先，然后按名称；和 Finder / VS Code 的习惯一致。
	sortEntries(out)
	return out, nil
}

func sortEntries(items []Entry) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0; j-- {
			a, b := items[j-1], items[j]
			if a.IsDir != b.IsDir {
				if !a.IsDir && b.IsDir {
					items[j-1], items[j] = b, a
					continue
				}
				break
			}
			if strings.ToLower(a.Name) > strings.ToLower(b.Name) {
				items[j-1], items[j] = b, a
				continue
			}
			break
		}
	}
}

// Create 在已授权的目录里新建空文件或子目录。
//
// 只接受单个路径片段作为名字：不允许 "a/b"、"." ".."，否则一个前端 bug
// 就能把文件写到授权目录之外。
func (s *Service) Create(dir, name string, isDir bool) (*Entry, error) {
	dir = filepath.Clean(dir)
	if !s.inRoot(dir) {
		return nil, errors.New("该目录尚未通过\"打开目录\"授权")
	}

	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("名字不能为空")
	}
	if name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return nil, errors.New("名字不能包含路径分隔符")
	}

	target := filepath.Join(dir, name)
	if _, err := os.Stat(target); err == nil {
		return nil, fmt.Errorf("%s 已经存在", name)
	}

	if isDir {
		if err := os.MkdirAll(target, 0o755); err != nil {
			return nil, fmt.Errorf("创建目录失败：%w", err)
		}
	} else {
		f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return nil, fmt.Errorf("创建文件失败：%w", err)
		}
		_ = f.Close()
	}

	st, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	entry := &Entry{
		Name:  name,
		Path:  target,
		IsDir: isDir,
		Size:  st.Size(),
	}
	if !isDir {
		entry.Lang = DetectLang(target)
	}
	return entry, nil
}

// Read 读取一个文件并把它加入可写白名单。
func (s *Service) Read(path string) (*Doc, error) {
	path = filepath.Clean(path)
	if !s.authorized(path) {
		return nil, errors.New("该文件不在已授权的目录内，请先打开它所在的目录")
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("无法打开 %s：%w", filepath.Base(path), err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s 是目录，不是文件", filepath.Base(path))
	}
	if st.Size() > MaxSize {
		return nil, fmt.Errorf("文件 %.1f MB，超过 %d MB 上限，请用终端里的编辑器处理",
			float64(st.Size())/(1<<20), MaxSize>>20)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取失败：%w", err)
	}
	// 二进制文件（含 NUL）不适合放进文本框，静默损坏比报错更糟。
	if strings.IndexByte(string(raw), 0) >= 0 {
		return nil, errors.New("这是二进制文件，内置编辑器只处理文本")
	}

	// 打开即视为一次编辑会话的开始：够久或内容变了才建新基线。
	if s.hist != nil {
		_ = s.hist.Begin(path, raw, false)
	}

	docID := newDocID()
	s.mu.Lock()
	s.allowed[path] = true
	s.docs[path] = docID
	s.mu.Unlock()

	return &Doc{
		Path:    path,
		Name:    filepath.Base(path),
		Dir:     filepath.Dir(path),
		Lang:    DetectLang(path),
		Content: string(raw),
		ModTime: st.ModTime().UnixMilli(),
		Size:    st.Size(),
		DocID:   docID,
	}, nil
}

// Save 把内容写回文件。
//
// expectedModTime 是打开时拿到的修改时间：若磁盘上的文件在那之后变过，
// 说明有别人（另一个终端里的 vim、日志轮转、部署脚本）改过它，
// 这时直接覆盖会悄悄丢掉别人的修改。force 为真才允许覆盖。
func (s *Service) Save(path, content, docID string, expectedModTime int64, force bool) (int64, int64, error) {
	path = filepath.Clean(path)

	s.mu.Lock()
	allowed := s.allowed[path]
	current := s.docs[path]
	s.mu.Unlock()
	if !allowed {
		return 0, 0, errors.New("该文件不是通过编辑器打开的，拒绝写入")
	}
	// 代次不符说明这份内容基于旧版本：可能文件被重新打开过、
	// 也可能编辑器停在很久以前的状态。此时写入会静默覆盖别人的修改。
	if current != "" && docID != current {
		return 0, 0, ErrStale
	}

	if !force {
		if st, err := os.Stat(path); err == nil {
			if st.ModTime().UnixMilli() != expectedModTime {
				return 0, 0, ErrConflict
			}
		}
	}

	// 覆盖之前把旧内容留一份到历史库。失败不阻断保存（见 History.Snapshot）。
	if s.hist != nil {
		if old, err := os.ReadFile(path); err == nil {
			_ = s.hist.OnSave(path, old, false)
		}
	}

	// 同目录临时文件 + rename：写入过程中崩溃也不会留下半个文件。
	tmp, err := os.CreateTemp(filepath.Dir(path), ".goshell-*")
	if err != nil {
		return 0, 0, fmt.Errorf("写入失败：%w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return 0, 0, fmt.Errorf("写入失败：%w", err)
	}
	// 保留原文件权限：配置文件常是 0644 甚至 0600，不能一律按默认值落盘。
	if st, err := os.Stat(path); err == nil {
		_ = tmp.Chmod(st.Mode().Perm())
	}
	if err := tmp.Close(); err != nil {
		return 0, 0, fmt.Errorf("写入失败：%w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return 0, 0, fmt.Errorf("写入失败：%w", err)
	}

	st, err := os.Stat(path)
	if err != nil {
		return 0, 0, nil
	}
	// 有些文件系统把 mtime 截到秒，回读一次拿到真实值再返回。
	return st.ModTime().UnixMilli(), st.Size(), nil
}

// SaveBytes 把二进制内容原子写回（Excel / PDF 编辑用）。
//
// 与 Save 走同一道授权与冲突检查；区别只在于内容是字节而不是文本，
// 也不校验 NUL——xlsx/pdf 本来就是二进制。
func (s *Service) SaveBytes(path string, data []byte, expectedModTime int64, force bool) (int64, int64, error) {
	path = filepath.Clean(path)

	s.mu.Lock()
	allowed := s.allowed[path]
	if !allowed {
		allowed = s.inRootLocked(path)
	}
	s.mu.Unlock()
	if !allowed {
		return 0, 0, errors.New("该文件不在已授权的目录内，拒绝写入")
	}

	if !force {
		if st, err := os.Stat(path); err == nil {
			if st.ModTime().UnixMilli() != expectedModTime {
				return 0, 0, ErrConflict
			}
		}
	}

	if s.hist != nil {
		if old, err := os.ReadFile(path); err == nil {
			// 二进制按会话粒度留档（6 小时），不是每次编辑都存整份。
			_ = s.hist.OnSave(path, old, true)
		}
	}

	if err := writeAtomicBytes(path, data); err != nil {
		return 0, 0, err
	}
	st, err := os.Stat(path)
	if err != nil {
		return 0, 0, nil
	}
	return st.ModTime().UnixMilli(), st.Size(), nil
}

// Restore 把某个历史版本写回文件。
//
// 恢复也算一次修改：先把当前内容快照掉，这样"恢复错了"还能再退回来。
func (s *Service) Restore(path, id string, expectedModTime int64, force bool) ([]byte, error) {
	path = filepath.Clean(path)

	s.mu.Lock()
	allowed := s.allowed[path]
	if !allowed {
		allowed = s.inRootLocked(path)
	}
	s.mu.Unlock()
	if !allowed {
		return nil, errors.New("该文件不在已授权的目录内，拒绝写入")
	}
	if s.hist == nil {
		return nil, errors.New("历史记录不可用")
	}

	data, err := s.hist.Read(path, id)
	if err != nil {
		return nil, fmt.Errorf("读取历史版本失败：%w", err)
	}
	if !force {
		if st, err := os.Stat(path); err == nil && st.ModTime().UnixMilli() != expectedModTime {
			return nil, ErrConflict
		}
	}
	if old, err := os.ReadFile(path); err == nil {
		// 恢复也是明确的状态切换：立即记一版，保证"恢复错了"还能退回来。
		binary := KindOf(path) != "text"
		_ = s.hist.Mark(path, old, binary)
	}
	if err := writeAtomicBytes(path, data); err != nil {
		return nil, err
	}
	return data, nil
}

// writeAtomicBytes 是同目录临时文件 + rename 的二进制版本。
func writeAtomicBytes(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".goshell-*")
	if err != nil {
		return fmt.Errorf("写入失败：%w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入失败：%w", err)
	}
	if st, err := os.Stat(path); err == nil {
		_ = tmp.Chmod(st.Mode().Perm())
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("写入失败：%w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("写入失败：%w", err)
	}
	return nil
}

// DetectLang 按扩展名判断高亮语言。判断不出来就用 plain。
func DetectLang(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".markdown":
		return "markdown"
	case ".yaml", ".yml":
		return "yaml"
	case ".json", ".jsonc":
		return "json"
	case ".toml":
		return "toml"
	case ".ini", ".conf", ".cfg", ".properties", ".env":
		return "ini"
	case ".sh", ".bash", ".zsh":
		return "shell"
	case ".go":
		return "go"
	case ".py":
		return "python"
	case ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx":
		return "javascript"
	case ".html", ".htm", ".xml", ".svg":
		return "markup"
	case ".css", ".scss":
		return "css"
	default:
		return "plain"
	}
}

var docSeq int64

// newDocID 生成一个打开代次标识：时间戳 + 序号，够唯一且可读。
func newDocID() string {
	n := atomic.AddInt64(&docSeq, 1)
	return fmt.Sprintf("%d-%d", time.Now().UnixNano(), n)
}
