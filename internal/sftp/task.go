// Package sftp 提供基于既有 SSH 连接池的专业级文件传输。
//
// 设计要点（对应需求规格）：
//   - 2TB 级支持：所有尺寸与偏移一律 int64（SFTP 协议本身 64 位），
//     分块位图只占 2TB/8MB=262144 位 ≈ 32KB，逐块记账零压力。
//   - 分段传输：按分块（默认 8MB，可配 4/8/16/32MB）切分；每任务默认
//     4 个（最大 8）并发 worker，**每个 worker 独立开一条 sftp 子系统
//     channel**（不用同一个 channel 并发读写），块内再由库按 32KB 包流水线。
//   - 断点续传：逐分块位图持久化到数据目录 transfers.json（0600），
//     应用重启后恢复为 paused；密码不落盘，继续任务时凭据由前端从
//     当前 SSH 会话内存里带来。
//   - 失败不破坏原始文件：上传写远端 .goshell-part 临时文件、下载写本地
//     .goshell-part，全部分块完成 + 大小/SHA-256 校验通过后才原子提交。
//   - 校验失败 → 重置该任务位图（重试即重传），临时文件保留到删除任务时清理。
package sftp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// 状态与策略常量。
const (
	StateQueued   = "queued"
	StateRunning  = "running"
	StateVerify   = "verifying"
	StatePaused   = "paused"
	StateDone     = "done"
	StateError    = "error"
	StateCanceled = "canceled"

	ConflictOverwrite = "overwrite"
	ConflictSkip      = "skip"
	ConflictRename    = "rename"

	KindUpload   = "upload"
	KindDownload = "download"

	// PartSuffix 是两侧临时文件的后缀（上传在远端、下载在本地）。
	PartSuffix = ".goshell-part"

	// stallWindow 多久没有进展就认为"停住了"，速度显示 0。
	//
	// 必须比"一个分块传完的时间"长得多：进度只在整块完成时跳一次，
	// 8MB 的块在 1MB/s 的链路上就是 8 秒，取 5 秒会把正常传输误报成停住。
	// 30 秒只在"真的没动静"时才触发，此时进度条本身也已经不动了。
	stallWindow = 30 * time.Second

	// speedMinWindow 是发布速度前要求的最短测量时长。
	//
	// 前 1 秒不发：那时基线刚建立、分母太小，一个分块落地就能算出
	// 几十 MB/s 的假峰值（真机实测 1MB/s 的链路显示过 72MB/s）。
	speedMinWindow = time.Second
)

// 默认分块 8MB，可选 4/8/16/32MB。
const (
	DefaultChunkSize int64 = 8 << 20
	MinChunkSize     int64 = 4 << 20
	MaxChunkSize     int64 = 32 << 20

	DefaultWorkers = 4
	MaxWorkers     = 8

	MaxRunningTasks = 2

	// MaxTransferSize 是业务层上限（2TB），挡手滑；协议层远大于此。
	MaxTransferSize int64 = 2 << 40

	chunkRetryLimit = 3
	verifyBufSize   = 1 << 20 // 校验阶段的 1MB 流式缓冲
)

// 明确错误：给用户下一步能执行的提示，而不是裸 errno。
var (
	errCtxCanceled = errors.New("已取消")
	errNoSpace     = errors.New("no space left on device")
	errPermission  = errors.New("permission denied")
)

// ---------------------------------------------------------------- 文件账本

// fileState 是任务内单个文件的持久化账本。
type fileState struct {
	Rel     string `json:"rel"`    // 相对路径（目录传输时保持结构；单文件为文件名）
	Local   string `json:"local"`  // 本地路径（下载时为 .goshell-part 临时文件）
	Remote  string `json:"remote"` // 远端路径（上传时为 .goshell-part 临时文件）
	Final   string `json:"final"`  // 提交后的正式路径
	Size    int64  `json:"size"`
	Chunks  string `json:"chunks"`            // base64 位图：第 i 位=1 表示第 i 块已完成
	Skipped bool   `json:"skipped,omitempty"` // 冲突策略=跳过：标记完成不传输
}

