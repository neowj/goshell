package terms

import (
	"bytes"
	"testing"
	"time"
)

// TestStreamCloseOrphansSessions 覆盖"通道抖动不该杀掉终端"。
//
// 以前流一断就把会话全关掉：机器从睡眠里醒来、WebView 被系统回收重建，
// 正在跑的编译/日志全部消失，用户只能重新连一遍。现在的约定是——
// 流断开只挂起，等新流认领；认领不回来才在宽限期结束时收掉。
func TestStreamCloseOrphansSessions(t *testing.T) {
	old := orphanGrace
	orphanGrace = 400 * time.Millisecond
	defer func() { orphanGrace = old }()

	srv := newTestServer(t)
	defer srv.Shutdown()

	conn := newFakeConn()
	go srv.serve(conn)

	conn.push(t, map[string]any{
		"id": 1, "method": "term.open",
		"params": map[string]any{"kind": "local", "shell": "/bin/sh", "cols": 80, "rows": 24},
	})
	resp := conn.waitResponse(t, 1, 5*time.Second)
	if resp.Error != nil {
		t.Fatalf("打开本地会话失败：%s", resp.Error.Message)
	}
	sid, _ := resp.Result.(map[string]any)["sessionId"].(string)

	// 模拟通道断开（睡眠唤醒 / WebView 重建）。
	conn.close()

	// 挂起状态：会话还在，但标记为 orphaned。
	deadline := time.Now().Add(2 * time.Second)
	for {
		list := srv.listSessions()
		if len(list) == 1 && list[0]["sessionId"] == sid {
			if orphaned, _ := list[0]["orphaned"].(bool); orphaned {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("流断开后会话应挂起而不是消失，当前列表：%v", srv.listSessions())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 新流接上来，认领这条会话。
	conn2 := newFakeConn()
	defer conn2.close()
	go srv.serve(conn2)
	conn2.push(t, map[string]any{"id": 2, "method": "term.resume", "params": map[string]any{"sessionId": sid}})
	if r := conn2.waitResponse(t, 2, 5*time.Second); r.Error != nil {
		t.Fatalf("认领会话失败：%s", r.Error.Message)
	}

	// 认领之后输入输出必须继续可用——这才是"恢复后能正常执行命令"。
	srv.sendInput(sid, []byte("still-alive\n"))
	var got bytes.Buffer
	wait := time.After(5 * time.Second)
	for !bytes.Contains(got.Bytes(), []byte("still-alive")) {
		select {
		case frame := <-conn2.out:
			if kind, _, payload, ok := decodeFrame(frame); ok && kind == KindData {
				got.Write(payload)
			}
		case <-wait:
			t.Fatalf("认领后输入没有回显，收到：%q", got.String())
		}
	}

	// 宽限期过了也不该被收掉：它已经重新有观众了。
	time.Sleep(600 * time.Millisecond)
	if n := len(srv.listSessions()); n != 1 {
		t.Fatalf("已认领的会话被误收掉，剩余 %d", n)
	}
}

// TestOrphanReapedWhenNobodyClaims 确认另一半：没人认领就要在宽限期后关掉，
// 否则一条连接上的会话会越积越多，最终撞上服务端 MaxSessions，
// 表现为"再次登录服务器时登录失败"。
func TestOrphanReapedWhenNobodyClaims(t *testing.T) {
	old := orphanGrace
	orphanGrace = 150 * time.Millisecond
	defer func() { orphanGrace = old }()

	srv := newTestServer(t)
	defer srv.Shutdown()

	conn := newFakeConn()
	go srv.serve(conn)

	conn.push(t, map[string]any{
		"id": 1, "method": "term.open",
		"params": map[string]any{"kind": "local", "shell": "/bin/sh", "cols": 80, "rows": 24},
	})
	if resp := conn.waitResponse(t, 1, 5*time.Second); resp.Error != nil {
		t.Fatalf("打开本地会话失败：%s", resp.Error.Message)
	}

	conn.close()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(srv.listSessions()) == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("宽限期过后没有人认领的会话应被收掉，仍有 %d 个残留", len(srv.listSessions()))
}

// TestInputQueueDeliversInOrder 覆盖"输入改成队列后仍按序送达"。
//
// 输入移出读循环是为了不让 Ctrl-S/大粘贴堵死整条流，但顺序必须保住：
// 一个字节都不能乱，否则命令行编辑会花。
func TestInputQueueDeliversInOrder(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Shutdown()

	conn := newFakeConn()
	go srv.serve(conn)

	// /bin/cat 原样回显 stdin，正好用来看输入有没有按顺序到达。
	conn.push(t, map[string]any{
		"id": 1, "method": "term.open",
		"params": map[string]any{"kind": "local", "shell": "/bin/cat", "cols": 80, "rows": 24},
	})
	resp := conn.waitResponse(t, 1, 5*time.Second)
	if resp.Error != nil {
		t.Fatalf("打开会话失败：%s", resp.Error.Message)
	}
	sid, _ := resp.Result.(map[string]any)["sessionId"].(string)
	if sid == "" {
		t.Fatal("没拿到 sessionId")
	}

	// 分两帧入队：既验证队列能按序送达，也顺带确认换行后 cat 才吐数据。
	const want = "seq-0123456789"
	srv.sendInput(sid, []byte(want))
	srv.sendInput(sid, []byte("\n"))

	var got bytes.Buffer
	deadline := time.After(5 * time.Second)
	for !bytes.Contains(got.Bytes(), []byte(want)) {
		select {
		case frame := <-conn.out:
			kind, _, payload, ok := decodeFrame(frame)
			if ok && kind == KindData {
				got.Write(payload)
			}
		case <-deadline:
			t.Fatalf("5 秒内没读回输入，已收到：%q", got.String())
		}
	}
}
