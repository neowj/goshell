package terms

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"goshell/internal/ptyx"
	"goshell/internal/sshx"
)

// termSession 是一个活跃的终端会话，可能是本地 shell，也可能是远程 SSH。
type termSession struct {
	id      string
	kind    string
	title   string
	host    string
	poolKey string // SSH 会话所属连接池键，用于把链路故障定位到具体标签
	sess    ptyx.Session
	cols    uint16
	rows    uint16
	closed  atomic.Bool

	// sizeMu 只保护 cols/rows 这对尺寸：resizeSession 写、listSessions 读，
	// 两者走的是不同的锁路径，不额外加这一层就是数据竞争
	//（-race 的现有用例不覆盖 resize 并发路径）。
	sizeMu sync.Mutex

	// mu 保护"输出该发给谁"这一组字段。终端的输出泵是热路径，
	// 而流可能在任意时刻断开/重连，所以这组字段必须真的加锁，
	// 不能像以前那样只在建立会话时写一次。
	mu sync.Mutex
	// stream / conn 记录当前把输出送到哪条流。
	//
	// 页面刷新会开一条新流，旧流断开；旧会话如果还活着，它的输出会被
	// 推到新流上——前端只认自己的 sessionId，这些帧全成了垃圾。
	// 记下归属就能做到：输出只回原流。
	stream uint64
	conn   streamConn
	// attached 表示这条会话曾经成功挂到某条流上。
	// 从未挂过（测试直接构造的会话）时才允许回退到"当前流"。
	attached bool
	// orphan 是流断开后的宽限计时器。
	//
	// 通道断开不等于用户不要这些终端了：机器从睡眠里醒来、WebView 被
	// 系统回收重建，都会让流无声消失。立刻杀掉所有会话的代价是正在跑的
	// 命令（编译、tail -f、长任务）全部丢失。所以先挂起，等新流来认领；
	// 超时才真正收掉。outBuf 就是挂起期间攒下的输出，认领时一并补发。
	orphan *time.Timer
	outBuf []byte

	// input 是输入队列，由单独的 writer goroutine 串行消费。
	//
	// 输入绝不能写在读循环里：终端处于 Ctrl-S（XOFF）或正在大段粘贴时，
	// 写 PTY 会阻塞，读循环一卡，同一条流上的 resize / close / 新连接
	// 全部排队——表现为"整个界面假死"。
	input chan []byte
	done  chan struct{}
}

// orphanGrace 是流断开后会话的存活宽限期。
//
// 取值要盖住"WebView 进程被回收后页面重建 + 前端重连流"的整个耗时
// （实测在 1~3 秒，机器繁忙时更久），又不能让真正没人要的会话
// 长期占着 SSH 连接与 PTY。60 秒之外还有一层保护：一条连接的服务端
// 会话数是有上限的（MaxSessions），留着不放会把后续连接堵死。
//
// 变量而非常量：回归测试要把宽限期压到毫秒级，否则一条用例就得跑一分钟。
var orphanGrace = 60 * time.Second

// orphanBufferMax 是挂起期间暂存的输出上限。
//
// 超过就丢最老的字节：宁可牺牲一点滚动历史，也不能让一条后台
// `yes` 把进程内存吃干净。256KB 大约能装下几千行日志。
const orphanBufferMax = 256 << 10

