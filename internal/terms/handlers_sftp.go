// SFTP 传输的 RPC 层：浏览/发起/控制/进度事件。
//
// 安全面：本地路径永远不信任前端——上传/下载的本地路径来自原生对话框
// （file.pick / dir.pick），对话框选中后签发一次性 token，start 只认 token。
package terms

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"time"

	"goshell/internal/sftp"
	"goshell/internal/store"
)

var errNoConnParams = errors.New("缺少连接信息：请先在 SSH 面板连接该主机（密码不落盘，继续任务需要当前会话的凭据）")

// sftpPick 记录"原生面板刚选过的本地路径"，start 凭 token 引用。
type sftpPick struct {
	path   string
	kind   string // file | dir
	expire time.Time
}

// initSFTP 在 Server 构造后接好传输管理器与事件回路。
func (s *Server) initSFTP() {
	s.sftpPicks = map[string]sftpPick{}
	s.sftpMgr = sftp.NewManager(s.sshPool, sftp.NewStore(s.st.Paths().Root), s.hostKeys)
	// 进度事件回到发起传输的那条流；重启恢复的任务（origin=nil）靠 list 轮询。
	s.sftpMgr.SetEmitter(func(origin any, ev sftp.Event) {
		// origin 为 nil 的是"没有发起流"的全局动作（比如清空已完成）：
		// emitTo 会退回到当前流，否则这类事件会被静默丢掉，界面不刷新。
		conn, _ := origin.(streamConn)
		s.emitTo(conn, event{Event: ev.Event, Data: ev.Transfers})
	})
}

// connFromCtx 取发起请求的那条流（与 attachStream 同一渠道）。
func connFromCtx(ctx context.Context) any {
	if st, ok := ctx.Value(streamCtxKey{}).(*streamCtx); ok && st != nil {
		return st.conn
	}
	return nil
}

