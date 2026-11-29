// Package terms 管理终端会话，并通过 Wails Stream 与界面通信。
//
// 为什么用 Stream 而不是自己起一个本地 WebSocket 服务：
//   - Stream 与 WebSocket 同构（二进制帧、双向、有背压），前端代码按 WebSocket 写即可；
//   - 它不占 TCP 端口，连接天然绑定在窗口上，不存在"同机其它进程能连进来"的问题；
//   - 也就不需要一次性 token、握手和端口分配这一整套东西。
package terms

import (
	"context"
	"encoding/json"
	"log"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"goshell/internal/clictx"
	"goshell/internal/creds"
	"goshell/internal/files"
	"goshell/internal/otp"
	"goshell/internal/ptyx"
	"goshell/internal/sftp"
	"goshell/internal/snippets"
	"goshell/internal/sshx"
	"goshell/internal/store"
	"goshell/internal/updater"
)

// streamConn 是 Stream 里我们用到的那两个方法。
//
// 抽成接口不是为了将来换传输，而是为了能测"请求并发处理"这条规则：
// 真 StreamConn 必须在有窗口的进程里才能构造，而这里恰恰需要一个
// 不依赖窗口的回归测试（黑洞主机的 term.open 不能堵住 app.info）。
type streamConn interface {
	Receive() ([]byte, error)
	Send(data []byte) error
}

type Server struct {
	// SFTP 传输管理器与"原生面板选中的本地路径"token 台账。
	sftpMgr     *sftp.Manager
	sftpPicks   map[string]sftpPick
	sftpPicksMu sync.Mutex

	version  string
	st       *store.Store
	hostKeys *sshx.HostKeyStore
	sshPool  *sshx.Pool
	files    *files.Service
	otp      *otp.Store
	// snips 是命令片段库，落盘加密（AES-256-GCM）。
	snips *snippets.Store

	// creds 是用户选择记住的 SSH/SFTP 密码，加密落盘（AES-256-GCM）。
	creds *creds.Store

	// updater 检查 GitHub Releases；openURL 由 main 注入以打开发布页。
	updater *updater.Checker
	openURL func(string) error

	// pickFile / revealFile 由 main 注入：原生对话框需要 application 实例，
	// terms 包不该依赖窗口层，否则测试就得先起一个 app。
	pickFile   func() (string, error)
	pickDir    func() (string, error)
	revealFile func(path string) error
	openWith   func(path string) error

	mu       sync.RWMutex
	sessions map[string]*termSession

	connMu sync.Mutex
	conn   streamConn

	// reqSlots 限制同时在跑的请求数。给得足够宽（同时开十几个终端也够），
	// 但必须有上限：请求里可能有秒级的网络动作，没有上限就等于没有背压。
	reqSlots chan struct{}

	startedAt time.Time

	// orphanGrace 在构造时固化：流断开后会话的存活宽限期。
	// 固化而不是每次读包级变量，是为了让测试能合法地把它调短，
	// 不与后台 goroutine 抢同一个变量（-race 会直接报出来）。
	orphanGrace time.Duration
}

// New 构造会话管理器。
func New(st *store.Store, hostKeys *sshx.HostKeyStore, version string) *Server {
	// 验证器密钥单独一个文件，权限 0600；打不开就当没有，不影响其他功能。
	otpStore, err := otp.Open(st.Paths().Root, filepath.Join(st.Paths().Root, "otp.json"))
	if err != nil {
		log.Printf("加载验证器数据失败：%v", err)
	}

	// 片段库同样是加密落盘；读不出来只打日志，不拖垮启动。
	snipStore, err := snippets.Open(st.Paths().Root, filepath.Join(st.Paths().Root, "snippets.json"))
	if err != nil {
		log.Printf("加载命令片段失败：%v", err)
	}

	// 密码库同理：打不开就当没有，用户重新输一次即可，不能让程序起不来。
	credStore, err := creds.Open(st.Paths().Root, st.Paths().Credentials)
	if err != nil {
		log.Printf("加载密码库失败：%v", err)
	}

	srv := &Server{
		version:     version,
		st:          st,
		hostKeys:    hostKeys,
		sshPool:     sshx.NewPool(),
		files:       files.NewService(),
		sftpPicks:   map[string]sftpPick{},
		otp:         otpStore,
		snips:       snipStore,
		creds:       credStore,
		updater:     updater.New(updater.DefaultEndpoint, filepath.Join(st.Paths().Root, "update.json")),
		sessions:    map[string]*termSession{},
		reqSlots:    make(chan struct{}, 16),
		startedAt:   time.Now(),
		orphanGrace: orphanGrace,
	}
	// 心跳判定链路已断时，给连在这台机器上的标签写一句能看懂的原因。
	srv.sshPool.SetHealthHook(srv.emitPoolHealth)
	// 版本历史落在数据目录下，覆盖所有可编辑文件（文本 / Markdown / Excel / PDF）。
	srv.files.SetHistory(files.NewHistory(filepath.Join(st.Paths().Root, "history")))
	srv.initSFTP()
	return srv
}