// taskPersist 是落盘记录。**不含任何凭据**（密码/口令不落盘是硬规则）。
type taskPersist struct {
	Version   int         `json:"version"`
	ID        string      `json:"id"`
	Kind      string      `json:"kind"`
	State     string      `json:"state"`
	Error     string      `json:"error,omitempty"`
	Host      string      `json:"host"`
	Port      int         `json:"port"`
	User      string      `json:"user"`
	Local     string      `json:"local"`
	Remote    string      `json:"remote"`
	Conflict  string      `json:"conflict"`
	Verify    bool        `json:"verify"`
	ChunkSize int64       `json:"chunkSize"`
	Workers   int         `json:"workers"`
	Total     int64       `json:"total"`
	Done      int64       `json:"done"`
	Files     []fileState `json:"files"`
	CreatedAt time.Time   `json:"createdAt"`
	Degraded  bool        `json:"degraded,omitempty"`
}

// ---------------------------------------------------------------- 位图

type bitmap struct {
	b []byte
	n int64
}

func newBitmap(nChunks int64) *bitmap {
	if nChunks <= 0 {
		nChunks = 1
	}
	return &bitmap{b: make([]byte, (nChunks+7)/8), n: nChunks}
}

func decodeBitmap(s string, nChunks int64) *bitmap {
	if nChunks <= 0 {
		nChunks = 1
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil || int64(len(raw))*8 < nChunks {
		return newBitmap(nChunks)
	}
	return &bitmap{b: raw, n: nChunks}
}

func (bm *bitmap) encode() string { return base64.StdEncoding.EncodeToString(bm.b) }

func (bm *bitmap) done(i int64) bool {
	if i < 0 || i >= bm.n {
		return false
	}
	return bm.b[i/8]&(1<<(uint(i)%8)) != 0
}

func (bm *bitmap) mark(i int64) {
	if i < 0 || i >= bm.n {
		return
	}
	bm.b[i/8] |= 1 << (uint(i) % 8)
}

func (bm *bitmap) count() int64 {
	var c int64
	for _, x := range bm.b {
		for x != 0 {
			c += int64(x & 1)
			x >>= 1
		}
	}
	return c
}

// ---------------------------------------------------------------- 运行时任务

// fileRT 是账本 + 运行位图。mu 保护位图的读写：
// worker goroutine 在标"完成"，持久化 goroutine 在做 base64 编码，
// 两边并发，必须互斥。
type fileRT struct {
	st      fileState
	bm      *bitmap
	nChunks int64
	skipped bool
	mu      sync.Mutex
}

func (f *fileRT) markChunk(i int64) {
	f.mu.Lock()
	f.bm.mark(i)
	f.mu.Unlock()
}

func (f *fileRT) chunksB64() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bm.encode()
}

// Task 一条传输任务：账本 + 运行时计数。
type Task struct {
	p     taskPersist
	files []*fileRT
	pmu   sync.Mutex // 保护 p 的可变字段与 files[i].st.Chunks

	done       atomic.Int64
	filesDone  atomic.Int64
	current    atomic.Value // string：正在传输的文件相对名
	speed      atomic.Int64
	veriHashed atomic.Int64
	cancelled  atomic.Bool
	// origin 是发起流（terms 注入的 streamConn）。用 pmu 保护而不是
	// atomic.Value：值可能是 nil，而 atomic.Value 存 nil 会 panic——
	// 这个 panic 曾经发生在 m.mu 临界区内，把整个 Manager 锁死。
	origin any

	cancel  context.CancelFunc
	persist func(*Task) // Manager 注入：节流落盘

	// 速度采样：spMu 只保护这几个字段，与 pmu 分开是为了让 200ms 一次的
	// 采样不去抢账本锁——账本锁在分块完成的高峰期会被频繁持有。
	spMu     sync.Mutex
	baseAt   time.Time // 本阶段起点（用于算平均速度）
	baseDone int64
	lastDone int64
	lastGrow time.Time // 最后一次看到进度增长的时刻（用于识别"停住了"）

	// runCfg 是本次执行的连接凭据（只存内存，不落盘——密码不落盘是硬规则）。
	runCfg ConnInfo
}

