// Manager：任务队列、账本持久化调度、进度事件泵。
package sftp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"sync"
	"time"

	"goshell/internal/sshx"
)

// TaskOpts 是发起任务时的可调参数。
type TaskOpts struct {
	ChunkSize int64  // 4/8/16/32MB，默认 8MB
	Workers   int    // 1-8，默认 4
	Conflict  string // overwrite | skip | rename，默认 overwrite
	Verify    bool   // 默认 true
}

// Event 是发往前端的进度事件。
type Event struct {
	Event     string     `json:"event"`
	Transfers []Snapshot `json:"transfers"`
}

// progressInterval 是进度事件的推送间隔。
//
// 没有这个心跳，"传输中"就是一个死状态：状态只在 Start/结束/暂停时推一次，
// 于是一个正在跑的任务在前端永远是"排队中 · 0B / 0B"，用户完全无法判断
// 是在传、卡住了、还是根本没开始。200ms 与前端重绘节奏对齐（人眼对
// 进度条的更新需求也就这个量级），同时把事件量压到每秒 5 条。
const progressInterval = 200 * time.Millisecond

// Manager 管理全部传输任务。并发安全。
type Manager struct {
	pool     *sshx.Pool
	store    *Store
	hostKeys *sshx.HostKeyStore

	mu    sync.Mutex
	tasks map[string]*Task
	order []string // 插入顺序（前端按此展示）
	seq   int

	emit func(origin any, ev Event)

	saveMu     sync.Mutex
	saveTimer  *time.Timer
	lastTaskID string

	quit chan struct{}
}

func NewManager(pool *sshx.Pool, store *Store, hostKeys *sshx.HostKeyStore) *Manager {
	m := &Manager{
		pool:     pool,
		store:    store,
		hostKeys: hostKeys,
		tasks:    map[string]*Task{},
		quit:     make(chan struct{}),
	}
	m.restore()
	go m.progressLoop()
	return m
}

// progressLoop 周期性推送运行中的任务进度。
//
// 为什么放在 Manager 而不是引擎里：一个任务要经历 计划→传输→校验→提交
// 四个阶段，只有"传输"阶段有分块完成的天然回调；校验阶段、多 worker
// 汇总、降级这些细节分散在引擎各处。统一由 Manager 按固定节奏采样，
// 任何阶段都能看到进度，也不必在每个阶段入口都记得补一次推送。
func (m *Manager) progressLoop() {
	ticker := time.NewTicker(progressInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.quit:
			return
		case <-ticker.C:
			m.tickProgress()
		}
	}
}

// tickProgress 采样一次：更新速度，并按"发起流"去重后各推一条事件。
func (m *Manager) tickProgress() {
	m.mu.Lock()
	ids := make([]string, len(m.order))
	copy(ids, m.order)
	m.mu.Unlock()

	// 同一条流上的多个任务合并成一条事件：Event 里带的是完整任务列表，
	// 同一个流收到两次完全一样的内容只会让前端白重绘。
	origins := make([]any, 0, 2)
	seen := map[any]struct{}{}
	for _, id := range ids {
		m.mu.Lock()
		t := m.tasks[id]
		m.mu.Unlock()
		if t == nil {
			continue
		}
		switch st := t.state(); st {
		case StateRunning, StateVerify:
			t.updateSpeed()
			o := t.getOrigin()
			if _, dup := seen[o]; !dup {
				seen[o] = struct{}{}
				origins = append(origins, o)
			}
		default:
			// 非活动任务清零：否则暂停/失败后横幅上还挂着上一次的速度。
			t.speed.Store(0)
			t.resetSpeed()
		}
	}
	for _, o := range origins {
		m.emitList(o)
	}
}

// emitList 把当前任务列表发给指定流。
func (m *Manager) emitList(origin any) {
	m.mu.Lock()
	emit := m.emit
	m.mu.Unlock()
	if emit == nil {
		return
	}
	emit(origin, Event{Event: "sftp.progress", Transfers: m.List()})
}

// SetEmitter 注入事件发送（terms 层：按 origin 回到发起流）。
func (m *Manager) SetEmitter(fn func(origin any, ev Event)) {
	m.mu.Lock()
	m.emit = fn
	m.mu.Unlock()
}

// Close 收尾：停掉全部任务并落盘。
func (m *Manager) Close() {
	close(m.quit)
	m.mu.Lock()
	tasks := make([]*Task, 0, len(m.tasks))
	for _, t := range m.tasks {
		tasks = append(tasks, t)
	}
	m.mu.Unlock()
	for _, t := range tasks {
		t.cancelled.Store(true)
		if c := t.cancelFn(); c != nil {
			c()
		}
	}
	m.saveAll()
}

// restore 从账本恢复任务：running/verifying 一律回到 paused
// （凭据不在磁盘上，继续需要当前 SSH 会话带来的连接参数）。
func (m *Manager) restore() {
	for _, p := range m.store.Load() {
		t := &Task{p: p}
		for _, f := range p.Files {
			t.files = append(t.files, &fileRT{st: f})
		}
		t.rebuildRuntime()
		switch p.State {
		case StateRunning, StateVerify, StateQueued:
			t.setState(StatePaused, "应用重启，任务已暂停；连接主机后可继续")
		case StateError:
			// 保留错误与位图，重试按钮可用
		}
		m.mu.Lock()
		m.tasks[p.ID] = t
		m.order = append(m.order, p.ID)
		if n := seqOf(p.ID); n > m.seq {
			m.seq = n
		}
		m.mu.Unlock()
	}
}

func seqOf(id string) int {
	var n int
	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			continue
		}
		n = n*10 + int(id[i]-'0')
	}
	return n
}

// ---------------------------------------------------------------- 发起

// Start 发起上传/下载。local/remote 的本地侧来自原生面板（pick token），
// 远端侧来自远端浏览面板。
func (m *Manager) Start(kind string, cfg ConnInfo, local, remote string, opts TaskOpts, origin any) (string, error) {
	if cfg.Host == "" || cfg.User == "" {
		return "", errors.New("缺少连接信息")
	}
	if local == "" || remote == "" {
		return "", errors.New("缺少本地或远端路径")
	}
	if !path.IsAbs(remote) {
		return "", errors.New("远端路径必须是绝对路径")
	}
	if kind == KindUpload && !os.IsPathSeparator(local[0]) && volumeNameLen(local) == 0 {
		return "", errors.New("本地路径必须是绝对路径（请通过文件面板选择）")
	}

	if opts.ChunkSize < MinChunkSize {
		opts.ChunkSize = DefaultChunkSize
	}
	if opts.ChunkSize > MaxChunkSize {
		opts.ChunkSize = MaxChunkSize
	}
	if opts.Workers <= 0 {
		opts.Workers = DefaultWorkers
	}
	if opts.Workers > MaxWorkers {
		opts.Workers = MaxWorkers
	}
	if opts.Conflict == "" {
		opts.Conflict = ConflictOverwrite
	}
	switch opts.Conflict {
	case ConflictOverwrite, ConflictSkip, ConflictRename:
	default:
		return "", fmt.Errorf("未知冲突策略：%s", opts.Conflict)
	}

	m.mu.Lock()
	m.seq++
	id := fmt.Sprintf("t%d", m.seq)
	t := &Task{p: taskPersist{
		Version:   1,
		ID:        id,
		Kind:      kind,
		State:     StateQueued,
		Host:      cfg.Host,
		Port:      cfg.Port,
		User:      cfg.User,
		Local:     local,
		Remote:    remote,
		Conflict:  opts.Conflict,
		Verify:    opts.Verify,
		ChunkSize: opts.ChunkSize,
		Workers:   opts.Workers,
		CreatedAt: time.Now(),
	}}
	t.runCfg = cfg
	m.tasks[id] = t
	m.order = append(m.order, id)
	m.mu.Unlock()

	t.setOrigin(origin)
	m.persistNow(t)
	m.pushEvent(t)
	m.pump()
	return id, nil
}

func volumeNameLen(p string) int {
	// Windows 盘符（C:\）；darwin/linux 返回 0。
	if len(p) >= 2 && p[1] == ':' {
		return 2
	}
	return 0
}

// ---------------------------------------------------------------- 操作

// Pause 暂停：停止 worker，账本保留（位图不动），可继续。
func (m *Manager) Pause(id string) bool {
	m.mu.Lock()
	t := m.tasks[id]
	m.mu.Unlock()
	if t == nil {
		return false
	}
	if st := t.state(); st != StateRunning && st != StateVerify && st != StateQueued {
		return false
	}
	t.cancelled.Store(true)
	if c := t.cancelFn(); c != nil {
		c()
	}
	t.setState(StatePaused, "")
	m.persistNow(t)
	m.pushEvent(t)
	m.pump()
	return true
}

// Continue 继续暂停/取消/失败的任务。cfg 是前端带来的当前会话凭据。
func (m *Manager) Continue(id string, cfg ConnInfo, origin any) error {
	m.mu.Lock()
	t := m.tasks[id]
	m.mu.Unlock()
	if t == nil {
		return errors.New("任务不存在")
	}
	switch t.state() {
	case StatePaused, StateCanceled, StateError:
	default:
		return errors.New("任务不在可继续的状态")
	}
	if cfg.Host == "" {
		cfg = ConnInfo{Host: t.header().Host, Port: t.header().Port, User: t.header().User}
	}
	t.cancelled.Store(false)
	t.resetSpeed()
	t.setState(StateRunning, "")
	t.setOrigin(origin)
	t.runCfg = cfg
	m.persistNow(t)
	m.pushEvent(t)

	go m.runTask(t)
	return nil
}

// Retry 对失败任务重试：校验失败会重置位图（在 engine 里），其余保留断点。
func (m *Manager) Retry(id string, cfg ConnInfo, origin any) error {
	return m.Continue(id, cfg, origin)
}

// ClearFinished 清空"已经结束"的记录：完成 / 已取消 / 失败。
//
// 为什么需要它：任务记录是账本，会跨重启保留。传了几十个文件之后，列表里
// 全是绿色的"已完成"，真正需要注意的失败项反而被淹掉；逐条点删除又太慢。
// 这里只清"结束态"，绝不动暂停/排队/运行中的任务——那些还带着断点数据，
// 删了就真丢了。返回清掉的条数，供界面回显。
func (m *Manager) ClearFinished() int {
	m.mu.Lock()
	kept := make([]string, 0, len(m.order))
	removed := 0
	for _, id := range m.order {
		t := m.tasks[id]
		if t == nil {
			continue
		}
		switch t.state() {
		case StateDone, StateCanceled, StateError:
			delete(m.tasks, id)
			removed++
		default:
			kept = append(kept, id)
		}
	}
	m.order = kept
	m.mu.Unlock()

	if removed == 0 {
		return 0
	}
	m.saveAll()
	// 清空是全局动作，没有具体的发起流：emit 会在 terms 层回退到当前流，
	// 让所有打开的面板都跟着刷新。
	m.emitList(nil)
	return removed
}

