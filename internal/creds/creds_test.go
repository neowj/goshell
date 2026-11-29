package creds

import (
	"os"
	"path/filepath"
	"testing"
)

func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "credentials.json")
	s, err := Open(dir, path)
	if err != nil {
		t.Fatalf("打开密码库失败：%v", err)
	}
	return s, path
}

func TestSetGetDelete(t *testing.T) {
	s, _ := newStore(t)

	if got := s.Get("10.0.0.5", 22, "root"); got != "" {
		t.Fatalf("空库不该取到密码，实际 %q", got)
	}
	if s.Has("10.0.0.5", 22, "root") {
		t.Fatal("空库不该报告有密码")
	}

	if err := s.Set("10.0.0.5", 22, "root", "s3cret"); err != nil {
		t.Fatalf("保存失败：%v", err)
	}
	if got := s.Get("10.0.0.5", 22, "root"); got != "s3cret" {
		t.Fatalf("取回的密码不对：%q", got)
	}
	if !s.Has("10.0.0.5", 22, "root") {
		t.Fatal("应有密码")
	}

	// 覆盖写
	if err := s.Set("10.0.0.5", 22, "root", "new-pass"); err != nil {
		t.Fatalf("覆盖失败：%v", err)
	}
	if got := s.Get("10.0.0.5", 22, "root"); got != "new-pass" {
		t.Fatalf("覆盖后取回不对：%q", got)
	}

	if err := s.Delete("10.0.0.5", 22, "root"); err != nil {
		t.Fatalf("删除失败：%v", err)
	}
	if s.Has("10.0.0.5", 22, "root") {
		t.Fatal("删除后仍报告有密码")
	}
}

// 端口 0 与 22 必须归一到同一条记录，否则"没填端口"和"填了 22"会存成两份。
func TestKeyNormalization(t *testing.T) {
	if Key("Host.Example", 0, "Root") != Key("host.example", 22, "root") {
		t.Fatalf("键没有归一化：%q vs %q", Key("Host.Example", 0, "Root"), Key("host.example", 22, "root"))
	}
	s, _ := newStore(t)
	if err := s.Set("host.example", 22, "root", "p"); err != nil {
		t.Fatal(err)
	}
	if got := s.Get("HOST.EXAMPLE", 0, "ROOT"); got != "p" {
		t.Fatalf("大小写/默认端口不匹配，取到 %q", got)
	}
}

// 重新打开必须能读回——密码库是要跨进程存活的，"下次不用输"全靠它。
func TestPersistence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "credentials.json")

	s1, err := Open(dir, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.Set("10.0.0.5", 22, "ops", "hunter2"); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(dir, path)
	if err != nil {
		t.Fatalf("重新打开失败：%v", err)
	}
	if got := s2.Get("10.0.0.5", 22, "ops"); got != "hunter2" {
		t.Fatalf("重启后密码丢了：%q", got)
	}
}

// 落盘必须是密文、权限 0600：明文密码写在磁盘上是不可接受的。
func TestFileIsSealedAndPrivate(t *testing.T) {
	s, path := newStore(t)
	if err := s.Set("10.0.0.5", 22, "root", "PlainTextPassword"); err != nil {
		t.Fatal(err)
	}

	blob, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读文件失败：%v", err)
	}
	if len(blob) == 0 {
		t.Fatal("文件是空的")
	}
	if contains(blob, "PlainTextPassword") {
		t.Fatal("密码以明文形式落在了磁盘上")
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("权限应为 0600，实际 %o", perm)
	}
}

// 空密码等于删除：避免库里留一条空记录，下次连接时误以为"有密码"。
func TestEmptyPasswordDeletes(t *testing.T) {
	s, _ := newStore(t)
	if err := s.Set("h", 22, "u", "x"); err != nil {
		t.Fatal(err)
	}
	if err := s.Set("h", 22, "u", ""); err != nil {
		t.Fatal(err)
	}
	if s.Has("h", 22, "u") {
		t.Fatal("空密码应删除记录")
	}
}

func contains(haystack []byte, needle string) bool {
	n := len(needle)
	if n == 0 || len(haystack) < n {
		return false
	}
	for i := 0; i+n <= len(haystack); i++ {
		if string(haystack[i:i+n]) == needle {
			return true
		}
	}
	return false
}
