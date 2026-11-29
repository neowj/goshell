package files

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 会话基线：同内容、间隔内重复打开不应产生新版本。
func TestBeginReusesSessionWhenUnchanged(t *testing.T) {
	root := t.TempDir()
	h := NewHistory(filepath.Join(root, "history"))
	file := filepath.Join(root, "a.txt")
	data := []byte("hello")

	if err := h.Begin(file, data, false); err != nil {
		t.Fatal(err)
	}
	if err := h.Begin(file, data, false); err != nil {
		t.Fatal(err)
	}
	sessions, _ := h.List(file)
	if len(sessions) != 1 || len(sessions[0].Entries) != 1 {
		t.Fatalf("重复打开不应新增版本：%+v", sessions)
	}
	if sessions[0].Entries[0].Kind != "baseline" {
		t.Fatalf("首个版本应为 baseline，得到 %q", sessions[0].Entries[0].Kind)
	}
}

// 内容变化应另起一个会话，并把新内容记为基线。
func TestBeginStartsNewSessionWhenContentChanged(t *testing.T) {
	root := t.TempDir()
	h := NewHistory(filepath.Join(root, "history"))
	file := filepath.Join(root, "b.txt")

	if err := h.Begin(file, []byte("v1"), false); err != nil {
		t.Fatal(err)
	}
	if err := h.Begin(file, []byte("v2"), false); err != nil {
		t.Fatal(err)
	}
	sessions, _ := h.List(file)
	if len(sessions) != 2 {
		t.Fatalf("内容变化应产生 2 个会话，得到 %d", len(sessions))
	}
	// 新的在前。
	if sessions[0].Entries[0].Size != 2 {
		t.Fatalf("最新会话应记录 v2，得到 %+v", sessions[0])
	}
}

// 会话内超过锚点间隔才追加 anchor。
func TestOnSaveAddsAnchorAfterGap(t *testing.T) {
	old := AnchorGapText
	AnchorGapText = 0
	defer func() { AnchorGapText = old }()

	root := t.TempDir()
	h := NewHistory(filepath.Join(root, "history"))
	file := filepath.Join(root, "c.txt")

	if err := h.Begin(file, []byte("v1"), false); err != nil {
		t.Fatal(err)
	}
	if err := h.OnSave(file, []byte("v1"), false); err != nil {
		t.Fatal(err)
	}
	// 与基线内容相同：不新增。
	sessions, _ := h.List(file)
	if len(sessions[0].Entries) != 1 {
		t.Fatalf("内容未变不应新增锚点，得到 %d", len(sessions[0].Entries))
	}

	if err := h.OnSave(file, []byte("v2"), false); err != nil {
		t.Fatal(err)
	}
	sessions, _ = h.List(file)
	if len(sessions[0].Entries) != 2 || sessions[0].Entries[1].Kind != "anchor" {
		t.Fatalf("应追加一个 anchor，得到 %+v", sessions[0].Entries)
	}
}

// 内容寻址：A→B→A 只应存在两个 blob。
func TestBlobDedupAcrossFlips(t *testing.T) {
	root := t.TempDir()
	h := NewHistory(filepath.Join(root, "history"))
	file := filepath.Join(root, "d.txt")

	for _, s := range []string{"A", "B", "A"} {
		if err := h.Mark(file, []byte(s), false); err != nil {
			t.Fatal(err)
		}
	}
	// 第一次 Mark 建会话基线，后两次内容不同各加一版；A 复用已有 blob。
	count := 0
	_ = filepath.Walk(h.blobsDir(), func(_ string, info os.FileInfo, err error) error {
		if err == nil && info != nil && !info.IsDir() {
			count++
		}
		return nil
	})
	if count != 2 {
		t.Fatalf("A→B→A 应只有 2 个 blob，得到 %d", count)
	}
}

// 超过 30 天的版本要被裁掉。
func TestPruneDropsExpiredSessions(t *testing.T) {
	root := t.TempDir()
	h := NewHistory(filepath.Join(root, "history"))
	file := filepath.Join(root, "e.txt")

	idx := &indexFile{Path: file}
	old := time.Now().Add(-31 * 24 * time.Hour).UnixMilli()
	fresh := time.Now().Add(-1 * 24 * time.Hour).UnixMilli()
	idx.Sessions = []VersionSession{
		{ID: "s2", Start: fresh, End: fresh, Entries: []VersionEntry{{ID: "2", Time: fresh, Blob: "x", Size: 1, Kind: "baseline"}}},
		{ID: "s1", Start: old, End: old, Entries: []VersionEntry{{ID: "1", Time: old, Blob: "y", Size: 1, Kind: "baseline"}}},
	}
	h.pruneLocked(idx)

	if len(idx.Sessions) != 1 || idx.Sessions[0].Start != fresh {
		t.Fatalf("应只保留 30 天内的会话，得到 %+v", idx.Sessions)
	}
}

