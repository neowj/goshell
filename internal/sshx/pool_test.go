package sshx

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// slowAuthServer 起一个认证故意慢 200ms 的 SSH 服务端，并统计被接受的 TCP 连接数。
// 用来验证"并发打开同一台主机只握手一次"。
func slowAuthServer(t *testing.T) (port int, accepts *int32, stop func()) {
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
			time.Sleep(200 * time.Millisecond)
			return nil, nil
		},
	}
	srvCfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var count int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			atomic.AddInt32(&count, 1)
			go serveTestConn(conn, srvCfg)
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port, &count, func() { _ = ln.Close() }
}

// TestConcurrentOpenSharesOneHandshake 保证并发打开同一台主机只发生一次握手。
//
// 没有这一层时，同时点开多个格子（或克隆）会各自发起完整认证：
// 最后一次握手成功、其余白做，用户感受到的就是"连接很慢"。
func TestConcurrentOpenSharesOneHandshake(t *testing.T) {
	port, accepts, stop := slowAuthServer(t)
	defer stop()

	pool := NewPool()
	defer pool.Close()
	cfg := testConfig(port)

	const n = 5
	var wg sync.WaitGroup
	errs := make(chan error, n)

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sess, err := pool.Dial(cfg)
			if err != nil {
				errs <- err
				return
			}
			_ = sess
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发连接失败：%v", err)
	}

	if got := atomic.LoadInt32(accepts); got != 1 {
		t.Errorf("并发打开 %d 个会话应只握手 1 次，实际 TCP 连接数 %d", n, got)
	}
	if got := pool.Stats(); got != 1 {
		t.Errorf("池里应只有 1 条连接，实际 %d", got)
	}
}

// TestHandshakeTimeout 保证"接线但不出声"的主机不会把连接悬住：
// 超时来自 SetDeadline，而不是等 TCP 自己重传超时。
func TestHandshakeTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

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
	defer func() {
		mu.Lock()
		for _, c := range held {
			_ = c.Close()
		}
		mu.Unlock()
	}()

	cfg := testConfig(ln.Addr().(*net.TCPAddr).Port)
	cfg.Timeout = 500 * time.Millisecond

	start := time.Now()
	_, err = dialClient(cfg)
	if err == nil {
		t.Fatal("对不出声的主机应该握手失败")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("握手超时没生效，耗时 %s", elapsed)
	}
}
