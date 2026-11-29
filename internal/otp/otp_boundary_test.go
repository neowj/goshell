package otp

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestAddRollsBackWhenSaveFails 锁定内存与磁盘的一致性：
// 落盘失败时，Add 不能把条目留在内存里——否则 otp.list 会一直显示
// 这条没写进磁盘的条目，重启后凭空消失。
func TestAddRollsBackWhenSaveFails(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, filepath.Join(dir, "otp.json"))
	if err != nil {
		t.Fatal(err)
	}

	// 让 saveLocked 必败：把数据目录整个变成只读。
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	_, err = s.Add(Entry{
		Secret:    "JBSWY3DPEHPK3PXP",
		Issuer:    "回滚测试",
		Algorithm: "SHA1",
	}, "")
	if err == nil {
		t.Fatal("只读目录下保存应当失败")
	}
	if n := len(s.List()); n != 0 {
		t.Fatalf("保存失败后内存里残留 %d 条——otp.list 会显示未落盘的条目", n)
	}
}

// TestCodeClampsCorruptDigits 锁定从磁盘读回的异常 digits 不能产生垃圾码。
func TestCodeClampsCorruptDigits(t *testing.T) {
	e := Entry{
		ID:        "x",
		Secret:    "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ",
		Algorithm: "SHA1",
		Period:    30,
		Digits:    15, // 手改的坏数据：15 位会让 uint32 回绕
	}
	code, _, err := Code(e, time.Unix(59, 0))
	if err != nil {
		t.Fatalf("坏 digits 不该算不出码：%v", err)
	}
	if len(code) != 8 {
		t.Fatalf("钳制后应为 8 位（合法上限），得到 %d 位：%s", len(code), code)
	}
}
