package terms

import (
	"encoding/json"
	"errors"
	"os"

	"goshell/internal/files"
)

// rpcFileHistory 列出某个文件的历史版本（新的在前）。
//
// 必须先过授权边界：历史里存的是文件内容，不查的话它就变成
// "读任意文件历史"的旁路——比直接读文件更隐蔽。
func (s *Server) rpcFileHistory(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if !s.files.Authorized(p.Path) {
		return nil, &rpcError{Code: "unauthorized", Message: "该文件不在已授权的目录内"}
	}
	h := s.files.History()
	if h == nil {
		return map[string]any{"sessions": []any{}, "binary": false}, nil
	}
	sessions, binary := h.List(p.Path)
	if sessions == nil {
		sessions = []files.VersionSession{}
	}
	return map[string]any{"sessions": sessions, "binary": binary}, nil
}

// rpcFileHistoryMark 手动记一版（面板上的"存个标记"）。
// 文本用前端传来的当前编辑内容；二进制没有文本可传，读磁盘上的内容。
func (s *Server) rpcFileHistoryMark(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if !s.files.Authorized(p.Path) {
		return nil, &rpcError{Code: "unauthorized", Message: "该文件不在已授权的目录内"}
	}
	h := s.files.History()
	if h == nil {
		return nil, &rpcError{Code: "unavailable", Message: "历史记录不可用"}
	}

	binary := files.KindOf(p.Path) != "text"
	data := []byte(p.Content)
	if binary || len(data) == 0 {
		onDisk, err := os.ReadFile(p.Path)
		if err != nil {
			return nil, &rpcError{Code: "read_failed", Message: err.Error()}
		}
		data = onDisk
	}
	if err := h.Mark(p.Path, data, binary); err != nil {
		return nil, &rpcError{Code: "mark_failed", Message: err.Error()}
	}
	return map[string]any{"ok": true}, nil
}

// rpcFileRestore 把某个历史版本写回文件，并返回恢复后的内容。
//
// 返回内容而不是只回 ok：前端要立刻把编辑器里的文本换成恢复后的版本，
// 否则界面显示的仍是旧内容，用户再敲一个字就会把它保存回去。
func (s *Server) rpcFileRestore(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Path    string `json:"path"`
		ID      string `json:"id"`
		ModTime int64  `json:"modTime"`
		Force   bool   `json:"force"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if !s.files.Authorized(p.Path) {
		return nil, &rpcError{Code: "unauthorized", Message: "该文件不在已授权的目录内"}
	}

	data, err := s.files.Restore(p.Path, p.ID, p.ModTime, p.Force)
	if err != nil {
		if errors.Is(err, files.ErrConflict) {
			return nil, &rpcError{Code: "conflict", Message: "文件已被外部修改"}
		}
		return nil, &rpcError{Code: "restore_failed", Message: err.Error()}
	}

	// 文本文件回内容，二进制文件回字节大小；前端按类型决定怎么刷新。
	if files.KindOf(p.Path) == "text" {
		doc, err := s.files.Read(p.Path)
		if err != nil {
			return nil, &rpcError{Code: "read_failed", Message: err.Error()}
		}
		return map[string]any{"kind": "text", "doc": doc}, nil
	}
	pv, err := s.files.Preview(p.Path)
	if err != nil {
		return map[string]any{"kind": "binary", "size": len(data)}, nil
	}
	return map[string]any{"kind": pv.Kind, "preview": pv}, nil
}

// rpcFileXlsxSave 把表格里的单元格修改写回 xlsx。
//
// 只接受已授权路径；写回前由 files.SaveBytes 做冲突检查与历史快照。
func (s *Server) rpcFileXlsxSave(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Path    string           `json:"path"`
		ModTime int64            `json:"modTime"`
		Force   bool             `json:"force"`
		Edits   []files.CellEdit `json:"edits"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if !s.files.Authorized(p.Path) {
		return nil, &rpcError{Code: "unauthorized", Message: "该文件不在已授权的目录内"}
	}
	if files.KindOf(p.Path) != "xlsx" && files.KindOf(p.Path) != "xlsm" {
		return nil, &rpcError{Code: "bad_type", Message: "只支持 xlsx / xlsm 表格"}
	}
	if len(p.Edits) == 0 {
		return map[string]any{"ok": true, "modTime": p.ModTime}, nil
	}

	src, err := os.ReadFile(p.Path)
	if err != nil {
		return nil, &rpcError{Code: "read_failed", Message: err.Error()}
	}
	patched, err := files.PatchXLSX(src, p.Edits)
	if err != nil {
		return nil, &rpcError{Code: "patch_failed", Message: err.Error()}
	}
	mod, size, err := s.files.SaveBytes(p.Path, patched, p.ModTime, p.Force)
	if err != nil {
		if errors.Is(err, files.ErrConflict) {
			return nil, &rpcError{Code: "conflict", Message: "文件已被外部修改"}
		}
		return nil, &rpcError{Code: "save_failed", Message: err.Error()}
	}
	return map[string]any{"modTime": mod, "size": size}, nil
}

// rpcFilePdfEdit 对 PDF 做页面级编辑（旋转 / 删页），写回前留历史快照。
func (s *Server) rpcFilePdfEdit(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Path    string `json:"path"`
		Action  string `json:"action"`
		Page    int    `json:"page"`
		ModTime int64  `json:"modTime"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if !s.files.Authorized(p.Path) {
		return nil, &rpcError{Code: "unauthorized", Message: "该文件不在已授权的目录内"}
	}
	if files.KindOf(p.Path) != "pdf" {
		return nil, &rpcError{Code: "bad_type", Message: "只支持 PDF"}
	}

	src, err := os.ReadFile(p.Path)
	if err != nil {
		return nil, &rpcError{Code: "read_failed", Message: err.Error()}
	}
	patched, err := files.PDFEdit(src, p.Action, p.Page)
	if err != nil {
		return nil, &rpcError{Code: "pdf_edit_failed", Message: err.Error()}
	}
	mod, size, err := s.files.SaveBytes(p.Path, patched, p.ModTime, false)
	if err != nil {
		if errors.Is(err, files.ErrConflict) {
			return nil, &rpcError{Code: "conflict", Message: "文件已被外部修改"}
		}
		return nil, &rpcError{Code: "save_failed", Message: err.Error()}
	}
	return map[string]any{"modTime": mod, "size": size}, nil
}

// rpcFileHistoryRead 取回某一版内容，供恢复前对比。
// 文本返回原文；二进制只回大小（逐行对比对二进制没有意义）。
func (s *Server) rpcFileHistoryRead(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Path string `json:"path"`
		ID   string `json:"id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if !s.files.Authorized(p.Path) {
		return nil, &rpcError{Code: "unauthorized", Message: "该文件不在已授权的目录内"}
	}
	h := s.files.History()
	if h == nil {
		return nil, &rpcError{Code: "unavailable", Message: "历史记录不可用"}
	}
	data, err := h.Read(p.Path, p.ID)
	if err != nil {
		return nil, &rpcError{Code: "read_failed", Message: err.Error()}
	}
	if files.KindOf(p.Path) == "text" {
		return map[string]any{"binary": false, "content": string(data), "size": len(data)}, nil
	}
	return map[string]any{"binary": true, "size": len(data)}, nil
}
