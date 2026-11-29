package sshx

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// writeTestKey 生成一个私钥文件，返回公钥（用于服务端校验）。
func writeTestKey(t *testing.T, path string, passphrase string, mode os.FileMode) ssh.PublicKey {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	var block *pem.Block
	if passphrase == "" {
		block, err = ssh.MarshalPrivateKey(priv, "test@example")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "test@example", []byte(passphrase))
	}
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, pem.EncodeToMemory(block), mode); err != nil {
		t.Fatal(err)
	}
	return signer.PublicKey()
}

// TestDiscoverKeys 覆盖"自动识别私钥"的核心：认出默认名、认出加密状态、
// 认出权限过宽，并且不去碰 .pub / config 这类文件。
func TestDiscoverKeys(t *testing.T) {
	dir := t.TempDir()

	writeTestKey(t, filepath.Join(dir, "id_rsa"), "", 0o600)           // 默认名，未加密
	writeTestKey(t, filepath.Join(dir, "id_ed25519"), "secret", 0o600) // 默认名，加密
	writeTestKey(t, filepath.Join(dir, "yops_test.pem"), "", 0o644)    // 额外别名，权限过宽
	os.WriteFile(filepath.Join(dir, "id_rsa.pub"), []byte("ssh-ed25519 AAAA test\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "known_hosts"), []byte("x"), 0o600)

	keys := DiscoverKeys(dir)
	if len(keys) != 3 {
		t.Fatalf("应识别出 3 个私钥，实际 %d 个：%+v", len(keys), keys)
	}

	// 默认名要排在前面，且顺序与 OpenSSH 一致（id_rsa 在 id_ed25519 之前）。
	if keys[0].Name != "id_rsa" || keys[1].Name != "id_ed25519" {
		t.Errorf("默认私钥未按 OpenSSH 顺序排在前面：%s, %s", keys[0].Name, keys[1].Name)
	}
	if !strings.HasSuffix(keys[2].Name, ".pem") {
		t.Errorf("额外私钥应排在后面，实际第三位是 %s", keys[2].Name)
	}

	byName := map[string]KeyInfo{}
	for _, k := range keys {
		byName[k.Name] = k
		if k.Type == "" && !k.Encrypted {
			t.Errorf("%s 应识别出密钥类型", k.Name)
		}
	}

	if byName["id_rsa"].Encrypted {
		t.Error("id_rsa 未加密，不该被标成 Encrypted")
	}
	if !byName["id_ed25519"].Encrypted {
		t.Error("带口令的 id_ed25519 应被标成 Encrypted")
	}
	if !byName["yops_test.pem"].Insecure {
		t.Error("0644 的私钥应被标成权限过宽")
	}
	if byName["id_rsa"].Insecure {
		t.Error("0600 的私钥不该被标成权限过宽")
	}
	if byName["id_rsa"].Fingerprint == "" {
		t.Error("未加密私钥应能算出指纹")
	}
}

// startKeyAuthServer 起一个只接受指定公钥的 sshd，用来验证 auto 模式
// 真的会把 ~/.ssh 里的默认私钥递上去。
func startKeyAuthServer(t *testing.T, allowed ssh.PublicKey) (port int, stop func()) {
	t.Helper()

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if ssh.FingerprintSHA256(key) == ssh.FingerprintSHA256(allowed) {
				return nil, nil
			}
			return nil, os.ErrPermission
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveTestConn(conn, srvCfg)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, func() { _ = ln.Close() }
}

// TestAutoAuthUsesDefaultKey 是需求的正向验证：
// 不给密码、不给路径，只靠 ~/.ssh 下的 id_ed25519 就连上了。
func TestAutoAuthUsesDefaultKey(t *testing.T) {
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pub := writeTestKey(t, filepath.Join(sshDir, "id_ed25519"), "", 0o600)

	port, stop := startKeyAuthServer(t, pub)
	defer stop()

	// 把 DefaultSSHDir 指到临时目录：改 HOME 对 os.UserHomeDir 生效。
	t.Setenv("HOME", home)
	// 避免本机 agent 干扰（agent 里可能有别的密钥，服务端只认我们这把）。
	t.Setenv("SSH_AUTH_SOCK", "")

	cfg := Config{
		Host:     "127.0.0.1",
		Port:     port,
		User:     "tester",
		AuthType: "auto",
		Cols:     80,
		Rows:     24,
		Timeout:  5 * time.Second,
	}

	pool := NewPool()
	defer pool.Close()

	sess, err := pool.Dial(cfg)
	if err != nil {
		t.Fatalf("auto 模式应能用默认私钥连上，实际：%v", err)
	}
	defer sess.Close()
}

// TestAutoAuthSkipsEncryptedKey 保证加密私钥不会让 auto 模式卡住或报错：
// 没有口令时它应该被跳过，连接以"认证失败"干净地结束。
func TestAutoAuthSkipsEncryptedKey(t *testing.T) {
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestKey(t, filepath.Join(sshDir, "id_ed25519"), "secret", 0o600)

	pub := writeTestKey(t, filepath.Join(sshDir, "id_rsa"), "", 0o600)
	port, stop := startKeyAuthServer(t, pub)
	defer stop()

	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")

	cfg := Config{
		Host:     "127.0.0.1",
		Port:     port,
		User:     "tester",
		AuthType: "auto",
		Cols:     80,
		Rows:     24,
		Timeout:  5 * time.Second,
	}

	pool := NewPool()
	defer pool.Close()

	// 加密的 id_ed25519 被跳过，id_rsa 有效 → 应该连上。
	sess, err := pool.Dial(cfg)
	if err != nil {
		t.Fatalf("应跳过加密私钥、用 id_rsa 连上，实际：%v", err)
	}
	defer sess.Close()
}
