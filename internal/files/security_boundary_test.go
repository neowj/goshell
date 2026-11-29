package files

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPreviewRequiresAuthorization 锁定预览与 Read 同一道授权边界。
// Preview 整份读取二进制并 base64 返回——不设防的话 file.open
// 就是一条任意文件读取通道，比文本分支更值得防。
func TestPreviewRequiresAuthorization(t *testing.T) {
	s := NewService()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.png") // png 走 image 预览分支
	if err := os.WriteFile(secret, []byte("\x89PNG-not-really"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Preview(secret); err == nil {
		t.Fatal("未授权路径的预览竟然成功了——任意文件读取漏洞仍在")
	}

	// 授权该目录后必须可用（正常路径不受影响）。
	s.AddRoot(outside)
	pv, err := s.Preview(secret)
	if err != nil {
		t.Fatalf("授权后预览失败：%v", err)
	}
	if pv.Path != filepath.Clean(secret) {
		t.Errorf("预览路径不对：%s", pv.Path)
	}
}

// TestRunWithTimeoutReleasesHeldPipe 锁定超时后不再泄漏 goroutine：
// 子进程派生的"持有 stdout 管道的孙进程"必须被 WaitDelay 解开，
// 否则每次转换超时都会挂一个 goroutine 和一份缓冲。
func TestRunWithTimeoutReleasesHeldPipe(t *testing.T) {
	start := time.Now()
	// sleep 通过管道挂在 cat 后面：即使 sh 被杀，管子仍被孙进程攥着。
	_, err := runWithTimeout(600*time.Millisecond, "/bin/sh", "-c", "sleep 30 | cat")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("应当超时报错")
	}
	if !strings.Contains(err.Error(), "超时") {
		t.Errorf("错误应说明超时：%v", err)
	}
	// 旧实现里 Output 等 pipe EOF，要等孙进程 30 秒睡眠结束才返回；
	// 修复后 WaitDelay 关管子，2 秒左右必然返回。
	if elapsed > 5*time.Second {
		t.Fatalf("耗时 %s：超时后 goroutine 仍被管道挂住（泄漏未修）", elapsed)
	}
}
