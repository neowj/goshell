package terms

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"

	"goshell/internal/store"
)

func (s *Server) rpcTermOpen(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var p openParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}

	ts, err := s.openSessionCtx(ctx, p)
	if err != nil {
		code := "spawn_failed"
		if p.Kind == "ssh" {
			code = "ssh_failed"
		}
		return nil, &rpcError{Code: code, Message: err.Error()}
	}

	return map[string]any{
		"sessionId": ts.id,
		"kind":      ts.kind,
		"title":     ts.title,
		"host":      ts.host,
		"cols":      ts.cols,
		"rows":      ts.rows,
	}, nil
}

func (s *Server) rpcTermWrite(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		SessionID string `json:"sessionId"`
		Data      string `json:"data"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	data, err := base64.StdEncoding.DecodeString(p.Data)
	if err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "输入数据编码错误"}
	}
	if err := s.writeSession(p.SessionID, data); err != nil {
		return nil, &rpcError{Code: "write_failed", Message: err.Error()}
	}
	return map[string]any{"ok": true}, nil
}

func (s *Server) rpcTermResize(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		SessionID string `json:"sessionId"`
		Cols      uint16 `json:"cols"`
		Rows      uint16 `json:"rows"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if err := s.resizeSession(p.SessionID, p.Cols, p.Rows); err != nil {
		return nil, &rpcError{Code: "resize_failed", Message: err.Error()}
	}
	return map[string]any{"ok": true}, nil
}

func (s *Server) rpcTermClose(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if err := s.closeSession(p.SessionID); err != nil {
		return nil, &rpcError{Code: "close_failed", Message: err.Error()}
	}
	return map[string]any{"ok": true}, nil
}

// rpcTermResume 把一条挂起的会话重新挂到当前流上。
//
// 前端在终端通道重连之后调用它：先 term.list 看后端还留着哪些会话，
// 还活着的逐个认领，不在的重建。认领的价值是"命令继续跑、输出不断档"，
// 新建一个会话做不到这一点——远端那条 shell 已经跟着断了。
func (s *Server) rpcTermResume(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	ts, err := s.resumeSession(ctx, p.SessionID)
	if err != nil {
		return nil, &rpcError{Code: "resume_failed", Message: err.Error()}
	}
	ts.sizeMu.Lock()
	cols, rows := ts.cols, ts.rows
	ts.sizeMu.Unlock()
	return map[string]any{
		"sessionId": ts.id,
		"kind":      ts.kind,
		"title":     ts.title,
		"host":      ts.host,
		"cols":      cols,
		"rows":      rows,
	}, nil
}
func (s *Server) rpcProfileSave(raw json.RawMessage) (any, *rpcError) {
	var p store.Profile
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	saved, err := s.st.SaveProfile(p)
	if err != nil {
		return nil, &rpcError{Code: "save_failed", Message: err.Error()}
	}
	return saved, nil
}

func (s *Server) rpcProfileDelete(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if err := s.st.DeleteProfile(p.ID); err != nil {
		return nil, &rpcError{Code: "delete_failed", Message: err.Error()}
	}
	return map[string]any{"ok": true}, nil
}

func (s *Server) rpcSettingsUpdate(raw json.RawMessage) (any, *rpcError) {
	var p store.Settings
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	next, err := s.st.UpdateSettings(p)
	if err != nil {
		return nil, &rpcError{Code: "save_failed", Message: err.Error()}
	}
	return next, nil
}

func (s *Server) rpcHostKeyForget(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Host string `json:"host"`
		Port int    `json:"port"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if p.Port == 0 {
		p.Port = 22
	}
	s.hostKeys.Forget(p.Host, p.Port)
	return map[string]any{"ok": true}, nil
}

// rpcDebugLog 把前端自检结果打到后端日志，便于在终端里查看。
// 只在 GOSHELL_SELFTEST 开启时使用，生产路径不会调用它。
func (s *Server) rpcDebugLog(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	fmt.Fprintln(os.Stderr, p.Text)
	return map[string]any{"ok": true}, nil
}
