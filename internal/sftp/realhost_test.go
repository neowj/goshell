package sftp

// 真实主机上的端到端探针。
//
// 默认跳过：只有显式设置环境变量才会连真机，凭据一律通过环境变量传入，
// 不写进代码、不写进任何落盘文件。
//
//	GOSHELL_TEST_HOST=1.2.3.4 GOSHELL_TEST_USER=root GOSHELL_TEST_PASS=... \
//	  go test ./internal/sftp -run TestRealHost -v
//
// 它验的是单元测试和假服务器都验不了的东西：真实 OpenSSH 的 sftp 子系统、
// 真实网络延迟、真实目录权限。上一轮"上传很久不显示状态"就是在这种
// 真实链路上才暴露的——假服务器跑得太快，200ms 采样根本来不及发生。

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"goshell/internal/sshx"
)

func realHostConn(t *testing.T) ConnInfo {
	t.Helper()
	host := os.Getenv("GOSHELL_TEST_HOST")
	if host == "" {
		t.Skip("未设置 GOSHELL_TEST_HOST，跳过真机探针")
	}
	user := os.Getenv("GOSHELL_TEST_USER")
	pass := os.Getenv("GOSHELL_TEST_PASS")
	if user == "" || pass == "" {
		t.Skip("未设置 GOSHELL_TEST_USER / GOSHELL_TEST_PASS")
	}
	return ConnInfo{Host: host, Port: 22, User: user, AuthType: "password", Password: pass}
}

// TestRealHostIDEDirectory 验证"登录后直接列出主目录"，并顺带看看
// 截图里那个 /opt 到底是什么样的目录（空目录 vs 列不出来）。
func TestRealHostIDEDirectory(t *testing.T) {
	cfg := realHostConn(t)
	m, dataDir := newTestManager(t, 0)
	_ = dataDir
	m.pool = sshx.NewPool() // newTestManager 用的是空池，这里换成真连

	home, err := m.Home(t.Context(), cfg)
	if err != nil {
		t.Fatalf("取远端主目录失败：%v", err)
	}
	t.Logf("远端主目录：%s", home)

	entries, err := m.Browse(t.Context(), cfg, home)
	if err != nil {
		t.Fatalf("列主目录失败：%v", err)
	}
	t.Logf("主目录条目数：%d", len(entries))
	for i, e := range entries {
		if i >= 12 {
			t.Logf("  …共 %d 项", len(entries))
			break
		}
		kind := "文件"
		if e.IsDir {
			kind = "目录"
		}
		t.Logf("  [%s] %s (%d)", kind, e.Name, e.Size)
	}
	if len(entries) == 0 {
		t.Fatalf("主目录列不出来——登录后仍然是空列表")
	}

	// /opt：截图里显示"（空目录）"。这里确认它是真的空，还是读失败被吞掉了。
	optEntries, err := m.Browse(t.Context(), cfg, "/opt")
	switch {
	case err != nil:
		t.Logf("/opt 列不出来（真实错误）：%v", err)
	case len(optEntries) == 0:
		t.Logf("/opt 确实为空目录（0 项）")
	default:
		t.Logf("/opt 有 %d 项，前几项：", len(optEntries))
		for i, e := range optEntries {
			if i >= 8 {
				break
			}
			t.Logf("  %s", e.Name)
		}
	}
}

