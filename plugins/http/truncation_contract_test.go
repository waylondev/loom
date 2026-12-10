package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	loomtest "github.com/waylondev/loom/sdk/testing"
	"github.com/waylondev/loom/sdk/types"
)

// ADR-090 的插件侧契约：截断必须自述、0 表示不截断、Set-Cookie 不许被合并掉。

func newSrv(t *testing.T, fn http.HandlerFunc) *loomtest.Host {
	t.Helper()
	srv := httptest.NewServer(fn)
	t.Cleanup(srv.Close)
	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	if err := h.Connect(context.Background(), "t", types.ConnConfig{Params: map[string]string{"base_url": srv.URL}}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	return h
}

// TestMaxBytesZeroMeansUnlimited：`max_bytes=0` 必须拿到完整 body。旧语义直接
// 报参数错误，agent 想下载资产、校验摘要时没有任何办法说「别截断」。
func TestMaxBytesZeroMeansUnlimited(t *testing.T) {
	const n = 3000
	h := newSrv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(n))
		_, _ = w.Write([]byte(strings.Repeat("a", n)))
	})
	res, err := h.Invoke(context.Background(), "t", "http.get", map[string]any{"path": "/big", "max_bytes": 0})
	if err != nil {
		t.Fatalf("max_bytes=0 必须表示不截断而不是参数错误: %v", err)
	}
	m := res.(map[string]any)
	if m["truncated"] != false || m["size"] != n || len(m["body"].(string)) != n {
		t.Fatalf("truncated=%v size=%v bodylen=%d", m["truncated"], m["size"], len(m["body"].(string)))
	}
	if m["bytes_total"] != n {
		t.Fatalf("bytes_total=%v want %d", m["bytes_total"], n)
	}
	if _, ok := m["warnings"]; ok {
		t.Fatalf("未截断不应带 warnings: %v", m["warnings"])
	}
}

// TestTruncationSelfReports：截断时 result 必须带 warnings + bytes_total，
// 否则 agent 会把半截 JSON 当完整数据（真机 R4 给出错答案的根因）。
func TestTruncationSelfReports(t *testing.T) {
	const n = 5000
	h := newSrv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(n))
		_, _ = w.Write([]byte(strings.Repeat("a", n)))
	})
	res, err := h.Invoke(context.Background(), "t", "http.get", map[string]any{"path": "/big", "max_bytes": 100})
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["truncated"] != true || m["size"] != 100 {
		t.Fatalf("truncated=%v size=%v", m["truncated"], m["size"])
	}
	if got := m["bytes_total"]; got != n {
		t.Fatalf("bytes_total=%v want %d（agent 需要知道原文多大）", got, n)
	}
	ws, ok := m["warnings"].([]string)
	if !ok || len(ws) == 0 {
		t.Fatalf("截断必须带 warnings，实际 %v", m["warnings"])
	}
	if !strings.Contains(ws[0], "100") || !strings.Contains(ws[0], "5000") || !strings.Contains(ws[0], "--max-bytes") {
		t.Fatalf("warnings 应说明截断与原文大小: %q", ws[0])
	}
}

// TestTruncationWithoutContentLength：chunked（对端不给长度）时 bytes_total 必须
// 诚实报 -1，并且 warnings 仍然存在——「不知道多大」不等于「不用告诉 agent」。
func TestTruncationWithoutContentLength(t *testing.T) {
	h := newSrv(t, func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush() // 触发 chunked
		_, _ = w.Write([]byte(strings.Repeat("a", 5000)))
	})
	res, err := h.Invoke(context.Background(), "t", "http.get", map[string]any{"path": "/chunked", "max_bytes": 100})
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["bytes_total"] != -1 {
		t.Fatalf("无 Content-Length 时 bytes_total 应为 -1，实际 %v", m["bytes_total"])
	}
	if ws, _ := m["warnings"].([]string); len(ws) == 0 {
		t.Fatalf("chunked 截断也必须带 warnings")
	}
}

// TestSetCookieNotMerged：两条 Set-Cookie 不能合并成一条（值里的逗号无法再拆，
// 「登录 → 带 cookie 再调」的 agent 会直接漏 cookie）。
func TestSetCookieNotMerged(t *testing.T) {
	h := newSrv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Set-Cookie", "sid=abc; Path=/")
		w.Header().Add("Set-Cookie", "tmp=xyz; Expires=Wed, 21 Oct 2026 07:28:00 GMT")
		w.WriteHeader(204)
	})
	res, err := h.Invoke(context.Background(), "t", "http.get", map[string]any{"path": "/login"})
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	sc, ok := m["set_cookie"].([]string)
	if !ok || len(sc) != 2 {
		t.Fatalf("set_cookie 应为两条原值，实际 %v", m["set_cookie"])
	}
	if !strings.Contains(sc[1], "Expires=Wed, 21 Oct 2026") {
		t.Fatalf("Set-Cookie 原值被改写: %q", sc[1])
	}
	if got := m["headers"].(map[string]string)["set-cookie"]; !strings.Contains(got, ", ") {
		t.Fatalf("headers 里的合并形态应保持 RFC 7230 口径: %q", got)
	}
}
