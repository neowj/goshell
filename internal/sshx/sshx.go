// Package sshx 封装远程 SSH 终端会话。
//
// 会话实现 ptyx.Session 接口，因此上层 API 与界面不需要区分
// “本地 shell” 和 “远程主机”——两者是同一种东西的两种来源。
package sshx

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"goshell/internal/ptyx"
)

// Config 描述一次 SSH 连接。
type Config struct {
	Host string
	Port int
	User string

	// 三种认证方式，按优先级排：私钥 > 密码 > ssh-agent。
	KeyPath       string
	KeyPassphrase string
	Password      string
	UseAgent      bool

	// AuthType 为连接面板选的方式：password | key | agent | auto。
	// auto 表示"自己找"：ssh-agent + ~/.ssh 下识别到的默认私钥，
	// 与 OpenSSH 直接 ssh host 的行为一致。
	AuthType string

	Cols uint16
	Rows uint16

	// Timeout 为建立连接的超时，零值取 15 秒。
	Timeout time.Duration

	// HostKeys 用于 TOFU 指纹校验，为 nil 时跳过校验（仅供调试）。
	HostKeys *HostKeyStore
	// OnHostKey 在拿到主机密钥时回调，便于界面提示“首次信任”。
	OnHostKey func(info HostKeyInfo)
}

type session struct {
	client *ssh.Client
	sess   *ssh.Session
	stdin  io.WriteCloser

	// gone 在整条连接断开时关闭；见 session.Wait 里为什么需要它。
	gone <-chan struct{}

	pool    *Pool
	poolKey string

	// sizeMu 保护 cols/rows：Resize 由 RPC 并发调用，Describe 由日志路径读取。
	sizeMu sync.Mutex
	cols   uint16
	rows   uint16

	waitCh     chan int
	closeOnce  sync.Once
	releaseOne sync.Once
	done       chan struct{}

	// closing 在 Close 开始时置位：之后的写直接失败，不再进 x/crypto。
	closing atomic.Bool
	// writeMu 串行化写，并让 Close 能等到"手上这一次写"结束。
	//
	// 需要它的原因在 x/crypto 里：Channel.Write 与 CloseWrite 会并发读写
	// 同一个 chanClose 状态，我们的"输入写 goroutine + 关标签"天然会撞上。
	// 那不是一个可以忽略的统计字段——写与关丢包会让协议层状态错位。
	writeMu sync.Mutex
}

// Dial 在给定连接池上建立一个新的交互式 shell 会话。
//
// 同一 user@host:port 的连接会被复用：第二个、第三个会话不重新认证，
// 也不重新校验指纹——这正是"克隆会话"能瞬间开出来的原因。
func (p *Pool) Dial(cfg Config) (ptyx.Session, error) {
	if err := normalize(&cfg); err != nil {
		return nil, err
	}

	h, err := p.acquire(cfg)
	if err != nil {
		return nil, err
	}

	sess, err := h.client.NewSession()
	if err != nil {
		// 服务端明确拒绝了这条新通道（而不是链路坏了）：
		// 最常见的是 sshd 的 MaxSessions，一台机器开满 10 个标签就到顶了，
		// 堡垒机/跳板机还会按策略限制。这时候整条连接是好的，把它
		// drop 掉等于**连带杀掉用户已经开着的所有标签**，然后重新认证、
		// 再被拒一次——用户看到的就是"点连接，全部标签闪断，然后登录失败"。
		var openErr *ssh.OpenChannelError
		if errors.As(err, &openErr) {
			p.release(h.key, h.client)
			return nil, fmt.Errorf("%s", describeOpenRejected(openErr))
		}

		if h.reused {
			// 复用的连接可能已经僵死：必须强删，不能只 release——
			// 引用计数可能因为历史泄漏不为零，release 之后这条坏连接还留在池里，
			// 下一次 acquire 又拿到它，就变成"再也连不上"。
			p.drop(h.key, h.client)
			h, err = p.acquire(cfg)
			if err != nil {
				return nil, err
			}
			sess, err = h.client.NewSession()
			if err != nil && errors.As(err, &openErr) {
				p.release(h.key, h.client)
				return nil, fmt.Errorf("%s", describeOpenRejected(openErr))
			}
		}
	}
	if err != nil {
		p.release(h.key, h.client)
		return nil, fmt.Errorf("打开会话失败：%w", err)
	}

	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	if err := sess.RequestPty("xterm-256color", int(cfg.Rows), int(cfg.Cols), modes); err != nil {
		_ = sess.Close()
		p.release(h.key, h.client)
		return nil, fmt.Errorf("请求伪终端失败：%w", err)
	}

	stdin, err := sess.StdinPipe()
	if err != nil {
		_ = sess.Close()
		p.release(h.key, h.client)
		return nil, fmt.Errorf("获取输入通道失败：%w", err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		p.release(h.key, h.client)
		return nil, fmt.Errorf("获取输出通道失败：%w", err)
	}
	sess.Stderr = sess.Stdout // 终端里标准错误与标准输出共用一路

	if err := sess.Shell(); err != nil {
		_ = sess.Close()
		p.release(h.key, h.client)
		return nil, fmt.Errorf("启动远端 shell 失败：%w", err)
	}

	s := &session{
		client:  h.client,
		sess:    sess,
		stdin:   stdin,
		gone:    h.gone,
		pool:    p,
		poolKey: h.key,
		cols:    cfg.Cols,
		rows:    cfg.Rows,
		waitCh:  make(chan int, 1),
		done:    make(chan struct{}),
	}

	go func() {
		err := sess.Wait()
		code := 0
		var exitErr *ssh.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitStatus()
		} else if err != nil {
			code = -1
		}

		// 没有 exit-status 的结束要分清是"shell 自己退了"还是"链路断了"。
		//
		// 这一步必须在 releaseConn 之前做：释放最后一个引用会主动 close 连接，
		// 那之后 gone 里就再也看不出是谁关的了（我们关的，会被记成 byUs）。
		// 之前放在 Wait() 里就是这个竞态——掉线时 release 抢先一步，
		// 于是掉线被判成正常退出，自动重连不触发。
		if code < 0 && !s.transportGone() {
			code = 0
		}

		s.waitCh <- code
		close(s.done)
		// 远端主动断开时也要把引用还回去，否则连接会一直挂在池里。
		s.releaseConn()
	}()

	return &reader{session: s, r: stdout}, nil
}

