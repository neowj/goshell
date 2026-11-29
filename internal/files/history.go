// Package files 的版本历史：按"编辑会话"组织，内容按 SHA-256 寻址。
//
// 为什么不是"每次保存存一份"：自动保存每 1.2 秒就可能触发，那样 30 天能积出
// 上万份重复内容，用户真正想回去的单位却是"今天下午改这个文件之前"。
// 所以这里以会话为边界：
//
//	打开文件            → 建一个会话基线（距上一份不足 10 分钟且内容没变则复用）
//	文本连续编辑 15 分钟 → 加一个锚点
//	二进制（xlsx/pdf）   → 6 小时粒度，整份存太贵，一天一两份就够
//	用户点"存个标记"     → 立即加一版
//
// 内容存 blob（文件名即 SHA-256）：A→B→A 来回改只占两份，跨文件也共享。
// 写序固定为"先 blob 后索引"，崩溃最多留下没人引用的 blob，不会出现
// 索引指向不存在内容；裁掉旧版本后再按可达性清理孤立 blob。
package files

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// MaxAge 是历史版本的保留时长。
	MaxAge = 30 * 24 * time.Hour
	// MaxEntries 是全局兜底上限，防止个别大文件把磁盘占满。
	MaxEntries = 2000

	// gcInterval 限制可达性清理的频率。
	gcInterval = 10 * time.Minute
)

// 这几个间隔做成变量而不是常量，单测可以把它们调短来验证会话/锚点逻辑。
var (
	// 文本：打开时距上一版超过这个间隔、或内容变了，就另起一个会话。
	BaselineGapText = 10 * time.Minute
	// 文本：会话内连续编辑每满这个间隔留一个锚点。
	AnchorGapText = 15 * time.Minute
	// 二进制：整份存储很贵，会话与锚点都用小时级粒度。
	BaselineGapBinary = 6 * time.Hour
	AnchorGapBinary   = 6 * time.Hour
)

// Entry 是某个时间点的一份内容快照。
type VersionEntry struct {
	ID   string `json:"id"`
	Time int64  `json:"time"` // Unix 毫秒
	Blob string `json:"blob"` // SHA-256
	Size int64  `json:"size"`
	// Kind: baseline（会话开始）/ anchor（会话内定时）/ mark（用户手动）
	Kind string `json:"kind"`
}

// Session 是一次连续的编辑过程。
type VersionSession struct {
	ID      string         `json:"id"`
	Start   int64          `json:"start"`
	End     int64          `json:"end"`
	Entries []VersionEntry `json:"entries"` // 旧的在前
}

type indexFile struct {
	Path     string           `json:"path"`
	Binary   bool             `json:"binary"`
	Sessions []VersionSession `json:"sessions"` // 新的在前
}

// History 是版本库。
type History struct {
	root   string
	mu     sync.Mutex
	lastGC time.Time
	seq    atomic.Int64
}

// NewHistory 构造版本库。root 通常是数据目录下的 history/。
func NewHistory(root string) *History { return &History{root: root} }

func (h *History) blobsDir() string { return filepath.Join(h.root, "blobs") }
func (h *History) indexDir() string { return filepath.Join(h.root, "index") }

// pathKey 用路径哈希做索引名：不把用户目录结构搬进数据目录。
func pathKey(path string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(path)))
	return hex.EncodeToString(sum[:8])
}

func (h *History) indexPath(path string) string {
	return filepath.Join(h.indexDir(), pathKey(path)+".json")
}

