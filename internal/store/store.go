// Package store 管理本地持久化：主机档案、界面设置、主机指纹路径。
//
// 第一版刻意用 JSON 而非 SQLite：数据量小、无并发写、便于用户直接查看与备份。
// 密码类敏感信息不落在这里（见文档说明）。
package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"time"
)

// Paths 汇总所有持久化文件的位置。
type Paths struct {
	Root       string
	Profiles   string
	Settings   string
	HostKeys   string
	Logs       string
	Wallpapers string
	// Credentials 是加密的 SSH/SFTP 密码库（AES-256-GCM）。
	Credentials string
}

// Resolve 按平台惯例决定数据目录。
func Resolve() (Paths, error) {
	var root string
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return Paths{}, err
		}
		root = filepath.Join(home, "Library", "Application Support", "GoShell")
	case "windows":
		base := os.Getenv("APPDATA")
		if base == "" {
			base = os.Getenv("LOCALAPPDATA")
		}
		if base == "" {
			return Paths{}, errors.New("无法定位 APPDATA 目录")
		}
		root = filepath.Join(base, "GoShell")
	default:
		home, err := os.UserHomeDir()
		if err != nil {
			return Paths{}, err
		}
		if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
			root = filepath.Join(xdg, "goshell")
		} else {
			root = filepath.Join(home, ".config", "goshell")
		}
	}
	p := Paths{
		Root:        root,
		Profiles:    filepath.Join(root, "profiles.json"),
		Settings:    filepath.Join(root, "settings.json"),
		HostKeys:    filepath.Join(root, "known_hosts.json"),
		Logs:        filepath.Join(root, "logs"),
		Wallpapers:  filepath.Join(root, "wallpapers"),
		Credentials: filepath.Join(root, "credentials.json"),
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return Paths{}, err
	}
	return p, nil
}

// Profile 是一个可复用的主机档案。
type Profile struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	AuthType string `json:"authType"` // password | key | agent
	KeyPath  string `json:"keyPath,omitempty"`
	Group    string `json:"group,omitempty"`
	Accent   string `json:"accent,omitempty"`
	LastUsed int64  `json:"lastUsed,omitempty"`

	// HasPassword 只在返回给界面时填充：表示这份档案在加密密码库里有一份密码。
	// 它不写进 profiles.json（保存时永远是零值），密码本身也不在这里。
	HasPassword bool `json:"hasPassword,omitempty"`
}

// LastSftp 是上一次独立登录 SFTP 用的主机信息（不含密码）。
//
// 由后端写进数据目录，而不是前端 localStorage：界面刷新、换 WebView 存储、
// 甚至清缓存都不该把"上次连哪台机器"弄丢。
type LastSftp struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	AuthType string `json:"authType,omitempty"`
	KeyPath  string `json:"keyPath,omitempty"`
}

// Settings 是界面与终端的外观配置。
type Settings struct {
	// Background 为背景图标识，内置值为 star / none，自定义为 custom:<文件名>。
	Background  string  `json:"background"`
	Opacity     float64 `json:"opacity"`  // 终端遮罩不透明度 0~1
	Blur        int     `json:"blur"`     // 背景模糊半径 px
	FontSize    int     `json:"fontSize"` // 终端字号 px
	FontFamily  string  `json:"fontFamily"`
	CursorStyle string  `json:"cursorStyle"` // block | bar | underline
	Shell       string  `json:"shell"`       // 本地 shell 覆盖，空为自动探测
	Accent      string  `json:"accent"`      // 强调色
	CursorBlink bool    `json:"cursorBlink"`
	// AutoUpdate 控制启动后是否自动检查 GitHub 上的新版本。
	// 只检查并提示，不静默替换二进制——当前 ad-hoc 签名下替换会被 Gatekeeper 拦。
	AutoUpdate bool `json:"autoUpdate"`
}

// DefaultSettings 返回一份有主张的默认值：深色玻璃、星空背景、块状光标。
func DefaultSettings() Settings {
	return Settings{
		Background:  "star",
		Opacity:     0.18,
		Blur:        0,
		FontSize:    14,
		FontFamily:  "JetBrains Mono, SF Mono, Menlo, Consolas, monospace",
		CursorStyle: "block",
		Accent:      "#4f7cff",
		CursorBlink: true,
		AutoUpdate:  true,
	}
}

// Store 提供并发安全的档案与设置读写。
type Store struct {
	mu       sync.Mutex
	paths    Paths
	profiles []Profile
	settings Settings
	treeDir  string
	lastSftp LastSftp
}

// Open 加载磁盘内容，缺失时写入默认值。
func Open(paths Paths) (*Store, error) {
	s := &Store{paths: paths, settings: DefaultSettings()}

	if raw, err := os.ReadFile(paths.Profiles); err == nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, &s.profiles); err != nil {
			_ = os.Rename(paths.Profiles, paths.Profiles+".corrupt")
			s.profiles = nil
		}
	}
	if raw, err := os.ReadFile(paths.Settings); err == nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, &s.settings); err != nil {
			_ = os.Rename(paths.Settings, paths.Settings+".corrupt")
			s.settings = DefaultSettings()
		}
	}
	if raw, err := os.ReadFile(filepath.Join(paths.Root, "sftp-last.json")); err == nil && len(raw) > 0 {
		var ls LastSftp
		if err := json.Unmarshal(raw, &ls); err == nil {
			s.lastSftp = ls
		}
	}
	if raw, err := os.ReadFile(filepath.Join(paths.Root, "tree.json")); err == nil && len(raw) > 0 {
		var ts treeState
		if err := json.Unmarshal(raw, &ts); err == nil {
			s.treeDir = ts.Dir
		}
	}
	return s, nil
}