// setCancel / cancelFn 保护 cancel 字段。
//
// Pause/CancelTask/Remove/Close 都会读它，而它由 pump 里的 goroutine 写，
// 两边没有同步。裸读写在 -race 下是数据竞争，在生产上是"偶发点暂停没反应"。
func (t *Task) setCancel(fn context.CancelFunc) {
	t.pmu.Lock()
	t.cancel = fn
	t.pmu.Unlock()
}

func (t *Task) cancelFn() context.CancelFunc {
	t.pmu.Lock()
	defer t.pmu.Unlock()
	return t.cancel
}

func (t *Task) setOrigin(o any) {
	t.pmu.Lock()
	t.origin = o
	t.pmu.Unlock()
}

func (t *Task) getOrigin() any {
	t.pmu.Lock()
	defer t.pmu.Unlock()
	return t.origin
}

func (t *Task) setState(state, errMsg string) {
	t.pmu.Lock()
	t.p.State = state
	t.p.Error = errMsg
	t.pmu.Unlock()
}

func (t *Task) state() string {
	t.pmu.Lock()
	defer t.pmu.Unlock()
	return t.p.State
}

func (t *Task) header() taskPersist {
	t.pmu.Lock()
	defer t.pmu.Unlock()
	return t.p
}

// resetSpeed 重置速度基线。任务开始/继续/进入校验阶段时调用。
func (t *Task) resetSpeed() {
	t.spMu.Lock()
	t.baseAt = time.Time{}
	t.baseDone = 0
	t.lastDone = 0
	t.lastGrow = time.Time{}
	t.spMu.Unlock()
	t.speed.Store(0)
}

// updateSpeed 计算"本阶段平均速度"。
//
// 为什么不用两次采样之间的瞬时增量：done 是按**分块**记账的（默认 8MB 一块），
// 4 个 worker 收尾时它一次跳 8MB。用 200ms 的采样窗口去量，得到的必然是
// "0 或几十 MB/s"的尖峰——真机实测 1MB/s 的链路上界面显示 72MB/s，
// ETA 跟着算成负数。按阶段平均则天然平滑，而且在带宽受限的链路上
// （这才是真实情况）平均速度就是最准的预测依据。
//
// 唯一需要额外处理的是"停住了"：平均速度会缓慢下降，不会变 0，
// 所以额外记录最后一次有进展的时间，超过 stallWindow 直接归零，
// 让用户一眼看出不是慢，是停了。
func (t *Task) updateSpeed() {
	now := time.Now()
	done := t.done.Load()
	if t.state() == StateVerify {
		// 校验阶段的计数器是"已哈希字节"，两侧各算一遍，除以 2 才和总大小同一量纲。
		done = t.veriHashed.Load() / 2
	}

	t.spMu.Lock()
	defer t.spMu.Unlock()

	if t.baseAt.IsZero() {
		t.baseAt, t.baseDone = now, done
		t.lastDone, t.lastGrow = done, now
		return
	}
	if done > t.lastDone {
		t.lastDone, t.lastGrow = done, now
	}
	if done < t.baseDone {
		// 进度回退（校验失败重置位图）：重新起基线，别算出负数。
		t.baseAt, t.baseDone = now, done
		return
	}
	if now.Sub(t.lastGrow) > stallWindow {
		t.speed.Store(0)
		return
	}
	if now.Sub(t.baseAt) < speedMinWindow {
		return
	}
	elapsed := now.Sub(t.baseAt).Seconds()
	t.speed.Store(int64(float64(done-t.baseDone) / elapsed))
}

