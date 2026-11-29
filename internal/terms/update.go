package terms

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
)

// rpcUpdateCheck 主动检查一次更新。网络动作放在请求自己的 ctx 上，
// 页面关掉后请求取消，不会留一个 goroutine 挂着等 8 秒超时。
func (s *Server) rpcUpdateCheck(ctx context.Context) (any, *rpcError) {
	return s.updater.Check(ctx, s.version), nil
}

// rpcUpdateOpen 在系统浏览器里打开发布页。
//
// 不接受前端传来的任意 URL：这个 RPC 一旦能打开任意地址，
// 界面上一个被诱导的点击就等于让应用替用户访问钓鱼站点。
// 只允许打开检查器缓存里那条发布页，且域名必须是 GitHub。
func (s *Server) rpcUpdateOpen(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		URL string `json:"url"`
	}
	_ = json.Unmarshal(raw, &p) // 参数可选：不传就用缓存里的发布页

	target := p.URL
	if target == "" {
		target = s.updater.Status(s.version).URL
	}
	if target == "" {
		target = "https://github.com/neowj/goshell/releases"
	}
	if !allowedReleaseURL(target) {
		return nil, &rpcError{Code: "unauthorized", Message: "只允许打开 goshell 的 GitHub 发布页"}
	}
	if s.openURL == nil {
		return nil, &rpcError{Code: "unavailable", Message: "当前环境不支持打开浏览器"}
	}
	if err := s.openURL(target); err != nil {
		return nil, &rpcError{Code: "open_failed", Message: err.Error()}
	}
	return map[string]any{"ok": true}, nil
}

// allowedReleaseURL 只放行 https://github.com/neowj/goshell 及其子路径。
// 用 net/url 解析而不是 strings.HasPrefix：后者会被
// https://github.com.evil.com/... 这种前缀骗过。
func allowedReleaseURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host != "github.com" && host != "www.github.com" {
		return false
	}
	path := strings.ToLower(strings.Trim(u.Path, "/"))
	return path == "neowj/goshell" || strings.HasPrefix(path, "neowj/goshell/")
}
