package store

import (
	"os"
	"path/filepath"
	"testing"
)

func tempPaths(t *testing.T) Paths {
	t.Helper()
	dir := t.TempDir()
	return Paths{
		Root:        dir,
		Profiles:    filepath.Join(dir, "profiles.json"),
		Settings:    filepath.Join(dir, "settings.json"),
		HostKeys:    filepath.Join(dir, "known_hosts.json"),
		Logs:        filepath.Join(dir, "logs"),
		Wallpapers:  filepath.Join(dir, "wallpapers"),
		Credentials: filepath.Join(dir, "credentials.json"),
	}
}

// 上次独立登录的 SFTP 主机必须落在数据目录里，且重启后能读回来。
// 不能用前端 localStorage——那是浏览器存储，不是"软件保存的目录"。
func TestLastSftpHostPersists(t *testing.T) {
	paths := tempPaths(t)
	st, err := Open(paths)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.LastSftpHost(); got.Host != "" {
		t.Fatalf("新库不该有上次主机，实际 %+v", got)
	}

	if err := st.SetLastSftpHost(LastSftp{Host: "10.0.0.5", Port: 2222, User: "ops", AuthType: "password"}); err != nil {
		t.Fatalf("保存失败：%v", err)
	}

	// 文件必须真的在数据目录里。
	path := filepath.Join(paths.Root, "sftp-last.json")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("数据目录里没有 sftp-last.json：%v", err)
	}

	// 重新打开（模拟重启）后仍能读到。
	st2, err := Open(paths)
	if err != nil {
		t.Fatal(err)
	}
	got := st2.LastSftpHost()
	if got.Host != "10.0.0.5" || got.Port != 2222 || got.User != "ops" {
		t.Fatalf("重启后读回不对：%+v", got)
	}
}

// 端口留空按 22 归一；主机或用户为空则拒绝，避免写入一条没用的记录。
func TestLastSftpHostValidation(t *testing.T) {
	st, err := Open(tempPaths(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetLastSftpHost(LastSftp{Host: "", User: "ops"}); err == nil {
		t.Fatal("空主机应被拒绝")
	}
	if err := st.SetLastSftpHost(LastSftp{Host: "h", User: ""}); err == nil {
		t.Fatal("空用户应被拒绝")
	}
	if err := st.SetLastSftpHost(LastSftp{Host: "h", User: "u"}); err != nil {
		t.Fatal(err)
	}
	if got := st.LastSftpHost(); got.Port != 22 {
		t.Fatalf("端口应归一成 22，实际 %d", got.Port)
	}
}
