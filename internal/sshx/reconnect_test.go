package sshx

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// startTestServer 起一个最小 SSH 服务端：密码永远通过，session channel 支持
// pty-req / shell，读到 "exit" 就关掉 channel（模拟远端 shell 退出）。
func startTestServer(t *testing.T) (port int, stop func()) {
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
			go serveTestConn(conn, srvCfg)
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port, func() { _ = ln.Close() }
}

func serveTestConn(nConn net.Conn, cfg *ssh.ServerConfig) {
	_, chans, reqs, err := ssh.NewServerConn(nConn, cfg)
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
					return // 和真实 shell 一样：退出即关闭通道
				}
			}
		}()
	}
}

func testConfig(port int) Config {
	return Config{
		Host:     "127.0.0.1",
		Port:     port,
		User:     "tester",
		Password: "secret",
		Cols:     80,
		Rows:     24,
		Timeout:  5 * time.Second,
	}
}

// TestReconnectAfterExit 覆盖用户报的场景：SSH 会话退出后，还能再连一次。
//
// 回归要点：pump 在会话自然结束时必须归还连接引用。少了那一步，
// 池里会留一条 refs 永不归零的失效连接，后续 Dial 一直复用它、一直失败。
func TestReconnectAfterExit(t *testing.T) {
	port, stop := startTestServer(t)
	defer stop()

	pool := NewPool()
	defer pool.Close()
	cfg := testConfig(port)

	first, err := pool.Dial(cfg)
	if err != nil {
		t.Fatalf("首次连接失败: %v", err)
	}
	if got := pool.Stats(); got != 1 {
		t.Fatalf("首次连接后池里应有 1 条连接，实际 %d", got)
	}

	// 模拟用户敲 exit：远端关掉 channel，本地读到 EOF 并 Wait 结束。
	if _, err := first.Write([]byte("exit\n")); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_, _ = first.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("等待会话结束超时")
	}

	// pump 在真实链路里会调 Close；这里显式调用以模拟同样的清理顺序。
	_ = first.Close()

	if got := pool.Stats(); got != 0 {
		t.Errorf("会话退出后池里应清空，实际还剩 %d 条（引用泄漏会导致重连失败）", got)
	}

	second, err := pool.Dial(cfg)
	if err != nil {
		t.Fatalf("退出后重连失败: %v", err)
	}
	defer second.Close()

	if got := pool.Stats(); got != 1 {
		t.Errorf("重连后池里应有 1 条连接，实际 %d", got)
	}
}

// TestReconnectWhenServerCloses 覆盖更恶劣的情况：远端把整条连接断掉，
// 客户端对象还在池里。acquire 必须探活失败后重建，而不是把死连接再递出去。
func TestReconnectWhenServerCloses(t *testing.T) {
	port, stop := startTestServer(t)
	defer stop()

	pool := NewPool()
	defer pool.Close()
	cfg := testConfig(port)

	first, err := pool.Dial(cfg)
	if err != nil {
		t.Fatalf("首次连接失败: %v", err)
	}

	// 只调 Close 而不减引用，制造"池里留下一条死连接"的状态。
	first.Close()
	pool.mu.Lock()
	for _, e := range pool.conns {
		_ = e.client.Close() // 直接把底层连接断掉，但条目仍在
	}
	pool.mu.Unlock()

	second, err := pool.Dial(cfg)
	if err != nil {
		t.Fatalf("远端断连后重连失败: %v", err)
	}
	defer second.Close()
}
