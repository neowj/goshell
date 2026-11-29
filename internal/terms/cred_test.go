package terms

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"goshell/internal/sshx"
	"goshell/internal/store"
)

// startPasswordSSHD 起一个只接受指定密码的 SSH 服务端。
//
// 用"限定密码"而不是"任意密码都过"，是为了让测试真的能区分
// "密码从库里补齐了"和"根本没带密码也能连上"——后者会让用例永远绿。
func startPasswordSSHD(t *testing.T, want string) (int, func()) {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if string(pass) == want {
				return nil, nil
			}
			return nil, errBadPassword
		},
	}
	cfg.AddHostKey(signer)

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
			go func() {
				defer conn.Close()
				sc, chans, reqs, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, requests, err := nc.Accept()
					if err != nil {
						continue
					}
					go func() {
						defer ch.Close()
						for req := range requests {
							if req.Type == "shell" || req.Type == "pty-req" {
								_ = req.Reply(true, nil)
							} else {
								_ = req.Reply(false, nil)
							}
						}
					}()
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, func() { _ = ln.Close() }
}

var errBadPassword = &authErr{}

type authErr struct{}

func (*authErr) Error() string { return "密码错误" }

// newCredsServer 建一个带独立密码库的测试 Server。
func newCredsServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	paths := store.Paths{
		Root:        dir,
		Profiles:    filepath.Join(dir, "profiles.json"),
		Settings:    filepath.Join(dir, "settings.json"),
		HostKeys:    filepath.Join(dir, "known_hosts.json"),
		Logs:        filepath.Join(dir, "logs"),
		Wallpapers:  filepath.Join(dir, "wallpapers"),
		Credentials: filepath.Join(dir, "credentials.json"),
	}
	if err := os.MkdirAll(paths.Logs, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(paths)
	if err != nil {
		t.Fatal(err)
	}
	hk, err := sshx.LoadHostKeyStore(paths.HostKeys)
	if err != nil {
		t.Fatal(err)
	}
	srv := New(st, hk, "test")
	t.Cleanup(srv.Shutdown)
	return srv
}

// TestProfileSaveRemembersPassword：保存档案时勾了"记住密码"，密码要进加密库、
// 档案本身不能带密码、列表要能标出 hasPassword。
func TestProfileSaveRemembersPassword(t *testing.T) {
	srv := newCredsServer(t)

	raw := mustJSON(t, map[string]any{
		"name": "ops@10.0.0.5", "host": "10.0.0.5", "port": 22, "user": "ops",
		"authType": "password", "password": "s3cret", "savePassword": true,
	})
	if _, rerr := srv.rpcProfileSave(raw); rerr != nil {
		t.Fatalf("保存档案失败：%s", rerr.Message)
	}

	if got := srv.creds.Get("10.0.0.5", 22, "ops"); got != "s3cret" {
		t.Fatalf("密码没有进库，实际 %q", got)
	}

	// profiles.json 里不能出现密码。
	blob, err := os.ReadFile(srv.st.Paths().Profiles)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(blob), "s3cret") {
		t.Fatal("密码被写进了 profiles.json")
	}

	list := srv.listProfiles()
	if len(list) != 1 || !list[0].HasPassword {
		t.Fatalf("列表应标出 hasPassword，实际 %+v", list)
	}
}

// TestProfileDeleteRemovesPassword：删档案要顺带清掉密码，不留孤儿记录。
func TestProfileDeleteRemovesPassword(t *testing.T) {
	srv := newCredsServer(t)

	saved, rerr := srv.rpcProfileSave(mustJSON(t, map[string]any{
		"name": "ops@10.0.0.5", "host": "10.0.0.5", "port": 22, "user": "ops",
		"authType": "password", "password": "s3cret", "savePassword": true,
	}))
	if rerr != nil {
		t.Fatalf("保存档案失败：%s", rerr.Message)
	}
	id := saved.(store.Profile).ID

	if _, rerr := srv.rpcProfileDelete(mustJSON(t, map[string]any{"id": id})); rerr != nil {
		t.Fatalf("删除档案失败：%s", rerr.Message)
	}
	if srv.creds.Has("10.0.0.5", 22, "ops") {
		t.Fatal("删除档案后密码还在库里")
	}
}

// TestOpenSSHUsesStoredPassword：本次不填密码、库里有一份，必须能连上。
// 服务端只认这一个密码，所以这条用例真的在验证"从库里补齐"。
func TestOpenSSHUsesStoredPassword(t *testing.T) {
	port, stop := startPasswordSSHD(t, "stored-pw")
	defer stop()

	srv := newCredsServer(t)
	if err := srv.creds.Set("127.0.0.1", port, "tester", "stored-pw"); err != nil {
		t.Fatal(err)
	}

	ts, err := srv.openSSH(t.Context(), openParams{
		Kind: "ssh",
		Cols: 80, Rows: 24,
		SSH: &sshParams{
			Host: "127.0.0.1", Port: port, User: "tester",
			AuthType: "password", // Password 留空，只能从库里补
		},
	})
	if err != nil {
		t.Fatalf("应当用库里保存的密码连上，实际失败：%v", err)
	}
	_ = srv.closeSession(ts.id)
}

