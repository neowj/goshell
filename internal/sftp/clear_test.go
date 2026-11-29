package sftp

import "testing"

// TestClearFinishedKeepsUnfinished 锁定"清理列表"的边界：
// 只清结束态（done/canceled/error），暂停、排队、运行中的任务必须留着。
//
// 删掉暂停中的任务等于把断点数据丢了——用户下次"继续"会从头传一遍。
func TestClearFinishedKeepsUnfinished(t *testing.T) {
	m, _ := newTestManager(t, 0)

	add := func(id, state string) {
		t := &Task{p: taskPersist{ID: id, Kind: KindUpload, State: state, ChunkSize: DefaultChunkSize}}
		m.mu.Lock()
		m.tasks[id] = t
		m.order = append(m.order, id)
		m.mu.Unlock()
	}
	add("t1", StateDone)
	add("t2", StateError)
	add("t3", StateCanceled)
	add("t4", StatePaused)
	add("t5", StateQueued)
	add("t6", StateRunning)

	if got := len(m.List()); got != 6 {
		t.Fatalf("准备阶段应有 6 条，实际 %d", got)
	}

	removed := m.ClearFinished()
	if removed != 3 {
		t.Fatalf("应清掉 3 条结束态任务，实际 %d", removed)
	}

	left := map[string]bool{}
	for _, s := range m.List() {
		left[s.ID] = true
	}
	for _, id := range []string{"t4", "t5", "t6"} {
		if !left[id] {
			t.Fatalf("未结束的任务 %s 被误删（断点数据会丢）", id)
		}
	}
	for _, id := range []string{"t1", "t2", "t3"} {
		if left[id] {
			t.Fatalf("结束态任务 %s 没被清掉", id)
		}
	}

	// 再清一次应该什么都不做（幂等）。
	if n := m.ClearFinished(); n != 0 {
		t.Fatalf("没有结束态任务时不该再删，实际 %d", n)
	}
}
