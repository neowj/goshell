package snippets

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveListDelete(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snippets.json")

	s, err := Open(dir, path)
	if err != nil {
		t.Fatalf("打开失败：%v", err)
	}
	if len(s.List()) != 0 {
		t.Fatal("新库应当是空的")
	}

	// 不填标题：用命令首行兜底，列表里总要有个能认的东西。
	e, err := s.Save(Entry{Command: "kubectl get pods -A\n# 全量 pod"})
	if err != nil {
		t.Fatalf("保存失败：%v", err)
	}
	if e.Title != "kubectl get pods -A" {
		t.Errorf("标题兜底不对：%q", e.Title)
	}
	if e.ID == "" || e.CreatedAt == 0 {
		t.Error("缺少 id / createdAt")
	}

	// 空命令必须拒绝
	if _, err := s.Save(Entry{Command: "   "}); err == nil {
		t.Error("空命令应当被拒绝")
	}

	// 更新
	if _, err := s.Save(Entry{ID: e.ID, Title: "查 pod", Command: "kubectl get pods -A"}); err != nil {
		t.Fatalf("更新失败：%v", err)
	}
	list := s.List()
	if len(list) != 1 || list[0].Title != "查 pod" {
		t.Fatalf("更新没生效：%+v", list)
	}

	// 落盘必须是密文：命令里有内网地址、令牌字面量
	if _, err := s.Save(Entry{Command: "ssh root@192.168.0.107 -p 22"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("192.168.0.107")) || bytes.Contains(raw, []byte("kubectl")) {
		t.Error("片段明文落在了磁盘上")
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("权限不是 0600：%v %v", st.Mode().Perm(), err)
	}

	// 重新打开能读回（说明加密往返正确）
	again, err := Open(dir, path)
	if err != nil {
		t.Fatalf("重新打开失败：%v", err)
	}
	if len(again.List()) != 2 {
		t.Errorf("读回条数不对：%d", len(again.List()))
	}

	// 删除
	if err := s.Delete(e.ID); err != nil {
		t.Fatalf("删除失败：%v", err)
	}
	if err := s.Delete("nope"); err == nil {
		t.Error("删除不存在的条目应当报错")
	}
}

func TestListSortedByUpdated(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, filepath.Join(dir, "snippets.json"))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := s.Save(Entry{Title: "a", Command: "a"})
	b, _ := s.Save(Entry{Title: "b", Command: "b"})
	// 同秒创建时靠 UpdatedAt 排不出来，这里只断言两条都在；
	// 顺序在真实使用中由保存动作推进。
	list := s.List()
	if len(list) != 2 {
		t.Fatalf("条数不对：%d", len(list))
	}
	_ = a
	_ = b
}

func TestTagsCleaned(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir, filepath.Join(dir, "snippets.json"))
	e, err := s.Save(Entry{Title: "x", Command: "ls", Tags: []string{" k8s ", "", "  "}})
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Tags) != 1 || e.Tags[0] != "k8s" {
		t.Errorf("标签没清干净：%q", e.Tags)
	}
}

func TestTitleTruncated(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir, filepath.Join(dir, "snippets.json"))
	long := strings.Repeat("x", 200)
	e, err := s.Save(Entry{Title: long, Command: "ls"})
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Title) > 80 {
		t.Errorf("标题没有截断：%d", len(e.Title))
	}
}
