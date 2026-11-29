// Package updater 检查 GitHub Releases 上的新版本。
//
// 这里刻意只做"发现新版本"，不做下载与替换：项目目前是 ad-hoc 签名，
// 静默替换正在运行的 .app 会被 Gatekeeper 拦下，做出来的"自动更新"
// 只会给用户一个打不开的应用。等 Developer ID 签名与公证落地之后再接安装器。
//
// 检查结果落盘缓存：网络失败时退回上一次成功的结果并如实标注错误，
// 这样离线启动也能看到"上次检查于…"，而不是一片空白或弹窗报错。
package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultEndpoint 是 goshell 的 GitHub Releases 最新发布接口。
const DefaultEndpoint = "https://api.github.com/repos/neowj/goshell/releases/latest"

// Release 是给界面展示的一次检查结果。
type Release struct {
	Tag       string `json:"tag"`       // 上游 tag，例如 v0.15.0
	Version   string `json:"version"`   // 去掉 v 前缀的版本号
	Name      string `json:"name"`      // release 标题
	URL       string `json:"url"`       // 发布页（浏览器打开）
	Notes     string `json:"notes"`     // 更新说明，截断到合理长度
	Published string `json:"published"` // ISO 8601 发布时间
	CheckedAt int64  `json:"checkedAt"` // Unix 秒，0 表示从未检查过
	Outdated  bool   `json:"outdated"`  // 当前版本是否落后
	Available bool   `json:"available"` // 是否查到了可用发布
	Error     string `json:"error,omitempty"`
}

type githubRelease struct {
	TagName     string `json:"tag_name"`
	Name        string `json:"name"`
	HTMLURL     string `json:"html_url"`
	Body        string `json:"body"`
	PublishedAt string `json:"published_at"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
}

// Checker 负责请求与缓存。并发检查合并成一次，避免设置页连点造成多个请求。
type Checker struct {
	mu       sync.Mutex
	endpoint string
	cache    string
	client   *http.Client
	inflight chan struct{}
	last     *Release
}

// New 构造检查器。cachePath 为空时不落盘（单测用）。
func New(endpoint, cachePath string) *Checker {
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	c := &Checker{
		endpoint: endpoint,
		cache:    cachePath,
		client:   &http.Client{Timeout: 8 * time.Second},
		inflight: make(chan struct{}, 1),
	}
	if cachePath != "" {
		c.last = loadCache(cachePath)
	}
	return c
}

// Status 返回缓存中的最近一次结果，不发网络请求。
func (c *Checker) Status(current string) Release {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last == nil {
		return Release{Version: current}
	}
	r := *c.last
	r.Outdated = r.Available && Compare(r.Version, current) > 0
	return r
}

// Check 强制检查一次。网络失败时返回上一次成功结果并填上 error。
func (c *Checker) Check(ctx context.Context, current string) Release {
	// single-flight：并发的第二次调用等第一次完成，直接复用结果。
	select {
	case c.inflight <- struct{}{}:
		defer func() { <-c.inflight }()
	default:
		// 已有检查在跑：短暂等待后读缓存，不把用户挂在同一个网络请求上。
		for i := 0; i < 40; i++ {
			time.Sleep(50 * time.Millisecond)
			c.mu.Lock()
			done := c.last != nil && c.last.CheckedAt > 0 && time.Since(time.Unix(c.last.CheckedAt, 0)) < 2*time.Minute
			c.mu.Unlock()
			if done {
				return c.Status(current)
			}
		}
	}

	r := c.fetch(ctx, current)
	c.mu.Lock()
	if r.Error == "" && r.Available {
		c.last = &r
		if c.cache != "" {
			_ = saveCache(c.cache, r)
		}
	} else if c.last != nil {
		// 失败或 404 不覆盖上一次成功的结果，只把错误带上。
		prev := *c.last
		prev.Error = r.Error
		prev.Outdated = prev.Available && Compare(prev.Version, current) > 0
		r = prev
	}
	c.mu.Unlock()
	return r
}

func (c *Checker) fetch(ctx context.Context, current string) Release {
	now := time.Now().Unix()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint, nil)
	if err != nil {
		return Release{Version: current, CheckedAt: now, Error: "更新检查地址无效"}
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	// GitHub API 对没有 User-Agent 的请求直接 403。
	req.Header.Set("User-Agent", "goshell-updater")

	resp, err := c.client.Do(req)
	if err != nil {
		return Release{Version: current, CheckedAt: now, Error: "检查更新失败：" + shortNetErr(err)}
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusNotFound:
		// 仓库还没有发布过版本，这不是错误。
		return Release{Version: current, CheckedAt: now}
	case resp.StatusCode != http.StatusOK:
		return Release{Version: current, CheckedAt: now, Error: fmt.Sprintf("检查更新失败：HTTP %d", resp.StatusCode)}
	}

	var g githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&g); err != nil {
		return Release{Version: current, CheckedAt: now, Error: "解析更新信息失败"}
	}
	if g.Draft || g.Prerelease || g.TagName == "" {
		// 预发布不推给普通用户；正式版才提示。
		return Release{Version: current, CheckedAt: now}
	}
	if g.HTMLURL == "" {
		g.HTMLURL = strings.TrimSuffix(c.endpoint, "/releases/latest") + "/releases"
	}

	ver := strings.TrimPrefix(strings.TrimSpace(g.TagName), "v")
	return Release{
		Tag:       g.TagName,
		Version:   ver,
		Name:      strings.TrimSpace(g.Name),
		URL:       g.HTMLURL,
		Notes:     trimNotes(g.Body, 2000),
		Published: g.PublishedAt,
		CheckedAt: now,
		Outdated:  Compare(ver, current) > 0,
		Available: true,
	}
}

func shortNetErr(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "网络超时"
	}
	msg := err.Error()
	if len(msg) > 80 {
		msg = msg[:80] + "…"
	}
	return msg
}

func trimNotes(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	// 按字节截可能切坏 UTF-8；逐 rune 截。
	r := []rune(s)
	if len(r) > max {
		r = r[:max]
	}
	return string(r) + "…"
}

// Compare 比较两个版本号，a > b 返回 1，相等返回 0，小于返回 -1。
//
// 只处理 goshell 用的点分数字版本（可带 v 前缀与 -rc 后缀），
// 不引第三方 semver 依赖——本项目对依赖体积有明确克制。
func Compare(a, b string) int {
	pa, pb := parts(a), parts(b)
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x < y {
			return -1
		}
		if x > y {
			return 1
		}
	}
	return 0
}

func parts(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	chunks := strings.Split(v, ".")
	out := make([]int, 0, len(chunks))
	for _, chunk := range chunks {
		n, err := strconv.Atoi(chunk)
		if err != nil {
			n = 0
		}
		out = append(out, n)
	}
	return out
}

func loadCache(path string) *Release {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var r Release
	if err := json.Unmarshal(raw, &r); err != nil || r.CheckedAt == 0 {
		return nil
	}
	return &r
}

func saveCache(path string, r Release) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
