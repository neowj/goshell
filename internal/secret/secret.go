// Package secret 提供"落盘即加密"的最小实现。
//
// 主密钥优先放系统钥匙串（macOS Keychain / Linux secret-tool /
// Windows 暂无，回退文件），数据用 AES-256-GCM 加密后再写盘。
// 这样即使有人拿到数据目录里的文件，也只是密文。
package secret

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	// magic 是密文文件头。读出时先看它，用来区分"加密文件"和"旧版明文"。
	magic = "GSEC1"

	keyringService = "goshell"
	keyringAccount = "master-key-v1"

	keySize = 32 // AES-256
)

// keyringRun 带超时地跑一条钥匙串命令并取 stdout。
func keyringRun(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), keyringTimeout)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Output()
}

var (
	keyMu     sync.Mutex
	cachedKey []byte

	// keyringTimeout 是单次钥匙串操作的上限。
	//
	// `security` / `secret-tool` 在钥匙串锁定、无桌面会话等场景会**永久等待**
	//（等解锁弹窗、等 DBus），没有超时就会把验证器和片段库一起拖死。
	// 超时按"钥匙串不可用"处理，走 0600 密钥文件回退——功能可用性优先。
	// var 而非 const：测试里会缩短它验证回退路径。
	keyringTimeout = 3 * time.Second
)

// Key 返回主密钥（32 字节）。dir 是钥匙串不可用时的回退目录。
func Key(dir string) ([]byte, error) {
	keyMu.Lock()
	defer keyMu.Unlock()
	if cachedKey != nil {
		return cachedKey, nil
	}

	if k, err := fromKeyring(); err == nil {
		cachedKey = k
		return k, nil
	}

	k, err := fromFile(filepath.Join(dir, "master.key"))
	if err != nil {
		return nil, err
	}
	cachedKey = k
	return k, nil
}

// fromKeyring 从系统钥匙串取密钥；没有就生成一把存进去。
func fromKeyring() ([]byte, error) {
	switch runtime.GOOS {
	case "darwin":
		out, err := keyringRun("security", "find-generic-password",
			"-s", keyringService, "-a", keyringAccount, "-w")
		if err == nil {
			return decodeKey(string(out))
		}
		// 取不到就新建：add-generic-password -U 会覆盖同名项。
		k := make([]byte, keySize)
		if _, err := rand.Read(k); err != nil {
			return nil, err
		}
		enc := base64.StdEncoding.EncodeToString(k)
		// 密钥必须走 stdin（security -i 的交互命令），不能作为 -w 参数上
		// 命令行：进程参数对本机所有用户可见（ps），那等于把主密钥广播出去。
		// Linux 路径一直是 stdin，这里对齐。
		ctx, cancel := context.WithTimeout(context.Background(), keyringTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "security", "-i")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(
			"add-generic-password -s %s -a %s -w %s -U\n",
			keyringService, keyringAccount, enc))
		if err := cmd.Run(); err != nil {
			return nil, err
		}
		return k, nil

	case "linux":
		if _, err := exec.LookPath("secret-tool"); err != nil {
			return nil, errors.New("没有 secret-tool")
		}
		out, err := keyringRun("secret-tool", "lookup", "service", keyringService,
			"account", keyringAccount)
		if err == nil && len(out) > 0 {
			return decodeKey(string(out))
		}
		k := make([]byte, keySize)
		if _, err := rand.Read(k); err != nil {
			return nil, err
		}
		enc := base64.StdEncoding.EncodeToString(k)
		ctx, cancel := context.WithTimeout(context.Background(), keyringTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "secret-tool", "store", "--label", "goshell master key",
			"service", keyringService, "account", keyringAccount)
		cmd.Stdin = strings.NewReader(enc)
		if err := cmd.Run(); err != nil {
			return nil, err
		}
		return k, nil

	default:
		return nil, errors.New("当前平台暂无钥匙串实现")
	}
}

// fromFile 是回退方案：0600 的密钥文件。
//
// 安全性低于钥匙串（拿到磁盘就能解开），但比明文好，而且不会让功能直接不可用。
func fromFile(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err == nil {
		// 老版本可能把密钥文件写成 0644：读取时顺手收紧，修复历史遗留的宽权限。
		_ = os.Chmod(path, 0o600)
		return decodeKey(string(raw))
	}
	if !os.IsNotExist(err) {
		return nil, err
	}

	k := make([]byte, keySize)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	enc := base64.StdEncoding.EncodeToString(k)
	if err := os.WriteFile(path, []byte(enc), 0o600); err != nil {
		return nil, err
	}
	return k, nil
}

func decodeKey(s string) ([]byte, error) {
	k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("密钥格式不对：%w", err)
	}
	if len(k) != keySize {
		return nil, fmt.Errorf("密钥长度是 %d，期望 %d", len(k), keySize)
	}
	return k, nil
}

// Sealed 判断一段字节是不是本包产生的密文。
func Sealed(blob []byte) bool {
	return len(blob) > len(magic) && string(blob[:len(magic)]) == magic
}

// Seal 加密：magic || nonce || ciphertext。
func Seal(key, plain []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}

	out := make([]byte, 0, len(magic)+len(nonce)+len(plain)+gcm.Overhead())
	out = append(out, magic...)
	out = append(out, nonce...)
	return gcm.Seal(out, nonce, plain, nil), nil
}

// Open 解密。密钥不对、数据被改动都会失败——GCM 自带完整性校验。
func Open(key, blob []byte) ([]byte, error) {
	if !Sealed(blob) {
		return nil, errors.New("不是加密文件")
	}
	body := blob[len(magic):]

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(body) < gcm.NonceSize() {
		return nil, errors.New("密文长度不足")
	}

	nonce, ct := body[:gcm.NonceSize()], body[gcm.NonceSize():]
	return gcm.Open(nil, nonce, ct, nil)
}

// WriteFile 把明文加密后原子写入 path（0600）。
func WriteFile(dir, path string, plain []byte) error {
	key, err := Key(dir)
	if err != nil {
		return err
	}
	blob, err := Seal(key, plain)
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".gs-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := os.Chmod(name, 0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(blob); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// ReadFile 读取并解密；文件不存在时返回 (nil, nil)。
func ReadFile(dir, path string) ([]byte, error) {
	blob, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(blob) == 0 {
		return nil, nil
	}
	if !Sealed(blob) {
		// 旧版明文：交给调用方处理，由它决定是否迁移。
		return blob, nil
	}
	key, err := Key(dir)
	if err != nil {
		return nil, err
	}
	return Open(key, blob)
}
