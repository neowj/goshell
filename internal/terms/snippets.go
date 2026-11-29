package terms

import (
	"encoding/json"

	"goshell/internal/snippets"
)

func (s *Server) rpcSnippetList(json.RawMessage) (any, *rpcError) {
	if s.snips == nil {
		return []snippets.Entry{}, nil
	}
	return s.snips.List(), nil
}

func (s *Server) rpcSnippetSave(raw json.RawMessage) (any, *rpcError) {
	if s.snips == nil {
		return nil, &rpcError{Code: "unavailable", Message: "片段库不可用"}
	}
	var p struct {
		ID      string   `json:"id"`
		Title   string   `json:"title"`
		Command string   `json:"command"`
		Tags    []string `json:"tags"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}

	entry, err := s.snips.Save(snippets.Entry{
		ID:      p.ID,
		Title:   p.Title,
		Command: p.Command,
		Tags:    p.Tags,
	})
	if err != nil {
		return nil, &rpcError{Code: "save_failed", Message: err.Error()}
	}
	return entry, nil
}

func (s *Server) rpcSnippetDelete(raw json.RawMessage) (any, *rpcError) {
	if s.snips == nil {
		return nil, &rpcError{Code: "unavailable", Message: "片段库不可用"}
	}
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	if err := s.snips.Delete(p.ID); err != nil {
		return nil, &rpcError{Code: "delete_failed", Message: err.Error()}
	}
	return map[string]any{"ok": true}, nil
}
