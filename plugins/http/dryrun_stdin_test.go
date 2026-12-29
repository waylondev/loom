package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/waylondev/loom/sdk/types"
)

// ADR-135 的两条 CLI 增强：`--dry-run`（只算请求不发网络）与 `--body -`（读标准输入）。

// TestDryRunDoesNotSend 断言"没发网络"是**观察得到的事实**，而不是文档里的一句话：
// 服务端计数为 0，而结果里仍给出了将要发出的 method/URL。
func TestDryRunDoesNotSend(t *testing.T) {
	var hits int
	h := newSrv(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte("should not reach here"))
	})
	res, err := h.Invoke(context.Background(), "t", "http.send", map[string]any{
		"method": "POST", "path": "/pets", "body": `{"a":1}`, "dry_run": true,
	})
	if err != nil {
		t.Fatalf("dry_run 不该报错: %v", err)
	}
	m := res.(map[string]any)
	if hits != 0 {
		t.Fatalf("--dry-run 仍打了对端 %d 次", hits)
	}
	if m["dry_run"] != true || m["sent"] != false {
		t.Fatalf("dry_run=%v sent=%v", m["dry_run"], m["sent"])
	}
	if m["body_bytes"] != len(`{"a":1}`) {
		t.Fatalf("body_bytes=%v", m["body_bytes"])
	}
	req := m["request"].(map[string]any)
	if req["method"] != "POST" || !strings.HasSuffix(req["url"].(string), "/pets") {
		t.Fatalf("request=%v", req)
	}
	// 响应态的键在 dry-run 态不该出现：出现就是"编造了一次响应"。
	for _, k := range []string{"status", "body", "size", "headers"} {
		if v, ok := m[k]; ok && k != "headers" {
			t.Fatalf("dry-run 结果不该带响应态键 %s=%v", k, v)
		}
	}
}

// TestDryRunRedactsHeaderValues：--dry-run 是执行前核对用的，顺手回显凭据等于
// 给凭据多开一条泄露路径。头只给名字，值一律 ***。
func TestDryRunRedactsHeaderValues(t *testing.T) {
	h := newSrv(t, func(w http.ResponseWriter, r *http.Request) {})
	res, err := h.Invoke(context.Background(), "t", "http.get", map[string]any{
		"path":    "/x",
		"dry_run": true,
		"headers": map[string]any{"Authorization": "Bearer SECRET-XYZ"},
	})
	if err != nil {
		t.Fatalf("dry_run: %v", err)
	}
	hdr := res.(map[string]any)["headers"].(map[string]any)
	if hdr["Authorization"] != "***" {
		t.Fatalf("凭据值必须脱敏，实际 %v", hdr)
	}
}

// TestBodyDashReadsStdin：`--body -` 把 stdin 原样当请求体（curl 的老约定）。
// 这里把 os.Stdin 换成管道，验证「字节完全一致」，不做任何重编码。
func TestBodyDashReadsStdin(t *testing.T) {
	payload := `{"a":1,"b":"中文","pad":"` + strings.Repeat("x", 4096) + `"}`
	var got string
	h := newSrv(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
	})
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	old := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = old; _ = r.Close() })
	// 写端必须在 goroutine 里写：管道缓冲区的大小是**平台相关**的（Linux 64 KiB，
	// Windows 上 os.Pipe 默认更小）。在主 goroutine 里先写满一管再调用，Windows 上
	// 会直接死锁——这条测试第一版就是在 windows-latest 上超时 10 分钟被抓出来的。
	go func() {
		if _, werr := w.WriteString(payload); werr != nil {
			t.Logf("write: %v", werr)
		}
		_ = w.Close()
	}()

	if _, err := h.Invoke(context.Background(), "t", "http.send", map[string]any{
		"method": "POST", "path": "/pets", "body": "-",
	}); err != nil {
		t.Fatalf("--body -: %v", err)
	}
	if got != payload {
		t.Fatalf("stdin 未被原样发送：got %d 字节 want %d", len(got), len(payload))
	}
}

// TestBodyDashTooLargeFails：超过 stdinBodyLimit 报错而不是截断发送——
// 发半截 JSON 只会让对端回一个 400，根因离调用方更远。
func TestBodyDashTooLargeFails(t *testing.T) {
	h := newSrv(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("超限时不该发出请求")
	})
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	old := os.Stdin
	os.Stdin = r
	// 先关读端：写端在缓冲区满后会阻塞，读端不关它就一直挂着（goroutine 泄漏到后续用例）。
	t.Cleanup(func() { os.Stdin = old; _ = r.Close(); _ = w.Close() })
	go func() {
		chunk := strings.Repeat("y", 1<<20)
		for i := 0; i < stdinBodyLimit/(1<<20)+2; i++ {
			if _, werr := w.WriteString(chunk); werr != nil {
				return
			}
		}
		_ = w.Close()
	}()
	_, err = h.Invoke(context.Background(), "t", "http.send", map[string]any{
		"method": "POST", "path": "/pets", "body": "-",
	})
	if err == nil {
		t.Fatalf("超限应报错")
	}
	if pe := types.FromError(err); pe.Code != types.ErrBadArgument {
		t.Fatalf("应为 BAD_ARGUMENT，实际 %s（%s）", pe.Code, pe.Message)
	}
}

// TestDryRunSkipsCredentialFetch：oauth2 令牌与 Jenkins crumb 都是**真网络往返**。
// 若 --dry-run 先 build 再截住，它在 oauth2 实例上仍会打 token_url——"不发网络"就成了
// 一句谎话。这里让 token_url 指向同一个计数服务端，断言它一次都没被碰。
func TestDryRunSkipsCredentialFetch(t *testing.T) {
	var hit int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit++ }))
	t.Cleanup(srv.Close)

	in, err := newInstance(types.ConnConfig{Params: map[string]string{
		"base_url":      srv.URL,
		"auth":          "oauth2",
		"token_url":     srv.URL + "/token",
		"client_id":     "cid",
		"client_secret": "csecret",
	}})
	if err != nil {
		t.Fatalf("newInstance: %v", err)
	}

	res, err := in.do(context.Background(), "GET", map[string]any{"path": "/x", "dry_run": true})
	if err != nil {
		t.Fatalf("dry_run: %v", err)
	}
	if hit != 0 {
		t.Fatalf("--dry-run 仍发了网络：对端被打了 %d 次", hit)
	}
	m := res.(map[string]any)
	sk, ok := m["credentials_skipped"].([]string)
	if !ok || len(sk) == 0 {
		t.Fatalf("必须写明凭据前置往返被跳过: %v", m["credentials_skipped"])
	}
}
