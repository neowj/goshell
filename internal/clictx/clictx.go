// Package clictx 读取并切换 k8s / AWS 的当前上下文。
//
// 只做两件事：把"当前在哪个集群、哪个账号"读出来给标题栏显示，
// 以及在用户点击切换时改掉它。不引 YAML 库——kubeconfig 里我们只需要
// 几个顶层字段，缩进解析足够，且不会因为格式微调就整份文件读不了。
package clictx

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Snapshot 是标题栏需要的一次快照。
type Snapshot struct {
	KubePath      string   `json:"kubePath"`
	KubeContext   string   `json:"kubeContext"`
	KubeCluster   string   `json:"kubeCluster"`
	KubeNamespace string   `json:"kubeNamespace"`
	KubeContexts  []string `json:"kubeContexts"`
	KubeError     string   `json:"kubeError,omitempty"`
	// KubeProd 表示当前上下文指向生产集群。
	KubeProd bool `json:"kubeProd"`

	AWSProfile  string   `json:"awsProfile"`
	AWSRegion   string   `json:"awsRegion"`
	AWSProfiles []string `json:"awsProfiles"`
	AWSProd     bool     `json:"awsProd"`

	// ProdReasons 说明"为什么判定为生产"，方便用户核对而不是盲信颜色。
	ProdReasons []string `json:"prodReasons,omitempty"`
}

func home() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return os.Getenv("HOME")
}

// KubeConfigPath 返回 kubeconfig 路径（尊重 KUBECONFIG 的第一个条目）。
func KubeConfigPath() string {
	if v := os.Getenv("KUBECONFIG"); v != "" {
		for _, p := range strings.Split(v, string(os.PathListSeparator)) {
			if p = strings.TrimSpace(p); p != "" {
				return expand(p)
			}
		}
	}
	return filepath.Join(home(), ".kube", "config")
}

func awsConfigPath() string {
	return filepath.Join(home(), ".aws", "config")
}

func expand(p string) string {
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home(), p[2:])
	}
	return p
}

// Read 读取当前上下文。任何一步失败都只写进 Error 字段，
// 因为"没装 kubeconfig"是常态，不该让整个面板报错。
func Read() Snapshot {
	snap := Snapshot{
		KubePath: KubeConfigPath(),
		AWSProfile: firstNonEmpty(
			os.Getenv("AWS_PROFILE"),
			os.Getenv("AWS_DEFAULT_PROFILE"),
			"",
		),
		AWSRegion: firstNonEmpty(
			os.Getenv("AWS_REGION"),
			os.Getenv("AWS_DEFAULT_REGION"),
			"",
		),
	}

	cfg, err := readKube(snap.KubePath)
	switch {
	case err != nil:
		snap.KubeError = err.Error()
	case cfg.current != "":
		snap.KubeContext = cfg.current
		snap.KubeCluster = cfg.clusterOf(cfg.current)
		snap.KubeNamespace = cfg.namespaceOf(cfg.current)
	}

	snap.KubeContexts = cfg.names
	if snap.AWSProfile == "" {
		snap.AWSProfile = "default"
	}
	snap.AWSProfiles = readAWSProfiles()

	// 生产判定：名字里带 prod/prd/生产/production。
	// 只看名字是有意的——真实集群可能叫 blue-01，只有人去命名时才暴露风险等级。
	if reason := prodReason("k8s 上下文", snap.KubeContext); reason != "" {
		snap.KubeProd = true
		snap.ProdReasons = append(snap.ProdReasons, reason)
	}
	if reason := prodReason("k8s 集群", snap.KubeCluster); reason != "" && !snap.KubeProd {
		snap.KubeProd = true
		snap.ProdReasons = append(snap.ProdReasons, reason)
	}
	if reason := prodReason("AWS profile", snap.AWSProfile); reason != "" {
		snap.AWSProd = true
		snap.ProdReasons = append(snap.ProdReasons, reason)
	}
	return snap
}

