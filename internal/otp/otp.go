// Package otp 实现 TOTP（RFC 6238）验证码，等价于 Google Authenticator。
//
// 只做"算码"这一件事：密钥存在本地 JSON 里（0600），不联网、不上报。
package otp

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"goshell/internal/secret"
)

// Entry 是一条验证器条目。
type Entry struct {
	ID        string `json:"id"`
	Issuer    string `json:"issuer"`
	Account   string `json:"account"`
	Secret    string `json:"secret"` // Base32，大写无填充
	Algorithm string `json:"algorithm"`
	Digits    int    `json:"digits"`
	Period    int    `json:"period"`
}

// Item 是列表项：带当前验证码和剩余秒数。
type Item struct {
	ID        string `json:"id"`
	Issuer    string `json:"issuer"`
	Account   string `json:"account"`
	Code      string `json:"code"`
	Remaining int    `json:"remaining"`
	Period    int    `json:"period"`
	Digits    int    `json:"digits"`
}

// Store 是磁盘上的条目集合。
type Store struct {
	mu   sync.Mutex
	dir  string // secret.Key 的回退目录
	path string
	list []Entry
}

type fileFormat struct {
	Entries []Entry `json:"entries"`
}

// Open 读取（或初始化）验证器数据文件。
//
// 密钥是敏感数据，落盘一律走 AES-GCM；旧版明文文件会在打开时自动迁移成密文。
func Open(dir, path string) (*Store, error) {
	s := &Store{dir: dir, path: path}

	blob, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	if len(blob) == 0 {
		return s, nil
	}

	plain := blob
	legacy := !secret.Sealed(blob)
	if !legacy {
		key, err := secret.Key(dir)
		if err != nil {
			return nil, fmt.Errorf("读取主密钥失败：%w", err)
		}
		plain, err = secret.Open(key, blob)
		if err != nil {
			return nil, fmt.Errorf("解密验证器数据失败：%w", err)
		}
	}

	var f fileFormat
	if err := json.Unmarshal(plain, &f); err != nil {
		return nil, fmt.Errorf("验证器数据损坏：%w", err)
	}
	// 落盘参数以 Add 时的校验为准，但从磁盘读回的条目可能被外部改过：
	// digits 越界会让 mod 循环算出垃圾码（uint32 回绕），这里钳回合法区间。
	for i := range f.Entries {
		if f.Entries[i].Digits < 6 || f.Entries[i].Digits > 8 {
			f.Entries[i].Digits = 6
		}
		if f.Entries[i].Period < 10 || f.Entries[i].Period > 120 {
			f.Entries[i].Period = 30
		}
	}
	s.list = f.Entries

	if legacy {
		// 顺手把明文升级成密文；失败不阻塞读取，下次保存还会再试。
		_ = s.saveLocked()
	}
	return s, nil
}

// List 返回当前所有条目（按添加顺序）。
func (s *Store) List() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Entry, len(s.list))
	copy(out, s.list)
	return out
}

// Items 返回带当前验证码的列表。
func (s *Store) Items(now time.Time) []Item {
	entries := s.List()
	out := make([]Item, 0, len(entries))
	for _, e := range entries {
		code, remaining, err := Code(e, now)
		if err != nil {
			// 密钥坏了不该让整个面板失效：占位显示，剩下的照常算。
			code, remaining = "------", e.Period
		}
		out = append(out, Item{
			ID:        e.ID,
			Issuer:    e.Issuer,
			Account:   e.Account,
			Code:      code,
			Remaining: remaining,
			Period:    e.Period,
			Digits:    e.Digits,
		})
	}
	return out
}

// Add 新增一条。传 uri 时优先按 otpauth:// 解析。
func (s *Store) Add(e Entry, uri string) (Item, error) {
	if strings.TrimSpace(uri) != "" {
		parsed, err := ParseURI(uri)
		if err != nil {
			return Item{}, err
		}
		// 用户同时填了名称/账号就以输入框为准，否则用 URI 里的。
		if strings.TrimSpace(e.Issuer) != "" {
			parsed.Issuer = e.Issuer
		}
		if strings.TrimSpace(e.Account) != "" {
			parsed.Account = e.Account
		}
		e = parsed
	}

	secret, err := NormalizeSecret(e.Secret)
	if err != nil {
		return Item{}, err
	}
	e.Secret = secret
	if e.Digits < 6 || e.Digits > 8 {
		e.Digits = 6
	}
	if e.Period < 10 || e.Period > 120 {
		e.Period = 30
	}
	switch strings.ToUpper(e.Algorithm) {
	case "SHA1", "":
		e.Algorithm = "SHA1"
	case "SHA256":
		e.Algorithm = "SHA256"
	case "SHA512":
		e.Algorithm = "SHA512"
	default:
		return Item{}, errors.New("只支持 SHA1 / SHA256 / SHA512")
	}
	if strings.TrimSpace(e.Issuer) == "" && strings.TrimSpace(e.Account) == "" {
		return Item{}, errors.New("请填写名称或账号")
	}
	e.ID = newID()

	s.mu.Lock()
	s.list = append(s.list, e)
	err = s.saveLocked()
	if err != nil {
		// 落盘失败要回滚内存：不然 otp.list 会一直显示这条没写进磁盘的
		// 条目，重启后凭空消失，用户以为保存成功了。
		s.list = s.list[:len(s.list)-1]
	}
	s.mu.Unlock()
	if err != nil {
		return Item{}, err
	}

	code, remaining, _ := Code(e, time.Now())
	return Item{
		ID: e.ID, Issuer: e.Issuer, Account: e.Account,
		Code: code, Remaining: remaining, Period: e.Period, Digits: e.Digits,
	}, nil
}