// SetFileHooks 注入原生面板与"在 Finder 中显示"。
func (s *Server) SetFileHooks(pickFile, pickDir func() (string, error), reveal, openWith func(path string) error) {
	s.pickFile = pickFile
	s.pickDir = pickDir
	s.revealFile = reveal
	s.openWith = openWith
}

// SetOpenURL 注入"用系统浏览器打开发布页"的能力。
// 与文件面板同理：浏览器调用需要 application 实例，terms 包不直接依赖窗口层。
func (s *Server) SetOpenURL(fn func(string) error) {
	s.openURL = fn
}

// ServeStream 是终端流的处理函数，阻塞直到前端断开。
func (s *Server) ServeStream(conn *application.StreamConn) {
	s.serve(conn)
}

// streamCtx 把"这条流是谁"带进请求处理链：会话要记住归属，
// 输出也要能回到创建它的那条流上。
type streamCtxKey struct{}

type streamCtx struct {
	id   uint64
	conn streamConn
}

var streamSeq atomic.Uint64

func (s *Server) serve(conn streamConn) {
	st := &streamCtx{id: streamSeq.Add(1), conn: conn}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), streamCtxKey{}, st))
	defer cancel()

	s.connMu.Lock()
	s.conn = conn
	s.connMu.Unlock()

	defer func() {
		s.connMu.Lock()
		if s.conn == conn {
			s.conn = nil
		}
		s.connMu.Unlock()

		// 页面刷新/关窗/WebView 被回收：这条流留下的会话先挂起。
		// 立刻杀掉会让"机器睡一觉回来"丢掉所有正在跑的命令；宽限期
		// 内由新流认领，超时才真正关闭（见 orphanStreamSessions）。
		s.orphanStreamSessions(st.id)
	}()

	for {
		frame, err := conn.Receive()
		if err != nil {
			return // 页面刷新、窗口关闭或应用退出
		}
		kind, sid, payload, ok := decodeFrame(frame)
		if !ok {
			continue
		}
		switch kind {
		case KindData:
			// 输入只入队，绝不在这里写 PTY：
			// Ctrl-S 或大段粘贴会让写操作阻塞，读循环一停，
			// 同一条流上的 resize / close / 新连接就全排到后面去了。
			s.sendInput(sid, payload)
		case KindJSON:
			s.goRequest(ctx, conn, payload)
		}
	}
}

// goRequest 把一条请求交给 goroutine 处理。
//
// 这里是"退出后连不上"的第二个根因：处理函数里可能有建立 SSH 连接这种
// 秒级的阻塞动作。以前它们在读循环里串行执行，于是一条连不上的主机就能
// 把整条流堵死 —— 后面的 term.open、term.resize、term.close 全部排队，
// 前端看到的只有"点了没反应"，而且越重试排得越长。
func (s *Server) goRequest(ctx context.Context, conn streamConn, raw []byte) {
	select {
	case s.reqSlots <- struct{}{}:
	default:
		// 并发已经打满：立刻回一条错误，绝不排队。
		// 必须把 id 带回去，否则前端匹配不上请求，只能干等到自己的超时。
		var hdr struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(raw, &hdr)
		s.sendJSONTo(conn, response{ID: hdr.ID, Error: &rpcError{
			Code:    "busy",
			Message: "后台正在处理其它请求，请稍候重试",
		}})
		return
	}

	go func() {
		defer func() { <-s.reqSlots }()
		s.handleRequest(ctx, conn, raw)
	}()
}

