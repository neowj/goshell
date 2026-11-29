package terms

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"goshell/internal/files"
)

// rpcFilePick 弹系统文件面板，返回选中的绝对路径。
//
// 不能用前端的 <input type=file>：WebKit 只给 File 对象，拿不到真实路径，
// 编辑器就无法写回原文件。必须走原生对话框。
func (s *Server) rpcFilePick(json.RawMessage) (any, *rpcError) {
	if s.pickFile == nil {
		return nil, &rpcError{Code: "unavailable", Message: "当前环境不支持文件面板"}
	}
	path, err := s.pickFile()
	if err != nil {
		return nil, &rpcError{Code: "pick_failed", Message: err.Error()}
	}
	if path == "" {
		return map[string]any{"cancelled": true}, nil
	}
	// 面板选中的文件 = 用户明确授权，先登记再读。
	s.files.Allow(path)
	return s.openPath(path)
}

// openPath 按文件类型决定交给编辑器还是预览器。
//
// 统一在这里分发，前端只需要一次调用，不必自己维护扩展名表——
// 扩展名表放在两处必然会漂移。
func (s *Server) openPath(path string) (any, *rpcError) {
	if files.KindOf(path) == "text" {
		doc, err := s.files.Read(path)
		if err != nil {
			return nil, &rpcError{Code: "read_failed", Message: err.Error()}
		}
		return map[string]any{"kind": "text", "doc": doc}, nil
	}

	pv, err := s.files.Preview(path)
	if err != nil {
		return nil, &rpcError{Code: "preview_failed", Message: err.Error()}
	}
	return map[string]any{"kind": pv.Kind, "preview": pv}, nil
}

// rpcFileOpen 文件树点击与"打开文件"面板共用的一条入口。
func (s *Server) rpcFileOpen(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	return s.openPath(p.Path)
}

// rpcFileExternal 用系统默认应用打开：旧版 .doc/.xls、超大 PDF 都靠它兜底。
//
// 必须过授权边界：Windows 侧的实现是 rundll32 FileProtocolHandler，
// 等于"用默认程序执行这个路径"——不设防的话，一次误发的 RPC 就是
// 任意程序执行原语。
func (s *Server) rpcFileExternal(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if !s.files.Authorized(p.Path) {
		return nil, &rpcError{Code: "unauthorized", Message: "该文件不在已授权的目录内"}
	}
	if s.openWith == nil {
		return nil, &rpcError{Code: "unavailable", Message: "当前环境不支持"}
	}
	if err := s.openWith(p.Path); err != nil {
		return nil, &rpcError{Code: "open_failed", Message: err.Error()}
	}
	return map[string]any{"ok": true}, nil
}

func (s *Server) rpcFileRead(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	doc, err := s.files.Read(p.Path)
	if err != nil {
		return nil, &rpcError{Code: "read_failed", Message: err.Error()}
	}
	return doc, nil
}

func (s *Server) rpcFileSave(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Path    string `json:"path"`
		Content string `json:"content"`
		DocID   string `json:"docId"`
		ModTime int64  `json:"modTime"`
		Force   bool   `json:"force"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}

	mod, size, err := s.files.Save(p.Path, p.Content, p.DocID, p.ModTime, p.Force)
	if err != nil {
		if errors.Is(err, files.ErrConflict) {
			// 单独一个 code：前端据此弹"覆盖 / 重新加载"，而不是一个字面报错。
			return nil, &rpcError{Code: "conflict", Message: "文件已被外部修改"}
		}
		if errors.Is(err, files.ErrStale) {
			return nil, &rpcError{Code: "stale", Message: err.Error()}
		}
		return nil, &rpcError{Code: "save_failed", Message: err.Error()}
	}
	return map[string]any{"modTime": mod, "size": size}, nil
}

// rpcFileReveal 在 Finder 里显示文件，方便用户确认自己改的是哪一个。
func (s *Server) rpcFileReveal(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if !s.files.Authorized(p.Path) {
		return nil, &rpcError{Code: "unauthorized", Message: "该文件不在已授权的目录内"}
	}
	if s.revealFile == nil {
		return nil, &rpcError{Code: "unavailable", Message: "当前环境不支持"}
	}
	if err := s.revealFile(p.Path); err != nil {
		return nil, &rpcError{Code: "reveal_failed", Message: err.Error()}
	}
	return map[string]any{"ok": true}, nil
}

// normalizeDir 把用户传进来的目录规整成可用路径；不存在就返回空。
func normalizeDir(dir string) string {
	if dir == "" {
		return ""
	}
	dir = filepath.Clean(dir)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return ""
	}
	return dir
}

// rpcDirPick 弹原生面板选一个目录，成功后把它记为文件树的根。
func (s *Server) rpcDirPick(json.RawMessage) (any, *rpcError) {
	if s.pickDir == nil {
		return nil, &rpcError{Code: "unavailable", Message: "当前环境不支持目录面板"}
	}
	dir, err := s.pickDir()
	if err != nil {
		return nil, &rpcError{Code: "pick_failed", Message: err.Error()}
	}
	if dir == "" {
		return map[string]any{"cancelled": true}, nil
	}
	s.files.AddRoot(dir)
	// 服务端记账"上次授权的目录"：dir.open 的重启恢复只认这条记录，
	// 不认前端 localStorage（那可以被任何脚本改写）。
	_ = s.st.SetTreeDir(dir)
	entries, err := s.files.List(dir)
	if err != nil {
		return nil, &rpcError{Code: "list_failed", Message: err.Error()}
	}
	return map[string]any{
		"root":    dir,
		"name":    filepath.Base(dir),
		"entries": entries,
	}, nil
}

// rpcDirList 展开文件树里的某个目录。
func (s *Server) rpcDirList(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	entries, err := s.files.List(p.Path)
	if err != nil {
		return nil, &rpcError{Code: "list_failed", Message: err.Error()}
	}
	return entries, nil
}

// rpcDirOpen 打开一个已知路径的目录（用于重启后恢复上次的目录）。
// 面板选择走 dir.pick；这条只是把"同一个目录"重新授权一次。
//
// 边界：它绝不能变成"拿任意路径就能授权"的入口——那样一个误发的 RPC
// 就能把 / 或 ~ 授权成文件树根，后面所有"只在已授权目录内"的检查全作废。
// 只放行三类目录：本会话已授权根内的（树内刷新）、dir.pick 服务端记账的
// 上次目录（重启恢复）、应用自己的数据目录（自检样本放在那里）。
func (s *Server) rpcDirOpen(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	dir := normalizeDir(p.Path)
	if dir == "" {
		return nil, &rpcError{Code: "not_found", Message: "目录不存在"}
	}
	if !s.files.Authorized(dir) && dir != s.st.TreeDir() && dir != s.st.Paths().Root {
		return nil, &rpcError{Code: "unauthorized", Message: "该目录不是上次打开的目录，请通过\"打开目录\"面板重新选择"}
	}
	s.files.AddRoot(dir)
	entries, err := s.files.List(dir)
	if err != nil {
		return nil, &rpcError{Code: "list_failed", Message: err.Error()}
	}
	return map[string]any{
		"root":    dir,
		"name":    filepath.Base(dir),
		"entries": entries,
	}, nil
}

// rpcFsCreate 在文件树里新建文件或目录。
func (s *Server) rpcFsCreate(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Dir   string `json:"dir"`
		Name  string `json:"name"`
		IsDir bool   `json:"isDir"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	entry, err := s.files.Create(p.Dir, p.Name, p.IsDir)
	if err != nil {
		return nil, &rpcError{Code: "create_failed", Message: err.Error()}
	}
	return entry, nil
}