// openParams 是 term.open 的入参。
type openParams struct {
	Kind string `json:"kind"` // local | ssh
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`

	// 本地会话
	Shell string `json:"shell,omitempty"`
	Dir   string `json:"dir,omitempty"`

	// 远程会话
	ProfileID string     `json:"profileId,omitempty"`
	SSH       *sshParams `json:"ssh,omitempty"`
}

type sshParams struct {
	Host          string `json:"host"`
	Port          int    `json:"port"`
	User          string `json:"user"`
	AuthType      string `json:"authType"` // password | key | agent
	Password      string `json:"password,omitempty"`
	KeyPath       string `json:"keyPath,omitempty"`
	KeyPassphrase string `json:"keyPassphrase,omitempty"`
	Title         string `json:"title,omitempty"`

	// SavePassword 表示用户勾了"记住密码"：认证成功后把密码写进加密密码库，
	// 下次连接不用再输。取消勾选则删除已存的那一份。
	SavePassword bool `json:"savePassword,omitempty"`
}

// openSessionCtx 与 openSession 相同，但会在连接建立后检查 ctx：
// 用户在这期间关掉窗口或刷新页面时，刚建好的会话要立刻收掉，
// 否则它会挂在注册表里继续吃一条连接，前端却永远看不到它。
func (s *Server) openSessionCtx(ctx context.Context, p openParams) (*termSession, error) {
	if p.Cols == 0 {
		p.Cols = 100
	}
	if p.Rows == 0 {
		p.Rows = 30
	}

	switch p.Kind {
	case "ssh":
		return s.openSSH(ctx, p)
	default:
		return s.openLocal(ctx, p)
	}
}

func (s *Server) openLocal(ctx context.Context, p openParams) (*termSession, error) {
	cfg := ptyx.Config{
		Shell: p.Shell,
		Dir:   p.Dir,
		Cols:  p.Cols,
		Rows:  p.Rows,
	}
	if cfg.Shell == "" {
		cfg.Shell = s.st.Settings().Shell
	}
	// 打包后的应用 cwd 通常是 "/"，直接继承会让终端开在根目录。
	// 用户期望的是自己的家目录。
	if cfg.Dir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			cfg.Dir = home
		}
	}

	sess, err := ptyx.Start(cfg)
	if err != nil {
		return nil, fmt.Errorf("启动本地终端失败：%w", err)
	}

	title := "本地终端"
	if cfg.Shell != "" {
		title = shortPath(cfg.Shell)
	}

	ts := &termSession{
		id:    newID(),
		kind:  "local",
		title: title,
		sess:  sess,
		cols:  p.Cols,
		rows:  p.Rows,
	}
	s.attachStream(ctx, ts)
	s.start(ts)
	return ts, nil
}

func (s *Server) openSSH(ctx context.Context, p openParams) (*termSession, error) {
	params := p.SSH
	profileID := p.ProfileID

	// 档案提供除密码外的连接信息；密码优先用本次请求的，其次用密码库里存的。
	if params == nil && profileID != "" {
		for _, pr := range s.st.Profiles() {
			if pr.ID == profileID {
				params = &sshParams{
					Host:     pr.Host,
					Port:     pr.Port,
					User:     pr.User,
					AuthType: pr.AuthType,
					KeyPath:  pr.KeyPath,
					Title:    pr.Name,
				}
				break
			}
		}
	}
	if params == nil {
		return nil, fmt.Errorf("缺少 SSH 连接参数")
	}

	// 本次没带密码就从加密库里取：勾过"记住密码"的主机，重连和重启后
	// 都不再要求手动输入。取不到也不报错，交给 SSH 层给出认证失败原因。
	//
	// providedPassword 区分"用户这次填的"和"从库里补的"：只有前者才按
	// 勾选状态写库/删库。否则从档案点连接（表单里没有密码）会被当成
	// "用户取消了记住"，把好端端的密码删掉。
	providedPassword := params.Password != ""
	if params.Password == "" {
		if saved := s.creds.Get(params.Host, params.Port, params.User); saved != "" {
			params.Password = saved
		}
	}

	cfg := sshx.Config{
		Host:          params.Host,
		Port:          params.Port,
		User:          params.User,
		Password:      params.Password,
		KeyPath:       params.KeyPath,
		KeyPassphrase: params.KeyPassphrase,
		UseAgent:      params.AuthType == "agent",
		AuthType:      params.AuthType,
		Cols:          p.Cols,
		Rows:          p.Rows,
		Timeout:       15 * time.Second,
		HostKeys:      s.hostKeys,
	}

	info := sshx.HostKeyInfo{Host: params.Host, Port: params.Port}
	cfg.OnHostKey = func(hi sshx.HostKeyInfo) {
		info = hi
	}

	sess, err := s.sshPool.Dial(cfg)
	if err != nil {
		return nil, err
	}

	// 认证成功才动密码库：失败时留着上一次的密码，用户改对后自然会覆盖。
	// 只在"密码认证"下管理，避免用私钥/agent 登录时误删已经存好的密码。
	if params.AuthType == "password" && providedPassword {
		if params.SavePassword {
			_ = s.creds.Set(params.Host, params.Port, params.User, params.Password)
		} else {
			_ = s.creds.Delete(params.Host, params.Port, params.User)
		}
	}
	// 握手期间用户可能已经关窗口/刷新页面：这条会话没有观众了，
	// 直接关掉把引用还回池子，不要留在注册表里。
	if ctx.Err() != nil {
		_ = sess.Close()
		return nil, ctx.Err()
	}

	title := params.Title
	if title == "" {
		title = fmt.Sprintf("%s@%s", params.User, params.Host)
	}

	ts := &termSession{
		id:    newID(),
		kind:  "ssh",
		title: title,
		host:  params.Host,
		sess:  sess,
		cols:  p.Cols,
		rows:  p.Rows,
	}
	// 记下连接池键：心跳断了要精确通知连在这台机器上的标签。
	if pk, ok := sess.(interface{ PoolKey() string }); ok {
		ts.poolKey = pk.PoolKey()
	}
	s.attachStream(ctx, ts)
	s.start(ts)

	// 首次连接时提示指纹，让用户知道这台机器被信任了。
	if info.Fingerprint != "" && info.Status == "new" {
		msg := "首次连接，已记录主机指纹"
		level := "info"
		// 写盘失败必须说出来：这次信任没被记住，下次连接还会再问一遍，
		// 不说的话用户会以为是客户端在反复抽风。
		if err := s.hostKeys.PersistError(); err != nil {
			msg = "首次连接，但主机指纹未能写入磁盘（" + err.Error() + "）：下次连接会再次提示"
			level = "warn"
		}
		s.emitTo(ts.conn, event{
			Event: "term.notice",
			Data: map[string]any{
				"sessionId":   ts.id,
				"level":       level,
				"message":     msg,
				"fingerprint": info.Fingerprint,
				"keyType":     info.KeyType,
			},
		})
	}

	if profileID != "" {
		s.st.TouchProfile(profileID)
	}

	return ts, nil
}

// attachStream 记下会话属于哪条流：输出只回原流，流断时能据此挂起。
func (s *Server) attachStream(ctx context.Context, ts *termSession) {
	st, ok := ctx.Value(streamCtxKey{}).(*streamCtx)
	if !ok || st == nil {
		return
	}
	ts.mu.Lock()
	ts.stream = st.id
	ts.conn = st.conn
	ts.attached = true
	ts.mu.Unlock()
}

// start 注册会话并拉起两个 goroutine：读输出、写输入。
//
// 读写分两条 goroutine 是刻意的：输入侧的写可能因为 Ctrl-S 或对端不读而
// 长时间阻塞，绝不能让它占住读循环。
func (s *Server) start(ts *termSession) {
	ts.input = make(chan []byte, 256)
	ts.done = make(chan struct{})
	s.register(ts)
	go s.inputWriter(ts)
	go s.pump(ts)
}

// inputWriter 串行消费输入队列，保证按键顺序不乱。
//
// 写失败必须**主动收掉会话**，不能悄悄 return。
//
// 这里是"敲键盘没反应，但界面还显示已连接"的一条独立成因：
// 写通道一旦出错（对端关掉了 shell、link 半死导致写永久失败），
// 这个 goroutine 直接退出，而会话仍留在注册表里。之后每一次按键都
// 进队列，256 帧之后开始被静默丢弃；输出泵还活着（对端仍在发数据时），
// 界面看上去一切正常。用户唯一的出路就是重启软件。
func (s *Server) inputWriter(ts *termSession) {
	for {
		select {
		case data := <-ts.input:
			if _, err := ts.sess.Write(data); err != nil {
				// 交给统一的收尾路径：pump 会读到 EOF、发 term.exit、
				// 归还连接引用。前端据此弹重连，而不是对着一个黑洞敲字。
				_ = ts.sess.Close()
				return
			}
		case <-ts.done:
			return
		}
	}
}

// sendInput 把一帧输入放进会话队列，永不阻塞调用方（也就是读循环）。
//
// 队列满意味着对端完全不读了（Ctrl-S 卡住、远端挂起）。这时丢帧是唯一
// 能让界面继续响应的选择——卡在这里会把 resize、close、开新终端一起拖死。
func (s *Server) sendInput(id string, data []byte) {
	ts, ok := s.session(id)
	if !ok {
		return
	}
	// payload 指向 Receive 的缓冲区，异步写必须自己留一份。
	buf := make([]byte, len(data))
	copy(buf, data)

	select {
	case ts.input <- buf:
	case <-ts.done:
	default:
		// 队列满：丢弃这一帧。
	}
}

// pump 是唯一读取终端输出的地方，读到多少推多少。
func (s *Server) pump(ts *termSession) {
	buf := make([]byte, 32*1024)
	for {
		n, err := ts.sess.Read(buf)
		if n > 0 {
			// encodeFrame 会把 payload 拷进新帧，可以放心复用 buf。
			s.emitData(ts, buf[:n])
		}
		if err != nil {
			break
		}
	}

	code, _ := ts.sess.Wait()
	ts.closed.Store(true)

	// 会话自己结束了（用户敲 exit、远端断线），也要把连接引用还回池里。
	// 少了这一步，池里会留一条 refs 永不归零的失效连接，
	// 下次连同一台机器必然失败——这就是"退出后无法重连"的根因。
	_ = ts.sess.Close()
	close(ts.done)

	// 挂起中的会话没有观众：exit 事件无处可送，也不该回退到"当前流"——
	// 新流的前端不认识这个 sessionId，收到只会是一帧垃圾。
	if conn, buffering := ts.outputTarget(); !buffering {
		s.emitTo(conn, event{
			Event: "term.exit",
			Data: map[string]any{
				"sessionId": ts.id,
				"code":      code,
			},
		})
	}
	s.unregister(ts.id)
}

// orphanStreamSessions 把一条流的会话挂起，而不是立刻杀掉。
//
// 为什么不能直接关：流断开有两种完全不同的成因。
//  1. 页面刷新/关窗——会话确实没人要了；
//  2. WebView 被系统回收重建、机器从睡眠里醒来——通道没了，但用户
//     正要回到同一个终端，里面可能还跑着编译或 tail -f。
//
// 这两者在后端看起来一模一样。以前一律按 1 处理，于是每一次通道抖动都
// 会让所有终端消失，正在跑的命令全部断掉，用户只能重新连一遍。
//
// 现在的做法：先挂起（输出继续收进有上限的缓冲），等新流来认领；
// orphanGrace 之内没人认领才真正关闭。这样 2 是无损的，1 只是延迟释放。
func (s *Server) orphanStreamSessions(streamID uint64) {
	s.mu.RLock()
	stale := make([]*termSession, 0, len(s.sessions))
	for _, ts := range s.sessions {
		ts.mu.Lock()
		if ts.stream == streamID {
			stale = append(stale, ts)
		}
		ts.mu.Unlock()
	}
	s.mu.RUnlock()

	for _, ts := range stale {
		ts.mu.Lock()
		if ts.stream != streamID {
			ts.mu.Unlock()
			continue
		}
		ts.conn = nil
		ts.stream = 0
		if ts.orphan != nil {
			ts.orphan.Stop()
		}
		ts.orphan = time.AfterFunc(s.orphanGrace, func() { s.reapOrphan(ts) })
		ts.mu.Unlock()
	}
}

// outputTarget 返回这条会话当前应该把输出送到哪条流。
//
// buffering=true 表示"曾经挂过流、此刻断了"——输出要攒起来等认领，
// 不能像新建会话那样回退到"当前流"（那会把旧会话的输出投给新页面，
// 前端只认自己的 sessionId，收到的全是垃圾帧）。
func (ts *termSession) outputTarget() (conn streamConn, buffering bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.conn != nil {
		return ts.conn, false
	}
	return nil, ts.attached
}

// reapOrphan 关掉宽限期结束仍没人认领的会话。
func (s *Server) reapOrphan(ts *termSession) {
	ts.mu.Lock()
	orphaned := ts.conn == nil
	ts.orphan = nil
	ts.mu.Unlock()
	if !orphaned {
		return
	}
	_ = ts.sess.Close()
}

// resumeSession 把一条挂起的会话重新挂到当前流上，并补发挂起期间的输出。
//
// 这是"流恢复后终端还能继续用"的关键：会话没死，命令继续在远端跑，
// 只是这段输出没人接。
func (s *Server) resumeSession(ctx context.Context, id string) (*termSession, error) {
	ts, ok := s.session(id)
	if !ok {
		return nil, fmt.Errorf("会话不存在或已结束")
	}
	if ts.closed.Load() {
		return nil, fmt.Errorf("会话已结束")
	}
	st, _ := ctx.Value(streamCtxKey{}).(*streamCtx)

	ts.mu.Lock()
	if ts.orphan != nil {
		ts.orphan.Stop()
		ts.orphan = nil
	}
	if st != nil {
		ts.stream = st.id
		ts.conn = st.conn
		ts.attached = true
	}
	buf := ts.outBuf
	ts.outBuf = nil
	conn := ts.conn
	ts.mu.Unlock()

	// 补发必须在新流已经挂上之后做：这段字节属于用户挂起前就看过的位置，
	// 丢掉会让恢复后的终端内容错位（提示符和输出对不上）。
	if len(buf) > 0 && conn != nil {
		_ = conn.Send(encodeFrame(KindData, ts.id, buf))
	}
	return ts, nil
}

func (s *Server) register(ts *termSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[ts.id] = ts
}

func (s *Server) unregister(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, id)
}

func (s *Server) session(id string) (*termSession, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ts, ok := s.sessions[id]
	return ts, ok
}

func (s *Server) listSessions() []map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]map[string]any, 0, len(s.sessions))
	for _, ts := range s.sessions {
		ts.sizeMu.Lock()
		cols, rows := ts.cols, ts.rows
		ts.sizeMu.Unlock()
		ts.mu.Lock()
		orphaned := ts.conn == nil
		ts.mu.Unlock()
		out = append(out, map[string]any{
			"sessionId": ts.id,
			"kind":      ts.kind,
			"title":     ts.title,
			"host":      ts.host,
			"cols":      cols,
			"rows":      rows,
			// orphaned 表示会话还在、只是当前没有流接它的输出。
			// 前端重连后先看这个列表：还在的就认领（命令继续跑），
			// 不在的才重建。
			"orphaned": orphaned,
		})
	}
	return out
}

func (s *Server) closeSession(id string) error {
	ts, ok := s.session(id)
	if !ok {
		return fmt.Errorf("会话不存在")
	}
	return ts.sess.Close()
}

// writeSession 是 JSON 通道上的显式写入（term.write），保留同步语义：
// 调用方要拿到"写失败"的错误。终端按键不走这里，走 sendInput 的队列。
func (s *Server) writeSession(id string, data []byte) error {
	ts, ok := s.session(id)
	if !ok {
		return fmt.Errorf("会话不存在或已结束")
	}
	_, err := ts.sess.Write(data)
	return err
}

func (s *Server) resizeSession(id string, cols, rows uint16) error {
	// 界面的 fit 只会发正值；0 会把会话尺寸打脏（term.list 回读 0，
	// 界面状态与后端从此对不上）。静默忽略，与"会话刚退出"同级处理。
	if cols == 0 || rows == 0 {
		return nil
	}
	s.mu.RLock()
	ts, ok := s.sessions[id]
	s.mu.RUnlock()
	if !ok {
		return nil // 会话刚退出时的 resize 不应报错打扰用户
	}
	ts.sizeMu.Lock()
	ts.cols, ts.rows = cols, rows
	ts.sizeMu.Unlock()
	// Resize 可能是一次 SSH 网络写，不能拿着会话表锁去做。
	return ts.sess.Resize(cols, rows)
}

var (
	idCounter uint64
	idMu      sync.Mutex
)

func newID() string {
	idMu.Lock()
	idCounter++
	n := idCounter
	idMu.Unlock()
	return fmt.Sprintf("t%d-%d", time.Now().UnixNano()%1e9, n)
}

func shortPath(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' || p[i] == '\\' {
			return p[i+1:]
		}
	}
	return p
}

// emitPoolHealth 把连接层的健康事件落到具体终端里。
//
// 为什么值得单独做一条：链路断掉时用户只能看到"连接已断开"，分不清是自己
// 敲了 exit、服务器重启，还是笔记本刚从睡眠里醒过来。心跳超时是唯一能给出
// 确定答案的地方——它背后是一次真实的往返请求，25 秒内必然有结论。
func (s *Server) emitPoolHealth(key, state string) {
	if state != "dead" || key == "" {
		return
	}

	s.mu.RLock()
	targets := make([]*termSession, 0, 4)
	for _, ts := range s.sessions {
		if ts.kind == "ssh" && ts.poolKey == key {
			targets = append(targets, ts)
		}
	}
	s.mu.RUnlock()

	for _, ts := range targets {
		ts.mu.Lock()
		conn := ts.conn
		ts.mu.Unlock()
		if conn == nil {
			continue // 挂起中的会话没有观众，等认领时自然看到 exit
		}
		frame, err := encodeJSONFrame("", event{
			Event: "term.notice",
			Data: map[string]any{
				"sessionId": ts.id,
				"level":     "warn",
				"message":   "到 " + ts.host + " 的连接心跳超时（长时间无响应），已按断线处理",
			},
		})
		if err != nil {
			continue
		}
		_ = conn.Send(frame)
	}
}
