package clictx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const kubeSample = `apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: AAA
    server: https://10.0.0.1:6443
  name: prod-shanghai
- cluster:
    server: https://10.0.0.2:6443
  name: dev-local
contexts:
- context:
    cluster: prod-shanghai
    namespace: payments
    user: admin
  name: prod-cn
- context:
    cluster: dev-local
    user: dev
  name: dev
current-context: dev
kind: Config
`

func writeKube(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	if err := os.WriteFile(path, []byte(kubeSample), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadKube(t *testing.T) {
	path := writeKube(t)
	t.Setenv("KUBECONFIG", path)
	t.Setenv("AWS_PROFILE", "prod-ops")
	t.Setenv("AWS_REGION", "cn-northwest-1")
	t.Setenv("HOME", t.TempDir()) // 避开真实 ~/.aws/config

	snap := Read()
	if snap.KubeContext != "dev" {
		t.Errorf("当前上下文不对：%q", snap.KubeContext)
	}
	if snap.KubeCluster != "dev-local" {
		t.Errorf("集群不对：%q", snap.KubeCluster)
	}
	if len(snap.KubeContexts) != 2 || snap.KubeContexts[0] != "prod-cn" {
		t.Errorf("上下文列表不对：%v", snap.KubeContexts)
	}
	if snap.AWSProfile != "prod-ops" || snap.AWSRegion != "cn-northwest-1" {
		t.Errorf("AWS 信息不对：%q %q", snap.AWSProfile, snap.AWSRegion)
	}
	// 当前是 dev，但 AWS profile 是生产：仍然要红。
	if !snap.AWSProd || snap.KubeProd {
		t.Errorf("生产判定不对：kube=%v aws=%v reasons=%v", snap.KubeProd, snap.AWSProd, snap.ProdReasons)
	}
	if len(snap.ProdReasons) == 0 {
		t.Error("缺少判定依据")
	}
}

func TestKubeProdDetection(t *testing.T) {
	path := writeKube(t)
	t.Setenv("KUBECONFIG", path)
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("HOME", t.TempDir())

	if err := SwitchKube("prod-cn"); err != nil {
		t.Fatalf("切换失败：%v", err)
	}

	snap := Read()
	if snap.KubeContext != "prod-cn" || snap.KubeCluster != "prod-shanghai" {
		t.Fatalf("切换后读回不对：%+v", snap)
	}
	if snap.KubeNamespace != "payments" {
		t.Errorf("namespace 没读到：%q", snap.KubeNamespace)
	}
	if !snap.KubeProd {
		t.Error("prod-cn 应当被判定为生产")
	}

	// 文件必须真的被改写、权限保留
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "current-context: prod-cn") {
		t.Error("current-context 没有写进文件")
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("权限被改坏：%o", st.Mode().Perm())
	}
}

func TestSwitchUnknownContext(t *testing.T) {
	path := writeKube(t)
	t.Setenv("KUBECONFIG", path)

	if err := SwitchKube("no-such"); err == nil {
		t.Error("不存在的上下文应当报错")
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "current-context: dev") {
		t.Error("失败时不该改动文件")
	}
}

func TestMissingKubeConfig(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nope"))
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_PROFILE", "")

	snap := Read()
	if snap.KubeError == "" {
		t.Error("找不到 kubeconfig 时应当给出说明")
	}
	if snap.KubeContext != "" {
		t.Errorf("不该凭空有上下文：%q", snap.KubeContext)
	}
	if snap.AWSProfile != "default" {
		t.Errorf("没有 AWS_PROFILE 时应回落到 default，实际 %q", snap.AWSProfile)
	}
}

func TestAWSProfilesListed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AWS_PROFILE", "dev")
	t.Setenv("KUBECONFIG", filepath.Join(home, "nope"))

	if err := os.MkdirAll(filepath.Join(home, ".aws"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "[default]\nregion = cn-north-1\n\n[profile prod-ops]\nregion = cn-northwest-1\n\n[sso-session corp]\n"
	if err := os.WriteFile(filepath.Join(home, ".aws", "config"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	snap := Read()
	got := strings.Join(snap.AWSProfiles, ",")
	if got != "default,prod-ops" {
		t.Errorf("profile 列表不对：%q", got)
	}
	if snap.AWSProd {
		t.Error("当前 profile 是 dev，不该判定为生产")
	}
}

func TestSwitchAWS(t *testing.T) {
	t.Setenv("AWS_PROFILE", "dev")
	if err := SwitchAWS("prod-ops"); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("AWS_PROFILE") != "prod-ops" {
		t.Error("AWS_PROFILE 没有切换")
	}
	if err := SwitchAWS("  "); err == nil {
		t.Error("空 profile 应当被拒绝")
	}
}

func TestProdReasonWords(t *testing.T) {
	cases := map[string]bool{
		"prod-cn":        true,
		"my-prd-cluster": true,
		"生产集群":           true,
		"dev":            false,
		"staging":        false,
		"products":       true, // 名字里含 prod 就按生产处理：宁可多报
	}
	for name, want := range cases {
		if got := prodReason("x", name) != ""; got != want {
			t.Errorf("%q 判定 %v，期望 %v", name, got, want)
		}
	}
}