func normalize(cfg *Config) error {
	if cfg.Host == "" {
		return errors.New("主机地址不能为空")
	}
	if cfg.User == "" {
		return errors.New("用户名不能为空")
	}
	if cfg.Port == 0 {
		cfg.Port = 22
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return fmt.Errorf("端口 %d 不合法，应为 1 到 65535", cfg.Port)
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 15 * time.Second
	}
	if cfg.Cols == 0 {
		cfg.Cols = 100
	}
	if cfg.Rows == 0 {
		cfg.Rows = 30
	}
	return nil
}

const (
	// keepAliveInterval 是心跳间隔。
	//
	// 它同时决定"多久能发现连接已经死了"：TCP 半开连接不会自己报错，
	// 只有下一次写失败才会暴露。这里取 15 秒，与界面自动重连的节奏对齐，
	// 最迟 15+10=25 秒内一定能发现，而不是等 TCP 自己重传超时（几分钟）。
	keepAliveInterval = 15 * time.Second
	// keepAliveTimeout 是单次心跳的上限。超时视为连接半死并主动断开。
	keepAliveTimeout = 10 * time.Second

	// privateDialTimeout 是内网地址的拨号上限。
	//
	// 内网地址只可能是两种：同网段（RTT 一般 <20ms）或根本不可达。
	// 合盖睡一夜、换了 Wi-Fi 或拔了 VPN 之后再去连旧网段的主机，包发出去
	// 没人应答，用默认 15 秒只是让人干等。5 秒足够覆盖同网段与 VPN 链路。
	privateDialTimeout = 5 * time.Second

	// TCP keepalive 参数：空闲 30 秒后开始探测，每 10 秒一次，连续 3 次
	// 无应答（约 1 分钟）由内核判定链路失效，让阻塞中的读写立刻返回错误。
	// 取值比 OpenSSH 默认（TCPKeepAlive yes，跟随系统约 2 小时）激进得多，
	// 目的是让"合盖睡眠 / 换网络"之后不必等内核的重传超时（可达 15 分钟）。
	tcpKeepAliveIdle     = 30 * time.Second
	tcpKeepAliveInterval = 10 * time.Second
	tcpKeepAliveCount    = 3
)