// Begin 在打开文件时调用：内容或时间跨度足够大就另起会话基线。
func (h *History) Begin(path string, data []byte, binary bool) error {
	if len(data) == 0 {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	idx, err := h.loadLocked(path)
	if err != nil {
		return err
	}
	idx.Binary = binary

	now := time.Now()
	gap := BaselineGapText
	if binary {
		gap = BaselineGapBinary
	}
	if last := idx.lastEntry(); last != nil {
		// 同一会话里反复打开、内容也没变：不重复记。
		if last.Blob == hashOf(data) && now.Sub(time.UnixMilli(last.Time)) < gap {
			return nil
		}
	}

	if err := h.startSessionLocked(idx, path, data, now); err != nil {
		return err
	}
	h.pruneLocked(idx)
	if err := h.saveIndexLocked(idx, path); err != nil {
		return err
	}
	h.gcLocked()
	return nil
}

// OnSave 在覆盖磁盘之前调用：会话内够久才留一个锚点。
func (h *History) OnSave(path string, before []byte, binary bool) error {
	if len(before) == 0 {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	idx, err := h.loadLocked(path)
	if err != nil {
		return err
	}
	idx.Binary = binary

	now := time.Now()
	if idx.lastEntry() == nil {
		// 没走过 Begin（例如文件是脚本直接写回的）：补一个会话。
		if err := h.startSessionLocked(idx, path, before, now); err != nil {
			return err
		}
		h.pruneLocked(idx)
		return h.saveIndexLocked(idx, path)
	}

	last := idx.lastEntry()
	// 内容没变：这次保存没有产生新状态。
	if last.Blob == hashOf(before) {
		return nil
	}
	gap := AnchorGapText
	if binary {
		gap = AnchorGapBinary
	}
	if now.Sub(time.UnixMilli(last.Time)) < gap {
		return nil
	}

	blob, err := h.putBlobLocked(before)
	if err != nil {
		return err
	}
	e := VersionEntry{ID: h.newID(), Time: now.UnixMilli(), Blob: blob, Size: int64(len(before)), Kind: "anchor"}
	s := &idx.Sessions[0]
	s.Entries = append(s.Entries, e)
	s.End = e.Time

	h.pruneLocked(idx)
	if err := h.saveIndexLocked(idx, path); err != nil {
		return err
	}
	h.gcLocked()
	return nil
}

// Mark 立即记一版（用户点"存个标记"）。不受节流限制，但内容重复会跳过。
func (h *History) Mark(path string, data []byte, binary bool) error {
	if len(data) == 0 {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	idx, err := h.loadLocked(path)
	if err != nil {
		return err
	}
	idx.Binary = binary

	now := time.Now()
	if last := idx.lastEntry(); last != nil && last.Blob == hashOf(data) {
		return nil
	}
	if idx.lastEntry() == nil {
		if err := h.startSessionLocked(idx, path, data, now); err != nil {
			return err
		}
		h.pruneLocked(idx)
		return h.saveIndexLocked(idx, path)
	}

	blob, err := h.putBlobLocked(data)
	if err != nil {
		return err
	}
	e := VersionEntry{ID: h.newID(), Time: now.UnixMilli(), Blob: blob, Size: int64(len(data)), Kind: "mark"}
	s := &idx.Sessions[0]
	s.Entries = append(s.Entries, e)
	s.End = e.Time

	h.pruneLocked(idx)
	if err := h.saveIndexLocked(idx, path); err != nil {
		return err
	}
	h.gcLocked()
	return nil
}

// List 返回按会话分组的历史，新的会话在前。
func (h *History) List(path string) ([]VersionSession, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	idx, err := h.loadLocked(path)
	if err != nil {
		return nil, false
	}
	return idx.Sessions, idx.Binary
}

// Read 取回某一版内容。
func (h *History) Read(path, entryID string) ([]byte, error) {
	if !validID(entryID) {
		return nil, fmt.Errorf("版本号不合法")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	idx, err := h.loadLocked(path)
	if err != nil {
		return nil, err
	}
	e := idx.findEntry(entryID)
	if e == nil {
		return nil, fmt.Errorf("版本不存在")
	}
	return h.readBlobLocked(e.Blob)
}

// ---------------------------------------------------------------- 内部

func (h *History) startSessionLocked(idx *indexFile, path string, data []byte, now time.Time) error {
	blob, err := h.putBlobLocked(data)
	if err != nil {
		return err
	}
	e := VersionEntry{ID: h.newID(), Time: now.UnixMilli(), Blob: blob, Size: int64(len(data)), Kind: "baseline"}
	s := VersionSession{ID: e.ID, Start: e.Time, End: e.Time, Entries: []VersionEntry{e}}
	idx.Sessions = append([]VersionSession{s}, idx.Sessions...)
	return nil
}

func (idx *indexFile) lastEntry() *VersionEntry {
	if len(idx.Sessions) == 0 {
		return nil
	}
	s := idx.Sessions[0]
	if len(s.Entries) == 0 {
		return nil
	}
	return &s.Entries[len(s.Entries)-1]
}

func (idx *indexFile) findEntry(id string) *VersionEntry {
	for i := range idx.Sessions {
		for j := range idx.Sessions[i].Entries {
			if idx.Sessions[i].Entries[j].ID == id {
				return &idx.Sessions[i].Entries[j]
			}
		}
	}
	return nil
}

func (h *History) newID() string {
	return fmt.Sprintf("%019d-%04d", time.Now().UnixNano(), h.seq.Add(1)%10000)
}

// validID 只接受数字与连字符：版本号来自前端，不能让它拼出路径。
func validID(id string) bool {
	if id == "" || len(id) > 32 {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

func hashOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (h *History) putBlobLocked(data []byte) (string, error) {
	hash := hashOf(data)
	dir := filepath.Join(h.blobsDir(), hash[:2])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	target := filepath.Join(dir, hash)
	if _, err := os.Stat(target); err == nil {
		return hash, nil // 内容已存在，天然去重
	}

	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(name, target); err != nil {
		return "", err
	}
	return hash, nil
}

func (h *History) readBlobLocked(hash string) ([]byte, error) {
	if len(hash) != 64 {
		return nil, fmt.Errorf("内容标识不合法")
	}
	for _, r := range hash {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return nil, fmt.Errorf("内容标识不合法")
		}
	}
	return os.ReadFile(filepath.Join(h.blobsDir(), hash[:2], hash))
}

func (h *History) loadLocked(path string) (*indexFile, error) {
	raw, err := os.ReadFile(h.indexPath(path))
	if err == nil {
		var idx indexFile
		if err := json.Unmarshal(raw, &idx); err == nil {
			return &idx, nil
		}
		// 索引损坏：备份后重建，不拖着坏数据走。
		_ = os.Rename(h.indexPath(path), h.indexPath(path)+".corrupt")
	}

	idx := &indexFile{Path: filepath.Clean(path)}
	h.migrateLegacyLocked(idx)
	return idx, nil
}

// migrateLegacyLocked 把旧版"每文件一目录、时间戳.snap"的历史导进来。
// 只在索引不存在时执行一次；旧目录保留不动，由用户自行清理。
func (h *History) migrateLegacyLocked(idx *indexFile) {
	oldDir := filepath.Join(h.root, pathKey(idx.Path))
	items, err := os.ReadDir(oldDir)
	if err != nil {
		return
	}

	type legacy struct {
		ms   int64
		data []byte
	}
	var all []legacy
	for _, it := range items {
		name := it.Name()
		if !strings.HasSuffix(name, ".snap") {
			continue
		}
		id := strings.TrimSuffix(name, ".snap")
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(oldDir, name))
		if err != nil || len(data) == 0 {
			continue
		}
		if n >= 1e14 {
			n /= 1e6 // 纳秒 ID 转毫秒
		}
		all = append(all, legacy{ms: n, data: data})
	}
	if len(all) == 0 {
		return
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ms < all[j].ms })

	s := VersionSession{ID: h.newID(), Start: all[0].ms, End: all[len(all)-1].ms}
	for _, l := range all {
		blob, err := h.putBlobLocked(l.data)
		if err != nil {
			continue
		}
		s.Entries = append(s.Entries, VersionEntry{
			ID:   fmt.Sprintf("%019d-%04d", l.ms*1e6, h.seq.Add(1)%10000),
			Time: l.ms,
			Blob: blob,
			Size: int64(len(l.data)),
			Kind: "anchor",
		})
	}
	if len(s.Entries) > 0 {
		idx.Sessions = append(idx.Sessions, s)
	}
}

func (h *History) saveIndexLocked(idx *indexFile, path string) error {
	if err := os.MkdirAll(h.indexDir(), 0o700); err != nil {
		return err
	}
	idx.Path = filepath.Clean(path)
	raw, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	target := h.indexPath(path)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

// pruneLocked 裁掉超过 30 天的版本与超出兜底上限的版本。
func (h *History) pruneLocked(idx *indexFile) {
	cutoff := time.Now().Add(-MaxAge).UnixMilli()
	kept := idx.Sessions[:0]
	for _, s := range idx.Sessions {
		entries := s.Entries[:0]
		for _, e := range s.Entries {
			if e.Time >= cutoff {
				entries = append(entries, e)
			}
		}
		if len(entries) == 0 {
			continue
		}
		s.Entries = entries
		s.Start = entries[0].Time
		s.End = entries[len(entries)-1].Time
		kept = append(kept, s)
	}
	idx.Sessions = kept

	// 兜底：从最旧的开始数，超出 MaxEntries 的删掉。
	count := 0
	for i := len(idx.Sessions) - 1; i >= 0; i-- {
		s := &idx.Sessions[i]
		entries := s.Entries[:0]
		for _, e := range s.Entries {
			if count < MaxEntries {
				entries = append(entries, e)
				count++
			}
		}
		s.Entries = entries
	}
	out := idx.Sessions[:0]
	for _, s := range idx.Sessions {
		if len(s.Entries) > 0 {
			// 第二遍裁剪后时间范围可能变了，重算一次供界面显示。
			s.Start = s.Entries[0].Time
			s.End = s.Entries[len(s.Entries)-1].Time
			out = append(out, s)
		}
	}
	idx.Sessions = out
}

// gc 删除没有任何索引引用的 blob。节流执行，避免每次保存都扫全库。
func (h *History) gcLocked() {
	if time.Since(h.lastGC) < gcInterval {
		return
	}
	h.lastGC = time.Now()

	keep := map[string]bool{}
	items, err := os.ReadDir(h.indexDir())
	if err != nil {
		return
	}
	for _, it := range items {
		if !strings.HasSuffix(it.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(h.indexDir(), it.Name()))
		if err != nil {
			continue
		}
		var idx indexFile
		if json.Unmarshal(raw, &idx) != nil {
			continue
		}
		for _, s := range idx.Sessions {
			for _, e := range s.Entries {
				keep[e.Blob] = true
			}
		}
	}

	shards, err := os.ReadDir(h.blobsDir())
	if err != nil {
		return
	}
	for _, sh := range shards {
		if !sh.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(h.blobsDir(), sh.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			if keep[f.Name()] {
				continue
			}
			info, err := f.Info()
			// 1 小时内的新 blob 可能是别的请求正在写，先不动。
			if err != nil || time.Since(info.ModTime()) < time.Hour {
				continue
			}
			_ = os.Remove(filepath.Join(h.blobsDir(), sh.Name(), f.Name()))
		}
	}
}
