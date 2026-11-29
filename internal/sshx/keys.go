package sshx

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/crypto/ssh"
)

// KeyInfo 描述一个本地可用的私钥文件。
type KeyInfo struct {
	Path        string `json:"path"`
	Name        string `json:"name"`
	Type        string `json:"type,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Comment     string `json:"comment,omitempty"`
	// Encrypted 表示私钥带口令。自动模式会跳过这类密钥——
	// 没有口令的自动尝试只会把连接卡在"等待输入"上。
	Encrypted bool `json:"encrypted"`
	// Insecure 表示权限过宽（组或其他用户可读）。OpenSSH 会直接拒绝，
	// 我们仍允许使用，但要在界面上提示改 600。
	Insecure bool `json:"insecure"`
}

// DefaultKeyNames 是 OpenSSH 依次尝试的默认私钥名，顺序即优先级。
//
// 顺序与 ssh(1) 默认的 IdentityFile 列表一致：先 RSA 兼容性最好，
// 再 ECDSA，最后 ED25519。
var DefaultKeyNames = []string{
	"id_rsa",
	"id_ecdsa",
	"id_ecdsa_sk",
	"id_ed25519",
	"id_ed25519_sk",
	"id_dsa",
}

// DiscoverKeys 扫描 sshDir 下的可用私钥。
//
// 排序规则：先按 OpenSSH 默认名字的顺序，再补目录里其它 *.pem / *.key。
// 只认能用 ssh.ParsePrivateKey 解析的文件，*.pub、config、known_hosts
// 以及 ControlMaster 的 socket 都会被跳过（Insecure 判断也依赖它是普通文件）。
func DiscoverKeys(sshDir string) []KeyInfo {
	if sshDir == "" {
		return nil
	}

	seen := make(map[string]bool)
	out := make([]KeyInfo, 0, len(DefaultKeyNames))

	add := func(path string) {
		if seen[path] {
			return
		}
		seen[path] = true
		if info, ok := inspectKey(path); ok {
			out = append(out, info)
		}
	}

	for _, name := range DefaultKeyNames {
		add(filepath.Join(sshDir, name))
	}

	entries, err := os.ReadDir(sshDir)
	if err != nil {
		return out
	}

	var extra []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".pub") {
			continue
		}
		if !strings.HasSuffix(name, ".pem") && !strings.HasSuffix(name, ".key") {
			continue
		}
		extra = append(extra, name)
	}
	sort.Strings(extra)
	for _, name := range extra {
		add(filepath.Join(sshDir, name))
	}

	return out
}

// inspectKey 读一个候选文件，判断它是不是私钥、能不能用、需不需要口令。
func inspectKey(path string) (KeyInfo, bool) {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return KeyInfo{}, false
	}

	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return KeyInfo{}, false
	}

	info := KeyInfo{
		Path:     path,
		Name:     filepath.Base(path),
		Insecure: st.Mode().Perm()&0o077 != 0,
	}

	signer, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		var missing *ssh.PassphraseMissingError
		if !errors.As(err, &missing) {
			return KeyInfo{}, false // 不是我们能用的私钥
		}
		// 加密私钥：能拿到公钥部分就拿到，拿不到就退回同名 .pub。
		info.Encrypted = true
		if missing.PublicKey != nil {
			fillFromPublic(&info, missing.PublicKey)
		} else {
			fillFromPubFile(&info)
		}
		return info, true
	}

	fillFromPublic(&info, signer.PublicKey())
	return info, true
}

func fillFromPublic(info *KeyInfo, pub ssh.PublicKey) {
	info.Type = keyTypeName(pub.Type())
	info.Fingerprint = ssh.FingerprintSHA256(pub)
}

// fillFromPubFile 从同目录的 <name>.pub 里补类型和注释。
// 加密私钥在 x/crypto 拿不到公钥部分时（例如老 PEM 格式）靠它兜底；
// 注释只有 authorized_keys 格式里才有，所以只能从这里取。
func fillFromPubFile(info *KeyInfo) {
	raw, err := os.ReadFile(info.Path + ".pub")
	if err != nil {
		return
	}
	pub, comment, _, _, err := ssh.ParseAuthorizedKey(raw)
	if err != nil {
		return
	}
	fillFromPublic(info, pub)
	info.Comment = comment
}

// keyTypeName 把 ssh 的算法名压成人看的短名。
func keyTypeName(t string) string {
	switch {
	case strings.HasPrefix(t, "ssh-rsa"), strings.HasPrefix(t, "rsa-sha2"):
		return "RSA"
	case strings.HasPrefix(t, "ecdsa-"):
		return "ECDSA"
	case strings.HasPrefix(t, "ssh-ed25519"):
		return "ED25519"
	case strings.HasPrefix(t, "ssh-dss"):
		return "DSA"
	default:
		return t
	}
}

// DefaultSSHDir 返回 ~/.ssh。
func DefaultSSHDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".ssh")
}