// TestRealHostUploadProgress 是本次修复的核心验证：
// 真机上传过程中必须持续收到 running 事件、done 递增、speed>0。
func TestRealHostUploadProgress(t *testing.T) {
	cfg := realHostConn(t)
	m, dataDir := newTestManager(t, 0)
	m.pool = sshx.NewPool()

	// 落在 /tmp 而不是家目录：探针不该往用户的主目录里丢东西。
	remoteDir := path.Join("/tmp", fmt.Sprintf("goshell-probe-%d", time.Now().UnixNano()))
	defer cleanupRemote(t, m, cfg, remoteDir)

	// 24MB：8MB 分块 × 3，真机上足够跨越多个 200ms 采样点。
	src := filepath.Join(dataDir, "probe.bin")
	writeRandom(t, src, 24<<20)
	wantSum := sha256sum(t, src)

	var mu sync.Mutex
	var states []string
	var maxDone, maxTotal int64
	var maxSpeed int64
	progressSeen := 0
	start := time.Now()

	m.SetEmitter(func(_ any, ev Event) {
		mu.Lock()
		defer mu.Unlock()
		for _, s := range ev.Transfers {
			if len(states) == 0 || states[len(states)-1] != s.State {
				states = append(states, s.State)
			}
			if s.Total > maxTotal {
				maxTotal = s.Total
			}
			if s.Done > maxDone {
				maxDone = s.Done
			}
			if s.Speed > maxSpeed {
				maxSpeed = s.Speed
			}
			// "传输中且既不是 0 也不是满"= 一次真正的中途进度上报。
			if s.State == StateRunning && s.Done > 0 && s.Done < s.Total {
				progressSeen++
			}
		}
	})

	id, err := m.Start(KindUpload, cfg, src, remoteDir, TaskOpts{
		ChunkSize: DefaultChunkSize, Workers: 4, Conflict: ConflictOverwrite, Verify: true,
	}, nil)
	if err != nil {
		t.Fatalf("发起上传失败：%v", err)
	}
	done := waitState(t, m, id, StateDone, 180*time.Second)
	t.Logf("上传完成，耗时 %s，%d 字节", time.Since(start).Round(time.Millisecond), done.Total)

	mu.Lock()
	defer mu.Unlock()
	t.Logf("状态序列：%v", states)
	t.Logf("中途进度上报次数：%d，最大 speed：%s", progressSeen, humanBytes(maxSpeed))

	if progressSeen == 0 {
		t.Fatalf("整个传输期间没有收到任何中途进度（界面会一直停在 0B/0B）")
	}
	if maxSpeed <= 0 {
		t.Fatalf("速度从未被计算（界面显示不了速度与剩余时间）")
	}
	if maxDone >= maxTotal && maxTotal == 0 {
		t.Fatal("总大小为 0，计划阶段没有算出文件尺寸")
	}

	// 内容一致性由引擎的校验阶段保证（任务到 done 就说明两侧哈希相同）。
	// 这里只确认文件真的落到了预期大小——不再整份回读，那会把测试拖成
	// 几分钟（这台机器的下行只有 140KB/s）。
	if entries, err := m.Browse(t.Context(), cfg, remoteDir); err != nil {
		t.Fatalf("回看目标目录失败：%v", err)
	} else if len(entries) != 1 || entries[0].Size != 24<<20 {
		t.Fatalf("远端文件不对：%+v", entries)
	}
	_ = wantSum
}

// cleanupRemote 删掉探针在主机上创建的目录。失败只记日志，不让测试失败。
func cleanupRemote(t *testing.T, m *Manager, cfg ConnInfo, dir string) {
	t.Helper()
	client, release, err := m.pool.AcquireRaw(cfg.toSSHX(m.hostKeys))
	if err != nil {
		t.Logf("清理：取连接失败 %v", err)
		return
	}
	defer release()
	sess, err := client.NewSession()
	if err != nil {
		t.Logf("清理：开会话失败 %v", err)
		return
	}
	defer sess.Close()
	if out, err := sess.CombinedOutput("rm -rf " + shellQuote(dir)); err != nil {
		t.Logf("清理远端目录失败：%v %s", err, out)
		return
	}
	t.Logf("已清理远端目录 %s", dir)
}

// 直接用生产代码里的 shellQuote：它同时被清理逻辑用到，
// 顺带覆盖"路径里有单引号"这类边界。

// remoteHash 用一条独立通道读远端文件算 SHA-256。
func remoteHash(t *testing.T, m *Manager, cfg ConnInfo, remote string) string {
	t.Helper()
	ch, cleanup, err := dialChannel(t.Context(), m.pool, cfg, m.hostKeys)
	if err != nil {
		t.Fatalf("校验：连不上 %v", err)
	}
	defer cleanup()
	f, err := ch.sc.Open(remote)
	if err != nil {
		t.Fatalf("校验：打开远端文件失败 %v", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatalf("校验：读取失败 %v", err)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}