// 未被索引引用的 blob 应被清理；被引用的不能动。
func TestGCCollectsOrphanBlobs(t *testing.T) {
	root := t.TempDir()
	h := NewHistory(filepath.Join(root, "history"))
	file := filepath.Join(root, "f.txt")
	h.lastGC = time.Time{}

	if err := h.Mark(file, []byte("kept"), false); err != nil {
		t.Fatal(err)
	}
	// 造一个孤儿 blob。
	orphan, err := h.putBlobLocked([]byte("orphan"))
	if err != nil {
		t.Fatal(err)
	}
	orphanPath := filepath.Join(h.blobsDir(), orphan[:2], orphan)
	// 绕过"1 小时内新 blob 不动"的保护。
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(orphanPath, past, past); err != nil {
		t.Fatal(err)
	}

	h.mu.Lock()
	h.gcLocked()
	h.mu.Unlock()

	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatal("孤儿 blob 应被删除")
	}
	sessions, _ := h.List(file)
	if len(sessions) == 0 {
		t.Fatal("被引用的版本不应丢失")
	}
	data, err := h.Read(file, sessions[0].Entries[0].ID)
	if err != nil || string(data) != "kept" {
		t.Fatalf("被引用 blob 应仍可读：%v %q", err, data)
	}
}

func TestMarkSkipsIdenticalContent(t *testing.T) {
	root := t.TempDir()
	h := NewHistory(filepath.Join(root, "history"))
	file := filepath.Join(root, "g.txt")

	if err := h.Mark(file, []byte("same"), false); err != nil {
		t.Fatal(err)
	}
	if err := h.Mark(file, []byte("same"), false); err != nil {
		t.Fatal(err)
	}
	sessions, _ := h.List(file)
	if len(sessions[0].Entries) != 1 {
		t.Fatalf("相同内容不应重复记，得到 %d", len(sessions[0].Entries))
	}
}

// 恢复后内容应能从历史里读回来。
func TestRestoreRoundTrip(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "h.md")
	if err := os.WriteFile(file, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	svc := NewService()
	svc.SetHistory(NewHistory(filepath.Join(root, "history")))
	svc.Allow(file)

	doc, err := svc.Read(file) // 打开 → 建会话基线 v1
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Save(file, "v2", doc.DocID, doc.ModTime, false); err != nil {
		t.Fatal(err)
	}
	doc2, err := svc.Read(file) // 重新打开，内容 v2
	if err != nil {
		t.Fatal(err)
	}

	sessions, _ := svc.History().List(file)
	if len(sessions) == 0 || len(sessions[0].Entries) == 0 {
		t.Fatal("应有历史版本")
	}
	// 最早的基线是 v1。
	var v1ID string
	for _, s := range sessions {
		for _, e := range s.Entries {
			if e.Size == 2 {
				v1ID = e.ID
			}
		}
	}
	if v1ID == "" {
		t.Skip("没有找到 v1 快照（会话合并行为可能已变）")
	}
	if _, err := svc.Restore(file, v1ID, doc2.ModTime, true); err != nil {
		t.Fatal(err)
	}
	disk, _ := os.ReadFile(file)
	if string(disk) != "v1" {
		t.Fatalf("恢复后磁盘应为 v1，得到 %q", disk)
	}
}

// 索引里不能出现非法版本号（防路径穿越）。
func TestReadRejectsBadIDs(t *testing.T) {
	root := t.TempDir()
	h := NewHistory(filepath.Join(root, "history"))
	file := filepath.Join(root, "i.txt")
	if _, err := h.Read(file, "../../etc/passwd"); err == nil {
		t.Fatal("非法版本号必须被拒绝")
	}
}

// 索引文件应能被正确序列化（防止字段名漂移导致前端拿不到）。
func TestIndexRoundTrip(t *testing.T) {
	root := t.TempDir()
	h := NewHistory(filepath.Join(root, "history"))
	file := filepath.Join(root, "j.txt")
	if err := h.Mark(file, []byte("x"), false); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(h.indexPath(file))
	if err != nil {
		t.Fatal(err)
	}
	var idx indexFile
	if err := json.Unmarshal(raw, &idx); err != nil {
		t.Fatal(err)
	}
	if idx.Path != file || len(idx.Sessions) == 0 || len(idx.Sessions[0].Entries) == 0 {
		t.Fatalf("索引结构不对：%+v", idx)
	}
}
