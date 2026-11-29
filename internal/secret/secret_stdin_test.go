package secret

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestKeyringWriteGoesThroughStdin 锁定一个信息泄露缺陷：
// macOS 写钥匙串时主密钥绝不能作为 -w 参数上命令行——
// 进程参数对本机所有用户可见（ps），等于把主密钥广播出去。
func TestKeyringWriteGoesThroughStdin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("security 只在 macOS 上")
	}

	dir := t.TempDir()
	shim := t.TempDir()
	argvFile := filepath.Join(shim, "argv.txt")
	// 假 security：把完整命令行记下来；find 失败（exit 1）触发写入路径。
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + argvFile + "\n" +
		"if [ \"$1\" = \"find-generic-password\" ]; then exit 1; fi\n" +
		"cat > /dev/null\n" + // 吃掉 stdin，模拟 security -i
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(shim, "security"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	oldTimeout := keyringTimeout
	keyringTimeout = 2 * time.Second
	cachedKey = nil
	oldPath := os.Getenv("PATH")
	_ = os.Setenv("PATH", shim)
	t.Cleanup(func() {
		keyringTimeout = oldTimeout
		cachedKey = nil
		_ = os.Setenv("PATH", oldPath)
	})

	key, err := Key(dir)
	if err != nil {
		t.Fatalf("写入路径不应失败：%v", err)
	}
	enc := base64Of(key)

	raw, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("shim 没被执行：%v", err)
	}
	if strings.Contains(string(raw), enc) {
		t.Fatal("主密钥出现在命令行参数里——ps 可见，信息泄露")
	}
	if len(key) != keySize {
		t.Fatalf("密钥长度 %d", len(key))
	}
}

// TestMasterKeyFilePermRepair 锁定历史遗留宽权限的修复：
// 老版本可能把 master.key 写成 0644，读取时必须顺手收紧到 0600。
func TestMasterKeyFilePermRepair(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX 权限只在 darwin/linux 上成立")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "master.key")
	k := make([]byte, keySize)
	for i := range k {
		k[i] = byte(i)
	}
	// 预置一把"老版本写的"宽权限密钥文件。
	if err := os.WriteFile(path, []byte(base64Of(k)), 0o644); err != nil {
		t.Fatal(err)
	}

	// 用假 security 让钥匙串路径失败：既保证走文件回退分支，
	// 也避免测试触碰真实钥匙串（优先 Mock 的原则）。
	shim := t.TempDir()
	if err := os.WriteFile(filepath.Join(shim, "security"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cachedKey = nil
	oldPath := os.Getenv("PATH")
	_ = os.Setenv("PATH", shim)
	t.Cleanup(func() {
		cachedKey = nil
		_ = os.Setenv("PATH", oldPath)
	})

	got, err := Key(dir)
	if err != nil {
		t.Fatalf("读取失败：%v", err)
	}
	if len(got) != keySize {
		t.Fatalf("密钥长度 %d", len(got))
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("master.key 权限是 %o，读取后应修复为 600", perm)
	}
}

func base64Of(b []byte) string {
	return base64.StdEncoding.EncodeToString(b)
}