// dialClient 建立一条新连接（认证 + 指纹校验），供连接池使用。
func dialClient(cfg Config) (*ssh.Client, error) {
	auths, cleanupAgent, err := buildAuth(cfg)
	if err != nil {
		return nil, err
	}
	defer cleanupAgent()

	hostKeyCB := func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if cfg.HostKeys == nil {
			return nil
		}
		info := HostKeyInfo{
			Host:        cfg.Host,
			Port:        cfg.Port,
			KeyType:     key.Type(),
			Fingerprint: ssh.FingerprintSHA256(key),
		}
		result, err := cfg.HostKeys.Verify(info)
		if err != nil {
			return err
		}
		if cfg.OnHostKey != nil {
			info.Status = result
			cfg.OnHostKey(info)
		}
		return nil
	}

	clientCfg := &ssh.ClientConfig{
		User:            cfg.User,
		Auth:            auths,
		HostKeyCallback: hostKeyCB,
		Timeout:         cfg.Timeout,
	}

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))

	// 内网地址不值得等 15 秒：要么同网段秒连，要么根本不在这个网络里。
	dialTimeout := dialTimeoutFor(cfg.Host, cfg.Timeout)

	// TCP 连接与 SSH 握手（密钥交换 + 认证）都必须有硬上限。
	//
	// ssh.ClientConfig.Timeout 只作用于 TCP 拨号：一台"接受连接但永远不说话"
	// 的机器（端口填错、前面挡着只放行 SYN 的设备、内核吞了 SYN-ACK）能让
	// 握手挂上几分钟——TCP 重传自己就要 75 秒以上。而这段时间里界面上
	// 一直显示"连接中"，用户只能反复重点，越点越堵。
	//
	// 内核层的 TCP keepalive 一并显式配置：应用层心跳（keepalive@openssh.com）
	// 每 15 秒一次，负责"判断业务是否可用"；TCP keepalive 负责让内核在链路
	// 静默消失后主动探测并最终把 socket 置为不可用（默认 idle 30s × 3 次 ≈
	// 1 分钟），这样即使应用层心跳的 goroutine 被系统睡眠拖住，连接也不会
	// 无限期地保持在"看起来已连接"的状态。
	dialer := net.Dialer{
		Timeout: dialTimeout,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     tcpKeepAliveIdle,
			Interval: tcpKeepAliveInterval,
			Count:    tcpKeepAliveCount,
		},
	}
	conn, err := dialer.Dial("tcp", addr)
	if err != nil {
		return nil, friendlyDialError(cfg, addr, err)
	}
	if err := conn.SetDeadline(time.Now().Add(dialTimeout)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("设置握手超时失败：%w", err)
	}

	sshConn, chans, reqs, err := ssh.NewClientConn(conn, addr, clientCfg)
	if err != nil {
		_ = conn.Close()
		return nil, friendlyDialError(cfg, addr, err)
	}
	// 握手完成后必须清掉 deadline：它是一个绝对时间点，
	// 留着的话连接会在 Timeout 之后整体失效（表现为"连上几十秒后突然断开"）。
	_ = conn.SetDeadline(time.Time{})

	client := ssh.NewClient(sshConn, chans, reqs)
	return client, nil
}

// reader 把 stdout 单独抽出来，避免在 session 上暴露多余字段。
type reader struct {
	*session
	r io.Reader
}

func (r *reader) Read(p []byte) (int, error) { return r.r.Read(p) }

func (s *session) Write(p []byte) (int, error) {
	if s.closing.Load() {
		return 0, io.ErrClosedPipe
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closing.Load() {
		return 0, io.ErrClosedPipe
	}
	return s.stdin.Write(p)
}

func (s *session) Resize(cols, rows uint16) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	s.sizeMu.Lock()
	s.cols, s.rows = cols, rows
	s.sizeMu.Unlock()
	// x/crypto 的参数顺序是 (height, width)，与直觉相反。
	return s.sess.WindowChange(int(rows), int(cols))
}

// Wait 返回退出码。判定在 Dial 的 goroutine 里做完，这里只取值。
func (s *session) Wait() (int, error) { return <-s.waitCh, nil }

// transportGone 判断整条连接是否已经异常断开（不是我们关的）。
//
// 预算 500ms：掉线时 mux 先关 channel、再把 IO 错误抛给 client.Wait()，
// 两者之间有个窗口，直接读 gone 会误判成"还活着"。这个等待只在异常路径
// （退出码为负）上发生，真实服务器都带 exit-status，用户正常 exit 零代价。
func (s *session) transportGone() bool {
	if s.gone == nil {
		return true
	}
	select {
	case <-s.gone:
		return true
	case <-time.After(500 * time.Millisecond):
		return false
	}
}

func (s *session) Pid() int { return 0 }