// LastSftpHost 返回上次独立登录 SFTP 的主机信息（可能为空）。
func (s *Store) LastSftpHost() LastSftp {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSftp
}

// SetLastSftpHost 记住本次独立登录的主机信息（不含密码），写入数据目录。
func (s *Store) SetLastSftpHost(h LastSftp) error {
	if h.Host == "" || h.User == "" {
		return errors.New("主机和用户名不能为空")
	}
	if h.Port == 0 {
		h.Port = 22
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSftp = h
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return writeFilePrivate(filepath.Join(s.paths.Root, "sftp-last.json"), data)
}

// writeFilePrivate 以 0600 原子写入：先写临时文件再 rename，
// 避免写到一半断电留下半截 JSON。
func writeFilePrivate(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".gs-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// Paths 返回数据目录，供界面显示“配置在哪”。
func (s *Store) Paths() Paths { return s.paths }

// Profiles 返回按最近使用排序的档案副本。
func (s *Store) Profiles() []Profile {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Profile, len(s.profiles))
	copy(out, s.profiles)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].LastUsed != out[j].LastUsed {
			return out[i].LastUsed > out[j].LastUsed
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// SaveProfile 新增或更新一条档案，返回落盘后的结果。
func (s *Store) SaveProfile(p Profile) (Profile, error) {
	if p.Host == "" {
		return p, errors.New("主机地址不能为空")
	}
	if p.User == "" {
		return p, errors.New("用户名不能为空")
	}
	if p.Port == 0 {
		p.Port = 22
	}
	if p.Name == "" {
		p.Name = p.User + "@" + p.Host
	}
	if p.AuthType == "" {
		p.AuthType = "password"
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if p.ID == "" {
		p.ID = randomID()
		s.profiles = append(s.profiles, p)
	} else {
		found := false
		for i := range s.profiles {
			if s.profiles[i].ID == p.ID {
				s.profiles[i] = p
				found = true
				break
			}
		}
		if !found {
			s.profiles = append(s.profiles, p)
		}
	}
	return p, s.saveProfilesLocked()
}

// TouchProfile 更新最近使用时间。
func (s *Store) TouchProfile(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.profiles {
		if s.profiles[i].ID == id {
			s.profiles[i].LastUsed = time.Now().Unix()
			_ = s.saveProfilesLocked()
			return
		}
	}
}

// DeleteProfile 删除一条档案。
func (s *Store) DeleteProfile(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.profiles[:0]
	for _, p := range s.profiles {
		if p.ID != id {
			out = append(out, p)
		}
	}
	s.profiles = out
	return s.saveProfilesLocked()
}

// Settings 返回当前设置副本。
func (s *Store) Settings() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings
}

// UpdateSettings 整体替换写入设置。
//
// 不是合并：前端每次提交全量字段，后端原样接管。哪天要支持"只改一个字段"，
// 这里必须改成逐字段合并，否则调用方拿旧结构一提交就会清掉其余设置。
func (s *Store) UpdateSettings(next Settings) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if next.FontSize < 9 {
		next.FontSize = 9
	}
	if next.FontSize > 28 {
		next.FontSize = 28
	}
	if next.Opacity < 0 {
		next.Opacity = 0
	}
	if next.Opacity > 1 {
		next.Opacity = 1
	}
	// Blur 是 px 半径，负值没有意义；上游 CSS 会把负值当 0 处理，
	// 但落盘前钳掉能避免"设置里显示 -10px"这种怪状态。
	if next.Blur < 0 {
		next.Blur = 0
	}
	s.settings = next
	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return next, err
	}
	return next, writeAtomic(s.paths.Settings, raw)
}

func (s *Store) saveProfilesLocked() error {
	raw, err := json.MarshalIndent(s.profiles, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(s.paths.Profiles, raw)
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// treeState 是文件树根目录的服务端记账。
//
// 前端自己也在 localStorage 里记了一份，但后端不能信它：dir.open 若照单
// 全收，一个误发的 RPC 就能把 / 或 ~ 授权成文件树根，前面所有
// "只在已授权目录内浏览"的防线就全部作废。所以"重启后恢复上次目录"
// 的凭据由服务端在 dir.pick 成功时自己写下，dir.open 只认它。
type treeState struct {
	Dir string `json:"dir"`
}

// TreeDir 返回上次通过"打开目录"面板授权的根目录；从未授权过返回空。
func (s *Store) TreeDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.treeDir
}

// SetTreeDir 记录最近一次授权的目录（原子写入，进程崩溃不留半个文件）。
func (s *Store) SetTreeDir(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.treeDir == dir {
		return nil
	}
	s.treeDir = dir
	raw, err := json.MarshalIndent(treeState{Dir: dir}, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(s.paths.Root, "tree.json"), raw)
}
