package terms

import (
	"encoding/json"
	"net"
	"sync"
	"testing"
	"time"
)

// fakeConn 是一个不依赖窗口的 streamConn，让并发行为可以在这里被断言。
type fakeConn struct {
	in   chan []byte
	out  chan []byte
	done chan struct{}
	once sync.Once
}

func newFakeConn() *fakeConn {
	return &fakeConn{
		in:   make(chan []byte, 16),
		out:  make(chan []byte, 64),
		done: make(chan struct{}),
	}
}

func (c *fakeConn) Receive() ([]byte, error) {
	select {
	case b := <-c.in:
		return b, nil
	case <-c.done:
		return nil, net.ErrClosed
	}
}

func (c *fakeConn) Send(b []byte) error {
	select {
	case c.out <- b:
		return nil
	case <-c.done:
		return net.ErrClosed
	}
}

func (c *fakeConn) close() { c.once.Do(func() { close(c.done) }) }

func (c *fakeConn) push(t *testing.T, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case c.in <- encodeFrame(KindJSON, "", raw):
	case <-time.After(2 * time.Second):
		t.Fatal("请求没能送进流")
	}
}

type testResponse struct {
	ID     int64 `json:"id"`
	Result any   `json:"result"`
	Error  *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// waitResponse 等指定 id 的响应。其它帧（终端输出、事件）直接跳过。
func (c *fakeConn) waitResponse(t *testing.T, id int64, timeout time.Duration) testResponse {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case frame := <-c.out:
			kind, _, payload, ok := decodeFrame(frame)
			if !ok || kind != KindJSON {
				continue
			}
			var resp testResponse
			if err := json.Unmarshal(payload, &resp); err != nil {
				continue
			}
			if resp.ID == id {
				return resp
			}
		case <-deadline:
			t.Fatalf("等待 id=%d 的响应超时（%s）", id, timeout)
			return testResponse{}
		}
	}
}

// blackhole 起一个"接线但永不出声"的服务端：Accept 之后既不送 banner
// 也不回包。这正是"端口填错 / 前面挡着只放行 SYN 的设备"的样子。
func blackhole(t *testing.T) (port int, stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var held []net.Conn

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port, func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range held {
			_ = c.Close()
		}
		held = nil
		mu.Unlock()
	}
}

// TestSlowSSHOpenDoesNotBlockStream 是"SSH 退出后无法重试重连"的回归测试。
//
// 旧实现里请求在读循环里串行执行：一条连不上的主机会让随后的 term.open、
// term.resize、term.close 全部排队，界面上就是"点了没反应、再也连不上"。
// 现在请求并发执行，黑洞主机只该拖慢它自己那一条请求。
func TestSlowSSHOpenDoesNotBlockStream(t *testing.T) {
	port, stop := blackhole(t)
	defer stop()

	srv := newTestServer(t)
	defer srv.Shutdown()

	conn := newFakeConn()
	defer conn.close()
	go srv.serve(conn)

	// 1) 指向黑洞主机的连接：握手不会有结果，直到对端被关掉。
	conn.push(t, map[string]any{
		"id":     1,
		"method": "term.open",
		"params": map[string]any{
			"kind": "ssh",
			"cols": 80,
			"rows": 24,
			"ssh": map[string]any{
				"host": "127.0.0.1", "port": port, "user": "tester",
				"authType": "password", "password": "x",
			},
		},
	})

	time.Sleep(100 * time.Millisecond) // 让它真的进到拨号阶段

	// 2) 紧接着的普通请求必须立刻有响应。
	conn.push(t, map[string]any{"id": 2, "method": "app.info"})
	if resp := conn.waitResponse(t, 2, 3*time.Second); resp.Error != nil {
		t.Fatalf("app.info 不该失败：%s", resp.Error.Message)
	}

	// 3) 把黑洞关掉，那条 term.open 最终要以错误收尾，而不是永远悬着。
	stop()
	if resp := conn.waitResponse(t, 1, 20*time.Second); resp.Error == nil {
		t.Fatal("连不上黑洞主机时 term.open 应该报错")
	}

	if got := srv.sshPool.Stats(); got != 0 {
		t.Errorf("连接失败后池里不该留下条目，实际 %d 条", got)
	}
}

// TestFailedOpenDoesNotPoisonNextAttempt 覆盖"一次失败之后再也连不上"：
// 失败的那次不能留下任何占位，第二次必须能正常走完。
func TestFailedOpenDoesNotPoisonNextAttempt(t *testing.T) {
	deadPort, closeDead := blackhole(t)
	closeDead()

	srv := newTestServer(t)
	defer srv.Shutdown()

	conn := newFakeConn()
	defer conn.close()
	go srv.serve(conn)

	open := func(id int64, port int) {
		conn.push(t, map[string]any{
			"id": id, "method": "term.open",
			"params": map[string]any{
				"kind": "ssh", "cols": 80, "rows": 24,
				"ssh": map[string]any{
					"host": "127.0.0.1", "port": port, "user": "tester",
					"authType": "password", "password": "x",
				},
			},
		})
	}

	open(1, deadPort)
	if resp := conn.waitResponse(t, 1, 20*time.Second); resp.Error == nil {
		t.Fatal("连不上的端口应该报错")
	}

	// 真服务端：第二次必须成功。
	goodPort, stopGood := startTestSSHD(t)
	defer stopGood()
	open(2, goodPort)
	resp := conn.waitResponse(t, 2, 10*time.Second)
	if resp.Error != nil {
		t.Fatalf("第一次失败之后的重连应该成功，实际：%s", resp.Error.Message)
	}
}
