package files

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func write(t *testing.T, dir, name, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestReadSaveRoundTrip 覆盖编辑器最基本的闭环。
func TestReadSaveRoundTrip(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, "app.yaml", "a: 1\n", 0o644)

	svc := NewService()
	svc.AddRoot(dir) // 真实场景里由"打开目录"授权
	doc, err := svc.Read(p)
	if err != nil {
		t.Fatalf("读取失败：%v", err)
	}
	if doc.Lang != "yaml" {
		t.Errorf("lang 应为 yaml，实际 %s", doc.Lang)
	}
	if doc.Name != "app.yaml" || doc.Dir != dir {
		t.Errorf("名称/目录不对：%s %s", doc.Name, doc.Dir)
	}
	// 时间戳必须落在 JS 的 2^53 安全整数内，否则 JSON 传过去会被截断，
	// 前端每次保存都会误判成"文件已被外部修改"。
	if doc.ModTime >= 1<<53 {
		t.Errorf("ModTime 超出 JS 安全整数范围，会被截断：%d", doc.ModTime)
	}

	mod, _, err := svc.Save(p, "a: 2\n", doc.DocID, doc.ModTime, false)
	if err != nil {
		t.Fatalf("保存失败：%v", err)
	}
	if mod == 0 {
		t.Error("应返回新的修改时间")
	}

	again, err := svc.Read(p)
	if err != nil {
		t.Fatal(err)
	}
	if again.Content != "a: 2\n" {
		t.Errorf("内容没写进去：%q", again.Content)
	}
	// 权限必须保留：配置文件不能因为编辑器保存就变成更宽或更窄。
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o644 {
		t.Errorf("权限被改动：%v", st.Mode().Perm())
	}
}

// TestSaveRejectsUnopenedPath 是安全边界：没被打开过的路径一律不写。
func TestSaveRejectsUnopenedPath(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, "secret.txt", "x", 0o600)
	svc := NewService()
	if _, _, err := svc.Save(p, "evil", "", 0, true); err == nil {
		t.Fatal("未打开过的文件不该被写入")
	}
}

// TestSaveDetectsExternalChange 覆盖"另一个终端改过这个文件"的场景。
func TestSaveDetectsExternalChange(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, "conf", "old\n", 0o644)

	svc := NewService()
	svc.AddRoot(dir)
	doc, err := svc.Read(p)
	if err != nil {
		t.Fatal(err)
	}

	// 模拟外部修改：内容与 mtime 都变。
	if err := os.WriteFile(p, []byte("someone else\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, time.Now(), time.Now().Add(1e9)); err != nil {
		t.Fatal(err)
	}

	if _, _, err := svc.Save(p, "mine\n", doc.DocID, doc.ModTime, false); err != ErrConflict {
		t.Fatalf("应报冲突，实际 %v", err)
	}
	// force 才允许覆盖。
	if _, _, err := svc.Save(p, "mine\n", doc.DocID, doc.ModTime, true); err != nil {
		t.Fatalf("force 保存应成功：%v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != "mine\n" {
		t.Errorf("内容不对：%q", b)
	}
}

// TestReadRejectsBinary 与体量上限：这两类文件放进文本框只会变成垃圾。
func TestReadRejectsBinary(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, "bin.dat", "ab\x00cd", 0o644)

	svc := NewService()
	if _, err := svc.Read(p); err == nil {
		t.Fatal("含 NUL 的文件应被拒绝")
	}
}

func TestDetectLang(t *testing.T) {
	cases := map[string]string{
		"a.md": "markdown", "a.yml": "yaml", "a.yaml": "yaml", "a.json": "json",
		"nginx.conf": "ini", "a.toml": "toml", "run.sh": "shell", "x.unknown": "plain",
	}
	for name, want := range cases {
		if got := DetectLang("/tmp/" + name); got != want {
			t.Errorf("%s → %s，期望 %s", name, got, want)
		}
	}
}

func TestCreateEntry(t *testing.T) {
	dir := t.TempDir()
	svc := NewService()
	svc.AddRoot(dir)

	// 未授权目录必须拒绝：文件树只该在"打开过的目录"里动土。
	if _, err := svc.Create(t.TempDir(), "x.txt", false); err == nil {
		t.Error("未授权目录不该允许创建")
	}

	file, err := svc.Create(dir, "note.md", false)
	if err != nil {
		t.Fatalf("建文件失败：%v", err)
	}
	if file.Name != "note.md" || file.Lang != "markdown" || file.IsDir {
		t.Errorf("返回的条目不对：%+v", file)
	}
	if st, err := os.Stat(file.Path); err != nil || st.Size() != 0 {
		t.Errorf("文件没有真正创建：%v", err)
	}

	// 重名不许覆盖：那等于静默清空别人的文件。
	if _, err := svc.Create(dir, "note.md", false); err == nil {
		t.Error("重名应当报错")
	}
	// 带路径分隔符的名字是越权写法，必须拦住。
	if _, err := svc.Create(dir, "../escape.txt", false); err == nil {
		t.Error("带 ../ 的名字应当被拒绝")
	}

	sub, err := svc.Create(dir, "docs", true)
	if err != nil {
		t.Fatalf("建目录失败：%v", err)
	}
	if st, err := os.Stat(sub.Path); err != nil || !st.IsDir() {
		t.Errorf("目录没有真正创建：%v", err)
	}
}

// TestReadRequiresAuthorization 是这一轮最重要的安全边界：
// 没有它，file.read 就是一个"读任意路径"的接口，能直接读走 ~/.ssh/id_rsa。
func TestReadRequiresAuthorization(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, "id_rsa", "PRIVATE KEY", 0o600)

	svc := NewService()
	if _, err := svc.Read(p); err == nil {
		t.Fatal("未授权的路径不该被读取")
	}
	if _, err := svc.Preview(p); err == nil {
		t.Fatal("未授权的路径不该被预览")
	}

	// 打开目录（或通过文件面板选中）之后才允许
	svc.AddRoot(dir)
	if _, err := svc.Read(p); err != nil {
		t.Fatalf("授权后应当可读：%v", err)
	}
}

// TestSaveRejectsStaleDoc 覆盖"编辑器停在旧版本上还想保存"的情况。
func TestSaveRejectsStaleDoc(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, "conf", "v1\n", 0o644)

	svc := NewService()
	svc.AddRoot(dir)
	first, err := svc.Read(p)
	if err != nil {
		t.Fatal(err)
	}
	// 重新打开：代次更新，第一次的凭据作废
	if _, err := svc.Read(p); err != nil {
		t.Fatal(err)
	}

	if _, _, err := svc.Save(p, "v2\n", first.DocID, first.ModTime, true); err != ErrStale {
		t.Fatalf("旧代次应当被拒绝，实际 %v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != "v1\n" {
		t.Errorf("文件被旧内容覆盖了：%q", b)
	}
}
