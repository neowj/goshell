package updater

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.15.0", "0.14.2", 1},
		{"0.14.2", "0.15.0", -1},
		{"0.14.2", "0.14.2", 0},
		{"v0.15.0", "0.14.2", 1},
		{"0.15", "0.15.0", 0},
		{"1.0.0", "0.99.99", 1},
		{"0.14.2-rc1", "0.14.2", 0},
		{"", "0.1.0", -1},
	}
	for _, c := range cases {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestCheckNoRelease(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := New(srv.URL, "")
	r := c.Check(context.Background(), "0.14.2")
	if r.Error != "" {
		t.Errorf("404 不应报错，得到 %q", r.Error)
	}
	if r.Available || r.Outdated {
		t.Error("404 时不应标记有可用更新")
	}
}

func TestCheckNewVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"tag_name":"v0.15.0","name":"0.15.0","html_url":"https://example.com/release","body":"修复若干问题","published_at":"2026-11-30T00:00:00Z","draft":false,"prerelease":false}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "")
	r := c.Check(context.Background(), "0.14.2")
	if !r.Available || !r.Outdated {
		t.Errorf("应检测到更新：%+v", r)
	}
	if r.Version != "0.15.0" || r.URL != "https://example.com/release" {
		t.Errorf("版本或链接解析错误：%+v", r)
	}
	if r.Notes != "修复若干问题" {
		t.Errorf("更新说明错误：%q", r.Notes)
	}
}

func TestCheckSkipsPrerelease(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"tag_name":"v1.0.0-rc1","prerelease":true}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "")
	r := c.Check(context.Background(), "0.14.2")
	if r.Available {
		t.Error("预发布版本不应提示给用户")
	}
}

func TestCacheSurvivesNetworkFailure(t *testing.T) {
	releases := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		releases++
		if releases > 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"tag_name":"v0.15.0","html_url":"https://example.com/r","published_at":"2026-11-30T00:00:00Z"}`))
	}))
	defer srv.Close()

	cache := filepath.Join(t.TempDir(), "update.json")
	c := New(srv.URL, cache)
	first := c.Check(context.Background(), "0.14.2")
	if !first.Available {
		t.Fatal("第一次检查应成功")
	}

	second := New(srv.URL, cache)
	r := second.Check(context.Background(), "0.14.2")
	if !r.Available || r.Error == "" {
		t.Errorf("网络失败时应退回缓存并标注错误：%+v", r)
	}
}
