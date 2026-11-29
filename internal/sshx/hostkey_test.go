package sshx

import (
	"os"
	"path/filepath"
	"testing"
)

// IPv6 主机的指纹键必须能对称往返：Verify 记录用 JoinHostPort，
// List 读回用 SplitHostPort。旧实现 fmt 拼出的 "::1:22" 两头都对不上。
func TestHostKeyStoreIPv6RoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts.json")
	s, err := LoadHostKeyStore(path)
	if err != nil {
		t.Fatal(err)
	}

	if status, err := s.Verify(HostKeyInfo{
		Host: "::1", Port: 22, KeyType: "ssh-ed25519", Fingerprint: "FP6",
	}); err != nil || status != "new" {
		t.Fatalf("IPv6 首次记录失败：%s %v", status, err)
	}
	// 二次校验必须命中同一条（键一致才查得到）。
	if status, err := s.Verify(HostKeyInfo{
		Host: "::1", Port: 22, KeyType: "ssh-ed25519", Fingerprint: "FP6",
	}); err != nil || status != "trusted" {
		t.Fatalf("IPv6 二次校验没命中：%s %v", status, err)
	}

	list := s.List()
	if len(list) != 1 || list[0].Host != "::1" || list[0].Port != 22 {
		t.Fatalf("IPv6 条目往返不一致：%+v", list)
	}

	// IPv4 旧格式兼容：JoinHostPort("127.0.0.1", 22) == "127.0.0.1:22"。
	s.Forget("127.0.0.1", 22) // 不存在的条目，删除不应报错
	if status, _ := s.Verify(HostKeyInfo{
		Host: "127.0.0.1", Port: 22, KeyType: "ssh-ed25519", Fingerprint: "FP4",
	}); status != "new" {
		t.Fatalf("IPv4 首次记录失败：%s", status)
	}
}

// Forget 的写盘失败必须记进 PersistError：内存删了、磁盘还在，
// 重启后指纹会"复活"，用户得知道重置没落盘。
func TestHostKeyForgetPersistsError(t *testing.T) {
	// 先造一个合法库，再把目录改成不可写的文件制造写盘失败。
	root := t.TempDir()
	path := filepath.Join(root, "known_hosts.json")
	s, err := LoadHostKeyStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := s.Verify(HostKeyInfo{Host: "h1", Port: 22, KeyType: "k", Fingerprint: "F"}); status != "new" {
		t.Fatalf("预置指纹失败：%s", status)
	}

	// 用只读目录挡住 saveLocked 的 .tmp 写入。
	blocked := filepath.Join(root, "blocked")
	if err := os.MkdirAll(blocked, 0o500); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.path = filepath.Join(blocked, "known_hosts.json")
	s.mu.Unlock()

	s.Forget("h1", 22)
	if s.PersistError() == nil {
		t.Fatal("Forget 写盘失败没有被记录，重启后指纹会复活")
	}
	if len(s.List()) != 0 {
		t.Fatal("内存里的条目没有删掉")
	}

	// 恢复可写路径后重新 Forget，错误应被清空。
	s.mu.Lock()
	s.path = filepath.Join(root, "known_hosts.json")
	s.mu.Unlock()
	s.Forget("h1", 22) // 内存已删，这里只是覆盖写
	if s.PersistError() != nil {
		t.Fatalf("写盘成功后 PersistError 没有清空：%v", s.PersistError())
	}
}

// saveLocked 落盘的文件必须是 0600。
func TestHostKeySaveFilePerm(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts.json")
	s, err := LoadHostKeyStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(HostKeyInfo{Host: "h", Port: 2222, KeyType: "k", Fingerprint: "F"}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("known_hosts.json 权限是 %o，期望 600", perm)
	}
}
