package sftp

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestUploadDirectoryWithEmptyFile 复现"目录上传 100% 后提交失败"。
//
// 用户上传 ide-eval-resetter 源码目录：81 个文件全部传完、进度到 100%，
// 然后报「提交远端文件失败：file does not exist」。目录里必然存在 0 字节
// 文件（__init__.py、.gitkeep、空的 resources）。这类文件不会走
// transferChunk（长度 <= 0 直接返回），所以远端临时文件**从来没有被创建**，
// 提交阶段的 rename 自然找不到源文件。
func TestUploadDirectoryWithEmptyFile(t *testing.T) {
	port, stop := startTestSFTP(t)
	defer stop()

	m, dataDir := newTestManager(t, port)

	src := filepath.Join(dataDir, "tree")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "b.txt"), []byte("world"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 0 字节文件：这就是触发点。
	if err := os.WriteFile(filepath.Join(src, "sub", "empty.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// 目标目录本身必须存在（用户选中的是 /opt 这类已存在目录）。
	remote := filepath.Join(dataDir, "remote")
	if err := os.MkdirAll(remote, 0o755); err != nil {
		t.Fatal(err)
	}

	id, err := m.Start(KindUpload, testConn(port), src, remote, TaskOpts{
		ChunkSize: DefaultChunkSize, Workers: 2, Conflict: ConflictOverwrite, Verify: true,
	}, nil)
	if err != nil {
		t.Fatalf("发起上传失败：%v", err)
	}

	done := waitState(t, m, id, StateDone, 60*time.Second)
	if done.FilesTotal != 3 {
		t.Fatalf("应统计到 3 个文件，实际 %d", done.FilesTotal)
	}

	base := filepath.Join(remote, "tree")
	for _, rel := range []string{"a.txt", "sub/b.txt", "sub/empty.txt"} {
		p := filepath.Join(base, filepath.FromSlash(rel))
		st, err := os.Stat(p)
		if err != nil {
			t.Fatalf("文件没有落到远端：%s：%v", rel, err)
		}
		if rel == "sub/empty.txt" && st.Size() != 0 {
			t.Fatalf("空文件大小不对：%d", st.Size())
		}
	}
}
