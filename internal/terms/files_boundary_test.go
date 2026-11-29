package terms

import (
	"path/filepath"
	"strings"
	"testing"

	"goshell/internal/sshx"
	"goshell/internal/store"
)

// TestDirOpenRejectsForeignDir 锁定 dir.open 的授权边界：
// 它只服务于"重启后恢复上次目录"，绝不能变成"拿任意路径就能授权"的入口。
// 之前它对任何存在的目录都 AddRoot，一次误发的 RPC 就能把 / 或 ~
// 变成文件树根，后续所有"只在已授权目录内"的防线全部作废。
func TestDirOpenRejectsForeignDir(t *testing.T) {
	srv := newTestServer(t)

	foreign := t.TempDir()
	_, rerr := srv.rpcDirOpen([]byte(`{"path": "` + jsonPath(foreign) + `"}`))
	if rerr == nil {
		t.Fatal("任意目录竟然被 dir.open 授权了")
	}
	if rerr.Code != "unauthorized" {
		t.Fatalf("应报 unauthorized，得到 %s（%s）", rerr.Code, rerr.Message)
	}

	// 目录里的东西也不该被读出来。
	if _, rerr := srv.rpcDirList([]byte(`{"path": "` + jsonPath(foreign) + `"}`)); rerr == nil {
		t.Fatal("未授权目录的列表竟然成功了")
	}
}

// dir.pick 服务端记账的目录，重启后（新 Server 实例、同一数据目录）必须能恢复。
func TestDirOpenRestoresServerRecordedDir(t *testing.T) {
	dir := t.TempDir()
	treeRoot := t.TempDir()

	paths := store.Paths{
		Root:        treeRoot,
		Profiles:    filepath.Join(treeRoot, "profiles.json"),
		Settings:    filepath.Join(treeRoot, "settings.json"),
		HostKeys:    filepath.Join(treeRoot, "known_hosts.json"),
		Logs:        filepath.Join(treeRoot, "logs"),
		Wallpapers:  filepath.Join(treeRoot, "wallpapers"),
		Credentials: filepath.Join(treeRoot, "credentials.json"),
	}
	srv := newTestServerAt(t, paths)
	// 记账必须发生在 dir.pick 之后——这里直接写 TreeDir 模拟一次历史授权。
	if err := srv.st.SetTreeDir(dir); err != nil {
		t.Fatal(err)
	}

	// 新实例 = 模拟重启（tree.json 从磁盘加载）。
	srv2 := newTestServerAt(t, paths)
	res, rerr := srv2.rpcDirOpen([]byte(`{"path": "` + jsonPath(dir) + `"}`))
	if rerr != nil {
		t.Fatalf("服务端记账的目录应可恢复：%v", rerr.Message)
	}
	m := res.(map[string]any)
	if m["root"] != dir {
		t.Fatalf("恢复的根不对：%v", m["root"])
	}
}

// 应用自己的数据目录（自检样本所在处）允许直接打开。
func TestDirOpenAllowsDataRoot(t *testing.T) {
	srv := newTestServer(t)
	res, rerr := srv.rpcDirOpen([]byte(`{"path": "` + jsonPath(srv.st.Paths().Root) + `"}`))
	if rerr != nil {
		t.Fatalf("数据目录应可直接打开：%v", rerr.Message)
	}
	_ = res
}

func jsonPath(p string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(p)
}

func newTestServerAt(t *testing.T, paths store.Paths) *Server {
	t.Helper()
	st, err := store.Open(paths)
	if err != nil {
		t.Fatal(err)
	}
	hk, err := sshx.LoadHostKeyStore(paths.HostKeys)
	if err != nil {
		t.Fatal(err)
	}
	return New(st, hk, "test")
}
