package terms

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// killableSSHD 起一个最小 SSH 服务端，并暴露 CloseAll：
// 用它模拟"网线被拔 / 防火墙把连接重置"——整条 TCP 直接没了，
// 而不是用户主动敲 exit 那种优雅退出。
type killableSSHD struct {
	port int

	mu    sync.Mutex
	conns []net.Conn
}

func startKillableSSHD(t *testing.T) (*killableSSHD, func()) {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	srvCfg := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
			return nil, nil
		},
	}
	srvCfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &killableSSHD{port: ln.Addr().(*net.TCPAddr).Port}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.mu.Lock()
			srv.conns = append(srv.conns, conn)
			srv.mu.Unlock()
			go serveKillableConn(conn, srvCfg)
		}
	}()

	return srv, func() {
		_ = ln.Close()
		srv.CloseAll()
	}
}

// CloseAll 直接掐断所有已建立的 TCP 连接，模拟链路中断。
func (s *killableSSHD) CloseAll() {
	s.mu.Lock()
	conns := s.conns
	s.conns = nil
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// serveKillableConn 与 startTestSSHD 里的处理逻辑一致，但不会因为收到
// "exit" 就关 channel —— 它只在 TCP 真的断掉时才结束，正好用来测链路中断。
func serveKillableConn(nConn net.Conn, cfg *ssh.ServerConfig) {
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
			buf := make([]byte, 64)
			for {
				if _, err := ch.Read(buf); err != nil {
					_ = ch.Close()
					return
				}
			}
		}()
	}
}

// TestDisconnectReportsNegativeCode 锁定前端自动重连的触发条件。
//
// 前端只有在 term.exit 的 code < 0 时才自动重连（用户主动 exit 的 0 不重连），
// 所以"链路中断必须报负数"这件事是协议的一部分，不能靠巧合。
func TestDisconnectReportsNegativeCode(t *testing.T) {
	srv, stop := startKillableSSHD(t)
	defer stop()

	mgr := newTestServer(t)
	defer mgr.Shutdown()

	conn := newFakeConn()
	defer conn.close()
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
	resp := conn.waitResponse(t, 1, 10*time.Second)
	if resp.Error != nil {
		t.Fatalf("连接失败：%s", resp.Error.Message)
	}

	// 掐断链路。
	srv.CloseAll()

	// 等 term.exit 事件到达。
	deadline := time.After(10 * time.Second)
	for {
		select {
		case frame := <-conn.out:
			kind, _, payload, ok := decodeFrame(frame)
			if !ok || kind != KindJSON {
				continue
			}
			ev := parseEvent(t, payload)
			if ev == nil || ev.Event != "term.exit" {
				continue
			}
			code, _ := ev.Data["code"].(float64)
			if code >= 0 {
				t.Fatalf("链路中断应报负数退出码（前端靠它判断要不要自动重连），实际 %v", code)
			}
			return
		case <-deadline:
			t.Fatal("链路断开后 10 秒内没有收到 term.exit")
		}
	}
}

// TestUserExitReportsZero 确认另一侧：用户主动 exit 报 0，
// 前端据此不自动重连（否则用户退不出去）。
func TestUserExitReportsZero(t *testing.T) {
	port, stop := startTestSSHD(t)
	defer stop()

	mgr := newTestServer(t)
	defer mgr.Shutdown()

	conn := newFakeConn()
	defer conn.close()
	go mgr.serve(conn)

	conn.push(t, map[string]any{
		"id": 1, "method": "term.open",
		"params": map[string]any{
			"kind": "ssh", "cols": 80, "rows": 24,
			"ssh": map[string]any{
				"host": "127.0.0.1", "port": port, "user": "tester",
				"authType": "password", "password": "x",
			},
		},
	})
	resp := conn.waitResponse(t, 1, 10*time.Second)
	if resp.Error != nil {
		t.Fatalf("连接失败：%s", resp.Error.Message)
	}
	sid, _ := resp.Result.(map[string]any)["sessionId"].(string)
	if sid == "" {
		t.Fatal("没拿到 sessionId")
	}

	// 测试服务端读到 "exit" 就关 channel，等价于用户敲了 exit。
	_ = mgr.writeSession(sid, []byte("exit\n"))

	deadline := time.After(10 * time.Second)
	for {
		select {
		case frame := <-conn.out:
			kind, _, payload, ok := decodeFrame(frame)
			if !ok || kind != KindJSON {
				continue
			}
			ev := parseEvent(t, payload)
			if ev == nil || ev.Event != "term.exit" {
				continue
			}
			code, _ := ev.Data["code"].(float64)
			if code != 0 {
				t.Fatalf("主动 exit 应报 0（前端据此不自动重连），实际 %v", code)
			}
			return
		case <-deadline:
			t.Fatal("exit 之后 10 秒内没有收到 term.exit")
		}
	}
}

type wireEvent struct {
	Event string         `json:"event"`
	Data  map[string]any `json:"data"`
}

func parseEvent(t *testing.T, payload []byte) *wireEvent {
	t.Helper()
	var ev wireEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		return nil
	}
	if ev.Event == "" {
		return nil
	}
	return &ev
}