// Shutdown 关闭所有会话与连接池，供应用退出时调用。
func (s *Server) Shutdown() {
	s.mu.Lock()
	sessions := make([]*termSession, 0, len(s.sessions))
	for _, ts := range s.sessions {
		sessions = append(sessions, ts)
	}
	s.mu.Unlock()

	for _, ts := range sessions {
		_ = ts.sess.Close()
	}
	if s.sftpMgr != nil {
		s.sftpMgr.Close()
	}
	if s.sshPool != nil {
		s.sshPool.Close()
	}
}

// ---------------------------------------------------------------- 传输

type request struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type event struct {
	Event string `json:"event"`
	Data  any    `json:"data"`
}

type rpcError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type response struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Result any             `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

func (s *Server) currentConn() streamConn {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	return s.conn
}

func (s *Server) handleRequest(ctx context.Context, conn streamConn, raw []byte) {
	var req request
	if err := json.Unmarshal(raw, &req); err != nil {
		s.sendJSONTo(conn, response{Error: &rpcError{Code: "bad_request", Message: "请求不是合法的 JSON"}})
		return
	}
	result, rerr := s.dispatch(ctx, req.Method, req.Params)
	s.sendJSONTo(conn, response{ID: req.ID, Result: result, Error: rerr})
}

// sendJSONTo 把响应送回发起它的那条流，而不是"当前"流。
// 请求是并发的，页面刷新后新旧流可能同时在跑，回错流会让响应石沉大海。
func (s *Server) sendJSONTo(conn streamConn, v any) {
	if conn == nil {
		return
	}
	frame, err := encodeJSONFrame("", v)
	if err != nil {
		return
	}
	if err := conn.Send(frame); err != nil {
		// 响应体超过传输层的单帧上限（约 64MB）：原样重发注定再失败，
		// 退化为一条错误响应，前端至少能拿到报错而不是无限等待。
		// 48MB 的预览经 base64 + JSON 包装正好可能越过这条线。
		if resp, ok := v.(response); ok && resp.Error == nil {
			if fallback, ferr := encodeJSONFrame("", response{
				ID:    resp.ID,
				Error: &rpcError{Code: "too_large", Message: "响应体超过传输上限，请改用\"系统打开\"查看该文件"},
			}); ferr == nil {
				_ = conn.Send(fallback)
			}
		}
	}
}

// emitTo 把事件发给会话所属的那条流。
//
// 不能用"当前流"：页面刷新后新旧流可能并存，旧会话的退出事件
// 会被投到新流上，前端看到的是一个它不认识的 sessionId。
func (s *Server) emitTo(conn streamConn, ev event) {
	if conn == nil {
		conn = s.currentConn()
	}
	s.sendJSONTo(conn, ev)
}

// emitData 推送终端输出。这是热路径，只做一次内存拷贝。
// 同样只回会话所属的流，避免旧泵的输出污染新页面。
//
// 没有流接的时候不丢，先攒在会话缓冲区里（上限 256KB），等新流认领时
// 一起补发。机器从睡眠里醒来、WebView 被回收重建之后，用户回到终端
// 看到的是连续的内容，而不是从这里开始断掉的一截。
func (s *Server) emitData(ts *termSession, data []byte) {
	conn, buffering := ts.outputTarget()
	if buffering {
		// 会话挂起中：攒起来等认领，别丢——用户回来要看到连续的内容。
		ts.mu.Lock()
		ts.outBuf = appendCapped(ts.outBuf, data, orphanBufferMax)
		ts.mu.Unlock()
		return
	}
	if conn == nil {
		// 从未挂过流（单测直接构造的会话）：退回到"当前流"。
		conn = s.currentConn()
		if conn == nil {
			return
		}
	}
	_ = conn.Send(encodeFrame(KindData, ts.id, data))
}

// appendCapped 追加字节但保留总长度不超过 max，超出时丢最老的。
// 用内存搬移而不是环形缓冲：这是低频路径（只在流断开时用），
// 可读性比常数因子更重要。
func appendCapped(buf []byte, data []byte, max int) []byte {
	if len(data) >= max {
		return append(buf[:0], data[len(data)-max:]...)
	}
	buf = append(buf, data...)
	if over := len(buf) - max; over > 0 {
		copy(buf, buf[over:])
		buf = buf[:len(buf)-over]
	}
	return buf
}

// ---------------------------------------------------------------- 分发

func (s *Server) dispatch(ctx context.Context, method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "app.info":
		return s.info(), nil
	case "term.open":
		return s.rpcTermOpen(ctx, params)
	case "term.write":
		return s.rpcTermWrite(params)
	case "term.resize":
		return s.rpcTermResize(params)
	case "term.close":
		return s.rpcTermClose(params)
	case "term.list":
		return s.listSessions(), nil
	case "term.resume":
		return s.rpcTermResume(ctx, params)
	case "profile.list":
		return s.listProfiles(), nil
	case "ssh.keys":
		return sshx.DiscoverKeys(sshx.DefaultSSHDir()), nil
	case "file.pick":
		return s.rpcFilePick(params)
	case "file.read":
		return s.rpcFileRead(params)
	case "file.save":
		return s.rpcFileSave(params)
	case "file.reveal":
		return s.rpcFileReveal(params)
	case "file.open":
		return s.rpcFileOpen(params)
	case "file.external":
		return s.rpcFileExternal(params)
	case "file.history":
		return s.rpcFileHistory(params)
	case "file.history.read":
		return s.rpcFileHistoryRead(params)
	case "file.history.mark":
		return s.rpcFileHistoryMark(params)
	case "file.restore":
		return s.rpcFileRestore(params)
	case "file.xlsx.save":
		return s.rpcFileXlsxSave(params)
	case "file.pdf.edit":
		return s.rpcFilePdfEdit(params)
	case "dir.pick":
		return s.rpcDirPick(params)
	case "dir.list":
		return s.rpcDirList(params)
	case "dir.open":
		return s.rpcDirOpen(params)
	case "fs.create":
		return s.rpcFsCreate(params)
	case "otp.list":
		return s.rpcOtpList(params)
	case "otp.add":
		return s.rpcOtpAdd(params)
	case "otp.delete":
		return s.rpcOtpDelete(params)
	case "snippet.list":
		return s.rpcSnippetList(params)
	case "snippet.save":
		return s.rpcSnippetSave(params)
	case "snippet.delete":
		return s.rpcSnippetDelete(params)
	case "ctx.get":
		return clictx.Read(), nil
	case "ctx.switch":
		return s.rpcCtxSwitch(params)
	case "profile.save":
		return s.rpcProfileSave(params)
	case "profile.delete":
		return s.rpcProfileDelete(params)
	case "settings.get":
		return s.st.Settings(), nil
	case "settings.update":
		return s.rpcSettingsUpdate(params)
	case "hostkey.list":
		return s.hostKeys.List(), nil
	case "hostkey.forget":
		return s.rpcHostKeyForget(params)
	case "debug.log":
		return s.rpcDebugLog(params)
	case "sftp.browse":
		return s.rpcSftpBrowse(params)
	case "sftp.lastHost":
		return s.st.LastSftpHost(), nil
	case "sftp.rememberHost":
		return s.rpcSftpRememberHost(params)
	case "sftp.home":
		return s.rpcSftpHome(params)
	case "sftp.pick":
		return s.rpcSftpPick(params)
	case "sftp.start":
		return s.rpcSftpStart(ctx, params)
	case "sftp.list":
		return s.rpcSftpList(params)
	case "sftp.clear":
		return s.rpcSftpClear(params)
	case "sftp.pause":
		return s.rpcSftpPause(params)
	case "sftp.cancel":
		return s.rpcSftpCancel(params)
	case "sftp.remove":
		return s.rpcSftpRemove(params)
	case "sftp.continue":
		return s.rpcSftpContinue(ctx, params)
	case "wallpaper.save":
		return s.rpcWallpaperSave(params)
	case "update.status":
		return s.updater.Status(s.version), nil
	case "update.check":
		return s.rpcUpdateCheck(ctx)
	case "update.open":
		return s.rpcUpdateOpen(params)
	default:
		return nil, &rpcError{Code: "unknown_method", Message: "未知方法：" + method}
	}
}

func (s *Server) info() map[string]any {
	shell, args := ptyx.DefaultShell()
	if custom := s.st.Settings().Shell; custom != "" {
		shell = custom
	}
	return map[string]any{
		"version":   s.version,
		"platform":  runtime.GOOS,
		"arch":      runtime.GOARCH,
		"shell":     shell,
		"shellArgs": args,
		"dataDir":   s.st.Paths().Root,
		"uptime":    int(time.Since(s.startedAt).Seconds()),
		// 毫秒级：前端用它算出"从进程启动到首屏可用"花在哪一段。
		// 秒级精度看不出 WebView 冷启动那一两秒。
		"uptimeMs": time.Since(s.startedAt).Milliseconds(),
	}
}
