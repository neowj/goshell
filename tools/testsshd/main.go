// Command testsshd 起一个只用于本地验证的最小 SSH 服务端。
//
// 默认：任意密码/任意公钥都通过；session 支持 pty-req / shell，
// 带一个最小化的"假 shell"——回显按键、执行 echo/pwd 等几条命令、
// 收到 exit 时回发 exit-status 再关 channel。
//
//	# 任意凭据均可登录（默认）
//	go run ./tools/testsshd -addr 127.0.0.1:2222
//	# 只接受指定密码（测"密码错误被拒"）；此模式下公钥一律拒绝
//	go run ./tools/testsshd -addr 127.0.0.1:2223 -password secret123
//
// 为什么 2026-11-28 版本加了假 shell：纯回显服务器读不到命令输出，
// 探针只能断言"连接上了"，断言不了"输入输出与退出码"。
// exit-status 是真实 sshd 的必备行为——没有它就无法验证
// "用户 exit 不触发自动重连"与"真实退出码"这两条核心承诺。
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"flag"
	"log"
	"net"
	"os"
	"strings"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// errWrongPassword 是 -password 模式下凭据不匹配时的拒绝原因。
var errWrongPassword = errors.New("密码错误")

// loadOrMakeHostKey 从 path 加载 ed25519 主机密钥；没有就生成一份存进去（0600）。
func loadOrMakeHostKey(path string) (ssh.Signer, error) {
	if raw, err := os.ReadFile(path); err == nil {
		k, err := ssh.ParseRawPrivateKey(raw)
		if err != nil {
			return nil, err
		}
		return ssh.NewSignerFromKey(k)
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, "testsshd host key")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, err
	}
	return ssh.NewSignerFromKey(priv)
}

func main() {
	addr := flag.String("addr", "127.0.0.1:2222", "监听地址")
	password := flag.String("password", "", "要求该密码；为空时任意密码通过（此模式下公钥认证关闭）")
	hostkeyFile := flag.String("hostkeyfile", "", "主机密钥持久化路径：重启后指纹不变，供断线重连测试使用；缺省每次生成新密钥")
	flag.Parse()

	var signer ssh.Signer
	var err error
	if *hostkeyFile != "" {
		signer, err = loadOrMakeHostKey(*hostkeyFile)
	} else {
		var priv ed25519.PrivateKey
		_, priv, err = ed25519.GenerateKey(rand.Reader)
		if err == nil {
			signer, err = ssh.NewSignerFromKey(priv)
		}
	}
	if err != nil {
		log.Fatalf("准备主机密钥失败: %v", err)
	}

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			// -password 模式必须**比对**密码而不是无条件拒绝：
			// 首版写成"开了 -password 就一律 errWrongPassword"，正确的密码也被拒。
			if *password != "" && string(pw) != *password {
				return nil, errWrongPassword
			}
			return nil, nil
		},
	}
	// -password 模式下关闭公钥：让"凭据错误"这条路径可以干净地测出来，
	// 否则客户端先递上任意可用的公钥，错误密码根本走不到。
	if *password == "" {
		cfg.PublicKeyCallback = func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			return nil, nil
		}
	}
	cfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("监听失败: %v", err)
	}
	if *password != "" {
		log.Printf("testsshd 监听 %s（要求密码 %q，拒绝公钥）", ln.Addr(), *password)
	} else {
		log.Printf("testsshd 监听 %s（任意用户 / 任意密码 / 任意公钥）", ln.Addr())
	}

	for {
		conn, err := ln.Accept()
		if err != nil {
			log.Printf("accept: %v", err)
			return
		}
		go serve(conn, cfg)
	}
}

func serve(nConn net.Conn, cfg *ssh.ServerConfig) {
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
		go handleSession(ch, chReqs)
	}
}

