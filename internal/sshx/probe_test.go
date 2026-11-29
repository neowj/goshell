package sshx

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// TestProbeFailureDoesNotKillLiveConnection 锁定一条不变式：
// 复用前的探活失败，只能让"下一条新会话"去建立新连接，
// **不能关掉这条连接**——上面还挂着用户正在用的终端。
//
// 这是"闲置一会儿回来点个新标签，所有标签一起闪断、还得重新登录"的直接成因：
// 一次 800ms 的探活超时（链路只是慢、对端只是在忙）就把整条连接 drop 了。
func TestProbeFailureDoesNotKillLiveConnection(t *testing.T) {
	srv, stop := startRejectingSSHD(t, 0) // 0 = 不限制
	defer stop()
	px := startBlackhole(t, srv.addr)

	pool := NewPool()
	defer pool.Close()

	cfg := Config{Host: "127.0.0.1", Port: px.port, User: "u", Password: "p", Timeout: 3 * time.Second}
	first, err := pool.Dial(cfg)
	if err != nil {
		t.Fatalf("首次连接失败：%v", err)
	}
	defer func() { _ = first.Close() }()

	// 链路静默失效：探活必然失败。
	px.freeze()
	if _, err := pool.Dial(cfg); err == nil {
		t.Fatal("链路已断，新连接不该成功")
	}
	if got := pool.Live(); got != 1 {
		t.Fatalf("探活失败后旧连接必须继续存活，实际 live=%d", got)
	}
	if got := pool.Stats(); got != 0 {
		t.Fatalf("探活失败的连接应被摘出复用池，实际 conns=%d", got)
	}

	// 链路恢复后，用户已经开着的那个终端必须还能正常输入——
	// 数据通道和"开新通道"是两条独立路径，前者不该被探活误判波及。
	px.thaw()
	if _, err := first.Write([]byte("x")); err != nil {
		t.Fatalf("探活失败把仍在使用的会话废掉了（用户的所有标签会一起闪断）：%v", err)
	}
}

// TestChannelRejectionKeepsConnection 覆盖"服务端拒绝开新通道"。
//
// sshd 的 MaxSessions（默认 10）或堡垒机策略会拒绝对话通道。这种拒绝说明
// **连接是好的、认证是好的**，只是这台机器上标签开太多。把它当成链路故障
// 去 drop 整条连接，会连带杀掉用户已经开着的所有标签，然后重新认证再被拒——
// 用户看到的就是"一连接就全部闪断，然后登录失败"。
func TestChannelRejectionKeepsConnection(t *testing.T) {
	srv, stop := startRejectingSSHD(t, 1) // 每条连接只允许 1 个会话通道
	defer stop()

	pool := NewPool()
	defer pool.Close()

	cfg := Config{Host: "127.0.0.1", Port: srv.port, User: "u", Password: "p", Timeout: 3 * time.Second}
	first, err := pool.Dial(cfg)
	if err != nil {
		t.Fatalf("第一次开会话失败：%v", err)
	}
	defer func() { _ = first.Close() }()

	_, err = pool.Dial(cfg)
	if err == nil {
		t.Fatal("服务端已拒绝开通道，第二次 Dial 不该成功")
	}
	if !containsAny(err.Error(), "会话数已到上限") {
		t.Fatalf("错误信息没有说清是 MaxSessions 限制：%v", err)
	}

	// 关键：第一条连接不能被连带关掉。
	if got := pool.Live(); got != 1 {
		t.Fatalf("被拒开通道后连接应保留，实际 live=%d", got)
	}
	if _, werr := first.Write([]byte("x")); werr != nil {
		t.Fatalf("已有会话被连带关掉了：%v", werr)
	}
}

// ---------------------------------------------------------------- 测试基建

type rejectingSSHD struct {
	addr string
	port int
}

// startRejectingSSHD 起一个最小 sshd：maxSessions > 0 时，
// 每条连接上最多允许这么多 session 通道，其余以 Prohibited 拒绝。
func startRejectingSSHD(t *testing.T, maxSessions int) (*rejectingSSHD, func()) {
	t.Helper()
	cfg := testServerConfig(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &rejectingSSHD{
		addr: ln.Addr().String(),
		port: ln.Addr().(*net.TCPAddr).Port,
	}

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(n net.Conn) {
				_, chans, reqs, err := ssh.NewServerConn(n, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				var opened int32
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(ssh.UnknownChannelType, "only session")
						continue
					}
					if maxSessions > 0 && atomic.AddInt32(&opened, 1) > int32(maxSessions) {
						_ = newCh.Reject(ssh.Prohibited, "too many sessions")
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
						buf := make([]byte, 256)
						for {
							if _, err := ch.Read(buf); err != nil {
								return
							}
						}
					}()
				}
			}(c)
		}
	}()

	return srv, func() { _ = ln.Close() }
}

// blackhole 是可以在不关闭 TCP 的前提下让字节全部消失的代理，
// 用来模拟"合盖睡眠 / 换 Wi-Fi / NAT 表项被静默丢弃"这种半开链路。
type blackhole struct {
	ln     net.Listener
	target string
	port   int
	frozen atomic.Bool
}

func startBlackhole(t *testing.T, target string) *blackhole {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &blackhole{ln: ln, target: target, port: ln.Addr().(*net.TCPAddr).Port}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", b.target)
			if err != nil {
				_ = c.Close()
				continue
			}
			go b.pump(c, up)
			go b.pump(up, c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return b
}

func (b *blackhole) freeze() { b.frozen.Store(true) }
func (b *blackhole) thaw()   { b.frozen.Store(false) }

func (b *blackhole) pump(src, dst net.Conn) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if b.frozen.Load() {
				continue // 读掉不转发：模拟静默丢包，而不是写阻塞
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

func testServerConfig(t *testing.T) *ssh.ServerConfig {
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
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
			return nil, nil
		},
	}
	cfg.AddHostKey(signer)
	return cfg
}

func (r *rejectingSSHD) String() string { return fmt.Sprintf("rejectingSSHD(%s)", r.addr) }
