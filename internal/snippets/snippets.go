// Package snippets 存命令片段。
//
// 片段里经常带主机名、内网地址、临时令牌，所以落盘一律走 internal/secret
// （AES-256-GCM，主密钥在系统钥匙串），不写明文、不联网、不上传。
package snippets

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"goshell/internal/secret"
)

// Entry 是一条命令片段。Command 原样保存，不做变量替换——
// 片段库的职责是"记住我敲过什么"，不是模板引擎。
type Entry struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Command   string   `json:"command"`
	Tags      []string `json:"tags,omitempty"`
	CreatedAt int64    `json:"createdAt"`
	UpdatedAt int64    `json:"updatedAt"`
}

type fileFormat struct {
	Entries []Entry `json:"entries"`
}

// Store 是片段库。所有读写都在一把锁里做，数据量小，不需要更细的粒度。
type Store struct {
	mu   sync.Mutex
	dir  string
	path string
	list []Entry
}

// Open 读取片段库；文件不存在时返回空库。
func Open(dir, path string) (*Store, error) {
	s := &Store{dir: dir, path: path}

	raw, err := secret.ReadFile(dir, path)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return s, nil
	}

	var f fileFormat
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("片段库数据损坏：%w", err)
	}
	s.list = f.Entries
	return s, nil
}

// List 返回副本，按最近更新排序（新的在前）。
func (s *Store) List() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]Entry, len(s.list))
	copy(out, s.list)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1].UpdatedAt < out[j].UpdatedAt; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// Save 新增或更新一条片段。ID 为空时视为新增。
func (s *Store) Save(e Entry) (Entry, error) {
	command := strings.TrimSpace(e.Command)
	if command == "" {
		return Entry{}, fmt.Errorf("命令内容不能为空")
	}
	title := strings.TrimSpace(e.Title)
	if title == "" {
		// 没填名字就用第一行命令兜底：列表里总得有个能认的东西。
		title = firstLine(command)
	}
	if len(title) > 80 {
		title = title[:80]
	}

	now := time.Now().Unix()

	s.mu.Lock()
	defer s.mu.Unlock()

	if e.ID == "" {
		e.ID = newID()
		e.CreatedAt = now
		e.UpdatedAt = now
		e.Title = title
		e.Command = command
		e.Tags = cleanTags(e.Tags)
		s.list = append(s.list, e)
	} else {
		found := false
		for i := range s.list {
			if s.list[i].ID != e.ID {
				continue
			}
			s.list[i].Title = title
			s.list[i].Command = command
			s.list[i].Tags = cleanTags(e.Tags)
			s.list[i].UpdatedAt = now
			e = s.list[i]
			found = true
			break
		}
		if !found {
			return Entry{}, fmt.Errorf("片段不存在，可能已被删除")
		}
	}

	if err := s.saveLocked(); err != nil {
		return Entry{}, err
	}
	return e, nil
}

// Delete 删除一条片段。
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.list {
		if s.list[i].ID != id {
			continue
		}
		s.list = append(s.list[:i], s.list[i+1:]...)
		return s.saveLocked()
	}
	return fmt.Errorf("片段不存在")
}

func (s *Store) saveLocked() error {
	data, err := json.MarshalIndent(fileFormat{Entries: s.list}, "", "  ")
	if err != nil {
		return err
	}
	return secret.WriteFile(s.dir, s.path, data)
}

func newID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func cleanTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.TrimSpace(t)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}