// TestOpenSSHWithoutStoredPasswordFails：库里没有、本次也没填，必须失败，
// 而不是悄悄用一个空密码去撞。
func TestOpenSSHWithoutStoredPasswordFails(t *testing.T) {
	port, stop := startPasswordSSHD(t, "stored-pw")
	defer stop()

	srv := newCredsServer(t)
	// 故意什么都不存。
	if _, err := srv.openSSH(t.Context(), openParams{
		Kind: "ssh",
		Cols: 80, Rows: 24,
		SSH: &sshParams{
			Host: "127.0.0.1", Port: port, User: "tester", AuthType: "password",
		},
	}); err == nil {
		t.Fatal("没有密码却能连上，说明用例失去了区分能力")
	}
}

// TestOpenSSHSavesPasswordAfterAuth：勾选保存 + 本次填了密码，认证成功后才落库。
func TestOpenSSHSavesPasswordAfterAuth(t *testing.T) {
	port, stop := startPasswordSSHD(t, "typed-pw")
	defer stop()

	srv := newCredsServer(t)
	ts, err := srv.openSSH(t.Context(), openParams{
		Kind: "ssh",
		Cols: 80, Rows: 24,
		SSH: &sshParams{
			Host: "127.0.0.1", Port: port, User: "tester",
			AuthType: "password", Password: "typed-pw", SavePassword: true,
		},
	})
	if err != nil {
		t.Fatalf("连接失败：%v", err)
	}
	_ = srv.closeSession(ts.id)

	if got := srv.creds.Get("127.0.0.1", port, "tester"); got != "typed-pw" {
		t.Fatalf("认证成功后应保存密码，实际 %q", got)
	}

	// 取消勾选后再连一次：用户的密码应该被清掉。
	if _, err := srv.openSSH(t.Context(), openParams{
		Kind: "ssh",
		Cols: 80, Rows: 24,
		SSH: &sshParams{
			Host: "127.0.0.1", Port: port, User: "tester",
			AuthType: "password", Password: "typed-pw", SavePassword: false,
		},
	}); err != nil {
		t.Fatalf("第二次连接失败：%v", err)
	}
	if srv.creds.Has("127.0.0.1", port, "tester") {
		t.Fatal("取消勾选后密码应被清除")
	}
}

// TestOpenSSHFromProfileDoesNotDropPassword：从档案点连接（表单里没有密码）
// 不能被当成"用户取消记住"而删掉密码。
func TestOpenSSHFromProfileDoesNotDropPassword(t *testing.T) {
	port, stop := startPasswordSSHD(t, "keep-me")
	defer stop()

	srv := newCredsServer(t)
	if err := srv.creds.Set("127.0.0.1", port, "tester", "keep-me"); err != nil {
		t.Fatal(err)
	}

	ts, err := srv.openSSH(t.Context(), openParams{
		Kind: "ssh",
		Cols: 80, Rows: 24,
		SSH: &sshParams{
			Host: "127.0.0.1", Port: port, User: "tester",
			AuthType: "password", Password: "", SavePassword: false,
		},
	})
	if err != nil {
		t.Fatalf("从库中取密码连接失败：%v", err)
	}
	_ = srv.closeSession(ts.id)

	if !srv.creds.Has("127.0.0.1", port, "tester") {
		t.Fatal("从库里取用的密码被误删了")
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var _ = time.Second

// TestDeleteOneProfileKeepsOthersPassword：删一条档案只清它自己的密码，
// 别的机器不能被牵连——库里是按 user@host:port 索引的，但删除路径写错
// （比如拿了空 host 去 Delete）就会误删或白删。
func TestDeleteOneProfileKeepsOthersPassword(t *testing.T) {
	srv := newCredsServer(t)

	save := func(host, user string) string {
		res, rerr := srv.rpcProfileSave(mustJSON(t, map[string]any{
			"name": user + "@" + host, "host": host, "port": 22, "user": user,
			"authType": "password", "password": "pw-" + host, "savePassword": true,
		}))
		if rerr != nil {
			t.Fatalf("保存 %s 失败：%s", host, rerr.Message)
		}
		return res.(store.Profile).ID
	}

	idA := save("10.0.0.1", "root")
	save("10.0.0.2", "root")

	if !srv.creds.Has("10.0.0.1", 22, "root") || !srv.creds.Has("10.0.0.2", 22, "root") {
		t.Fatal("两条密码都应存在")
	}

	if _, rerr := srv.rpcProfileDelete(mustJSON(t, map[string]any{"id": idA})); rerr != nil {
		t.Fatalf("删除失败：%s", rerr.Message)
	}

	if srv.creds.Has("10.0.0.1", 22, "root") {
		t.Fatal("被删档案的密码应清除")
	}
	if !srv.creds.Has("10.0.0.2", 22, "root") {
		t.Fatal("另一台机器的密码被误删了")
	}
}
