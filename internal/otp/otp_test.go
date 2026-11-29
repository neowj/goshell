package otp

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// RFC 6238 附录 B 的测试向量（密钥是 ASCII "12345678901234567890"，
// 对应 Base32 的 GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ）。
const rfcSecret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"

func TestCodeMatchesRFC6238(t *testing.T) {
	cases := []struct {
		unix int64
		want string // 8 位
	}{
		{59, "94287082"},
		{1111111109, "07081804"},
		{1111111111, "14050471"},
		{1234567890, "89005924"},
		{2000000000, "69279037"},
	}
	for _, c := range cases {
		e := Entry{Secret: rfcSecret, Digits: 8, Period: 30, Algorithm: "SHA1"}
		got, remaining, err := Code(e, time.Unix(c.unix, 0))
		if err != nil {
			t.Fatalf("T=%d 计算失败：%v", c.unix, err)
		}
		if got != c.want {
			t.Errorf("T=%d 得到 %s，期望 %s", c.unix, got, c.want)
		}
		if remaining < 1 || remaining > 30 {
			t.Errorf("T=%d 剩余秒数越界：%d", c.unix, remaining)
		}
	}
}

func TestCodeSixDigits(t *testing.T) {
	// Google Authenticator 默认 6 位：取 8 位结果的后 6 位
	e := Entry{Secret: rfcSecret, Digits: 6, Period: 30}
	got, _, err := Code(e, time.Unix(59, 0))
	if err != nil {
		t.Fatal(err)
	}
	if got != "287082" {
		t.Errorf("6 位验证码不对：%s", got)
	}
}

func TestCodeSHA256(t *testing.T) {
	// RFC 6238 的 SHA256 向量：同一密钥的 ASCII 形式，密钥长度 32 字节
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQGEZA"
	e := Entry{Secret: secret, Digits: 8, Period: 30, Algorithm: "SHA256"}
	got, _, err := Code(e, time.Unix(59, 0))
	if err != nil {
		t.Fatal(err)
	}
	if got != "46119246" {
		t.Errorf("SHA256 验证码不对：%s", got)
	}
}

func TestNormalizeSecret(t *testing.T) {
	cases := map[string]string{
		"jbsw y3dp ehpk 3pxp": "JBSWY3DPEHPK3PXP",
		"JBSW-Y3DP-EHPK-3PXP": "JBSWY3DPEHPK3PXP",
		"jbswy3dpehpk3pxp===": "JBSWY3DPEHPK3PXP",
	}
	for in, want := range cases {
		got, err := NormalizeSecret(in)
		if err != nil {
			t.Fatalf("%q 清洗失败：%v", in, err)
		}
		if got != want {
			t.Errorf("%q → %q，期望 %q", in, got, want)
		}
	}
	if _, err := NormalizeSecret("不是 base32!"); err == nil {
		t.Error("非法密钥应当报错")
	}
}

func TestParseURI(t *testing.T) {
	e, err := ParseURI("otpauth://totp/GitHub:me%40example.com?secret=JBSWY3DPEHPK3PXP&issuer=GitHub&digits=6&period=30")
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if e.Issuer != "GitHub" || e.Account != "me@example.com" {
		t.Errorf("名称/账号不对：%q / %q", e.Issuer, e.Account)
	}
	if e.Secret != "JBSWY3DPEHPK3PXP" || e.Digits != 6 || e.Period != 30 {
		t.Errorf("参数不对：%+v", e)
	}

	if _, err := ParseURI("otpauth://hotp/x?secret=JBSWY3DPEHPK3PXP"); err == nil {
		t.Error("HOTP 应当被拒绝")
	}
	if _, err := ParseURI("https://example.com"); err == nil {
		t.Error("非 otpauth 链接应当被拒绝")
	}
}

func TestStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "otp.json")

	s, err := Open(dir, path)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Items(time.Now())) != 0 {
		t.Error("新库应当是空的")
	}

	item, err := s.Add(Entry{Issuer: "GitHub", Account: "me"}, "otpauth://totp/GitHub:me?secret=JBSWY3DPEHPK3PXP")
	if err != nil {
		t.Fatalf("新增失败：%v", err)
	}
	if item.Code == "" || len(item.Code) != 6 {
		t.Errorf("没算出验证码：%+v", item)
	}

	// 落盘权限必须是 0600：密钥泄露比丢配置严重得多。
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("文件没有落盘：%v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("权限是 %o，期望 600", perm)
	}

	// 重新打开仍然读得到
	again, err := Open(dir, path)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.List()) != 1 {
		t.Errorf("重新打开后条目数不对：%d", len(again.List()))
	}

	if err := again.Delete(item.ID); err != nil {
		t.Fatalf("删除失败：%v", err)
	}
	if len(again.List()) != 0 {
		t.Error("删除后仍有条目")
	}
	if err := again.Delete("不存在"); err == nil {
		t.Error("删除不存在的条目应当报错")
	}
}

func TestStoreRejectsBadInput(t *testing.T) {
	d := t.TempDir()
	s, err := Open(d, filepath.Join(d, "otp.json"))
	if err != nil {
		t.Fatal(err)
	}
	// 注意 "bad-secret" 去掉短横线后是合法 Base32，用它测不出问题；
	// 这里用真正越界的字符。
	if _, err := s.Add(Entry{}, "otpauth://totp/x?secret=11@@@"); err == nil {
		t.Error("非法密钥应当被拒绝")
	}
	if _, err := s.Add(Entry{Secret: "JBSWY3DPEHPK3PXP"}, ""); err == nil {
		t.Error("没有名称/账号应当被拒绝")
	}
}