// PoolKey 返回这条会话所属连接在池里的键（user@host:port）。
// 上层用它把"这条连接的心跳断了"精确地告诉连在这台机器上的那几个标签，
// 而不是给所有终端发一条无关的通告。
func (s *session) PoolKey() string { return s.poolKey }

func (s *session) Describe() string {
	s.sizeMu.Lock()
	defer s.sizeMu.Unlock()
	return fmt.Sprintf("ssh %dx%d", s.cols, s.rows)
}

func (s *session) Close() error {
	s.closeOnce.Do(func() {
		s.closing.Store(true)

		// 等手上那一次写结束再关。写一次最坏是对端窗口满而阻塞，
		// 所以必须给上限——关标签这个动作绝不能被一个卡住的写无限拖住。
		// 超时后就硬关：连接层的 watchdog 随后会收掉整条链路。
		released := make(chan struct{})
		go func() {
			s.writeMu.Lock()
			s.writeMu.Unlock()
			close(released)
		}()
		select {
		case <-released:
		case <-time.After(500 * time.Millisecond):
		}

		_ = s.stdin.Close()
		_ = s.sess.Close()
		s.releaseConn()
	})
	return nil
}

// releaseConn 确保引用只归还一次（Close 与远端退出都会走到这里）。
func (s *session) releaseConn() {
	s.releaseOne.Do(func() {
		if s.pool != nil {
			s.pool.release(s.poolKey, s.client)
		}
	})
}

func buildAuth(cfg Config) ([]ssh.AuthMethod, func(), error) {
	var auths []ssh.AuthMethod
	cleanup := func() {}

	// 1. 显式指定的私钥
	if cfg.KeyPath != "" {
		signer, err := loadSigner(cfg.KeyPath, cfg.KeyPassphrase)
		if err != nil {
			return nil, cleanup, err
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}

	// 2. 密码
	if cfg.Password != "" {
		auths = append(auths, ssh.Password(cfg.Password))
	}

	// 3. agent。auto 模式下也带上它：OpenSSH 本来就会先问 agent。
	wantAgent := cfg.UseAgent || cfg.AuthType == "agent" || cfg.AuthType == "auto"
	if !wantAgent && len(auths) == 0 && os.Getenv("SSH_AUTH_SOCK") != "" {
		wantAgent = true // 兜底：什么都没配，但机器上真有个 agent
	}
	if wantAgent {
		if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
			if conn, err := net.Dial("unix", sock); err == nil {
				ag := agent.NewClient(conn)
				auths = append(auths, ssh.PublicKeysCallback(ag.Signers))
				cleanup = func() { _ = conn.Close() }
			}
		}
	}

	// 4. auto：把 ~/.ssh 下识别到的默认私钥都递上去，让服务端挑。
	//    只试未加密的——加密私钥没有口令，试也是白试，只会拖慢失败。
	if cfg.AuthType == "auto" && cfg.KeyPath == "" {
		for _, info := range DiscoverKeys(DefaultSSHDir()) {
			if info.Encrypted {
				continue
			}
			signer, err := loadSigner(info.Path, "")
			if err != nil {
				continue
			}
			auths = append(auths, ssh.PublicKeys(signer))
		}
	}

	if len(auths) == 0 {
		return nil, cleanup, errors.New("没有可用的认证方式：请在 ~/.ssh 下准备私钥、填写密码，或启动 ssh-agent")
	}
	return auths, cleanup, nil
}

// loadSigner 读并解析一个私钥文件。
func loadSigner(path, passphrase string) (ssh.Signer, error) {
	raw, err := os.ReadFile(expandHome(path))
	if err != nil {
		return nil, fmt.Errorf("读取私钥 %s 失败：%w", path, err)
	}

	var signer ssh.Signer
	if passphrase != "" {
		signer, err = ssh.ParsePrivateKeyWithPassphrase(raw, []byte(passphrase))
	} else {
		signer, err = ssh.ParsePrivateKey(raw)
	}
	if err != nil {
		var missing *ssh.PassphraseMissingError
		if errors.As(err, &missing) {
			return nil, fmt.Errorf("私钥 %s 已加密，需要填写私钥口令", filepath.Base(path))
		}
		return nil, fmt.Errorf("解析私钥 %s 失败：%w", filepath.Base(path), err)
	}
	return signer, nil
}

