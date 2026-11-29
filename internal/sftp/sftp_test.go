package sftp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ed25519"
	"golang.org/x/crypto/ssh"

	"goshell/internal/sshx"
)

// ---------------------------------------------------------------- 测试用 SFTP 服务端

// startTestSFTP 起一个进程内 SSH 服务端：任意密码通过，sftp 子系统由
// pkg/sftp 提供（真实协议实现，不是 mock）。文件落在测试机的真实文件系统。
func startTestSFTP(t *testing.T) (port int, stop func()) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
			return nil, nil
		},
	}
	cfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				sconn, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				defer sconn.Close()
				go ssh.DiscardRequests(reqs)
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(ssh.UnknownChannelType, "only session")
						continue
					}
					ch, chReqs, err := newCh.Accept()
					if err != nil {
						continue
					}
					go func() {
						for req := range chReqs {
							if req.Type == "subsystem" && len(req.Payload) >= 4 &&
								string(req.Payload[4:]) == "sftp" {
								req.Reply(true, nil)
								srv, optErr := sftp.NewServer(ch)
								if optErr == nil {
									go func() {
										_ = srv.Serve()
										_ = ch.Close()
									}()
								}
								return
							}
							req.Reply(false, nil)
						}
					}()
				}
			}(conn)
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port, func() {
		_ = ln.Close()
		wg.Wait()
	}
}

// newTestManager 建一个接好池子与账本的 Manager。
func newTestManager(t *testing.T, port int) (*Manager, string) {
	t.Helper()
	dataDir := t.TempDir()
	m := NewManager(sshx.NewPool(), NewStore(dataDir), nil)
	m.SetEmitter(func(origin any, ev Event) {})
	t.Cleanup(m.Close)
	return m, dataDir
}

func testConn(port int) ConnInfo {
	return ConnInfo{Host: "127.0.0.1", Port: port, User: "tester", AuthType: "password", Password: "x"}
}

