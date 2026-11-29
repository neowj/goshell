// Package creds 保存用户选择记住的 SSH / SFTP 登录密码。
//
// 落盘一律走 secret 包（AES-256-GCM，主密钥在系统钥匙串，回退到 0600 文件），
// 与验证器、命令片段用同一套机制。文件本身是 0600，内容是整体加密的 JSON。
//
// 设计取舍：
//   - 只按 user@host:port 存一份。SSH 终端与 SFTP 是同一台机器的同一套凭据，
//     分成两处保存会出现"终端能连、SFTP 要重输"这种割裂。
//   - 不存私钥口令之外的其它东西；私钥路径仍由档案管理。
//   - 用户没勾"记住密码"的，这里不会留下任何痕迹。
package creds

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"goshell/internal/secret"
)

// Store 是用户名密码的加密集合。并发安全。
type Store struct {
	mu   sync.Mutex
	dir  string // secret.Key 的回退目录
	path string
	m    map[string]string
}

// Open 读取（或初始化）凭据文件。文件不存在时返回空集合。
func Open(dir, path string) (*Store, error) {
	s := &Store{dir: dir, path: path, m: map[string]string{}}

	plain, err := secret.ReadFile(dir, path)
	if err != nil {
		return nil, fmt.Errorf("读取密码库失败：%w", err)
	}
	if len(plain) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(plain, &s.m); err != nil {
		// 损坏的库不能阻塞启动：密码丢了还能重新输，程序起不来就全废了。
		s.m = map[string]string{}
		return s, nil
	}
	if s.m == nil {
		s.m = map[string]string{}
	}
	return s, nil
}

// Key 是凭据的索引键。端口统一归一化，避免 22 与 0 存成两份。
func Key(host string, port int, user string) string {
	if port <= 0 {
		port = 22
	}
	return strings.ToLower(user) + "@" + strings.ToLower(strings.TrimSpace(host)) + ":" + strconv.Itoa(port)
}

// Get 取密码；不存在返回空串。
func (s *Store) Get(host string, port int, user string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[s.keyLocked(host, port, user)]
}

// Has 判断是否存有该主机的密码。
func (s *Store) Has(host string, port int, user string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.m[s.keyLocked(host, port, user)]
	return ok
}

// Set 保存（或覆盖）一条密码。
func (s *Store) Set(host string, port int, user, password string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if password == "" {
		delete(s.m, s.keyLocked(host, port, user))
		return s.saveLocked()
	}
	s.m[s.keyLocked(host, port, user)] = password
	return s.saveLocked()
}

// Delete 删除一条密码（用户取消勾选或删除档案时调用）。
func (s *Store) Delete(host string, port int, user string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, s.keyLocked(host, port, user))
	return s.saveLocked()
}

func (s *Store) keyLocked(host string, port int, user string) string {
	return Key(host, port, user)
}

func (s *Store) saveLocked() error {
	data, err := json.Marshal(s.m)
	if err != nil {
		return err
	}
	return secret.WriteFile(s.dir, s.path, data)
}