// ping 做一次端到端探活，并给等待设上限。
//
// 为什么不用 keepalive@openssh.com 的全局请求：x/crypto 的 mux 对带
// wantReply 的全局请求是"持锁等回包"的，而这个锁只有**收到回包**才会释放。
// 一旦某次回包在链路上丢了（半开连接、NAT 表项超时），那个 goroutine 就
// 永远留在锁里，此后这条连接上任何全局请求——包括下一次心跳——都发不出去。
// 结果是我们既不能说它活，也不能说它死，只能靠 Close 强行解锁，
// 而那会把连在这条连接上的所有终端一起打掉。
//
// 所以改用"打开一个空会话通道再立刻关掉"：
//   - 它走的是通道多路复用，不碰全局请求锁，超时不会污染后续探测；
//   - 它是真正的端到端往返（服务端要回 channel-open confirmation），
//     比只写一个字节更能证明链路可用；
//   - 服务端明确拒绝（MaxSessions 满了、策略禁止）会回 OpenChannelError，
//     这恰恰证明连接是活的——必须判活，否则"标签开满 10 个"会被误判成掉线。
func ping(client *ssh.Client, timeout time.Duration) bool {
	done := make(chan bool, 1)
	go func() {
		sess, err := client.NewSession()
		if err != nil {
			var rejected *ssh.OpenChannelError
			// 有回包（哪怕是拒绝）就说明链路通、服务端在正常工作。
			done <- errors.As(err, &rejected)
			return
		}
		_ = sess.Close()
		done <- true
	}()

	select {
	case ok := <-done:
		return ok
	case <-time.After(timeout):
		return false
	}
}

// describeOpenRejected 把"服务端拒绝开通道"翻译成用户能行动的话。
func describeOpenRejected(err *ssh.OpenChannelError) string {
	if err.Reason == ssh.Prohibited {
		return "远端拒绝打开新会话：同一连接上的会话数已到上限（sshd 的 MaxSessions 或堡垒机策略）。" +
			"请关掉这台机器上的一些标签后重试；已有会话不受影响"
	}
	return fmt.Sprintf("远端拒绝打开新会话：%s（%v）", err.Message, err.Reason)
}

func friendlyDialError(cfg Config, addr string, err error) error {
	var netErr net.Error
	switch {
	case errors.As(err, &netErr) && netErr.Timeout():
		// 内网地址超时，十有八九是"换了网络位置"：笔记本从公司带回家、
		// 拔了 VPN、换了个 Wi-Fi。把本机地址一起报出来，用户一眼就知道
		// 是网段不对，而不是以为终端坏了。这是最常见的一种"连不上"。
		if isPrivateAddress(cfg.Host) {
			return fmt.Errorf(
				"连接 %s 超时：这是内网地址，当前网络可能不在同一网段（本机 %s）。"+
					"请确认 VPN 是否已连接、是否换了 Wi-Fi",
				addr, localIPv4())
		}
		return fmt.Errorf("连接 %s 超时：主机不可达，或 %d 端口没有在跑 SSH（握手也要在超时内完成）", addr, cfg.Port)
	case err != nil && (containsAny(err.Error(), "no such host")):
		return fmt.Errorf("无法解析主机 %s", cfg.Host)
	case err != nil && containsAny(err.Error(), "connection refused"):
		return fmt.Errorf("%s 拒绝连接：请确认 sshd 正在监听 %d 端口", addr, cfg.Port)
	case err != nil && containsAny(err.Error(), "unable to authenticate", "no supported methods"):
		return fmt.Errorf("认证失败：用户名 %s 的凭据被拒绝", cfg.User)
	default:
		return fmt.Errorf("连接 %s 失败：%w", addr, err)
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// dialTimeoutFor 给内网地址收紧拨号预算：同网段要么秒连，要么就是不在
// 这个网络里，没有"慢一点但能连上"的中间态值得等 15 秒。
// 主机名一律按公网处理——解析出来是什么网段，只有拨号时才知道。
func dialTimeoutFor(host string, base time.Duration) time.Duration {
	if isPrivateAddress(host) && base > privateDialTimeout {
		return privateDialTimeout
	}
	return base
}

// isPrivateAddress 判断目标是不是 RFC1918 / 链路本地地址。
func isPrivateAddress(host string) bool {
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return false
	}
	return ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLoopback()
}

// localIPv4 返回本机第一个非回环 IPv4，用于告诉用户"你现在在哪个网段"。
func localIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "未知"
	}
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.IsLoopback() {
			continue
		}
		if v4 := n.IP.To4(); v4 != nil {
			return v4.String()
		}
	}
	return "未知"
}

func expandHome(p string) string {
	if len(p) > 1 && p[0] == '~' {
		if home, err := os.UserHomeDir(); err == nil {
			return home + p[1:]
		}
	}
	return p
}
