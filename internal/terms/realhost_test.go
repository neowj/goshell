package terms

// 真机 RPC 探针：走的是界面真正使用的那条链路
// （Stream 帧 → dispatch → sftp.Manager → 远端），而不是直接调 sftp 包。
//
// 默认跳过，凭据只从环境变量读：
//
//	GOSHELL_TEST_HOST=1.2.3.4 GOSHELL_TEST_USER=root GOSHELL_TEST_PASS=… \
//	  go test ./internal/terms -run TestRealHostSftpRPC -v

import (
	"os"
	"testing"
	"time"
)

func realHostParams(t *testing.T) map[string]any {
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
	return map[string]any{
		"host": host, "port": 22, "user": user,
		"authType": "password", "password": pass,
	}
}

// TestRealHostSftpRPC 覆盖"打开面板 → 取主目录 → 列目录"这条前端实际走的路径。
func TestRealHostSftpRPC(t *testing.T) {
	params := realHostParams(t)

	mgr := newTestServer(t)
	defer mgr.Shutdown()

	conn := newFakeConn()
	defer conn.close()
	go mgr.serve(conn)

	// 1) 主目录
	conn.push(t, map[string]any{"id": 1, "method": "sftp.home", "params": params})
	resp := conn.waitResponse(t, 1, 30*time.Second)
	if resp.Error != nil {
		t.Fatalf("sftp.home 失败：%s", resp.Error.Message)
	}
	home, _ := resp.Result.(map[string]any)["home"].(string)
	if home == "" {
		t.Fatal("主目录为空")
	}
	t.Logf("主目录：%s", home)

	// 2) 列主目录（这就是"登录后把目录列出来"那一步）
	p := map[string]any{"path": home}
	for k, v := range params {
		p[k] = v
	}
	conn.push(t, map[string]any{"id": 2, "method": "sftp.browse", "params": p})
	resp = conn.waitResponse(t, 2, 30*time.Second)
	if resp.Error != nil {
		t.Fatalf("sftp.browse 失败：%s", resp.Error.Message)
	}
	entries, _ := resp.Result.(map[string]any)["entries"].([]any)
	if len(entries) == 0 {
		t.Fatal("主目录列出来是空的——面板会显示「空目录」")
	}
	t.Logf("主目录条目数：%d", len(entries))
	for i, raw := range entries {
		if i >= 6 {
			break
		}
		if e, ok := raw.(map[string]any); ok {
			t.Logf("  %v (isDir=%v)", e["name"], e["isDir"])
		}
	}

	// 3) 目录不存在时必须是错误，而不是"空目录"——
	//    前端靠这个区分"读失败"和"真的空"，否则会让人以为目录是空的。
	bad := map[string]any{"path": "/nonexistent-goshell-probe"}
	for k, v := range params {
		bad[k] = v
	}
	conn.push(t, map[string]any{"id": 3, "method": "sftp.browse", "params": bad})
	resp = conn.waitResponse(t, 3, 30*time.Second)
	if resp.Error == nil {
		t.Fatal("不存在的目录应当返回错误，否则界面会显示成「空目录」")
	}
	t.Logf("不存在的目录返回错误（正确）：%s", resp.Error.Message)
}
