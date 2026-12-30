package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

	// http.auth 需要授权码实例（ADR-143）：单开一个 instance，别把它的声明塞进普通实例。
	dir := t.TempDir()
	if err := h.Connect(ctx, "auth", types.ConnConfig{Params: map[string]string{
		"base_url": srv.URL, "auth": "oauth2-authcode",
		"authorize_url": "https://as.example.com/authorize",
		"token_url":     "https://as.example.com/token",
		"client_id":     "cid", "client_secret": "csecret",
		"token_file": filepath.Join(dir, "token.json"),
	}}); err != nil {
		t.Fatalf("Connect(auth): %v", err)
	}

	m := buildManifest()
	cases := map[string]map[string]any{
		"http.get":  {"path": "/json"},
		"http.send": {"method": "POST", "path": "/echo", "body": `{"a":1}`},
		"http.auth": {"action": "status"},
	}
	instOf := func(capName string) string {
		if capName == "http.auth" {
			return "auth"
		}
		return "t"
	}
	for _, capName := range m.Capabilities {
		res, err := h.Invoke(ctx, instOf(capName), capName, cases[capName])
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

// ---- OAuth2 client_credentials（ADR-065）----

// oauthFixture 是一个极小的授权服务器 + 受保护 API，令牌"只认最新的那个"——
// 用它才能既验缓存命中，又验 401 后重取一次（旧令牌被吊销就是这个形状）。
type oauthFixture struct {
	api    *httptest.Server
	token  *httptest.Server
	mu     sync.Mutex
	issued int // 已被发出的令牌代数
	calls  int // 受保护端点被调用次数
}

func newOAuthFixture(t *testing.T) *oauthFixture {
	f := &oauthFixture{}
	f.token = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Form.Get("grant_type") != "client_credentials" ||
			r.Form.Get("client_id") != "cid" || r.Form.Get("client_secret") != "sec" ||
			r.Form.Get("scope") != "api.read" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"bad form"}`))
			return
		}
		f.issued++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok-` + strconv.Itoa(f.issued) + `","token_type":"Bearer","expires_in":3600}`))
	}))
	t.Cleanup(f.token.Close)

	f.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		want := "Bearer tok-" + strconv.Itoa(f.issued)
		f.calls++
		f.mu.Unlock()
		if r.Header.Get("Authorization") != want {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(f.api.Close)
	return f
}

