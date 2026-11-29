package sshx

import (
	"strings"
	"testing"
	"time"
)

// TestIsPrivateAddress 决定"要不要按 5 秒快速失败"，判错会把公网主机
// 误杀或让内网主机继续干等 15 秒。
func TestIsPrivateAddress(t *testing.T) {
	private := []string{"192.168.0.107", "10.12.10.216", "172.16.200.210", "127.0.0.1", "169.254.1.1"}
	public := []string{"8.8.8.8", "203.0.113.10", "example.com", "ssh.example.com"}

	for _, host := range private {
		if !isPrivateAddress(host) {
			t.Errorf("%s 应判定为内网地址", host)
		}
	}
	for _, host := range public {
		if isPrivateAddress(host) {
			t.Errorf("%s 不该判定为内网地址", host)
		}
	}
}

// TestDialTimeoutForPrivateHost 锁定"内网地址 5 秒、公网 15 秒"这条策略。
func TestDialTimeoutForPrivateHost(t *testing.T) {
	cases := []struct {
		host string
		want time.Duration
	}{
		{"192.168.0.107", privateDialTimeout},
		{"10.12.10.216", privateDialTimeout},
		{"203.0.113.10", 15 * time.Second},
		{"example.com", 15 * time.Second},
	}
	for _, c := range cases {
		got := dialTimeoutFor(c.host, 15*time.Second)
		if got != c.want {
			t.Errorf("dialTimeoutFor(%s) = %s，期望 %s", c.host, got, c.want)
		}
	}
}

// TestPrivateHostTimeoutMessage 是这次需求的回归点：
// 换了网段后连内网主机，报错必须点出"网段不对"，而不是笼统的"超时"。
func TestPrivateHostTimeoutMessage(t *testing.T) {
	cfg := Config{Host: "192.168.0.107", Port: 22, User: "root"}
	err := friendlyDialError(cfg, "192.168.0.107:22", timeoutErr{})
	if err == nil {
		t.Fatal("应返回错误")
	}
	msg := err.Error()
	for _, want := range []string{"内网地址", "同一网段", "VPN"} {
		if !strings.Contains(msg, want) {
			t.Errorf("错误信息缺少 %q：%s", want, msg)
		}
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }
