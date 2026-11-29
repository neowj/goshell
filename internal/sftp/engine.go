// 传输引擎：分块调度、多通道 worker、SHA-256 校验、原子提交。
package sftp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"goshell/internal/sshx"
)

// ConnInfo 是建立连接所需的凭据（来自前端当前 SSH 会话的内存，不落盘）。
type ConnInfo struct {
	Host          string `json:"host"`
	Port          int    `json:"port"`
	User          string `json:"user"`
	AuthType      string `json:"authType"`
	Password      string `json:"password,omitempty"`
	KeyPath       string `json:"keyPath,omitempty"`
	KeyPassphrase string `json:"keyPassphrase,omitempty"`
}

func (c ConnInfo) toSSHX(hostKeys *sshx.HostKeyStore) sshx.Config {
	return sshx.Config{
		Host:          c.Host,
		Port:          c.Port,
		User:          c.User,
		AuthType:      c.AuthType,
		Password:      c.Password,
		KeyPath:       c.KeyPath,
		KeyPassphrase: c.KeyPassphrase,
		HostKeys:      hostKeys,
		Timeout:       15 * time.Second,
		Cols:          80,
		Rows:          24,
	}
}

// channel 是一条独立的 sftp 子系统通道。
// 并发 worker 不共用 channel：一是避免单通道的流量窗口成为瓶颈，
// 二是协议层职责清晰——每条通道上的文件句柄互不干扰。
type channel struct {
	sc   *sftp.Client
	sess sessCloser
}

type sessCloser interface{ Close() error }

// dialChannel 在连接池的一条 TCP 连接上开一条新的 sftp 子系统通道。
func dialChannel(ctx context.Context, pool *sshx.Pool, cfg ConnInfo, hostKeys *sshx.HostKeyStore) (*channel, func(), error) {
	client, release, err := pool.AcquireRaw(cfg.toSSHX(hostKeys))
	if err != nil {
		return nil, nil, fmt.Errorf("建立 SSH 连接失败：%w", err)
	}
	sess, err := client.NewSession()
	if err != nil {
		release()
		return nil, nil, fmt.Errorf("打开 SSH 会话失败：%w", err)
	}
	go func() {
		<-ctx.Done()
		_ = sess.Close()
	}()
	rd, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		release()
		return nil, nil, err
	}
	wr, err := sess.StdinPipe()
	if err != nil {
		_ = sess.Close()
		release()
		return nil, nil, err
	}
	if err := sess.RequestSubsystem("sftp"); err != nil {
		_ = sess.Close()
		release()
		return nil, nil, errors.New("远端没有 SFTP 服务（sshd 未启用 sftp 子系统）")
	}
	// 分段流水线：32KB 单包（SFTP 规范上限，全服务器兼容）+ 并发挂起请求。
	sc, err := sftp.NewClientPipe(rd, wr,
		sftp.UseConcurrentReads(true),
		sftp.UseConcurrentWrites(true),
		sftp.MaxPacket(32<<10),
	)
	if err != nil {
		_ = sess.Close()
		release()
		return nil, nil, fmt.Errorf("初始化 SFTP 失败：%w", err)
	}
	return &channel{sc: sc, sess: sess}, func() {
		_ = sc.Close()
		_ = sess.Close()
		release()
	}, nil
}

// ---------------------------------------------------------------- 引擎主体

// engine 一次任务执行的运行时。
type engine struct {
	m          *Manager
	t          *Task
	cfg        ConnInfo
	ctx        context.Context
	execCancel context.CancelFunc // 只终止本次执行；与"用户暂停/取消"分离
	degraded   atomic.Bool

	// chunk 游标：所有 worker 通过它认领下一个未完成块，天然互不重叠
	//（禁止多线程覆盖同一区域：块所有权由游标唯一分配）。
	cursorMu sync.Mutex
	fileIdx  int
	chunkIdx int64

	errOnce sync.Once
	taskErr error
}

// claim 认领下一个未完成块。返回 false 表示全部完成。
func (e *engine) claim() (*fileRT, int64, int64, bool) {
	e.cursorMu.Lock()
	defer e.cursorMu.Unlock()
	for {
		if e.fileIdx >= len(e.t.files) {
			return nil, 0, 0, false
		}
		f := e.t.files[e.fileIdx]
		if f.skipped {
			e.t.filesDone.Add(1)
			e.fileIdx++
			e.chunkIdx = 0
			continue
		}
		// 跳过已完成块（断点续传的核心：不重复传已完成的分块）。
		f.mu.Lock()
		for e.chunkIdx < f.nChunks && f.bm.done(e.chunkIdx) {
			e.chunkIdx++
		}
		f.mu.Unlock()
		if e.chunkIdx < f.nChunks {
			i := e.chunkIdx
			e.chunkIdx++
			return f, i, i * e.t.p.ChunkSize, true
		}
		// 本文件完成 → 下一个文件。
		e.t.filesDone.Add(1)
		e.fileIdx++
		e.chunkIdx = 0
	}
}

// markDone 块完成：记账 + 节流落盘。
func (e *engine) markDone(f *fileRT, i int64, n int64) {
	f.markChunk(i)
	e.t.done.Add(n)
	e.m.schedulePersist(e.t)
}

// run 执行任务全程：计划（新任务）→ 分块传输 → 校验 → 提交。
func (e *engine) run() error {
	if e.fresh() {
		if err := e.plan(); err != nil {
			return e.fail(err)
		}
	} else if err := e.recheck(); err != nil {
		return e.fail(err)
	}

	if err := e.transferAll(); err != nil {
		return e.fail(err)
	}
	if e.t.header().Verify {
		if err := e.verifyAll(); err != nil {
			// 校验失败：位图作废（重试=重传），临时文件保留到删除任务时清理。
			e.t.resetBitmaps()
			return e.fail(fmt.Errorf("SHA-256 校验失败，进度已重置：%w", err))
		}
	}
	if err := e.commitAll(); err != nil {
		return e.fail(err)
	}
	e.t.setState(StateDone, "")
	e.m.persistNow(e.t)
	e.m.pump()
	return nil
}

func (e *engine) fresh() bool { return len(e.t.files) == 0 }

// fail 记录错误并停止。
func (e *engine) fail(err error) error {
	if err == nil {
		return nil
	}
	e.errOnce.Do(func() {
		// 取消/暂停的终态在 Pause/Cancel 里已设好；worker 因 ctx 退出时
		// 只有任务还停在运行态才需要补一个 paused（不能把 canceled 冲掉）。
		if e.t.cancelled.Load() || e.ctx.Err() != nil {
			switch e.t.state() {
			case StateRunning, StateVerify, StateQueued:
				e.t.setState(StatePaused, "")
			}
		} else {
			e.t.setState(StateError, mapErr(err))
		}
		e.m.persistNow(e.t)
		e.m.pump()
	})
	return err
}

// plan 新任务的计划阶段：遍历源、算尺寸、定冲突策略、建远端/本地目录。
func (e *engine) plan() error {
	// 计划阶段（遍历目录、逐个 stat、按冲突策略改名）在几万个文件的目录上
	// 要跑好几秒，期间 done 和 total 都是 0。给它一句话，界面至少能说明
	// "我在干活"，而不是让用户对着 0B/0B 猜。
	e.t.current.Store("正在统计源文件…")
	defer e.t.current.Store("")

	ch, cleanup, err := dialChannel(e.ctx, e.m.pool, e.cfg, e.m.hostKeys)
	if err != nil {
		return err
	}
	defer cleanup()

	var files []*fileRT
	var total int64

	if e.t.p.Kind == KindUpload {
		st, err := os.Stat(e.t.p.Local)
		if err != nil {
			return fmt.Errorf("本地路径不可读：%w", err)
		}
		remoteRoot := e.t.p.Remote
		if st.IsDir() {
			remoteRoot = path.Join(e.t.p.Remote, filepath.Base(e.t.p.Local))
		}
		if err := mkdirAllRemote(ch.sc, path.Dir(remoteRoot)); err != nil {
			return err
		}
		var locals []string
		if st.IsDir() {
			err = filepath.WalkDir(e.t.p.Local, func(p string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.Type().IsRegular() {
					locals = append(locals, p)
				}
				return e.ctx.Err()
			})
			if err != nil {
				return err
			}
			sort.Strings(locals)
		} else {
			locals = []string{e.t.p.Local}
		}
		if len(locals) == 0 {
			return errors.New("目录里没有可上传的文件")
		}
		for _, lp := range locals {
			info, err := os.Stat(lp)
			if err != nil {
				return err
			}
			rel := relPath(e.t.p.Local, lp, st.IsDir())
			rp := path.Join(remoteRoot, rel)
			if err := mkdirAllRemote(ch.sc, path.Dir(rp)); err != nil {
				return err
			}
			final := rp
			skip := false
			final, skip, err = resolveConflict(final, e.t.p.Conflict, func(p string) (bool, error) {
				_, err := ch.sc.Stat(p)
				if err == nil {
					return true, nil
				}
				return false, nil
			})
			if err != nil {
				return err
			}
			if skip {
				files = append(files, &fileRT{st: fileState{Rel: rel, Local: lp, Remote: rp, Final: final, Size: info.Size()}, skipped: true})
				total += info.Size()
				continue
			}
			files = append(files, &fileRT{
				st: fileState{
					Rel: rel, Local: lp,
					Remote: partPath(final), Final: final, Size: info.Size(),
				},
			})
			total += info.Size()
		}
	} else {
		rst, err := ch.sc.Stat(e.t.p.Remote)
		if err != nil {
			return fmt.Errorf("远端路径不存在：%w", err)
		}
		var remotes []string
		remoteRoot := e.t.p.Remote
		_ = remoteRoot
		if rst.IsDir() {
			err = walkRemote(e.ctx, ch.sc, e.t.p.Remote, func(p string, info os.FileInfo) error {
				remotes = append(remotes, p)
				return e.ctx.Err()
			})
			if err != nil {
				return err
			}
			sort.Strings(remotes)
		} else {
			remotes = []string{e.t.p.Remote}
		}
		if len(remotes) == 0 {
			return errors.New("远端目录里没有可下载的文件")
		}
		localRoot := e.t.p.Local
		if rst.IsDir() {
			localRoot = filepath.Join(e.t.p.Local, filepath.Base(e.t.p.Remote))
		}
		for _, rp := range remotes {
			info, err := ch.sc.Stat(rp)
			if err != nil {
				return err
			}
			rel := relPath(e.t.p.Remote, rp, rst.IsDir())
			final := filepath.Join(localRoot, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
				return fmt.Errorf("创建本地目录失败：%w", err)
			}
			final, skip, err := resolveConflict(final, e.t.p.Conflict, func(p string) (bool, error) {
				_, err := os.Stat(p)
				if err == nil {
					return true, nil
				}
				return false, nil
			})
			if err != nil {
				return err
			}
			if skip {
				files = append(files, &fileRT{st: fileState{Rel: rel, Local: final, Remote: rp, Final: final, Size: info.Size()}, skipped: true})
				total += info.Size()
				continue
			}
			files = append(files, &fileRT{
				st: fileState{
					Rel: rel, Remote: rp,
					Local: localPartPath(final),
					Final: final,
					Size:  info.Size(),
				},
			})
			total += info.Size()
		}
	}

	if total > MaxTransferSize {
		return fmt.Errorf("传输总量 %s 超过 2TB 上限", humanBytes(total))
	}

	// 位图初始化 + 临时文件占位。
	//
	// 0 字节文件必须在这里显式把临时文件建出来：它没有分块，claim() 会
	// 直接把它标成完成、transferChunk 一次都不会被调用，于是临时文件
	// 从来不存在。提交阶段对临时文件做 rename 就必然报
	// "file does not exist"——这就是"目录上传到 100% 再失败"的成因
	// （源码目录里 __init__.py、.gitkeep 这类空文件太常见了）。
	for _, f := range files {
		f.nChunks = chunkCount(f.st.Size, e.t.p.ChunkSize)
		f.bm = newBitmap(f.nChunks)
		if f.skipped {
			continue
		}
		if e.t.p.Kind == KindDownload {
			// 下载：随机偏移写入需要稀疏文件先就位（0 字节也要建出来）。
			if err := truncateLocal(f.st.Local, f.st.Size); err != nil {
				return err
			}
			continue
		}
		if f.st.Size == 0 {
			if err := createRemoteEmpty(ch.sc, f.st.Remote); err != nil {
				return err
			}
		}
	}

	e.t.pmu.Lock()
	e.t.p.Files = make([]fileState, len(files))
	for i, f := range files {
		e.t.p.Files[i] = f.st
	}
	e.t.p.Total = total
	e.t.files = files
	e.t.pmu.Unlock()
	e.t.rebuildRuntime()
	return nil
}

// recheck 续传前核对源尺寸：变了就作废旧位图（内容不可信）。
func (e *engine) recheck() error {
	ch, cleanup, err := dialChannel(e.ctx, e.m.pool, e.cfg, e.m.hostKeys)
	if err != nil {
		return err
	}
	defer cleanup()

	reset := false
	for _, f := range e.t.files {
		if f.skipped {
			continue
		}
		if e.t.p.Kind == KindUpload {
			info, err := os.Stat(f.st.Local)
			if err != nil {
				return fmt.Errorf("本地源已不可读：%s：%w", f.st.Rel, err)
			}
			if info.Size() != f.st.Size {
				f.mu.Lock()
				f.bm = newBitmap(chunkCount(info.Size(), e.t.p.ChunkSize))
				f.st.Size = info.Size()
				f.mu.Unlock()
				reset = true
			}
		} else {
			info, err := ch.sc.Stat(f.st.Remote)
			if err != nil {
				return fmt.Errorf("远端源已不可读：%s：%w", f.st.Rel, err)
			}
			if info.Size() != f.st.Size {
				f.mu.Lock()
				f.bm = newBitmap(chunkCount(info.Size(), e.t.p.ChunkSize))
				f.st.Size = info.Size()
				f.mu.Unlock()
				reset = true
			}
		}
	}
	// 续传同样要保证 0 字节文件的临时文件存在：上一次可能正是卡在提交
	// 这一步失败的，重试时不会重新走 plan()。
	for _, f := range e.t.files {
		if f.skipped || f.st.Size != 0 {
			continue
		}
		if e.t.p.Kind == KindUpload {
			if err := createRemoteEmpty(ch.sc, f.st.Remote); err != nil {
				return err
			}
		} else if err := truncateLocal(f.st.Local, 0); err != nil {
			return err
		}
	}

	e.t.rebuildRuntime()
	if reset {
		e.t.setState(StateRunning, "源文件大小与账本不一致，已重置受影响文件的进度")
	}
	return nil
}

// transferAll 分块传输主循环：N 个 worker，各自独立 channel。
func (e *engine) transferAll() error {
	workers := e.t.header().Workers
	if workers < 1 {
		workers = 1
	}
	if workers > MaxWorkers {
		workers = MaxWorkers
	}

	type workerRes struct{ err error }
	resCh := make(chan workerRes, workers)
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			resCh <- workerRes{e.workerLoop(slot)}
		}(i)
	}
	go func() {
		wg.Wait()
		close(resCh)
	}()

	var firstErr error
	for r := range resCh {
		if r.err != nil && firstErr == nil {
			firstErr = r.err
			// 一个 worker 失败即停止本次执行：让其余 worker 退出（账本保留）。
			if e.execCancel != nil {
				e.execCancel()
			}
		}
	}
	if firstErr != nil {
		return firstErr
	}
	return e.ctx.Err()
}

// workerLoop 单个 worker：开自己的独立 channel，循环认领块直到完成或失败。
// 服务器不允许同时开这么多通道（MaxSessions 限制）时，slot>0 的 worker
// 自动退出并把任务标记为降级——认领游标是共享的，剩 1 个 worker 继续即可。
func (e *engine) workerLoop(slot int) error {
	ch, cleanup, err := dialChannel(e.ctx, e.m.pool, e.cfg, e.m.hostKeys)
	if err != nil {
		if slot > 0 {
			e.degrade()
			return nil
		}
		return err
	}
	return e.workerRetryLoop(ch, cleanup, slot)
}

// workerRetryLoop 块级重试：失败重试 3 次，传输层错误时换新 channel。
func (e *engine) workerRetryLoop(ch *channel, cleanup func(), slot int) error {
	defer cleanup()
	retries := 0
	for {
		if err := e.ctx.Err(); err != nil {
			return nil // 暂停/取消：正常退出，账本保留
		}
		f, idx, offset, ok := e.claim()
		if !ok {
			return nil
		}

		e.t.current.Store(f.st.Rel)
		err := e.transferChunk(ch, f, idx, offset)
		if err == nil {
			retries = 0
			e.markDone(f, idx, chunkLen(f.st.Size, e.t.p.ChunkSize, idx))
			continue
		}
		if e.ctx.Err() != nil || e.t.cancelled.Load() {
			return nil
		}
		retries++
		if retries >= chunkRetryLimit {
			return fmt.Errorf("%s 第 %d 块重试 %d 次仍失败：%w", f.st.Rel, idx+1, chunkRetryLimit, err)
		}
		// 换新 channel（连接可能半死）：旧 channel 丢弃重开。
		cleanup()
		nch, ncleanup, derr := dialChannel(e.ctx, e.m.pool, e.cfg, e.m.hostKeys)
		if derr != nil {
			if slot > 0 {
				// 开不出新通道（服务器 MaxSessions 限制等）：本 worker 退场降级。
				e.degrade()
				return nil
			}
			time.Sleep(500 * time.Millisecond)
			nch, ncleanup, derr = dialChannel(e.ctx, e.m.pool, e.cfg, e.m.hostKeys)
			if derr != nil {
				return fmt.Errorf("重开 SFTP 通道失败：%w", derr)
			}
		}
		ch, cleanup = nch, ncleanup
	}
}

// degrade 标记任务已降级（UI 显示"并发1（服务器不支持多通道）"）。
func (e *engine) degrade() {
	e.degraded.Store(true)
	e.t.pmu.Lock()
	if !e.t.p.Degraded {
		e.t.p.Degraded = true
		e.t.p.Workers = 1
	}
	e.t.pmu.Unlock()
	e.m.pushEvent(e.t)
}

// transferChunk 传输一个分块：用 SFTP 偏移量读写（ReadAt/WriteAt）。
// 下载：远端 ReadAt(offset) → 本地 WriteAt(offset)（随机偏移写入）。
// 上传：本地 ReadAt(offset) → 远端 WriteAt(offset)（临时文件）。
func (e *engine) transferChunk(ch *channel, f *fileRT, idx, offset int64) error {
	length := chunkLen(f.st.Size, e.t.p.ChunkSize, idx)
	if length <= 0 {
		return nil
	}
	buf := make([]byte, length) // 有界缓冲：每 worker 同时最多一个分块在内存

	if e.t.p.Kind == KindDownload {
		src, err := ch.sc.Open(f.st.Remote)
		if err != nil {
			return fmt.Errorf("打开远端文件失败：%w", err)
		}
		defer src.Close()
		if _, err := src.ReadAt(buf, offset); err != nil && err != io.EOF {
			return fmt.Errorf("读取远端分块失败：%w", err)
		}
		dst, err := os.OpenFile(f.st.Local, os.O_WRONLY|os.O_CREATE, 0o644)
		if err != nil {
			return mapLocalErr(err)
		}
		defer dst.Close()
		if _, err := dst.WriteAt(buf, offset); err != nil {
			return mapLocalErr(err)
		}
		return nil
	}

	src, err := os.Open(f.st.Local)
	if err != nil {
		return mapLocalErr(err)
	}
	defer src.Close()
	if _, err := src.ReadAt(buf, offset); err != nil && err != io.EOF {
		return mapLocalErr(err)
	}
	dst, err := ch.sc.OpenFile(f.st.Remote, os.O_WRONLY|os.O_CREATE)
	if err != nil {
		return fmt.Errorf("打开远端临时文件失败：%w", err)
	}
	defer dst.Close()
	if _, err := dst.WriteAt(buf, offset); err != nil {
		return fmt.Errorf("写入远端分块失败：%w", err)
	}
	return nil
}

// verifyAll 全量校验：逐文件比对两侧 SHA-256。
//
// 远端那一侧优先让**服务器自己算**（sha256sum），只回传 64 字节；只有在
// 服务器不允许执行命令、或者没有 sha256sum/shasum 时才退回 SFTP 回读。
//
// 这不是微优化：家用/办公宽带的上下行通常不对称（真机实测某台阿里云
// 上行 1MB/s、下行 140KB/s），回读校验 200MB 的包要二十多分钟，
// 用户只会以为程序卡死了。让远端算，同样 200MB 一秒内结束。
func (e *engine) verifyAll() error {
	e.t.setState(StateVerify, "")
	e.t.veriHashed.Store(0)
	// 换阶段换量纲（已哈希字节），平均速度的基线要跟着重起，
	// 否则校验速度会拿传输阶段的累计值去除，算出一个离谱的数。
	e.t.resetSpeed()

	ch, cleanup, err := dialChannel(e.ctx, e.m.pool, e.cfg, e.m.hostKeys)
	if err != nil {
		return err
	}
	defer cleanup()

	// 单独取一条连接用于"让远端算哈希"。拿不到就全程走回读，不影响正确性。
	var execClient *ssh.Client
	if client, release, rerr := e.m.pool.AcquireRaw(e.cfg.toSSHX(e.m.hostKeys)); rerr == nil {
		execClient = client
		defer release()
	}

	for _, f := range e.t.files {
		if f.skipped || f.st.Size == 0 {
			continue
		}
		if err := e.ctx.Err(); err != nil {
			return err
		}
		e.t.current.Store(f.st.Rel)

		// 回读路径要对两侧各读一遍全量数据，大文件上耗时与传输同量级。
		// 不报进度的话界面会一直停在"校验中 0B"，用户以为卡死了。
		add := func(n int64) { e.t.veriHashed.Add(n) }
		var localHash, remoteHash [32]byte
		if e.t.p.Kind == KindUpload {
			localHash, err = hashLocal(e.ctx, f.st.Local, add)
			if err == nil {
				remoteHash, err = e.hashRemote(e.ctx, execClient, ch.sc, f.st.Remote, add)
			}
		} else {
			remoteHash, err = e.hashRemote(e.ctx, execClient, ch.sc, f.st.Remote, add)
			if err == nil {
				localHash, err = hashLocal(e.ctx, f.st.Local, add)
			}
		}
		if err != nil {
			return err
		}
		if localHash != remoteHash {
			return fmt.Errorf("%s 两侧 SHA-256 不一致", f.st.Rel)
		}
	}
	return e.ctx.Err()
}

// commitAll 提交：临时文件原子改名成正式文件（两侧同规则）。
func (e *engine) commitAll() error {
	ch, cleanup, err := dialChannel(e.ctx, e.m.pool, e.cfg, e.m.hostKeys)
	if err != nil {
		return err
	}
	defer cleanup()

	// filesDone 由 claim 游标统一记账（跳过/完成都在那里 +1），这里不再重复。
	for _, f := range e.t.files {
		if f.skipped {
			continue
		}
		if e.t.p.Kind == KindUpload {
			if err := commitRemote(ch.sc, f.st.Remote, f.st.Final); err != nil {
				// 带上相对路径：81 个文件里哪一个是坏的，用户和日志都得能看出来。
				return fmt.Errorf("%s：%w", f.st.Rel, err)
			}
		} else {
			if err := os.Rename(f.st.Local, f.st.Final); err != nil {
				return mapLocalErr(fmt.Errorf("%s：提交本地文件失败：%w", f.st.Rel, err))
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------- 帮助函数

// partPath 上传的远端临时路径：<dir>/.<name>.goshell-part。
func partPath(final string) string {
	dir, name := path.Split(path.Clean(final))
	return dir + "." + name + PartSuffix
}

func localPartPath(final string) string {
	return filepath.Join(filepath.Dir(final), "."+filepath.Base(final)+PartSuffix)
}

func relPath(base, p string, isRoot bool) string {
	if !isRoot {
		return filepath.Base(p)
	}
	r, err := filepath.Rel(base, p)
	if err != nil {
		return filepath.Base(p)
	}
	return filepath.ToSlash(r)
}

func path_Clean(p string) string { return path.Clean(p) }

func truncateLocal(p string, size int64) error {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return mapLocalErr(err)
	}
	defer f.Close()
	return f.Truncate(size)
}

// createRemoteEmpty 在远端建出一个空文件（0 字节文件的临时占位）。
//
// 不能因为"没有内容要写"就省掉这一步：提交阶段是靠 rename 临时文件
// 落地的，临时文件不存在就没法提交。截断写保证重复执行也安全。
func createRemoteEmpty(sc *sftp.Client, p string) error {
	f, err := sc.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return fmt.Errorf("创建远端空文件失败：%w", err)
	}
	return f.Close()
}

func mapLocalErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	switch {
	case containsFold(msg, "no space left"):
		return fmt.Errorf("%w：%s", errNoSpace, msg)
	case errors.Is(err, os.ErrPermission) || containsFold(msg, "permission denied"):
		return fmt.Errorf("%w：%s", errPermission, msg)
	}
	return err
}

func splitRemote(dir string) []string {
	return strings.Split(strings.Trim(dir, "/"), "/")
}

func mkdirAllRemote(sc *sftp.Client, dir string) error {
	if dir == "/" || dir == "" || dir == "." {
		return nil
	}
	parts := splitRemote(dir)
	cur := ""
	for _, p := range parts {
		cur += "/" + p
		if st, err := sc.Stat(cur); err == nil {
			if st.IsDir() {
				continue
			}
			return fmt.Errorf("远端 %s 已存在且不是目录", cur)
		}
		if err := sc.Mkdir(cur); err != nil {
			// 并发 worker 可能刚建好：再确认一次，是目录就当成功。
			if st2, err2 := sc.Stat(cur); err2 == nil && st2.IsDir() {
				continue
			}
			return fmt.Errorf("创建远端目录 %s 失败：%w", cur, err)
		}
	}
	return nil
}

// walkRemote 递归列出远端文件（pkg/sftp 的 ReadDir 返回 os.FileInfo）。
func walkRemote(ctx context.Context, sc *sftp.Client, dir string, fn func(string, os.FileInfo) error) error {
	entries, err := sc.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("读取远端目录失败：%s：%w", dir, err)
	}
	for _, en := range entries {
		p := path.Join(dir, en.Name())
		if en.IsDir() {
			if err := walkRemote(ctx, sc, p, fn); err != nil {
				return err
			}
			continue
		}
		if en.Mode().IsRegular() {
			if err := fn(p, en); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// commitRemote 远端提交：优先 posix-rename（原子覆盖），不支持时回退。
func commitRemote(sc *sftp.Client, part, final string) error {
	// 上传过程中可能残留同名正式文件：先按覆盖语义清掉（posix-rename 可覆盖，
	// 不支持的旧服务器走 Remove+Rename）。
	if err := sc.PosixRename(part, final); err == nil {
		return nil
	}
	if _, err := sc.Stat(final); err == nil {
		if err := sc.Remove(final); err != nil {
			return fmt.Errorf("覆盖远端旧文件失败：%w", err)
		}
	}
	if err := sc.Rename(part, final); err != nil {
		return fmt.Errorf("提交远端文件失败：%w", err)
	}
	return nil
}

// hashLocal 本地流式 SHA-256（1MB 有界缓冲）。
func hashLocal(ctx context.Context, p string, add func(int64)) ([32]byte, error) {
	var out [32]byte
	f, err := os.Open(p)
	if err != nil {
		return out, mapLocalErr(err)
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, verifyBufSize)
	for {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			if add != nil {
				add(int64(n))
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return out, mapLocalErr(rerr)
		}
	}
	copy(out[:], h.Sum(nil))
	return out, nil
}

// hashRemote 远端流式 SHA-256。
//
// 必须用 ReadAt 而不是 WriteTo/Read：pkg/sftp 的**顺序读**是"一个包一个
// 往返"，包大小受 MaxPacket（32KB）限制——24MB 文件就是 750 次串行 RTT，
// 30ms 的链路上要 20 秒以上，校验阶段看起来就像卡死（真机实测 180 秒
// 都没跑完）。ReadAt 在缓冲区大于一个包时会把请求拆成最多
// maxConcurrentRequests（默认 64）路并发，把 RTT 重叠起来。
// hashRemote 取远端文件的 SHA-256：优先让服务器自己算，失败再回读。
//
// 两条路径在结果上没有区别——都是远端文件在磁盘上的真实内容摘要；
// 区别只在传输量：回读要把整份文件拉回本地，远端计算只回传 64 字节十六进制。
func (e *engine) hashRemote(ctx context.Context, client *ssh.Client, sc *sftp.Client, p string, add func(int64)) ([32]byte, error) {
	if client != nil {
		if sum, ok := execSHA256(ctx, client, p); ok {
			return sum, nil
		}
	}
	return hashRemote(ctx, sc, p, add)
}

// execSHA256 让远端 shell 算文件摘要。ok=false 表示这条路不可用
// （没有执行权限、命令不存在、输出格式不对），调用方退回 SFTP 回读。
func execSHA256(ctx context.Context, client *ssh.Client, p string) ([32]byte, bool) {
	var out [32]byte
	sess, err := client.NewSession()
	if err != nil {
		return out, false
	}
	defer sess.Close()

	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	// 两条命令都试：GNU coreutils 是 sha256sum，BSD/macOS 与部分精简系统是 shasum。
	cmd := "sha256sum -- " + shellQuote(p) + " 2>/dev/null || shasum -a 256 -- " + shellQuote(p)
	go func() {
		b, err := sess.Output(cmd)
		done <- result{out: b, err: err}
	}()

	select {
	case <-ctx.Done():
		_ = sess.Close() // 让上面的 Output 立刻返回
		return out, false
	case r := <-done:
		if r.err != nil {
			return out, false
		}
		fields := strings.Fields(string(r.out))
		if len(fields) == 0 || len(fields[0]) != 64 {
			return out, false
		}
		raw, derr := hex.DecodeString(fields[0])
		if derr != nil || len(raw) != 32 {
			return out, false
		}
		copy(out[:], raw)
		return out, true
	}
}

// shellQuote 用单引号包住路径，内部单引号按 POSIX 规则转义。
// 远端路径来自用户在浏览面板里的选择，必须当数据而不是命令片段对待。
func shellQuote(p string) string {
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}

// hashRemote 回读远端文件算 SHA-256（远端不能执行命令时的兜底路径）。
//
// 必须用 ReadAt 而不是 WriteTo/Read：pkg/sftp 的**顺序读**是"一个包一个
// 往返"，包大小受 MaxPacket（32KB）限制——高延迟链路上要几百次串行 RTT，
// 校验阶段看起来就像卡死。ReadAt 在缓冲区大于一个包时会把请求拆成最多
// maxConcurrentRequests（默认 64）路并发，把 RTT 重叠起来。
func hashRemote(ctx context.Context, sc *sftp.Client, p string, add func(int64)) ([32]byte, error) {
	var out [32]byte
	src, err := sc.Open(p)
	if err != nil {
		return out, fmt.Errorf("打开远端文件失败：%w", err)
	}
	defer src.Close()

	st, err := src.Stat()
	if err != nil {
		return out, fmt.Errorf("读取远端文件信息失败：%w", err)
	}

	h := sha256.New()
	// 4MB 一块：远大于 32KB 包长，能凑满 64 路并发，又不会一次吃掉太多内存。
	buf := make([]byte, 4<<20)
	var off int64
	for off < st.Size() {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		n := int64(len(buf))
		if rest := st.Size() - off; rest < n {
			n = rest
		}
		read, rerr := src.ReadAt(buf[:n], off)
		if read > 0 {
			h.Write(buf[:read])
			if add != nil {
				add(int64(read))
			}
			off += int64(read)
		}
		if rerr != nil && rerr != io.EOF {
			return out, rerr
		}
		if read == 0 {
			break
		}
	}
	copy(out[:], h.Sum(nil))
	return out, nil
}

// hashWriter 把远端读出的字节喂给 SHA-256，同时校验 ctx。
type hashWriter struct {
	h   interface{ Write(p []byte) (int, error) }
	ctx context.Context
	// add 上报已哈希字节数，供界面显示校验进度（可为 nil）。
	add func(int64)
}

func (w *hashWriter) Write(b []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	w.h.Write(b)
	if w.add != nil {
		w.add(int64(len(b)))
	}
	return len(b), nil
}

func humanBytes(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	v := float64(n)
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%dB", n)
	}
	return fmt.Sprintf("%.1f%s", v, units[i])
}