func (f *oauthFixture) connect(t *testing.T, extra map[string]string) *loomtest.Host {
	t.Helper()
	params := map[string]string{
		"base_url":      f.api.URL,
		"auth":          "oauth2",
		"token_url":     f.token.URL + "/token",
		"client_id":     "cid",
		"client_secret": "sec",
		"scope":         "api.read",
	}
	for k, v := range extra {
		params[k] = v
	}
	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	if err := h.Connect(context.Background(), "t", types.ConnConfig{Params: params}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	return h
}

// TestOAuth2ClientCredentials：取一次令牌、注入 Bearer、进程内缓存（第二次不再取）。
func TestOAuth2ClientCredentials(t *testing.T) {
	f := newOAuthFixture(t)
	h := f.connect(t, nil)
	ctx := context.Background()

	res, err := h.Invoke(ctx, "t", "http.get", map[string]any{"path": "/x"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if st := res.(map[string]any)["status"]; st != 200 {
		t.Fatalf("status=%v（令牌没被接受）", st)
	}
	if _, err := h.Invoke(ctx, "t", "http.get", map[string]any{"path": "/x"}); err != nil {
		t.Fatalf("Invoke#2: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.issued != 1 {
		t.Fatalf("取令牌 %d 次，应为 1（缓存未生效）", f.issued)
	}
	if f.calls != 2 {
		t.Fatalf("API 被调用 %d 次，应为 2", f.calls)
	}
}

// TestOAuth2RetryOnceOn401：令牌被吊销（服务端只认最新）→ 401 → 重取一次 → 成功；且只重试一次。
func TestOAuth2RetryOnceOn401(t *testing.T) {
	f := newOAuthFixture(t)
	h := f.connect(t, nil)
	ctx := context.Background()

	if _, err := h.Invoke(ctx, "t", "http.get", map[string]any{"path": "/x"}); err != nil {
		t.Fatalf("首调: %v", err)
	}
	f.mu.Lock()
	f.issued += 3 // 让缓存的 tok-1 变成旧令牌（等价于被吊销）
	f.mu.Unlock()

	res, err := h.Invoke(ctx, "t", "http.get", map[string]any{"path": "/x"})
	if err != nil {
		t.Fatalf("401 后重试: %v", err)
	}
	if st := res.(map[string]any)["status"]; st != 200 {
		t.Fatalf("重试后 status=%v，应为 200", st)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.issued != 5 { // 1 次首取 + 1 次重取；401 那次不产生令牌
		t.Fatalf("令牌代数=%d，应恰好重取一次（1+1 次取用，代数为 5 只因步进 3）", f.issued)
	}
	if f.calls != 3 { // 首调 1 + 401 1 + 重发 1
		t.Fatalf("API 调用 %d 次，应为 3（401 后只重发一次）", f.calls)
	}
}

// TestOAuth2Always401Stops：对端一直 401 时不能让调用变慢/变长——只重发一次就返回 status=401。
func TestOAuth2Always401Stops(t *testing.T) {
	f := newOAuthFixture(t)
	// 受保护端点恒 401
	f.api.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls++
		f.mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
	})
	h := f.connect(t, nil)

	res, err := h.Invoke(context.Background(), "t", "http.get", map[string]any{"path": "/x"})
	if err != nil {
		t.Fatalf("401 是数据不该是错误: %v", err)
	}
	if st := res.(map[string]any)["status"]; st != 401 {
		t.Fatalf("status=%v，应为 401", st)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls != 2 {
		t.Fatalf("API 调用 %d 次，应为 2（重试有界）", f.calls)
	}
}

// TestOAuth2TokenEndpointError：token 端点 4xx → CONNECT_FAILED + 端点原文（I4）。
func TestOAuth2TokenEndpointError(t *testing.T) {
	f := newOAuthFixture(t)
	h := f.connect(t, map[string]string{"client_secret": "wrong"})
	_, err := h.Invoke(context.Background(), "t", "http.get", map[string]any{"path": "/x"})
	if err == nil {
		t.Fatal("错误凭据应当失败")
	}
	te, ok := err.(*types.PluginError)
	if !ok || te.Code != types.ErrConnectFailed {
		t.Fatalf("错误码=%v，应为 CONNECT_FAILED", err)
	}
	if !strings.Contains(te.Message, "invalid_client") || !strings.Contains(te.Message, "400") {
		t.Fatalf("message 应含端点原文与状态码: %s", te.Message)
	}
}

// TestOAuth2MissingFields：缺 token_url / client_id / client_secret → 连接期 BAD_ARGUMENT（fail-closed）。
func TestOAuth2MissingFields(t *testing.T) {
	cases := []map[string]string{
		{"auth": "oauth2", "base_url": "https://x.test", "client_id": "c", "client_secret": "s"},
		{"auth": "oauth2", "base_url": "https://x.test", "token_url": "https://t.test/tok", "client_secret": "s"},
		{"auth": "oauth2", "base_url": "https://x.test", "token_url": "https://t.test/tok", "client_id": "c"},
		{"auth": "oauth2", "base_url": "https://x.test", "token_url": "t.test/tok", "client_id": "c", "client_secret": "s"},
	}
	for i, p := range cases {
		if _, err := newInstance(types.ConnConfig{Params: p}); err == nil {
			t.Fatalf("case %d 应当报错", i)
		} else if te, ok := err.(*types.PluginError); !ok || te.Code != types.ErrBadArgument {
			t.Fatalf("case %d 错误码应为 BAD_ARGUMENT: %v", i, err)
		}
	}
}

// TestOAuth2ExcludesOtherSchemes：oauth2 与 basic/bearer 同声明 → 拒绝（两个 Authorization 来源）。
func TestOAuth2ExcludesOtherSchemes(t *testing.T) {
	_, err := newInstance(types.ConnConfig{Params: map[string]string{
		"auth": "oauth2", "base_url": "https://x.test", "token_url": "https://t.test/tok",
		"client_id": "c", "client_secret": "s", "token": "TOK",
	}})
	if err == nil || !strings.Contains(err.Error(), "不接受 token") {
		t.Fatalf("应拒绝叠加认证: %v", err)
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

// TestJenkinsCrumbSessionBound 复刻真实 Jenkins 的 DefaultCrumbIssuer 行为：
// crumb 绑定 JSESSIONID，令牌与会话不是同一会话时一律 403。
//
// 这是真机暴露的缺陷：假服务器若只校验"头里有没有 c1"，无 jar 的实现也是绿的，
// 而真实 Jenkins 会直接拒绝。测试必须把"绑定"这一条建模进去（ADR-067）。
func TestJenkinsCrumbSessionBound(t *testing.T) {
	const session = "JSESSIONID=real-session"
	mux := http.NewServeMux()
	mux.HandleFunc("/crumbIssuer/api/json", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "real-session", Path: "/"})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"crumb":"c1","crumbRequestField":"Jenkins-Crumb"}`))
	})
	mux.HandleFunc("/job/build", func(w http.ResponseWriter, r *http.Request) {
		ck, err := r.Cookie("JSESSIONID")
		if err != nil || ck.Value != "real-session" || r.Header.Get("Jenkins-Crumb") != "c1" {
			http.Error(w, "No valid crumb was included in the request", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	_ = session

	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	ctx := context.Background()
	if err := h.Connect(ctx, "t", types.ConnConfig{Params: map[string]string{
		"base_url": srv.URL, "auth": "basic", "username": "u", "password": "p", "preflight": "jenkins-crumb",
	}}); err != nil {
		t.Fatal(err)
	}
	out, err := h.Invoke(ctx, "t", "http.send", map[string]any{"method": "POST", "path": "/job/build"})
	if err != nil {
		t.Fatal(err)
	}
	status := out.(map[string]any)["status"]
	if status != 200 {
		t.Fatalf("crumb 与会话未同行，真实 Jenkins 会 403，实得 %v", status)
	}
}

// TestNoJarWithoutPreflight 保证无 preflight 的路径不受影响：
// 服务端下发的 cookie 不会被自动回放（默认面无状态）。
func TestNoJarWithoutPreflight(t *testing.T) {
	var replayed bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("sid"); err == nil {
			replayed = true
		}
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "x", Path: "/"})
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	ctx := context.Background()
	if err := h.Connect(ctx, "t", types.ConnConfig{Params: map[string]string{
		"base_url": srv.URL, "auth": "none",
	}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := h.Invoke(ctx, "t", "http.get", map[string]any{"path": "/"}); err != nil {
			t.Fatal(err)
		}
	}
	if replayed {
		t.Fatal("无 preflight 的路径不应回放 cookie")
	}
}

// ---- path 里的查询串（ADR-068） ----

func TestPathQueryIsParsedNotEncoded(t *testing.T) {
	var gotPath, gotQ string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQ = r.URL.Path, r.URL.RawQuery
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	ctx := context.Background()
	if err := h.Connect(ctx, "t", types.ConnConfig{Params: map[string]string{"base_url": srv.URL, "auth": "none"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Invoke(ctx, "t", "http.get", map[string]any{"path": "/createItem?name=probe&mode=free"}); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/createItem" {
		t.Fatalf("? 应被切成查询串，实得路径 %q", gotPath)
	}
	if gotQ != "mode=free&name=probe" {
		t.Fatalf("查询串丢失或错序: %q", gotQ)
	}
}

func TestPathQueryConflictRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()

	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	ctx := context.Background()
	if err := h.Connect(ctx, "t", types.ConnConfig{Params: map[string]string{"base_url": srv.URL, "auth": "none"}}); err != nil {
		t.Fatal(err)
	}
	_, err := h.Invoke(ctx, "t", "http.get", map[string]any{
		"path":  "/x?a=1",
		"query": map[string]any{"a": "2"},
	})
	if err == nil {
		t.Fatal("同一个键出现在两处时必须报错，不能静默择一")
	}
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("应为 BAD_ARGUMENT，实得 %v", err)
	}
}

func TestPathFragmentRejected(t *testing.T) {
	u, err := url.Parse("http://example.com")
	if err != nil {
		t.Fatal(err)
	}
	in := &instance{base: u}
	if _, _, _, err := in.buildRequest(context.Background(), "GET", map[string]any{"path": "/a#frag"}, false); err == nil {
		t.Fatal("fragment 永远不会发给服务端，必须拒绝而不是静默丢弃")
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

// ---- 企业网的三个真实阻塞点：私有 CA / mTLS / 代理 ----

// selfSignedPair 生成一张自签证书（同时具备 serverAuth 与 clientAuth 用途），
// 供"私有 CA 信任"与"mTLS 客户端证书"两类用例共用。
func selfSignedPair(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成密钥: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "loom-http-e2e"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("签发证书: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("编码私钥: %v", err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	cb := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	kb := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certFile, cb, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, kb, 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

func tlsServerWith(t *testing.T, certFile, keyFile string, clientAuth tls.ClientAuthType, h http.Handler) *httptest.Server {
	t.Helper()
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatalf("加载证书: %v", err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{pair},
		ClientAuth:   clientAuth,
		MinVersion:   tls.VersionTLS12,
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// 私有 CA：不给 ca_file 就必须失败（证书校验不许被绕过），给了才通。
func TestPrivateCABundle(t *testing.T) {
	certFile, keyFile := selfSignedPair(t)
	srv := tlsServerWith(t, certFile, keyFile, tls.NoClientCert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tls":"ok"}`))
	}))

	// 1) 不声明 ca_file → x509 校验失败，错误原文透传
	in, err := newInstance(types.ConnConfig{Params: map[string]string{"base_url": srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := in.do(context.Background(), http.MethodGet, map[string]any{"path": "/p"}); err == nil {
		t.Fatal("未知 CA 的 TLS 服务端必须连接失败")
	} else if types.FromError(err).Code != types.ErrConnectFailed {
		t.Fatalf("code=%s want CONNECT_FAILED", types.FromError(err).Code)
	}

	// 2) 声明 ca_file → 200，且 json 正常解析
	in2, err := newInstance(types.ConnConfig{Params: map[string]string{
		"base_url": srv.URL, "ca_file": certFile,
	}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := in2.do(context.Background(), http.MethodGet, map[string]any{"path": "/p"})
	if err != nil {
		t.Fatalf("ca_file 未被信任: %v", err)
	}
	m := res.(map[string]any)
	if m["status"] != 200 || !strings.Contains(m["body"].(string), `"tls":"ok"`) {
		t.Fatalf("status=%v body=%v", m["status"], m["body"])
	}
}

// mTLS：服务端要求客户端证书；不带证必然握手失败，带了才通。
func TestMutualTLS(t *testing.T) {
	certFile, keyFile := selfSignedPair(t)
	srv := tlsServerWith(t, certFile, keyFile, tls.RequireAnyClientCert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"mtls":"ok"}`))
	}))

	if _, err := newInstance(types.ConnConfig{Params: map[string]string{
		"base_url": srv.URL, "ca_file": certFile,
	}}); err != nil {
		t.Fatal(err)
	}

	withCert, err := newInstance(types.ConnConfig{Params: map[string]string{
		"base_url": srv.URL, "ca_file": certFile, "client_cert": certFile, "client_key": keyFile,
	}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := withCert.do(context.Background(), http.MethodGet, map[string]any{"path": "/p"})
	if err != nil {
		t.Fatalf("带客户端证书仍失败: %v", err)
	}
	if res.(map[string]any)["status"] != 200 {
		t.Fatalf("status=%v", res.(map[string]any)["status"])
	}

	// 只给一半 → BAD_ARGUMENT（配置错，不是网络错）
	_, err = newInstance(types.ConnConfig{Params: map[string]string{
		"base_url": srv.URL, "client_cert": certFile,
	}})
	assertCode(t, err, types.ErrBadArgument)
}

// 代理：显式声明后，请求真的落到代理（目标域名不需要解析）。
func TestExplicitProxyIsUsed(t *testing.T) {
	var sawHost atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawHost.Store(r.URL.Host)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"via":"proxy"}`))
	}))
	defer proxy.Close()

	in, err := newInstance(types.ConnConfig{Params: map[string]string{
		"base_url": "http://upstream.example", "proxy": proxy.URL,
	}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := in.do(context.Background(), http.MethodGet, map[string]any{"path": "/p"})
	if err != nil {
		t.Fatalf("显式代理未生效: %v", err)
	}
	if got, _ := sawHost.Load().(string); got != "upstream.example" {
		t.Fatalf("代理收到的目标 host=%q", got)
	}
	if body, _ := res.(map[string]any)["body"].(string); !strings.Contains(body, `"via":"proxy"`) {
		t.Fatalf("响应不是代理返回的: %v", res)
	}
}

// 代理三态：proxy=none 必须无视环境变量（否则"直连"这个声明就是假的）。
func TestProxyNoneIgnoresEnv(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1") // 一个必然连不上的代理
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")

	certFile, keyFile := selfSignedPair(t)
	srv := tlsServerWith(t, certFile, keyFile, tls.NoClientCert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"direct":"ok"}`))
	}))

	in, err := newInstance(types.ConnConfig{Params: map[string]string{
		"base_url": srv.URL, "ca_file": certFile, "proxy": "none",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := in.do(context.Background(), http.MethodGet, map[string]any{"path": "/p"}); err != nil {
		t.Fatalf("proxy=none 仍被环境代理劫持: %v", err)
	}
}

// ---- instance 级默认头/查询：必须生效，且逐请求可覆盖 ----

func TestInstanceDefaults(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	in, err := newInstance(types.ConnConfig{Params: map[string]string{
		"base_url": srv.URL,
		"headers":  `{"X-Inst":"1","Accept":"application/vnd.github+json"}`,
		"query":    `{"format":["json"]}`,
	}})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}

	// 1) 默认生效（agent 不必每次手抄）
	if _, err := in.do(context.Background(), http.MethodGet, map[string]any{"path": "/p"}); err != nil {
		t.Fatal(err)
	}
	if got.Header.Get("X-Inst") != "1" || got.Header.Get("Accept") != "application/vnd.github+json" {
		t.Fatalf("instance 默认头未生效: %v", got.Header)
	}
	if got.URL.Query().Get("format") != "json" {
		t.Fatalf("instance 默认 query 未生效: %v", got.URL.RawQuery)
	}

	// 2) 逐请求声明优先
	if _, err := in.do(context.Background(), http.MethodGet, map[string]any{
		"path":    "/p",
		"headers": map[string]any{"X-Inst": "2"},
		"query":   map[string]any{"format": "raw"},
	}); err != nil {
		t.Fatal(err)
	}
	if got.Header.Get("X-Inst") != "2" || got.Header.Get("Accept") != "application/vnd.github+json" {
		t.Fatalf("逐请求未覆盖默认头: %v", got.Header)
	}
	if got.URL.Query().Get("format") != "raw" {
		t.Fatalf("逐请求未覆盖默认 query: %v", got.URL.RawQuery)
	}

	// 3) config 里写坏 JSON → 连接期报错（不静默）
	_, err = newInstance(types.ConnConfig{Params: map[string]string{
		"base_url": srv.URL, "headers": `{"X-Inst":`,
	}})
	assertCode(t, err, types.ErrBadArgument)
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

// ADR-088：body 透传，不额外给一份解析过的 json。
// 这条用例盯三件事：① 结果里没有 `json` 键；② body 与响应原文逐字节一致（空格、字段顺序、
// 1.0 这种数字形态都不许被改写）；③ 响应头说它是 JSON 也一样不改。
func TestBodyIsTransparentNoJSONCopy(t *testing.T) {
	const rawBody = "{\n  \"z\": 1.0,\n  \"a\": \"x\",\n  \"big\": 9223372036854775807\n}\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(rawBody))
	}))
	defer srv.Close()

	in, err := newInstance(types.ConnConfig{Params: map[string]string{"base_url": srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := in.do(context.Background(), http.MethodGet, map[string]any{"path": "/p"})
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if _, ok := m["json"]; ok {
		t.Fatal("result 不应再有 json 键（ADR-088：透传，不解析）")
	}
	if got := m["body"].(string); got != rawBody {
		t.Fatalf("body 被改写了：\n got=%q\nwant=%q", got, rawBody)
	}
	if m["size"] != len(rawBody) {
		t.Fatalf("size=%v want=%d", m["size"], len(rawBody))
	}
}

// TestInstanceConfigTypoFailClosed：`config:` 里拼错的键必须报错（ADR-131）。
//
// 静默忽略的后果不是"少一个配置项"，而是 **`spec_sha256` 拼错就等于漂移检测没开**——
// 用户以为自己开着，插件以为用户没配。
func TestInstanceConfigTypoFailClosed(t *testing.T) {
	_, err := newInstance(types.ConnConfig{
		Params: map[string]string{"base_url": "http://127.0.0.1:1", "spec_sha_256": "abc"},
	})
	if err == nil {
		t.Fatal("拼错的键应 BAD_ARGUMENT")
	}
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("错误码应为 BAD_ARGUMENT，实际 %v", err)
	}
	if !strings.Contains(pe.Message, "spec_sha_256") || !strings.Contains(pe.Message, "spec_sha256") {
		t.Fatalf("message 应同时点出拼错的键与认识的键，实际 %q", pe.Message)
	}
	// 正确拼写必须通过（否则这条测试会掩盖"全都不认"的回归）。
	if _, err := newInstance(types.ConnConfig{
		Params: map[string]string{"base_url": "http://127.0.0.1:1", "spec_sha256": strings.Repeat("a", 64)},
	}); err != nil {
		t.Fatalf("正确配置不该失败: %v", err)
	}
}
