package terms

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// bhProxy 是"黑洞代理"：可以在不关闭 TCP 的前提下，让两个方向的字节
// 全部消失。它模拟的是真实世界最常见的一种掉线——
// 合盖睡眠、换 Wi-Fi、NAT/防火墙把会话表项静默丢弃之后，
// 连接在本机仍然是 ESTABLISHED，但对端再也收不到任何东西，
// 也不会有 RST 通知我们。这正是"界面显示已连接、实际已经断了"的成因。
type bhProxy struct {
	ln     net.Listener
	target string
	frozen atomic.Bool
	wiped  atomic.Bool

	mu    sync.Mutex
	conns []net.Conn
}

func startBHProxy(t *testing.T, target string) *bhProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("代理监听失败: %v", err)
	}
	p := &bhProxy{ln: ln, target: target}
	go p.acceptLoop()
	t.Cleanup(p.Close)
	return p
}

func (p *bhProxy) Addr() string { return p.ln.Addr().String() }

func (p *bhProxy) Port() int { return p.ln.Addr().(*net.TCPAddr).Port }

func (p *bhProxy) Freeze() { p.frozen.Store(true) }

func (p *bhProxy) Thaw() { p.frozen.Store(false) }

func (p *bhProxy) acceptLoop() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		up, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = c.Close()
			continue
		}
		p.mu.Lock()
		p.conns = append(p.conns, c, up)
		p.mu.Unlock()
		go p.pump(c, up)
		go p.pump(up, c)
	}
}

// pump 把 src 读到的东西转给 dst；冻结期间"读掉但不转发"，
// 避免本机 TCP 缓冲区写满——那会变成另一种错误（写阻塞），
// 而我们要复现的是"静默丢弃"。
func (p *bhProxy) pump(src, dst net.Conn) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if p.wiped.Load() {
				return
			}
			if p.frozen.Load() {
				continue
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *bhProxy) Close() {
	_ = p.ln.Close()
	p.mu.Lock()
	conns := p.conns
	p.conns = nil
	p.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// TestIdleHalfOpenIsDetected 是本轮排查的核心探针：
//
// 空闲半开连接必须在一个可预期的窗口内被发现，并让前端收到 code<0 的
// term.exit（前端据此自动重连），而不是"界面显示已连接、敲键盘没反应"。
func TestIdleHalfOpenIsDetected(t *testing.T) {
	if testing.Short() {
		// 心跳周期 15s + 单次预算 10s，这条用例至少要跑 25 秒。
		t.Skip("慢用例：完整心跳检测窗口，-short 下跳过")
	}
	srv, stop := startKillableSSHD(t)
	defer stop()

	px := startBHProxy(t, fmt.Sprintf("127.0.0.1:%d", srv.port))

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
				"host": "127.0.0.1", "port": px.Port(), "user": "tester",
				"authType": "password", "password": "x",
			},
		},
	})
	resp := conn.waitResponse(t, 1, 15*time.Second)
	if resp.Error != nil {
		t.Fatalf("连接失败：%s", resp.Error.Message)
	}

	// 链路静默失效：之后所有字节都被丢弃，但 TCP 依然是"已连接"。
	start := time.Now()
	px.Freeze()

	deadline := time.After(60 * time.Second)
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
				t.Fatalf("半开链路被判成正常退出（code=%v），自动重连不会触发", code)
			}
			t.Logf("半开链路在 %s 内被发现（code=%v）", time.Since(start).Round(time.Second), code)
			return
		case <-deadline:
			t.Fatalf("半开链路 60 秒内未被发现：界面会一直显示已连接，输入无反应")
		}
	}
}
