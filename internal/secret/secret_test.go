package secret

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestSealOpenRoundTrip(t *testing.T) {
	dir := t.TempDir()
	key, err := Key(dir)
	if err != nil {
		t.Fatalf("取密钥失败：%v", err)
	}
	if len(key) != 32 {
		t.Fatalf("密钥长度 %d", len(key))
	}

	plain := []byte(`{"secret":"JBSWY3DPEHPK3PXP"}`)
	blob, err := Seal(key, plain)
	if err != nil {
		t.Fatalf("加密失败：%v", err)
	}
	if !Sealed(blob) {
		t.Error("密文没有魔数")
	}
	if bytes.Contains(blob, []byte("JBSWY3DPEHPK3PXP")) {
		t.Error("明文泄漏进密文")
	}

	got, err := Open(key, blob)
	if err != nil {
		t.Fatalf("解密失败：%v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Errorf("往返不一致：%s", got)
	}

	// 篡改任何一个字节都必须被 GCM 发现
	tampered := append([]byte(nil), blob...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := Open(key, tampered); err == nil {
		t.Error("改过的密文竟然解开了")
	}

	// 换一把密钥必须失败
	other := make([]byte, 32)
	other[0] = key[0] ^ 0xff
	if _, err := Open(other, blob); err == nil {
		t.Error("错误的密钥竟然解开了")
	}
}

func TestWriteReadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vault.json")
	plain := []byte("sensitive")

	if err := WriteFile(dir, path, plain); err != nil {
		t.Fatalf("写失败：%v", err)
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("权限是 %o，期望 600", perm)
	}
	raw, _ := os.ReadFile(path)
	if bytes.Contains(raw, plain) {
		t.Error("磁盘上是明文")
	}

	got, err := ReadFile(dir, path)
	if err != nil {
		t.Fatalf("读失败：%v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Errorf("读回不一致：%s", got)
	}

	// 不存在时返回 nil，不报错
	missing, err := ReadFile(dir, filepath.Join(dir, "nope"))
	if err != nil || missing != nil {
		t.Errorf("缺文件时行为不对：%v %v", missing, err)
	}
}

// TestKeyringHangFallsBackToFile：钥匙串命令挂死时，必须在超时内回退到
// 0600 密钥文件，而不是把验证器和片段库一起拖死。
//
// 回归背景：隔离 HOME / 钥匙串锁定 / 无桌面会话下，`security find-generic-password`
// 会永久等待（旧实现没有超时，GUI 自检在 otp.add 上挂到 RPC 超时）。
// 这里用一个 sleep 30 的假 security 挡住 PATH，验证回退路径能按时走通。
func TestKeyringHangFallsBackToFile(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("钥匙串实现只在 darwin/linux 上")
	}

	dir := t.TempDir()
	shim := t.TempDir()
	bin := "security"
	if runtime.GOOS == "linux" {
		bin = "secret-tool"
	}
	if err := os.WriteFile(filepath.Join(shim, bin), []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 包级缓存会把其它用例的密钥带进来，先清掉；测试完再清一次。
	oldTimeout := keyringTimeout
	keyringTimeout = 500 * time.Millisecond
	cachedKey = nil
	defer func() {
		keyringTimeout = oldTimeout
		cachedKey = nil
	}()

	oldPath := os.Getenv("PATH")
	if err := os.Setenv("PATH", shim); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Setenv("PATH", oldPath) }()

	start := time.Now()
	key, err := Key(dir)
	if err != nil {
		t.Fatalf("钥匙串挂死时应回退到密钥文件：%v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("回退耗时 %s，超时保护没生效", elapsed)
	}
	if len(key) != keySize {
		t.Errorf("回退密钥长度 %d", len(key))
	}

	// 回退产生的密钥文件必须 0600。
	st, err := os.Stat(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("没有回退密钥文件：%v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("master.key 权限是 %o，期望 600", perm)
	}
}
