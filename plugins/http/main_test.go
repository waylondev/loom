package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	loomtest "github.com/waylondev/loom/sdk/testing"
	"github.com/waylondev/loom/sdk/types"
)

// ---- 声明面：output_schemas ↔ 真实 result（ADR-044 的插件侧门禁） ----

func TestOutputSchemasMatchInvoke(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"n":3}`))
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"method":"` + r.Method + `"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	ctx := context.Background()
	if err := h.Connect(ctx, "t", types.ConnConfig{Params: map[string]string{"base_url": srv.URL}}); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	m := buildManifest()
	cases := map[string]map[string]any{
		"http.get":  {"path": "/json"},
		"http.send": {"method": "POST", "path": "/echo", "body": `{"a":1}`},
	}
	for _, capName := range m.Capabilities {
		res, err := h.Invoke(ctx, "t", capName, cases[capName])
		if err != nil {
			t.Fatalf("%s: %v", capName, err)
		}
		assertResultMatchesSchema(t, capName, m.OutputSchemas[capName], res)
	}
}

func assertResultMatchesSchema(t *testing.T, capName string, raw json.RawMessage, res any) {
	t.Helper()
	var sch struct {
		Properties map[string]any `json:"properties"`
		Required   []string       `json:"required"`
	}
	if err := json.Unmarshal(raw, &sch); err != nil {
		t.Fatalf("%s: output schema 不可解析: %v", capName, err)
	}
	obj, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("%s: result 不是对象（%T）", capName, res)
	}
	for _, k := range sch.Required {
		if _, exists := obj[k]; !exists {
			t.Errorf("%s: result 缺少 required 键 %q", capName, k)
		}
	}
	for k := range obj {
		if _, declared := sch.Properties[k]; !declared {
			t.Errorf("%s: 出现未声明键 %q", capName, k)
		}
	}
}

// ---- 认证：五种位置/派生组合都只看"最终请求长什么样" ----

func TestAuthSchemes(t *testing.T) {
	cases := []struct {
		name   string
		params map[string]string
		check  func(*http.Request) bool
		desc   string
	}{
		{"none", map[string]string{}, func(r *http.Request) bool {
			return r.Header.Get("Authorization") == "" && r.URL.Query().Get("api_key") == ""
		}, "不带认证"},
		{"bearer", map[string]string{"auth": "bearer", "token": "TOK-b"}, func(r *http.Request) bool {
			return r.Header.Get("Authorization") == "Bearer TOK-b"
		}, "Authorization: Bearer"},
		{"basic", map[string]string{"auth": "basic", "username": "u1", "password": "p1"}, func(r *http.Request) bool {
			want := "Basic " + base64.StdEncoding.EncodeToString([]byte("u1:p1"))
			return r.Header.Get("Authorization") == want
		}, "Authorization: Basic"},
		{"header", map[string]string{"auth": "header", "token": "TOK-h", "header_name": "PRIVATE-TOKEN"}, func(r *http.Request) bool {
			return r.Header.Get("PRIVATE-TOKEN") == "TOK-h"
		}, "自定义头（GitLab/GitHub 形态）"},
		{"query", map[string]string{"auth": "query", "token": "TOK-q", "query_name": "api_key"}, func(r *http.Request) bool {
			return r.URL.Query().Get("api_key") == "TOK-q"
		}, "query 参数（Nexus/旧式 API 形态）"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got *http.Request
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()

			params := map[string]string{"base_url": srv.URL}
			for k, v := range c.params {
				params[k] = v
			}
			h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
			ctx := context.Background()
			if err := h.Connect(ctx, "t", types.ConnConfig{Params: params}); err != nil {
				t.Fatalf("Connect: %v", err)
			}
			if _, err := h.Invoke(ctx, "t", "http.get", map[string]any{"path": "/p"}); err != nil {
				t.Fatalf("%s: %v", c.desc, err)
			}
			if !c.check(got) {
				t.Fatalf("%s: 认证没有按声明落在请求上（headers=%v query=%v）",
					c.desc, got.Header, got.URL.Query())
			}
		})
	}
}

// ---- 4xx 是数据，不是错误 ----

func TestErrorStatusIsData(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("nope"))
	}))
	defer srv.Close()

	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	ctx := context.Background()
	if err := h.Connect(ctx, "t", types.ConnConfig{Params: map[string]string{"base_url": srv.URL}}); err != nil {
		t.Fatal(err)
	}
	res, err := h.Invoke(ctx, "t", "http.get", map[string]any{"path": "/x"})
	if err != nil {
		t.Fatalf("4xx 必须返回数据而不是错误，got err=%v", err)
	}
	m := res.(map[string]any)
	if m["status"] != http.StatusNotFound {
		t.Fatalf("status=%v want 404", m["status"])
	}
	if m["body"] != "nope" || m["truncated"] != false {
		t.Fatalf("body/truncated=%v/%v", m["body"], m["truncated"])
	}
}

// ---- 3xx 不跟随 ----

func TestNoRedirectFollow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()

	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	ctx := context.Background()
	if err := h.Connect(ctx, "t", types.ConnConfig{Params: map[string]string{"base_url": srv.URL}}); err != nil {
		t.Fatal(err)
	}
	res, err := h.Invoke(ctx, "t", "http.get", map[string]any{"path": "/r"})
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["status"] != http.StatusFound {
		t.Fatalf("status=%v want 302（不跟随重定向）", m["status"])
	}
	if loc := m["headers"].(map[string]string)["location"]; loc != "/elsewhere" {
		t.Fatalf("location=%q", loc)
	}
}

// ---- 截断：不静默，明确标记 ----

func TestTruncationIsExplicit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(strings.Repeat("a", 2000)))
	}))
	defer srv.Close()

	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	ctx := context.Background()
	if err := h.Connect(ctx, "t", types.ConnConfig{Params: map[string]string{"base_url": srv.URL}}); err != nil {
		t.Fatal(err)
	}
	res, err := h.Invoke(ctx, "t", "http.get", map[string]any{"path": "/big", "max_bytes": 10})
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["truncated"] != true || m["size"] != 10 || len(m["body"].(string)) != 10 {
		t.Fatalf("truncated=%v size=%v bodylen=%d", m["truncated"], m["size"], len(m["body"].(string)))
	}
}

// ---- query/headers 的入参表达（array/object 是一等公民，ADR-043） ----

func TestQueryAndHeaders(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	ctx := context.Background()
	if err := h.Connect(ctx, "t", types.ConnConfig{Params: map[string]string{"base_url": srv.URL}}); err != nil {
		t.Fatal(err)
	}
	_, err := h.Invoke(ctx, "t", "http.get", map[string]any{
		"path":    "/q",
		"query":   map[string]any{"a": "1", "b": []any{"2", "3"}},
		"headers": map[string]any{"X-Trace": "abc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.URL.Query().Get("a") != "1" || len(got.URL.Query()["b"]) != 2 {
		t.Fatalf("query 未按声明展开: %v", got.URL.RawQuery)
	}
	if got.Header.Get("X-Trace") != "abc" {
		t.Fatalf("自定义头丢失: %v", got.Header)
	}
}

// ---- 边界与注入：path 不能逃出 base_url；方法名不能带 CRLF ----

func TestPathCannotEscapeBase(t *testing.T) {
	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	if err := h.Connect(context.Background(), "t",
		types.ConnConfig{Params: map[string]string{"base_url": "http://example.com"}}); err != nil {
		t.Fatal(err)
	}
	_, err := h.Invoke(context.Background(), "t", "http.get", map[string]any{"path": "https://evil.example/x"})
	assertCode(t, err, types.ErrBadArgument)
}

func TestMethodInjectionRejected(t *testing.T) {
	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	if err := h.Connect(context.Background(), "t",
		types.ConnConfig{Params: map[string]string{"base_url": "http://example.com"}}); err != nil {
		t.Fatal(err)
	}
	_, err := h.Invoke(context.Background(), "t", "http.send", map[string]any{
		"method": "GET\r\nX-Injected: 1", "path": "/",
	})
	assertCode(t, err, types.ErrBadArgument)
}

// ---- 前置往返：Jenkins crumb（认证与 preflight 是两条正交的轴） ----

func TestJenkinsCrumbPreflight(t *testing.T) {
	var sawCrumb bool
	mux := http.NewServeMux()
	mux.HandleFunc("/crumbIssuer/api/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"crumb":"c1","crumbRequestField":"Jenkins-Crumb"}`))
	})
	mux.HandleFunc("/job/build", func(w http.ResponseWriter, r *http.Request) {
		sawCrumb = r.Header.Get("Jenkins-Crumb") == "c1"
		_, _ = w.Write([]byte(`{}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	ctx := context.Background()
	err := h.Connect(ctx, "t", types.ConnConfig{Params: map[string]string{
		"base_url": srv.URL, "auth": "basic", "username": "u", "password": "p", "preflight": "jenkins-crumb",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Invoke(ctx, "t", "http.send", map[string]any{"method": "POST", "path": "/job/build"}); err != nil {
		t.Fatal(err)
	}
	if !sawCrumb {
		t.Fatal("POST 未带上 Jenkins-Crumb")
	}
}

// ---- 凭据脱敏：URL 回显与错误文本都不许出现 token ----

func TestSecretRedaction(t *testing.T) {
	in := &instance{secrets: []string{"SECRET-123"}}
	if got := in.redact("failed: http://h/p?api_key=SECRET-123"); strings.Contains(got, "SECRET-123") {
		t.Fatalf("凭据未被脱敏: %s", got)
	}
	if got := in.redact("url http://h/p?api_key=SECRET-123"); !strings.Contains(got, "***") {
		t.Fatalf("应替换为 ***: %s", got)
	}
}

func TestQueryAuthURLIsRedacted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	ctx := context.Background()
	err := h.Connect(ctx, "t", types.ConnConfig{Params: map[string]string{
		"base_url": srv.URL, "auth": "query", "token": "SECRET-Q-123", "query_name": "api_key",
	}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.Invoke(ctx, "t", "http.get", map[string]any{"path": "/p"})
	if err != nil {
		t.Fatal(err)
	}
	url := res.(map[string]any)["request"].(map[string]any)["url"].(string)
	if strings.Contains(url, "SECRET-Q-123") {
		t.Fatalf("result.request.url 泄漏凭据: %s", url)
	}
}

// ---- 配置错误是 CONNECT_FAILED / BAD_ARGUMENT，不是 GENERIC ----

func TestConnectRequiresBaseURL(t *testing.T) {
	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	err := h.Connect(context.Background(), "t", types.ConnConfig{Params: map[string]string{}})
	assertCode(t, err, types.ErrConnectFailed)
}

func TestUnknownAuthScheme(t *testing.T) {
	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	err := h.Connect(context.Background(), "t", types.ConnConfig{Params: map[string]string{
		"base_url": "http://example.com", "auth": "ntlm",
	}})
	assertCode(t, err, types.ErrBadArgument)
}

func TestUnimplementedCapability(t *testing.T) {
	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	if err := h.Connect(context.Background(), "t",
		types.ConnConfig{Params: map[string]string{"base_url": "http://example.com"}}); err != nil {
		t.Fatal(err)
	}
	_, err := h.Invoke(context.Background(), "t", "http.ftp", nil)
	assertCode(t, err, types.ErrServiceNotAvailable)
}

func assertCode(t *testing.T, err error, want types.ErrorCode) {
	t.Helper()
	if err == nil {
		t.Fatalf("want %s, got nil", want)
	}
	pe := types.FromError(err)
	if pe.Code != want {
		t.Fatalf("code=%s want %s (msg=%s)", pe.Code, want, pe.Message)
	}
}

// ---- 连接复用：截断不许把 keep-alive 赔进去 ----

// 截断后若不把 body 读干净，Transport 只能丢弃连接：每次截断都重新握手（TLS 下最贵）。
// 这里用服务端视角的连接计数证明"3 次截断请求仍只开 1 条连接"。
func TestTruncatedBodyKeepsConnectionReusable(t *testing.T) {
	var newConns int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			atomic.AddInt64(&newConns, 1)
		}
	}
	srv.Start()
	defer srv.Close()

	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	ctx := context.Background()
	if err := h.Connect(ctx, "t", types.ConnConfig{Params: map[string]string{"base_url": srv.URL}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		res, err := h.Invoke(ctx, "t", "http.get", map[string]any{"path": "/big", "max_bytes": 100})
		if err != nil {
			t.Fatalf("第 %d 次: %v", i+1, err)
		}
		if res.(map[string]any)["truncated"] != true {
			t.Fatalf("第 %d 次未被标记截断", i+1)
		}
	}
	if got := atomic.LoadInt64(&newConns); got != 1 {
		t.Fatalf("3 次截断请求用了 %d 条连接（应复用同一条）", got)
	}
}

// ---- insecure 只关证书校验，不连 TLS 基线一起丢 ----

func TestInsecureKeepsTLSBaseline(t *testing.T) {
	in, err := newInstance(types.ConnConfig{Params: map[string]string{
		"base_url": "https://self-hosted.internal", "insecure": "true",
	}})
	if err != nil {
		t.Fatal(err)
	}
	tr := in.client.Transport.(*http.Transport)
	if tr.TLSClientConfig == nil || !tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("insecure=true 未生效")
	}
	if tr.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatalf("TLS 基线被放宽到 MinVersion=%x（应 >= TLS1.2）", tr.TLSClientConfig.MinVersion)
	}
	if tr.MaxResponseHeaderBytes != maxResponseHeaderBytes {
		t.Fatalf("响应头未设上限: %d", tr.MaxResponseHeaderBytes)
	}
}

// ---- body 归属：http.get 拒绝（不静默丢弃），http.send 照发 ----

func TestGetRejectsBodyButSendCarriesIt(t *testing.T) {
	var gotMethod, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotMethod, gotBody = r.Method, string(b)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	ctx := context.Background()
	if err := h.Connect(ctx, "t", types.ConnConfig{Params: map[string]string{"base_url": srv.URL}}); err != nil {
		t.Fatal(err)
	}

	_, err := h.Invoke(ctx, "t", "http.get", map[string]any{"path": "/p", "body": `{"a":1}`})
	assertCode(t, err, types.ErrBadArgument)

	// 显式声明方法后可以带 body 发 GET —— 能力边界由能力决定，不由方法名猜。
	if _, err := h.Invoke(ctx, "t", "http.send", map[string]any{
		"method": "GET", "path": "/p", "body": `{"a":1}`,
	}); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodGet || gotBody != `{"a":1}` {
		t.Fatalf("method=%q body=%q（http.send 应原样发出）", gotMethod, gotBody)
	}
}

// ---- 前置往返只取一次：并发写不许把 crumbIssuer 打穿，也不许有数据竞争 ----

func TestCrumbFetchedOnceUnderConcurrency(t *testing.T) {
	var crumbHits, withCrumb int64
	mux := http.NewServeMux()
	mux.HandleFunc("/crumbIssuer/api/json", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&crumbHits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"crumb":"c1","crumbRequestField":"Jenkins-Crumb"}`))
	})
	mux.HandleFunc("/job/build", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Jenkins-Crumb") == "c1" {
			atomic.AddInt64(&withCrumb, 1)
		}
		_, _ = w.Write([]byte(`{}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	h := &impl{insts: map[string]*instance{}}
	ctx := context.Background()
	if err := h.Connect(ctx, "t", types.ConnConfig{Params: map[string]string{
		"base_url": srv.URL, "auth": "basic", "username": "u", "password": "p", "preflight": "jenkins-crumb",
	}}); err != nil {
		t.Fatal(err)
	}

	const n = 8
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := h.Invoke(ctx, "t", "http.send", map[string]any{"method": "POST", "path": "/job/build"}); err != nil {
				t.Errorf("并发写失败: %v", err)
			}
		}()
	}
	wg.Wait()

	if got := atomic.LoadInt64(&crumbHits); got != 1 {
		t.Fatalf("crumbIssuer 被打了 %d 次（应只取一次）", got)
	}
	if got := atomic.LoadInt64(&withCrumb); got != n {
		t.Fatalf("只有 %d/%d 个请求带上了 crumb", got, n)
	}
}