// handleSession 先处理 channel 请求，按类型分流：
// subsystem=sftp → 真实 SFTP 服务端（pkg/sftp），该通道**不能**收到 shell 横幅
// ——客户端会把 "testsshd ready" 当 SFTP 版本包解析，直接 "packet too long"；
// shell → 进入交互式假 shell（回显、内置命令、exit 带退出码）。
func handleSession(ch ssh.Channel, chReqs <-chan *ssh.Request) {
	defer ch.Close()

	for req := range chReqs {
		switch req.Type {
		case "pty-req", "env", "window-change":
			req.Reply(true, nil)
		case "subsystem":
			if len(req.Payload) >= 4 && string(req.Payload[4:]) == "sftp" {
				req.Reply(true, nil)
				if srv, srvErr := sftp.NewServer(ch); srvErr == nil {
					_ = srv.Serve()
				}
				return
			}
			req.Reply(false, nil)
		case "shell":
			req.Reply(true, nil)
			shellLoop(ch, chReqs)
			return
		default:
			req.Reply(false, nil)
		}
	}
}

// shellLoop 交互式假 shell：横幅、回显、几条内置命令、exit 带退出码。
// 同时继续处理 window-change 之类的后续请求。
func shellLoop(ch ssh.Channel, chReqs <-chan *ssh.Request) {
	go func() {
		for req := range chReqs {
			switch req.Type {
			case "pty-req", "env", "window-change", "shell":
				req.Reply(true, nil)
			default:
				req.Reply(false, nil)
			}
		}
	}()

	_, _ = ch.Write([]byte("testsshd ready\r\n$ "))

	var line []byte
	buf := make([]byte, 256)
	for {
		n, err := ch.Read(buf)
		if err != nil {
			return
		}
		for _, b := range buf[:n] {
			switch b {
			case 0x15: // Ctrl-U：清空当前行（真实终端行编辑语义，批量执行依赖它）
				line = line[:0]
			case '\r', '\n':
				if len(line) == 0 {
					_, _ = ch.Write([]byte("\r\n$ "))
					continue
				}
				cmd := string(line)
				line = line[:0]
				_, _ = ch.Write([]byte("\r\n"))
				// 回显换行后执行命令，返回值决定是否结束会话。
				if code, done := runCommand(ch, cmd); done {
					sendExitStatus(ch, code)
					return
				}
				_, _ = ch.Write([]byte("$ "))
			case 0x7f: // backspace
				if len(line) > 0 {
					line = line[:len(line)-1]
					_, _ = ch.Write([]byte("\b \b"))
				}
			case 0x03: // Ctrl+C：作废当前行
				line = line[:0]
				_, _ = ch.Write([]byte("^C\r\n$ "))
			default:
				line = append(line, b)
				_, _ = ch.Write([]byte{b})
			}
		}
	}
}

// runCommand 执行一行命令。done=true 表示 shell 要退出，code 是退出码。
// 支持 ";" 分隔的复合命令与 $?（上一条命令的退出码）——批量执行探针
// 追加的哨兵形如 `; echo __GXxx__$?`，没有这两样就测不出真实退出码。
func runCommand(ch ssh.Channel, line string) (code int, done bool) {
	last := 0
	for _, cmd := range strings.Split(line, ";") {
		fields := strings.Fields(cmd)
		if len(fields) == 0 {
			continue
		}
		out := func(s string) { _, _ = ch.Write([]byte(s + "\r\n")) }
		switch fields[0] {
		case "exit", "logout":
			if len(fields) > 1 {
				return parseIntOr(fields[1]), true
			}
			return last, true
		case "echo":
			args := make([]string, 0, len(fields)-1)
			for _, a := range fields[1:] {
				args = append(args, strings.ReplaceAll(a, "$?", itoa(last)))
			}
			out(strings.Join(args, " "))
			last = 0
		case "pwd":
			out("/home/fake")
			last = 0
		case "true":
			last = 0
		case "false":
			last = 1
		case "env":
			out("HOME=/home/fake")
			out("USER=fake")
			last = 0
		default:
			out("sh: " + fields[0] + ": command not found")
			last = 127
		}
	}
	return last, false
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func parseIntOr(s string) int {
	n := 0
	neg := false
	for i, c := range s {
		if i == 0 && (c == '-' || c == '+') {
			neg = c == '-'
			continue
		}
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	if neg {
		return -n
	}
	return n
}

// sendExitStatus 在关 channel 前回发 exit-status，模拟真实 sshd。
func sendExitStatus(ch ssh.Channel, code int) {
	payload := make([]byte, 4)
	binary.BigEndian.PutUint32(payload, uint32(int32(code)))
	_, _ = ch.SendRequest("exit-status", false, payload)
}
