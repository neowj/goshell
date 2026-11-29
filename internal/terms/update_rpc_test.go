package terms

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"goshell/internal/updater"
)

func TestUpdateRPCDispatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"tag_name":"v9.9.9","html_url":"https://github.com/neowj/goshell/releases/tag/v9.9.9","published_at":"2026-11-30T00:00:00Z"}`))
	}))
	defer srv.Close()

	s := &Server{
		version: "0.14.2",
		updater: updater.New(srv.URL, ""),
	}

	// status 在没检查过时应返回稳定结构。
	got, rerr := s.dispatch(context.Background(), "update.status", nil)
	if rerr != nil {
		t.Fatalf("update.status 出错：%v", rerr)
	}
	if _, ok := got.(updater.Release); !ok {
		t.Fatalf("update.status 返回类型错误：%T", got)
	}

	// check 应真的走一次 HTTP 并识别新版本。
	got, rerr = s.dispatch(context.Background(), "update.check", nil)
	if rerr != nil {
		t.Fatalf("update.check 出错：%v", rerr)
	}
	rel, ok := got.(updater.Release)
	if !ok || !rel.Outdated || rel.Version != "9.9.9" {
		t.Fatalf("update.check 结果错误：%+v", rel)
	}

	// open 不接受任意 URL。
	raw, _ := json.Marshal(map[string]string{"url": "https://evil.com/x"})
	_, rerr = s.dispatch(context.Background(), "update.open", raw)
	if rerr == nil || rerr.Code != "unauthorized" {
		t.Fatalf("update.open 应拒绝外部 URL，得到 %+v", rerr)
	}
}
