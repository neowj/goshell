package sshx

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// dialTestClient 建一条真实 SSH 连接供 keepAliveTick 使用。
func dialTestClient(t *testing.T) *ssh.Client {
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
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(n net.Conn) {
				_, _, _, _ = ssh.NewServerConn(n, cfg)
			}(c)
		}
	}()

	ccfg := &ssh.ClientConfig{
		User:            "t",
		Auth:            []ssh.AuthMethod{ssh.Password("x")},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         2 * time.Second,
	}
	cl, err := ssh.Dial("tcp", ln.Addr().String(), ccfg)
	if err != nil {
		t.Fatal(err)
	}
	return cl
}

// TestKeepAliveTickByUsCloseDoesNotMarkGone 锁定一条不变式：
// 引用归零后我们自己 close 的连接，心跳失败时绝不能 markGone。
// gone 一旦被误关，同一条连接上其他会话的 transportGone 判定会被污染，
// 用户刚正常退出就被当成掉线触发自动重连。
func TestKeepAliveTickByUsCloseDoesNotMarkGone(t *testing.T) {
	cl := dialTestClient(t)
	e := &pooledConn{client: cl, gone: make(chan struct{})}
	e.byUs.Store(true)
	_ = cl.Close() // 我们主动关

	if keepAliveTick(e) {
		t.Fatal("已关闭的连接心跳应该失败")
	}
	select {
	case <-e.gone:
		t.Fatal("我们自己关的连接被标记成 gone——用户退出会被误判成掉线")
	default:
	}
}

// 对照组：不是我们关的（对端消失），心跳失败必须 markGone，
// 否则上层永远发现不了掉线，自动重连不会触发。
func TestKeepAliveTickPeerGoneMarksGone(t *testing.T) {
	cl := dialTestClient(t)
	e := &pooledConn{client: cl, gone: make(chan struct{})}
	// 对端断开：直接关底层 TCP（sshx 没暴露 transport，用 Close 模拟对端消失，
	// byUs 保持 false）。
	_ = cl.Close()

	if keepAliveTick(e) {
		t.Fatal("对端已断的连接心跳应该失败")
	}
	select {
	case <-e.gone:
	default:
		t.Fatal("对端断开没有被标记成 gone——自动重连不会触发")
	}
}