// sftpConnParams 从请求里取出连接凭据（前端从当前 SSH 会话内存带来）。
//
// 密码为空时回落到加密密码库：这样"跟随当前 SSH 会话"和"独立登录"都能
// 免去重复输入。第三个返回值表示本次连接是否要求记住密码。
func (s *Server) sftpConnParams(raw json.RawMessage) (sftp.ConnInfo, bool, error) {
	var p struct {
		Host          string `json:"host"`
		Port          int    `json:"port"`
		User          string `json:"user"`
		AuthType      string `json:"authType"`
		Password      string `json:"password,omitempty"`
		KeyPath       string `json:"keyPath,omitempty"`
		KeyPassphrase string `json:"keyPassphrase,omitempty"`
		SavePassword  bool   `json:"savePassword,omitempty"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return sftp.ConnInfo{}, false, err
	}
	if p.Host == "" || p.User == "" {
		return sftp.ConnInfo{}, false, errNoConnParams
	}
	if p.Port == 0 {
		p.Port = 22
	}
	if p.Password == "" {
		if saved := s.creds.Get(p.Host, p.Port, p.User); saved != "" {
			p.Password = saved
		}
	}
	return sftp.ConnInfo{
		Host:          p.Host,
		Port:          p.Port,
		User:          p.User,
		AuthType:      p.AuthType,
		Password:      p.Password,
		KeyPath:       p.KeyPath,
		KeyPassphrase: p.KeyPassphrase,
	}, p.SavePassword, nil
}

// rememberSFTP 在连接确认可用后把密码写进加密库（用户勾了"记住密码"才写）。
func (s *Server) rememberSFTP(cfg sftp.ConnInfo, save bool) {
	if !save || cfg.Password == "" {
		return
	}
	if err := s.creds.Set(cfg.Host, cfg.Port, cfg.User, cfg.Password); err != nil {
		log.Printf("保存 SFTP 密码失败：%v", err)
	}
}

// rpcSftpBrowse 列远端目录。
func (s *Server) rpcSftpBrowse(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	cfg, save, cerr := s.sftpConnParams(raw)
	if cerr != nil {
		return nil, &rpcError{Code: "bad_params", Message: cerr.Error()}
	}
	entries, err := s.sftpMgr.Browse(context.Background(), cfg, p.Path)
	if err != nil {
		return nil, &rpcError{Code: "browse_failed", Message: err.Error()}
	}
	s.rememberSFTP(cfg, save)
	return map[string]any{"entries": entries}, nil
}

// rpcSftpRememberHost 记住本次独立登录的主机信息（不含密码），写进数据目录。
func (s *Server) rpcSftpRememberHost(raw json.RawMessage) (any, *rpcError) {
	var p store.LastSftp
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if err := s.st.SetLastSftpHost(p); err != nil {
		return nil, &rpcError{Code: "save_failed", Message: err.Error()}
	}
	return map[string]any{"ok": true}, nil
}

// rpcSftpHome 返回远端主目录。
func (s *Server) rpcSftpHome(raw json.RawMessage) (any, *rpcError) {
	cfg, save, cerr := s.sftpConnParams(raw)
	if cerr != nil {
		return nil, &rpcError{Code: "bad_params", Message: cerr.Error()}
	}
	home, err := s.sftpMgr.Home(context.Background(), cfg)
	if err != nil {
		return nil, &rpcError{Code: "browse_failed", Message: err.Error()}
	}
	s.rememberSFTP(cfg, save)
	return map[string]any{"home": home}, nil
}

// rpcSftpPick 弹原生面板选本地文件/目录，签发一次性 token（5 分钟有效）。
func (s *Server) rpcSftpPick(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Kind string `json:"kind"` // file | dir
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	var path string
	var err error
	switch p.Kind {
	case "file":
		if s.pickFile == nil {
			return nil, &rpcError{Code: "unavailable", Message: "当前环境不支持文件面板"}
		}
		path, err = s.pickFile()
	case "dir":
		if s.pickDir == nil {
			return nil, &rpcError{Code: "unavailable", Message: "当前环境不支持目录面板"}
		}
		path, err = s.pickDir()
	default:
		return nil, &rpcError{Code: "bad_params", Message: "kind 必须是 file 或 dir"}
	}
	if err != nil {
		return nil, &rpcError{Code: "pick_failed", Message: err.Error()}
	}
	if path == "" {
		return map[string]any{"cancelled": true}, nil
	}

	s.sftpPicksMu.Lock()
	defer s.sftpPicksMu.Unlock()
	for k, v := range s.sftpPicks {
		if time.Now().After(v.expire) {
			delete(s.sftpPicks, k)
		}
	}
	token := newID()
	s.sftpPicks[token] = sftpPick{path: path, kind: p.Kind, expire: time.Now().Add(5 * time.Minute)}
	return map[string]any{"token": token, "path": path}, nil
}

// rpcSftpStart 发起传输。本地路径必须来自 pick token；远端路径由远端浏览面板给出。
func (s *Server) rpcSftpStart(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Token     string `json:"token"`
		Kind      string `json:"kind"` // upload | download
		Remote    string `json:"remote"`
		ChunkSize int64  `json:"chunkSize,omitempty"`
		Workers   int    `json:"workers,omitempty"`
		Conflict  string `json:"conflict,omitempty"`
		Verify    *bool  `json:"verify,omitempty"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if p.Kind != sftp.KindUpload && p.Kind != sftp.KindDownload {
		return nil, &rpcError{Code: "bad_params", Message: "kind 必须是 upload 或 download"}
	}

	s.sftpPicksMu.Lock()
	pick, ok := s.sftpPicks[p.Token]
	if ok {
		delete(s.sftpPicks, p.Token) // 一次性
	}
	s.sftpPicksMu.Unlock()
	if !ok || time.Now().After(pick.expire) {
		return nil, &rpcError{Code: "bad_token", Message: "本地路径凭据已失效，请重新选择文件"}
	}

	cfg, _, cerr := s.sftpConnParams(raw)
	if cerr != nil {
		return nil, &rpcError{Code: "bad_params", Message: cerr.Error()}
	}

	opts := sftp.TaskOpts{
		ChunkSize: p.ChunkSize,
		Workers:   p.Workers,
		Conflict:  p.Conflict,
		Verify:    p.Verify == nil || *p.Verify,
	}
	id, err := s.sftpMgr.Start(p.Kind, cfg, pick.path, p.Remote, opts, connFromCtx(ctx))
	if err != nil {
		return nil, &rpcError{Code: "start_failed", Message: err.Error()}
	}
	return map[string]any{"id": id}, nil
}

func (s *Server) rpcSftpList(json.RawMessage) (any, *rpcError) {
	return map[string]any{"tasks": s.sftpMgr.List()}, nil
}

// rpcSftpClear 清空已完成/已取消/失败的记录（暂停与进行中的任务不受影响）。
func (s *Server) rpcSftpClear(json.RawMessage) (any, *rpcError) {
	return map[string]any{"removed": s.sftpMgr.ClearFinished()}, nil
}

func (s *Server) rpcSftpPause(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.ID == "" {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if !s.sftpMgr.Pause(p.ID) {
		return nil, &rpcError{Code: "not_allowed", Message: "任务当前状态不可暂停"}
	}
	return map[string]any{"ok": true}, nil
}

func (s *Server) rpcSftpCancel(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.ID == "" {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if !s.sftpMgr.CancelTask(p.ID) {
		return nil, &rpcError{Code: "not_allowed", Message: "任务当前状态不可取消"}
	}
	return map[string]any{"ok": true}, nil
}

func (s *Server) rpcSftpRemove(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.ID == "" {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if !s.sftpMgr.Remove(p.ID) {
		return nil, &rpcError{Code: "not_found", Message: "任务不存在"}
	}
	return map[string]any{"ok": true}, nil
}

// rpcSftpContinue 继续/重试。凭据由前端从当前 SSH 会话内存带来。
func (s *Server) rpcSftpContinue(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.ID == "" {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	cfg, _, cerr := s.sftpConnParams(raw)
	if cerr != nil {
		return nil, &rpcError{Code: "bad_params", Message: cerr.Error()}
	}
	if err := s.sftpMgr.Continue(p.ID, cfg, connFromCtx(ctx)); err != nil {
		return nil, &rpcError{Code: "continue_failed", Message: err.Error()}
	}
	return map[string]any{"ok": true}, nil
}