// filesSnapshot 返回账本副本（持久化用）。
func (t *Task) ledger() taskPersist {
	t.pmu.Lock()
	defer t.pmu.Unlock()
	out := t.p
	out.Files = make([]fileState, len(t.files))
	for i, f := range t.files {
		// 位图回写进**活的账本**：同进程内的"暂停→继续"靠 f.st.Chunks
		// 恢复进度（rebuildRuntime 读它）。之前只写进落盘副本，
		// 导致暂停后继续时进度全部归零、从头重传。
		f.mu.Lock()
		f.st.Chunks = f.bm.encode()
		out.Files[i] = f.st
		f.mu.Unlock()
	}
	out.Done = t.done.Load()
	return out
}

// chunkCount 按 64 位尺寸计算分块数。
func chunkCount(size, chunk int64) int64 {
	if size <= 0 {
		return 0
	}
	return (size + chunk - 1) / chunk
}

// chunkLen 第 i 块的实际长度（最后一块可短）。
func chunkLen(size, chunk, i int64) int64 {
	off := i * chunk
	rest := size - off
	if rest > chunk {
		return chunk
	}
	if rest < 0 {
		return 0
	}
	return rest
}

// rebuildRuntime 从账本恢复运行位图，并重算精确的 done 字节
// （最后一块可能是部分完成：按位图算块数 × 实际块长）。
func (t *Task) rebuildRuntime() {
	total := int64(0)
	for _, f := range t.files {
		n := chunkCount(f.st.Size, t.p.ChunkSize)
		f.nChunks = n
		f.bm = decodeBitmap(f.st.Chunks, n)
		for i := int64(0); i < n; i++ {
			if f.bm.done(i) {
				total += chunkLen(f.st.Size, t.p.ChunkSize, i)
			}
		}
		if f.skipped {
			total += f.st.Size
		}
	}
	t.done.Store(total)
}

// resetBitmaps 清空全部进度（校验失败后重试=重传）。
func (t *Task) resetBitmaps() {
	for _, f := range t.files {
		f.mu.Lock()
		f.bm = newBitmap(f.nChunks)
		f.mu.Unlock()
	}
	t.done.Store(0)
	t.filesDone.Store(0)
}

// ---------------------------------------------------------------- 快照（UI）

// Snapshot 是给前端的任务视图。
type Snapshot struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	State      string `json:"state"`
	Error      string `json:"error,omitempty"`
	Host       string `json:"host"`
	Local      string `json:"local"`
	Remote     string `json:"remote"`
	Total      int64  `json:"total"`
	Done       int64  `json:"done"`
	Speed      int64  `json:"speed"`
	FilesDone  int    `json:"filesDone"`
	FilesTotal int    `json:"filesTotal"`
	Current    string `json:"current,omitempty"`
	Workers    int    `json:"workers"`
	ChunkSize  int64  `json:"chunkSize"`
	Conflict   string `json:"conflict"`
	Verify     bool   `json:"verify"`
	Degraded   bool   `json:"degraded"`
	Stage      string `json:"stage"` // transfer | verify（运行中的两阶段）
}