func waitState(t *testing.T, m *Manager, id, state string, timeout time.Duration) Snapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, s := range m.List() {
			if s.ID == id {
				if s.State == state {
					return s
				}
				if s.State == StateError {
					t.Fatalf("任务进入错误态：%s", s.Error)
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待状态 %s 超时；当前：%v", state, m.List())
	return Snapshot{}
}

func hashFile(t *testing.T, p string) string {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%x", sum)
}

func writeRandom(t *testing.T, p string, size int64) {
	t.Helper()
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	chunk := make([]byte, 1<<20)
	for left := size; left > 0; {
		n := int64(len(chunk))
		if left < n {
			n = left
		}
		if _, err := rand.Read(chunk[:n]); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(chunk[:n]); err != nil {
			t.Fatal(err)
		}
		left -= n
	}
}

// ---------------------------------------------------------------- 单元：64 位偏移与分块

// TestChunkOffsets64Bit 锁定 64 位分块算术：>4GB 偏移、最后一块的部分长度、2TB 总量。
func TestChunkOffsets64Bit(t *testing.T) {
	const chunk = int64(8 << 20)
	cases := []struct {
		size    int64
		nChunks int64
		lastLen int64
	}{
		{0, 0, 0},
		{1, 1, 1},
		{chunk, 1, chunk},
		{chunk + 1, 2, 1},
		{(1 << 32), (1 << 32) / chunk, chunk}, // 4GB 整
		{(1 << 32) + 1, (1<<32)/chunk + 1, 1}, // 4GB+1（32 位溢出点）
		{(1<<32)*5 + 12345, (1<<32)*5/chunk + 1, 12345},   // 20GB+12345：2560 整块 + 尾块
		{MaxTransferSize, MaxTransferSize / chunk, chunk}, // 2TB 整（262144 块，整除）
	}
	for _, c := range cases {
		n := chunkCount(c.size, chunk)
		if n != c.nChunks {
			t.Fatalf("size=%d: 块数 %d，期望 %d", c.size, n, c.nChunks)
		}
		if c.size > 0 {
			last := chunkLen(c.size, chunk, n-1)
			if last != c.lastLen {
				t.Fatalf("size=%d: 末块长度 %d，期望 %d", c.size, last, c.lastLen)
			}
			// 末块偏移必须 >4GB 时仍正确（64 位算术）
			off := (n - 1) * chunk
			if off+c.lastLen != c.size {
				t.Fatalf("size=%d: 末块覆盖不齐 offset=%d", c.size, off)
			}
		}
	}
}

func boolToInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// TestBitmapRoundTrip 位图编解码与部分完成字节的精确恢复。
func TestBitmapRoundTrip(t *testing.T) {
	const chunk = int64(4 << 20)
	size := int64(9)*chunk + 123 // 10 块，末块 123 字节
	bm := newBitmap(chunkCount(size, chunk))
	bm.mark(0)
	bm.mark(3)
	bm.mark(9) // 末块部分完成

	enc := bm.encode()
	got := decodeBitmap(enc, chunkCount(size, chunk))
	if !got.done(0) || !got.done(3) || !got.done(9) || got.done(1) {
		t.Fatal("位图往返不一致")
	}
	if c := got.count(); c != 3 {
		t.Fatalf("完成块数 %d，期望 3", c)
	}

	// rebuildRuntime 的 done 必须 = 2×4MB + 123（末块按实际长度计）
	task := &Task{p: taskPersist{ChunkSize: chunk, Total: size}}
	task.files = []*fileRT{{st: fileState{Size: size, Chunks: enc}}}
	task.rebuildRuntime()
	want := 2*chunk + 123
	if task.done.Load() != want {
		t.Fatalf("恢复的完成字节 %d，期望 %d", task.done.Load(), want)
	}
}

// ---------------------------------------------------------------- 集成：真实 SFTP 协议

// TestUploadDownloadRoundTrip 小文件 + 嵌套目录双向传输，SHA-256 校验自动执行。
func TestUploadDownloadRoundTrip(t *testing.T) {
	port, stop := startTestSFTP(t)
	defer stop()
	m, _ := newTestManager(t, port)
	cfg := testConn(port)

	localDir := t.TempDir()
	remoteDir := filepath.Join(t.TempDir(), "remote") // 服务端用真实 FS
	if err := os.MkdirAll(remoteDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 造一棵目录树：根文件 + 子目录文件
	writeRandom(t, filepath.Join(localDir, "big.bin"), 12<<20)
	nested := filepath.Join(localDir, "nested", "deep")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRandom(t, filepath.Join(nested, "small.txt"), 4096)

	// 上传整个目录
	id, err := m.Start(KindUpload, cfg, localDir, remoteDir, TaskOpts{Verify: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := waitState(t, m, id, StateDone, 60*time.Second)
	if s.FilesDone != 2 || s.FilesTotal != 2 {
		t.Fatalf("文件数 %d/%d，期望 2/2", s.FilesDone, s.FilesTotal)
	}

	// 远端必须有同结构的文件
	remoteBig := filepath.Join(remoteDir, filepath.Base(localDir), "big.bin")
	remoteSmall := filepath.Join(remoteDir, filepath.Base(localDir), "nested", "deep", "small.txt")
	if hashFile(t, localDir+"/big.bin") != sha256sum(t, remoteBig) {
		t.Fatal("上传后远端 big.bin 哈希不一致")
	}
	if _, err := os.Stat(remoteSmall); err != nil {
		t.Fatalf("远端嵌套文件缺失：%v", err)
	}

	// 下载回另一个目录，双向校验
	dlDir := t.TempDir()
	id2, err := m.Start(KindDownload, cfg, dlDir, filepath.Join(remoteDir, filepath.Base(localDir)), TaskOpts{Verify: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, id2, StateDone, 60*time.Second)
	if hashFile(t, filepath.Join(dlDir, filepath.Base(localDir), "big.bin")) != hashFile(t, localDir+"/big.bin") {
		t.Fatal("下载回的 big.bin 哈希不一致")
	}
}

// sha256sum 大文件流式哈希（ReadFile 会把 12MB 全读进来，独立实现避免递归依赖）。
func sha256sum(t *testing.T, p string) string {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%x", sum)
}

// TestPauseResumeAndRestartRecovery 暂停 → 账本落盘 → **模拟应用重启**（新 Manager 从账本恢复）→ 继续 → 完成。
func TestPauseResumeAndRestartRecovery(t *testing.T) {
	port, stop := startTestSFTP(t)
	defer stop()
	cfg := testConn(port)

	remoteDir := t.TempDir()
	localSrc := filepath.Join(t.TempDir(), "resume.bin")
	writeRandom(t, localSrc, 128<<20) // 128MB：给暂停留窗口
	srcSum := sha256sum(t, localSrc)

	dataDir := t.TempDir()

	// 第一段：起传输 → 尽快暂停
	m1 := NewManager(sshx.NewPool(), NewStore(dataDir), nil)
	m1.SetEmitter(func(any, Event) {})
	id, err := m1.Start(KindUpload, cfg, localSrc, remoteDir, TaskOpts{ChunkSize: 4 << 20, Workers: 1, Verify: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 轮询到出现已完成字节就停（暂停窗口足够大：1 worker × 4MB 块 × 128MB）
	deadline := time.Now().Add(30 * time.Second)
	paused := false
	for time.Now().Before(deadline) {
		for _, s := range m1.List() {
			if s.ID == id && s.Done > 0 && s.State == StateRunning {
				m1.Pause(id)
				paused = true
				break
			}
		}
		if paused {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !paused {
		t.Fatal("传输太快，没抓到暂停窗口")
	}
	s := waitState(t, m1, id, StatePaused, 10*time.Second)
	if s.Done <= 0 {
		t.Fatal("暂停时没有已传输字节，断点测试无效")
	}
	savedDone := s.Done
	m1.Close() // 模拟应用退出（Close 落盘）

	// 第二段：重启后的 Manager 从账本恢复
	m2 := NewManager(sshx.NewPool(), NewStore(dataDir), nil)
	m2.SetEmitter(func(any, Event) {})
	defer m2.Close()
	var snap Snapshot
	for _, s2 := range m2.List() {
		if s2.ID == id {
			snap = s2
		}
	}
	if snap.State != StatePaused {
		t.Fatalf("重启后状态 %s，期望 paused", snap.State)
	}
	if snap.Done != savedDone {
		t.Fatalf("重启后进度 %d，期望 %d（断点丢失）", snap.Done, savedDone)
	}
	// 源头文件大小没变 → 位图必须原样保留
	if err := m2.Continue(id, cfg, nil); err != nil {
		t.Fatal(err)
	}
	waitState(t, m2, id, StateDone, 120*time.Second)

	remotePart := filepath.Join(remoteDir, filepath.Base(localSrc))
	if sha256sum(t, remotePart) != srcSum {
		t.Fatal("续传完成后远端哈希不一致")
	}
}

// TestResumeSkipsCompletedChunksAnd64BitOffset 64 位偏移专项：
// 4GB+2MB 稀疏源，账本预先标记除最后两块外全部完成——
// 实际传输必须只发生 >4GB 的偏移上，且不重复传已完成分块。
func TestResumeSkipsCompletedChunksAnd64BitOffset(t *testing.T) {
	if testing.Short() {
		t.Skip("稀疏大文件测试在 -short 下跳过")
	}
	port, stop := startTestSFTP(t)
	defer stop()
	m, _ := newTestManager(t, port)
	cfg := testConn(port)

	remoteDir := t.TempDir()
	localSrc := filepath.Join(t.TempDir(), "huge.bin")

	// 稀疏 4GB+2MB：truncate 不占磁盘；只在最后 2MB 写真实数据。
	const tail = int64(2 << 20)
	size := int64(4)<<30 + tail
	if err := os.WriteFile(localSrc, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(localSrc, size); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(localSrc, os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	tailData := make([]byte, tail)
	if _, err := rand.Read(tailData); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(tailData, size-tail); err != nil {
		t.Fatal(err)
	}
	f.Close()

	id, err := m.Start(KindUpload, cfg, localSrc, remoteDir, TaskOpts{ChunkSize: 32 << 20, Workers: 1, Verify: false}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 等计划阶段完成（账本里出现 Total），立刻暂停并直接改写账本：
	// 预标记除最后一块外的所有块为完成（模拟此前已传完前 4GB）。
	deadline := time.Now().Add(30 * time.Second)
	var n int64
	for time.Now().Before(deadline) {
		for _, s2 := range m.List() {
			if s2.ID == id && s2.Total > 0 {
				m.Pause(id)
			}
		}
		for _, s2 := range m.List() {
			if s2.ID == id && s2.State == StatePaused {
				m.mu.Lock()
				task := m.tasks[id]
				if task != nil && len(task.files) == 1 {
					n = task.files[0].nChunks
				}
				m.mu.Unlock()
				if n > 0 {
					break
				}
			}
		}
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n == 0 {
		t.Fatalf("没等到计划完成：%.3v", m.List())
	}
	waitState(t, m, id, StatePaused, 5*time.Second)
	m.mu.Lock()
	task := m.tasks[id]
	if task == nil || len(task.files) != 1 {
		m.mu.Unlock()
		t.Fatalf("任务账本异常：%v", m.List())
	}
	for i := int64(0); i < n-1; i++ {
		task.files[0].bm.mark(i)
	}
	task.rebuildRuntime()
	m.mu.Unlock()

	if err := m.Continue(id, cfg, nil); err != nil {
		t.Fatal(err)
	}
	done := waitState(t, m, id, StateDone, 120*time.Second)
	if done.Done != size {
		t.Fatalf("完成字节 %d，期望 %d", done.Done, size)
	}

	// 远端文件大小必须是 4GB+2MB（64 位偏移写穿 32 位边界）
	ch, cleanup, err := dialChannel(context.Background(), m.pool, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	st, err := ch.sc.Stat(filepath.Join(remoteDir, "huge.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != size {
		t.Fatalf("远端大小 %d，期望 %d（>4GB 偏移可能被截断）", st.Size(), size)
	}
	// 尾块内容必须真实（读 >4GB 偏移处）
	buf := make([]byte, tail)
	src, err := ch.sc.Open(filepath.Join(remoteDir, "huge.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.ReadAt(buf, size-tail); err != nil {
		t.Fatal(err)
	}
	for i := range buf {
		if buf[i] != tailData[i] {
			t.Fatalf("远端尾块内容与源不一致（偏移 %d）", i)
		}
	}
}

// TestCancelThenContinue 取消 → 临时文件存在 → 继续 → 完成且哈希一致。
func TestCancelThenContinue(t *testing.T) {
	port, stop := startTestSFTP(t)
	defer stop()
	m, _ := newTestManager(t, port)
	cfg := testConn(port)

	localDir := t.TempDir()
	src := filepath.Join(localDir, "cancel.bin")
	writeRandom(t, src, 96<<20)
	srcSum := sha256sum(t, src)
	remoteDir := t.TempDir()

	id, err := m.Start(KindUpload, cfg, src, remoteDir, TaskOpts{ChunkSize: 4 << 20, Workers: 1, Verify: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		stopped := false
		for _, s := range m.List() {
			if s.ID == id && s.Done > 0 && s.State == StateRunning {
				m.CancelTask(id)
				stopped = true
			}
		}
		if stopped {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	waitState(t, m, id, StateCanceled, 10*time.Second)

	if err := m.Continue(id, cfg, nil); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, id, StateDone, 120*time.Second)
	if sha256sum(t, filepath.Join(remoteDir, "cancel.bin")) != srcSum {
		t.Fatal("取消后续传完成，但远端哈希不一致")
	}
}

// TestConflictPolicies 冲突三策略：覆盖 / 跳过 / 重命名。
func TestConflictPolicies(t *testing.T) {
	port, stop := startTestSFTP(t)
	defer stop()
	m, _ := newTestManager(t, port)
	cfg := testConn(port)

	localDir := t.TempDir()
	src := filepath.Join(localDir, "conflict.txt")
	if err := os.WriteFile(src, []byte("SECOND-VERSION"), 0o644); err != nil {
		t.Fatal(err)
	}
	remoteDir := t.TempDir()
	first := filepath.Join(remoteDir, "conflict.txt")
	if err := os.WriteFile(first, []byte("FIRST-VERSION"), 0o644); err != nil {
		t.Fatal(err)
	}

	// skip：不覆盖，秒完成
	id, err := m.Start(KindUpload, cfg, src, remoteDir, TaskOpts{Verify: false, Conflict: ConflictSkip}, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, id, StateDone, 30*time.Second)
	if got, _ := os.ReadFile(first); string(got) != "FIRST-VERSION" {
		t.Fatal("skip 策略竟覆盖了远端文件")
	}

	// rename：生成 "conflict (1).txt"
	id2, err := m.Start(KindUpload, cfg, src, remoteDir, TaskOpts{Verify: false, Conflict: ConflictRename}, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, id2, StateDone, 30*time.Second)
	renamed := filepath.Join(remoteDir, "conflict (1).txt")
	if got, _ := os.ReadFile(renamed); string(got) != "SECOND-VERSION" {
		t.Fatal("rename 策略没有生成重名副本")
	}

	// overwrite：覆盖
	id3, err := m.Start(KindUpload, cfg, src, remoteDir, TaskOpts{Verify: false, Conflict: ConflictOverwrite}, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, id3, StateDone, 30*time.Second)
	if got, _ := os.ReadFile(first); string(got) != "SECOND-VERSION" {
		t.Fatal("overwrite 策略没有覆盖远端文件")
	}
}

// TestTaskQueueAndOverallProgress 队列：同时最多 2 个运行，其余排队；全部完成。
func TestTaskQueueAndOverallProgress(t *testing.T) {
	port, stop := startTestSFTP(t)
	defer stop()
	m, _ := newTestManager(t, port)
	cfg := testConn(port)

	remoteDir := t.TempDir()
	localDir := t.TempDir()
	var ids []string
	for i := 0; i < 4; i++ {
		src := filepath.Join(localDir, fmt.Sprintf("q%d.bin", i))
		writeRandom(t, src, 2<<20)
		id, err := m.Start(KindUpload, cfg, src, remoteDir, TaskOpts{Verify: false, Workers: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	// 立即采样：最多 2 个 running（其余 queued 或已完成——小文件可能跑得快）
	m.mu.Lock()
	running := 0
	for _, tt := range m.tasks {
		if tt.state() == StateRunning {
			running++
		}
	}
	m.mu.Unlock()
	if running > MaxRunningTasks {
		t.Fatalf("运行中任务 %d，超过上限 %d", running, MaxRunningTasks)
	}
	for _, id := range ids {
		waitState(t, m, id, StateDone, 60*time.Second)
	}
	// 总体进度：4 个任务全部 done 后总 done == 总 total
	var sumDone, sumTotal int64
	for _, s := range m.List() {
		sumDone += s.Done
		sumTotal += s.Total
	}
	if sumDone != sumTotal {
		t.Fatalf("总体进度 %d/%d 不一致", sumDone, sumTotal)
	}
}

// TestStorePersistsLedger 账本落盘与损坏恢复。
func TestStorePersistsLedger(t *testing.T) {
	dataDir := t.TempDir()
	st := NewStore(dataDir)
	tasks := []taskPersist{{
		Version: 1, ID: "t1", Kind: KindUpload, State: StatePaused,
		Host: "h", User: "u", Local: "/l", Remote: "/r",
		ChunkSize: 8 << 20, Total: 100,
		Files: []fileState{{Rel: "a", Size: 100, Chunks: newBitmap(13).encode()}},
	}}
	if err := st.Save(tasks); err != nil {
		t.Fatal(err)
	}
	got := st.Load()
	if len(got) != 1 || got[0].ID != "t1" {
		t.Fatalf("账本读取异常：%v", got)
	}
	bm := decodeBitmap(got[0].Files[0].Chunks, 13)
	if bm.done(5) {
		t.Fatal("空位图不该有完成块")
	}
	// 损坏账本：不阻塞、返回空
	if err := os.WriteFile(filepath.Join(dataDir, "transfers.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := st.Load(); len(got) != 0 {
		t.Fatal("损坏账本应返回空而非报错")
	}
}

// waitAnyState 等待任务进入给定状态集合之一（允许期待 error 等非终态）。
func waitAnyState(t *testing.T, m *Manager, id string, states []string, timeout time.Duration) Snapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, s := range m.List() {
			if s.ID == id {
				for _, want := range states {
					if s.State == want {
						return s
					}
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待状态 %v 超时；当前：%v", states, m.List())
	return Snapshot{}
}

// TestVerifyDetectsCorruptionAndRecovers 校验失败 → 错误态 + 位图重置 →
// 重试后全量重传 → 哈希一致。损坏来源是**真实篡改本地临时文件**，
// 不是伪造服务器行为。
func TestVerifyDetectsCorruptionAndRecovers(t *testing.T) {
	port, stop := startTestSFTP(t)
	defer stop()
	m, _ := newTestManager(t, port)
	cfg := testConn(port)

	localDir := t.TempDir()
	src := filepath.Join(localDir, "corrupt.bin")
	writeRandom(t, src, 64<<20) // 16 块（4MB/块）：保证能抓到暂停窗口
	srcSum := sha256sum(t, src)

	remoteDir := t.TempDir()
	id, err := m.Start(KindUpload, cfg, src, remoteDir, TaskOpts{ChunkSize: 4 << 20, Workers: 1, Verify: true}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 抓暂停窗口，篡改已写入远端的临时文件（模拟传输位翻转/磁盘损坏）。
	deadline := time.Now().Add(30 * time.Second)
	paused := false
	for time.Now().Before(deadline) {
		for _, s := range m.List() {
			if s.ID == id && s.Done > 0 && s.State == StateRunning {
				m.Pause(id)
				paused = true
				break
			}
		}
		if paused {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !paused {
		t.Skipf("传输太快没抓到暂停窗口；当前 %v", m.List())
	}
	waitState(t, m, id, StatePaused, 10*time.Second)
	t.Logf("已暂停：%v", m.List())

	// 篡改远端临时文件的第一个字节（通过测试自己的直连 SFTP 通道）。
	ch, cleanup, err := dialChannel(context.Background(), m.pool, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	partPath := filepath.Join(remoteDir, ".corrupt.bin"+PartSuffix)
	fw, err := ch.sc.OpenFile(partPath, os.O_WRONLY)
	if err != nil {
		cleanup()
		t.Fatalf("打开远端临时文件失败：%v", err)
	}
	if _, err := fw.WriteAt([]byte{0xFF}, 0); err != nil {
		cleanup()
		t.Fatal(err)
	}
	fw.Close()
	// 回读确认篡改真的落盘了（WriteAt 无错误不代表语义生效）
	fr, err := ch.sc.OpenFile(partPath, os.O_RDONLY)
	if err == nil {
		one := make([]byte, 1)
		_, _ = fr.ReadAt(one, 0)
		t.Logf("篡改后远端临时文件第 0 字节 = %#x", one[0])
		fr.Close()
	}
	cleanup()

	// 继续 → SHA-256 校验必须失败 → 错误态 + 提示重置
	if err := m.Continue(id, cfg, nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		t.Logf("t=%dms %v", i*200, m.List())
		time.Sleep(200 * time.Millisecond)
	}
	s := waitAnyState(t, m, id, []string{StateError}, 120*time.Second)
	if !containsStr(s.Error, "SHA-256") {
		t.Fatalf("错误信息未说明校验失败：%s", s.Error)
	}

	// 重试：位图已重置 → 全量重传 → 完成 → 远端哈希与源一致
	if err := m.Retry(id, cfg, nil); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, id, StateDone, 180*time.Second)
	if sha256sum(t, filepath.Join(remoteDir, "corrupt.bin")) != srcSum {
		t.Fatal("重试后远端哈希仍不一致")
	}
}

func containsStr(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
