package sshx

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// HostKeyInfo 描述一次握手看到的主机密钥信息。
type HostKeyInfo struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	KeyType     string `json:"keyType"`
	Fingerprint string `json:"fingerprint"`
	// Status 取值：trusted（指纹一致）、new（首次记录）、changed（变了，已拒绝）。
	Status string `json:"status,omitempty"`
}

type hostEntry struct {
	KeyType     string `json:"keyType"`
	Fingerprint string `json:"fingerprint"`
	FirstSeen   int64  `json:"firstSeen"`
}

// HostKeyStore 实现 TOFU（Trust On First Use）指纹校验。
//
// 策略与 OpenSSH 一致：首次连接记录指纹并放行，之后指纹必须完全一致；
// 一旦变化立即拒绝——这是抵抗中间人攻击的最后一道闸门，不能给“记住并继续”的捷径。
type HostKeyStore struct {
	mu      sync.Mutex
	path    string
	entries map[string]hostEntry
	// lastSaveErr 记录最近一次写盘失败。
	// 写不进去意味着"这次信任不会被记住"，下次连接还会再审一次——
	// 不把这件事说出来的话，用户会以为是客户端在反复抽风。
	lastSaveErr error
}

// LoadHostKeyStore 从磁盘加载指纹库，文件不存在时返回一个空库。
func LoadHostKeyStore(path string) (*HostKeyStore, error) {
	s := &HostKeyStore{path: path, entries: map[string]hostEntry{}}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	if len(raw) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(raw, &s.entries); err != nil {
		// 指纹库损坏不应阻断启动：隔离旧文件后重建。
		_ = os.Rename(path, path+".corrupt")
		s.entries = map[string]hostEntry{}
	}
	return s, nil
}

// hostKey 把 host + port 规整成指纹库的键。
//
// 必须用 JoinHostPort 而不是 fmt 拼接：IPv6 地址自带冒号，"::1:22" 没法用
// SplitHostPort 对称解析，"[::1]:22" 才行。JoinHostPort 对 IPv4 的输出
// 与旧格式（"1.2.3.4:22"）完全一致，旧指纹库无缝兼容。
func hostKey(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// Verify 校验主机密钥，返回状态字符串；指纹不一致时返回错误。
func (s *HostKeyStore) Verify(info HostKeyInfo) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := hostKey(info.Host, info.Port)
	prev, ok := s.entries[key]
	if !ok {
		s.entries[key] = hostEntry{
			KeyType:     info.KeyType,
			Fingerprint: info.Fingerprint,
			FirstSeen:   nowUnix(),
		}
		s.lastSaveErr = s.saveLocked()
		return "new", nil
	}
	if prev.Fingerprint != info.Fingerprint {
		return "changed", fmt.Errorf(
			"主机密钥已变更，连接中止：%s 原为 %s，现为 %s。"+
				"若确属重装系统，请删除 %s 中的对应条目后重试",
			key, prev.Fingerprint, info.Fingerprint, s.path)
	}
	return "trusted", nil
}

// PersistError 返回最近一次写盘失败的原因（成功后会被清空）。
func (s *HostKeyStore) PersistError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSaveErr
}

// Forget 删除某个主机的指纹记录，供用户在处理“密钥变更”后手动重置。
//
// 写盘失败必须记进 lastSaveErr：内存里删了、磁盘还在，重启后指纹会"复活"，
// 用户会以为重置没生效。与 Verify 首次记录走同一个暴露口（PersistError）。
func (s *HostKeyStore) Forget(host string, port int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, hostKey(host, port))
	s.lastSaveErr = s.saveLocked()
}

// List 返回全部指纹记录。
func (s *HostKeyStore) List() []HostKeyInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]HostKeyInfo, 0, len(s.entries))
	for key, e := range s.entries {
		host, port := key, 22
		if h, p, err := splitHostPort(key); err == nil {
			host, port = h, p
		}
		out = append(out, HostKeyInfo{
			Host:        host,
			Port:        port,
			KeyType:     e.KeyType,
			Fingerprint: e.Fingerprint,
		})
	}
	return out
}

func nowUnix() int64 { return time.Now().Unix() }

func splitHostPort(key string) (string, int, error) {
	host, portStr, err := net.SplitHostPort(key)
	if err != nil {
		return key, 22, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return host, 22, err
	}
	return host, port, nil
}

func (s *HostKeyStore) saveLocked() error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s.entries, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