func (t *Task) snapshot() Snapshot {
	p := t.header()
	s := Snapshot{
		ID:        p.ID,
		Kind:      p.Kind,
		Name:      displayName(p.Kind, p.Local, p.Remote),
		State:     p.State,
		Error:     p.Error,
		Host:      hostLabel(p.Host, p.Port, p.User),
		Local:     p.Local,
		Remote:    p.Remote,
		Total:     p.Total,
		Workers:   p.Workers,
		ChunkSize: p.ChunkSize,
		Conflict:  p.Conflict,
		Verify:    p.Verify,
		Degraded:  p.Degraded,
		Done:      t.done.Load(),
		Speed:     t.speed.Load(),
		FilesDone: int(t.filesDone.Load()),
		Stage:     "transfer",
	}
	t.pmu.Lock()
	s.FilesTotal = len(t.files)
	t.pmu.Unlock()
	if p.State == StateVerify {
		s.Stage = "verify"
		// 校验要对**两侧各读一遍**，所以原始计数最多是总大小的 2 倍。
		// 直接拿它当进度会让进度条冲到 200%，超过 100% 的条看起来像坏掉了。
		// 除以 2 之后：单调递增，且恰好在校验结束时到 100%。
		s.Done = t.veriHashed.Load() / 2
		if s.Done > s.Total {
			s.Done = s.Total
		}
	}
	s.Current, _ = t.current.Load().(string)
	return s
}

func hostLabel(host string, port int, user string) string {
	if port == 22 || port == 0 {
		return user + "@" + host
	}
	return fmt.Sprintf("%s@%s:%d", user, host, port)
}

func displayName(kind, local, remote string) string {
	if kind == KindUpload {
		return filepath.Base(local)
	}
	return filepath.Base(remote)
}

// resolveConflict 按策略决定提交路径；返回 (最终路径, 跳过)。
func resolveConflict(final, policy string, exists func(string) (bool, error)) (string, bool, error) {
	hit, err := exists(final)
	if err != nil {
		return "", false, err
	}
	if !hit {
		return final, false, nil
	}
	switch policy {
	case ConflictSkip:
		return final, true, nil
	case ConflictRename:
		ext := filepath.Ext(final)
		base := final[:len(final)-len(ext)]
		for i := 1; i < 1000; i++ {
			cand := fmt.Sprintf("%s (%d)%s", base, i, ext)
			hit, err := exists(cand)
			if err != nil {
				return "", false, err
			}
			if !hit {
				return cand, false, nil
			}
		}
		return "", false, errors.New("冲突重命名超过 1000 次，请手动清理目标目录")
	default:
		return final, false, nil
	}
}

// mapErr 把底层错误翻译成明确的中文提示。
func mapErr(err error) string {
	if err == nil || errors.Is(err, errCtxCanceled) {
		return ""
	}
	msg := err.Error()
	switch {
	case errors.Is(err, errNoSpace) || containsFold(msg, "no space left"):
		return "磁盘空间不足（" + msg + "）"
	case errors.Is(err, errPermission) || containsFold(msg, "permission denied"):
		return "权限不足（" + msg + "）"
	case containsFold(msg, "i/o timeout") || containsFold(msg, "connection timed out"):
		return "连接超时（" + msg + "）"
	case containsFold(msg, "connection refused"):
		return "连接被拒绝（" + msg + "）"
	case containsFold(msg, "failed request") || containsFold(msg, "bad message"):
		return "SFTP 协议错误（" + msg + "）"
	default:
		return msg
	}
}

func containsFold(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if eqFold(s[i:i+len(sub)], sub) {
			return true
		}
	}
	return false
}

func eqFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 32
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 32
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------- 持久化账本

// Store 是任务账本（数据目录 transfers.json，0600）。只存路径/进度/位图。
type Store struct {
	mu   sync.Mutex
	path string
}

func NewStore(dataDir string) *Store {
	return &Store{path: filepath.Join(dataDir, "transfers.json")}
}

func (s *Store) Load() []taskPersist {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return nil
	}
	var doc struct {
		Version int           `json:"version"`
		Tasks   []taskPersist `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		_ = os.Rename(s.path, s.path+".corrupt")
		return nil
	}
	return doc.Tasks
}

func (s *Store) Save(tasks []taskPersist) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc := struct {
		Version int           `json:"version"`
		SavedAt time.Time     `json:"savedAt"`
		Tasks   []taskPersist `json:"tasks"`
	}{Version: 1, SavedAt: time.Now(), Tasks: tasks}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