// Delete 按 id 删除。
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.list[:0]
	found := false
	for _, e := range s.list {
		if e.ID == id {
			found = true
			continue
		}
		kept = append(kept, e)
	}
	if !found {
		return errors.New("条目不存在")
	}
	s.list = kept
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	data, err := json.MarshalIndent(fileFormat{Entries: s.list}, "", "  ")
	if err != nil {
		return err
	}
	// 加密 + 原子写 + 0600，全在 secret 包里。
	if err := secret.WriteFile(s.dir, s.path, data); err != nil {
		return fmt.Errorf("保存失败：%w", err)
	}
	return nil
}

// Code 计算某个条目在 now 时刻的验证码与剩余秒数。
func Code(e Entry, now time.Time) (string, int, error) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(e.Secret))
	if err != nil {
		return "", 0, err
	}
	period := e.Period
	if period <= 0 {
		period = 30
	}
	digits := e.Digits
	if digits <= 0 {
		digits = 6
	}
	if digits > 8 {
		digits = 8
	}

	counter := uint64(now.Unix()) / uint64(period)
	sum := hotp(key, counter, e.Algorithm)

	// RFC 4226 的动态截断
	offset := sum[len(sum)-1] & 0x0f
	bin := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	mod := uint32(1)
	for i := 0; i < digits; i++ {
		mod *= 10
	}
	code := fmt.Sprintf("%0*d", digits, bin%mod)

	remaining := period - int(now.Unix()%int64(period))
	return code, remaining, nil
}

func hotp(key []byte, counter uint64, alg string) []byte {
	var h func() hash.Hash
	switch strings.ToUpper(alg) {
	case "SHA256":
		h = sha256.New
	case "SHA512":
		h = sha512.New
	default:
		h = sha1.New
	}
	mac := hmac.New(h, key)
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)
	mac.Write(buf[:])
	return mac.Sum(nil)
}

// NormalizeSecret 清洗用户粘贴的密钥：去空格/短横线，补足填充。
func NormalizeSecret(raw string) (string, error) {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.NewReplacer(" ", "", "-", "", "\t", "").Replace(s)
	s = strings.TrimRight(s, "=")
	if s == "" {
		return "", errors.New("密钥不能为空")
	}
	if _, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s); err != nil {
		return "", errors.New("密钥不是合法的 Base32 字符串")
	}
	return s, nil
}

// ParseURI 解析 otpauth://totp/Issuer:account?secret=...&digits=&period=&algorithm=
func ParseURI(raw string) (Entry, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return Entry{}, errors.New("链接格式不对")
	}
	if u.Scheme != "otpauth" {
		return Entry{}, errors.New("只支持 otpauth:// 开头的链接")
	}
	if host := strings.ToLower(u.Host); host != "totp" {
		return Entry{}, fmt.Errorf("只支持 TOTP（当前是 %s）", host)
	}

	label := strings.TrimPrefix(u.Path, "/")
	issuer, account := "", label
	if i := strings.Index(label, ":"); i >= 0 {
		issuer = strings.TrimSpace(label[:i])
		account = strings.TrimSpace(label[i+1:])
	}
	q := u.Query()
	if v := strings.TrimSpace(q.Get("issuer")); v != "" {
		issuer = v
	}

	digits := 6
	if v := q.Get("digits"); v != "" {
		digits = atoi(v, 6)
	}
	period := 30
	if v := q.Get("period"); v != "" {
		period = atoi(v, 30)
	}

	return Entry{
		Issuer:    issuer,
		Account:   account,
		Secret:    q.Get("secret"),
		Algorithm: strings.ToUpper(q.Get("algorithm")),
		Digits:    digits,
		Period:    period,
	}, nil
}

func atoi(s string, fallback int) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return fallback
	}
	return n
}

var idSeq uint64

var idMu sync.Mutex

func newID() string {
	idMu.Lock()
	defer idMu.Unlock()
	idSeq++
	return fmt.Sprintf("otp-%d-%d", time.Now().UnixNano(), idSeq)
}