func prodReason(kind, name string) string {
	low := strings.ToLower(name)
	if low == "" {
		return ""
	}
	for _, word := range []string{"prod", "prd", "production", "生产"} {
		if strings.Contains(low, word) {
			return fmt.Sprintf("%s %q 名字含 %q", kind, name, word)
		}
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// ---------------------------------------------------------------- kubeconfig

type kubeContext struct {
	name      string
	cluster   string
	namespace string
}

type kubeConfig struct {
	current  string
	names    []string
	contexts []kubeContext
}

func (c kubeConfig) clusterOf(name string) string {
	for _, it := range c.contexts {
		if it.name == name {
			return it.cluster
		}
	}
	return ""
}

func (c kubeConfig) namespaceOf(name string) string {
	for _, it := range c.contexts {
		if it.name == name {
			return it.namespace
		}
	}
	return ""
}

// readKube 用缩进解析 kubeconfig 里我们关心的部分。
func readKube(path string) (kubeConfig, error) {
	var cfg kubeConfig

	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, errors.New("未找到 ~/.kube/config")
		}
		return cfg, fmt.Errorf("读取 kubeconfig 失败：%w", err)
	}

	section := ""
	var cur *kubeContext

	flush := func() {
		if cur == nil {
			return
		}
		if cur.name != "" {
			cfg.contexts = append(cfg.contexts, *cur)
			cfg.names = append(cfg.names, cur.name)
		}
		cur = nil
	}

	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))

		// 顶层的 current-context 可能出现在任何位置。
		if indent == 0 && strings.HasPrefix(trimmed, "current-context:") {
			cfg.current = unquote(strings.TrimSpace(strings.TrimPrefix(trimmed, "current-context:")))
			continue
		}

		// 列表项在 kubeconfig 里是从第 0 列开始的 "- context:"，
		// 所以必须先判 "- "，再判"顶层段落"——否则每个 context
		// 都会被当成新段落，整份文件解析出 0 个上下文。
		if strings.HasPrefix(trimmed, "- ") {
			if section != "contexts:" {
				continue
			}
			flush()
			cur = &kubeContext{}
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
		} else if indent == 0 {
			// 顶层段落切换。只关心 contexts。
			flush()
			section = trimmed
			continue
		} else if section != "contexts:" {
			continue
		}

		if cur == nil {
			continue
		}

		key, val, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		val = unquote(strings.TrimSpace(val))
		switch strings.TrimSpace(key) {
		case "name":
			if cur.name == "" {
				cur.name = val
			}
		case "cluster":
			if cur.cluster == "" {
				cur.cluster = val
			}
		case "namespace":
			cur.namespace = val
		}
	}
	flush()

	if cfg.current == "" && len(cfg.names) > 0 {
		// kubeconfig 允许没有 current-context；界面上标出来比假装连上了好。
		cfg.current = ""
	}
	return cfg, nil
}

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' && s[len(s)-1] == '"' || s[0] == '\'' && s[len(s)-1] == '\'') {
		return s[1 : len(s)-1]
	}
	return s
}

// ---------------------------------------------------------------- 切换

// SwitchKube 改写 kubeconfig 的 current-context。
//
// 不用 kubectl：那会把"没装 kubectl 就用不了"变成硬依赖，
// 而这件事本质只是改一行文本。写入走临时文件 + rename，保留原权限。
func SwitchKube(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("上下文名不能为空")
	}

	path := KubeConfigPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读取 kubeconfig 失败：%w", err)
	}

	cfg, err := readKube(path)
	if err != nil {
		return err
	}
	found := false
	for _, n := range cfg.names {
		if n == name {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("kubeconfig 里没有名为 %q 的上下文", name)
	}

	lines := strings.Split(string(raw), "\n")
	replaced := false
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "current-context:") &&
			len(line)-len(strings.TrimLeft(line, " ")) == 0 {
			lines[i] = "current-context: " + name
			replaced = true
			break
		}
	}
	if !replaced {
		lines = append(lines, "current-context: "+name)
	}

	out := strings.Join(lines, "\n")

	perm := os.FileMode(0o600)
	if st, err := os.Stat(path); err == nil {
		perm = st.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".kubeconfig-*")
	if err != nil {
		return fmt.Errorf("写入 kubeconfig 失败：%w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(out); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// SwitchAWS 切换当前进程的 AWS_PROFILE。
//
// 环境变量只对本进程及其子进程生效，所以它影响的是**之后新开的终端**，
// 已经开着的 shell 还是旧 profile。这是无法绕过的：进程改不了别人的环境。
func SwitchAWS(profile string) error {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return errors.New("profile 不能为空")
	}
	return os.Setenv("AWS_PROFILE", profile)
}

// readAWSProfiles 列出 ~/.aws/config 里的 profile 名。
func readAWSProfiles() []string {
	raw, err := os.ReadFile(awsConfigPath())
	if err != nil {
		return nil
	}

	seen := map[string]bool{}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[") || !strings.HasSuffix(line, "]") {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(line, "["), "]")
		name = strings.TrimSpace(name)
		if strings.HasPrefix(name, "profile ") {
			name = strings.TrimSpace(strings.TrimPrefix(name, "profile "))
		} else if strings.HasPrefix(name, "sso-session ") {
			continue
		}
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}