// Remove 删除任务记录并清理两侧临时文件（正式文件不动）。
func (m *Manager) Remove(id string) bool {
	m.mu.Lock()
	t := m.tasks[id]
	delete(m.tasks, id)
	for i, o := range m.order {
		if o == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
	if t == nil {
		return false
	}
	t.cancelled.Store(true)
	if c := t.cancelFn(); c != nil {
		c()
	}
	// 清理临时文件：尽力而为，失败不影响删除记录。
	go func() {
		p := t.header()
		for _, f := range t.files {
			if f.skipped {
				continue
			}
			if p.Kind == KindDownload {
				_ = os.Remove(f.st.Local)
			}
		}
		// 远端临时文件清理需要连接：留待下次连接该主机时由用户手动清理，
		// 或在重新 Continue 时覆盖。这里不做网络 IO。
	}()
	m.saveAll()
	m.pushEvent(t)
	return true
}

// CancelTask 取消（账本保留，可继续）。
func (m *Manager) CancelTask(id string) bool {
	m.mu.Lock()
	t := m.tasks[id]
	m.mu.Unlock()
	if t == nil {
		return false
	}
	if st := t.state(); st == StateDone || st == StateCanceled {
		return false
	}
	t.cancelled.Store(true)
	if c := t.cancelFn(); c != nil {
		c()
	}
	t.setState(StateCanceled, "")
	m.persistNow(t)
	m.pushEvent(t)
	m.pump()
	return true
}

// List 返回全部任务快照。
func (m *Manager) List() []Snapshot {
	m.mu.Lock()
	ids := make([]string, len(m.order))
	copy(ids, m.order)
	m.mu.Unlock()
	out := make([]Snapshot, 0, len(ids))
	for i := len(ids) - 1; i >= 0; i-- {
		m.mu.Lock()
		t := m.tasks[ids[i]]
		m.mu.Unlock()
		if t != nil {
			out = append(out, t.snapshot())
		}
	}
	return out
}

// ---------------------------------------------------------------- 队列调度

// pump 保证最多 MaxRunningTasks 个任务在跑：把 queued 的按顺序补上。
// 在任务状态变化后调用。
func (m *Manager) pump() {
	m.mu.Lock()
	running := 0
	var queued []*Task
	for _, id := range m.order {
		t := m.tasks[id]
		if t == nil {
			continue
		}
		switch t.state() {
		case StateRunning, StateVerify:
			running++
		case StateQueued:
			queued = append(queued, t)
		}
	}
	var starts []*Task
	for _, t := range queued {
		if running >= MaxRunningTasks {
			break
		}
		running++
		starts = append(starts, t)
	}
	m.mu.Unlock()

	for _, t := range starts {
		// 速度基线清零 + 立刻推一条：让界面从"排队中"切到"传输中"，
		// 而不是等到第一次 200ms 采样（目录任务计划阶段可能要几秒）。
		t.resetSpeed()
		t.setState(StateRunning, "")
		m.pushEvent(t)
		go m.runTask(t)
	}
}

// runTask 执行一个任务，并保证任何退出路径都会推事件、放行队列。
//
// 这里的 recover 不是防御性编程的摆设：引擎里一旦 panic，goroutine 直接
// 消失，任务就会永远停在"传输中"，而 pump 认为它还在跑——后续排队的
// 任务一个都起不来。用户看到的就是"点了上传，永远排队中/永远 0%"。
// 把 panic 变成一条可见的错误，至少能让人知道发生了什么、能重试。
func (m *Manager) runTask(t *Task) {
	defer func() {
		if r := recover(); r != nil {
			t.setState(StateError, fmt.Sprintf("传输内部错误：%v", r))
			m.persistNow(t)
		}
		m.pushEvent(t)
		m.pump()
	}()

	e := &engine{m: m, t: t, cfg: t.runCfg}
	ctx, cancel := context.WithCancel(context.Background())
	t.setCancel(cancel)
	e.ctx = ctx
	if err := e.run(); err != nil {
		if t.cancelled.Load() && t.state() == StateRunning {
			t.setState(StatePaused, "")
			m.persistNow(t)
		}
	}
}

// ---------------------------------------------------------------- 事件与持久化

// pushEvent 把任务列表发给发起流。
func (m *Manager) pushEvent(t *Task) {
	m.mu.Lock()
	emit := m.emit
	m.mu.Unlock()
	if emit == nil {
		return
	}
	origin := t.getOrigin()
	emit(origin, Event{Event: "sftp.progress", Transfers: m.List()})
}

// persistNow 立即落盘单任务。
func (m *Manager) persistNow(t *Task) {
	m.mu.Lock()
	all := make([]taskPersist, 0, len(m.order))
	for _, id := range m.order {
		if tt := m.tasks[id]; tt != nil {
			all = append(all, tt.ledger())
		}
	}
	m.mu.Unlock()
	_ = m.store.Save(all)
}

// schedulePersist 节流落盘：每 800ms 合并一次（分块完成频率远高于此）。
func (m *Manager) schedulePersist(t *Task) {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	if m.saveTimer != nil {
		return
	}
	m.saveTimer = time.AfterFunc(800*time.Millisecond, func() {
		m.saveMu.Lock()
		m.saveTimer = nil
		m.saveMu.Unlock()
		m.mu.Lock()
		all := make([]taskPersist, 0, len(m.order))
		for _, id := range m.order {
			if tt := m.tasks[id]; tt != nil {
				all = append(all, tt.ledger())
			}
		}
		m.mu.Unlock()
		_ = m.store.Save(all)
	})
}

func (m *Manager) saveAll() {
	m.mu.Lock()
	all := make([]taskPersist, 0, len(m.order))
	for _, id := range m.order {
		if tt := m.tasks[id]; tt != nil {
			all = append(all, tt.ledger())
		}
	}
	m.mu.Unlock()
	_ = m.store.Save(all)
}

// ---------------------------------------------------------------- 远端浏览

// DirEntry 是远端目录条目。
type DirEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"isDir"`
	Size  int64  `json:"size"`
}

// Browse 列出远端目录（每次调用临时开一条通道，用完即还）。
func (m *Manager) Browse(ctx context.Context, cfg ConnInfo, dir string) ([]DirEntry, error) {
	if dir == "" {
		return nil, errors.New("缺少远端路径")
	}
	if !path.IsAbs(dir) {
		return nil, errors.New("远端路径必须是绝对路径")
	}
	ch, cleanup, err := dialChannel(ctx, m.pool, cfg, m.hostKeys)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	st, err := ch.sc.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("远端路径不存在：%w", err)
	}
	if !st.IsDir() {
		return nil, errors.New("远端路径不是目录")
	}
	entries, err := ch.sc.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("读取远端目录失败：%w", err)
	}
	out := make([]DirEntry, 0, len(entries))
	for _, en := range entries {
		out = append(out, DirEntry{
			Name:  en.Name(),
			Path:  path.Join(dir, en.Name()),
			IsDir: en.IsDir(),
			Size:  en.Size(),
		})
	}
	// 目录在前，同级按名称排序。
	for i := 1; i < len(out); i++ {
		for j := i; j > 0; j-- {
			a, b := out[j-1], out[j]
			if a.IsDir != b.IsDir {
				if !a.IsDir && b.IsDir {
					out[j-1], out[j] = b, a
					continue
				}
				break
			}
			if a.Name > b.Name {
				out[j-1], out[j] = b, a
				continue
			}
			break
		}
	}
	return out, nil
}

// Home 返回远端用户主目录。
func (m *Manager) Home(ctx context.Context, cfg ConnInfo) (string, error) {
	ch, cleanup, err := dialChannel(ctx, m.pool, cfg, m.hostKeys)
	if err != nil {
		return "", err
	}
	defer cleanup()
	wd, err := ch.sc.Getwd()
	if err != nil {
		return "", err
	}
	return wd, nil
}
