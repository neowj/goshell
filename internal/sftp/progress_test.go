package sftp

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestUpdateSpeedComputesRate 锁定速度采样本身。
//
// 这个数字直接显示在界面上（"12.3MB/s · 剩余 40s"）。算错的话用户会看到
// 速度为 0 或者天文数字，ETA 跟着变成负数——比不显示更糟。
func TestUpdateSpeedComputesRate(t *testing.T) {
	task := &Task{p: taskPersist{State: StateRunning}}
	task.resetSpeed()

	task.done.Store(0)
	task.updateSpeed() // 只建立基线

	task.done.Store(10 << 20) // 10MB
	time.Sleep(1200 * time.Millisecond)
	task.updateSpeed()

	got := task.speed.Load()
	// 1.2s 内 10MB → 约 8.3MB/s。只校验数量级：测试机负载会让耗时抖动，
	// 但不会差一个数量级。太短（<1s）时按设计不发布速度，所以这里必须
	// 跨过 speedMinWindow。
	if got < 3<<20 || got > 40<<20 {
		t.Fatalf("速度采样明显偏离（1.2s 走了 10MB，期望约 8MB/s），实际 %d B/s", got)
	}
}

// TestSpeedResetsWhenNotRunning 暂停/结束后速度必须归零，
// 否则横幅上会一直挂着"12MB/s"而进度条不动——看起来像卡住。
func TestSpeedResetsWhenNotRunning(t *testing.T) {
	m, dataDir := newTestManager(t, 0)
	_ = dataDir

	task := &Task{p: taskPersist{ID: "t1", Kind: KindUpload, State: StateRunning, ChunkSize: DefaultChunkSize}}
	m.mu.Lock()
	m.tasks["t1"] = task
	m.order = append(m.order, "t1")
	m.mu.Unlock()
	task.speed.Store(5 << 20)

	task.setState(StatePaused, "")
	m.tickProgress()

	if got := task.speed.Load(); got != 0 {
		t.Fatalf("非活动任务的速度应清零，实际 %d", got)
	}
}

// TestStartPushesRunningEvent 是这次"上传很久不显示状态"的回归用例。
//
// 约定：任务一被调度就必须推一条 running 事件，之后的进度由 200ms 心跳
// 持续推送。以前 Start 只推了一条 queued，而调度、分块完成、校验全都不发
// 事件——前端于是永远停在"排队中 · 0B / 0B"，直到任务结束才跳变。
func TestStartPushesRunningEvent(t *testing.T) {
	port, stop := startTestSFTP(t)
	defer stop()

	m, dataDir := newTestManager(t, port)

	var mu sync.Mutex
	var seen []string
	gotRunning := make(chan struct{}, 1)
	m.SetEmitter(func(_ any, ev Event) {
		mu.Lock()
		for _, s := range ev.Transfers {
			seen = append(seen, s.State)
			if s.State == StateRunning {
				select {
				case gotRunning <- struct{}{}:
				default:
				}
			}
		}
		mu.Unlock()
	})

	src := filepath.Join(dataDir, "payload.bin")
	writeRandom(t, src, 12<<20)
	// remote 是**目标目录**：引擎会把本地文件名拼到它下面。
	remote := t.TempDir()
	remoteFile := filepath.Join(remote, "payload.bin")

	id, err := m.Start(KindUpload, testConn(port), src, remote, TaskOpts{
		ChunkSize: DefaultChunkSize, Workers: 2, Conflict: ConflictOverwrite, Verify: true,
	}, nil)
	if err != nil {
		t.Fatalf("发起上传失败：%v", err)
	}

	select {
	case <-gotRunning:
	case <-time.After(5 * time.Second):
		mu.Lock()
		states := append([]string(nil), seen...)
		mu.Unlock()
		t.Fatalf("任务开始后没有推送 running 状态（界面会一直显示排队中）；已收到状态序列：%v", states)
	}

	waitState(t, m, id, StateDone, 30*time.Second)

	mu.Lock()
	defer mu.Unlock()
	if len(seen) == 0 {
		t.Fatal("没有收到任何进度事件")
	}
	if seen[0] != StateQueued {
		t.Fatalf("第一条事件应反映入队状态，实际 %q", seen[0])
	}
	// 目标文件必须真的落到位（事件修复不能掩盖传输本身的问题）。
	if st, err := os.Stat(remoteFile); err != nil || st.Size() != 12<<20 {
		t.Fatalf("远端文件不完整：err=%v", err)
	}
}
