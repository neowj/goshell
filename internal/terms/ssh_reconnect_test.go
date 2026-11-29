package terms

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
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

// startTestSSHD 起一个最小 SSH 服务端：密码永远通过，session 支持 pty-req / shell，
// 读到 "exit" 就关 channel（模拟远端 shell 退出）。
func startTestSSHD(t *testing.T) (port int, stop func()) {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成主机密钥失败: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("构造 signer 失败: %v", err)
	}

	srvCfg := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
			return nil, nil
		},
	}
	srvCfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(nConn net.Conn) {
				_, chans, reqs, err := ssh.NewServerConn(nConn, srvCfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(ssh.UnknownChannelType, "only session")
						continue
					}
					ch, chReqs, err := newCh.Accept()
					if err != nil {
						continue
					}
					go func() {
						for req := range chReqs {
							switch req.Type {
							case "pty-req", "shell":
								req.Reply(true, nil)
							default:
								req.Reply(false, nil)
							}
						}
					}()
					go func() {
						defer ch.Close()
						buf := make([]byte, 64)
						for {
							n, err := ch.Read(buf)
							if err != nil {
								return
							}
							if strings.Contains(string(buf[:n]), "exit") {
								return
							}
						}
					}()
				}
			}(conn)
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port, func() { _ = ln.Close() }
}

func newTestServer(t *testing.T) *Server {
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
	return New(st, hk, "test")
}

// TestSSHReconnectAfterExit 复现用户报的"SSH 退出后无法重连"。
func TestSSHReconnectAfterExit(t *testing.T) {
	port, stop := startTestSSHD(t)
	defer stop()

	srv := newTestServer(t)
	params := openParams{
		Kind: "ssh",
		Cols: 80,
		Rows: 24,
		SSH: &sshParams{
			Host:     "127.0.0.1",
			Port:     port,
			User:     "tester",
			AuthType: "password",
			Password: "secret",
			Title:    "test",
		},
	}

	first, err := srv.openSessionCtx(context.Background(), params)
	if err != nil {
		t.Fatalf("首次连接失败: %v", err)
	}

	// 模拟用户敲 exit。
	if _, err := first.sess.Write([]byte("exit\n")); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	// 等 pump 把会话收掉（远端关 channel → 读到 EOF → unregister）。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := srv.session(first.id); !ok {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, ok := srv.session(first.id); ok {
		t.Fatal("会话退出后仍留在注册表里")
	}

	// 关键断言：池里不该留下这条已经没用的连接。
	if got := srv.sshPool.Stats(); got != 0 {
		t.Errorf("会话退出后连接池应为空，实际还剩 %d 条", got)
	}

	// 再连一次，必须成功。
	second, err := srv.openSessionCtx(context.Background(), params)
	if err != nil {
		t.Fatalf("退出后重连失败: %v", err)
	}
	defer func() { _ = second.sess.Close() }()

	if got := srv.sshPool.Stats(); got != 1 {
		t.Errorf("重连后连接池应有 1 条连接，实际 %d", got)
	}
}

// TestStreamDropKeepsSSHConnection 覆盖用户实际遇到的那条链：
// 空闲很久 → 终端通道（前端那条流）断掉 → 用户回来发现"敲键盘没反应"。
//
// 约定是：流断只挂起，**不拆 SSH 连接、不重新认证**。新流接上来认领之后，
// 远端那条 shell 还是原来那条——正在跑的命令、当前目录、历史都在。
// 如果这里退化成"重建"，用户就会看到又要输一次密码/二次验证，
// 堡垒机上那一步几乎必然失败。
func TestStreamDropKeepsSSHConnection(t *testing.T) {
	srv, stop := startKillableSSHD(t)
	defer stop()

	mgr := newTestServer(t)
	defer mgr.Shutdown()

	conn := newFakeConn()
	go mgr.serve(conn)

	conn.push(t, map[string]any{
		"id": 1, "method": "term.open",
		"params": map[string]any{
			"kind": "ssh", "cols": 80, "rows": 24,
			"ssh": map[string]any{
				"host": "127.0.0.1", "port": srv.port, "user": "tester",
				"authType": "password", "password": "x",
			},
		},
	})
	resp := conn.waitResponse(t, 1, 15*time.Second)
	if resp.Error != nil {
		t.Fatalf("连接失败：%s", resp.Error.Message)
	}
	sid, _ := resp.Result.(map[string]any)["sessionId"].(string)
	if sid == "" {
		t.Fatal("没拿到 sessionId")
	}
	if got := mgr.sshPool.Stats(); got != 1 {
		t.Fatalf("应有 1 条 SSH 连接，实际 %d", got)
	}

	// 通道没了（睡眠唤醒 / WebView 重建）。
	conn.close()

	deadline := time.Now().Add(3 * time.Second)
	for {
		list := mgr.listSessions()
		if len(list) == 1 {
			if orphaned, _ := list[0]["orphaned"].(bool); orphaned {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("流断开后 SSH 会话应挂起，当前：%v", mgr.listSessions())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 关键断言：连接还在，没有被拆掉重连。
	if got := mgr.sshPool.Stats(); got != 1 {
		t.Fatalf("流断开不该拆掉 SSH 连接（那会要求重新认证），实际 %d", got)
	}

	conn2 := newFakeConn()
	defer conn2.close()
	go mgr.serve(conn2)
	conn2.push(t, map[string]any{"id": 2, "method": "term.resume", "params": map[string]any{"sessionId": sid}})
	if r := conn2.waitResponse(t, 2, 5*time.Second); r.Error != nil {
		t.Fatalf("认领会话失败：%s", r.Error.Message)
	}

	// 认领之后输入必须能写进原来那条连接。
	mgr.sendInput(sid, []byte("echo ok\n"))
	if got := mgr.sshPool.Stats(); got != 1 {
		t.Fatalf("认领后连接数应仍为 1（复用了原连接），实际 %d", got)
	}
}
