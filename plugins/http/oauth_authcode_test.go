package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	loomtest "github.com/waylondev/loom/sdk/testing"
	"github.com/waylondev/loom/sdk/types"
)

// authCodeEnv 起一个真 token 端点 + 真资源端点，并建好授权码实例（ADR-143）。
type authCodeEnv struct {
	h        types.Handler
	dir      string
	port     int
	api      *httptest.Server
	gotAuth  []string
	tokenReq url.Values
	expires  int
}

func newAuthCodeEnv(t *testing.T) *authCodeEnv {
	t.Helper()
	env := &authCodeEnv{dir: t.TempDir(), expires: 3600}
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		env.tokenReq = r.PostForm
		if r.PostForm.Get("grant_type") != "authorization_code" || r.PostForm.Get("code_verifier") == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_request","error_description":"缺 code_verifier"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token":"at-123","refresh_token":"rt-9","token_type":"Bearer","scope":"read","expires_in":%d}`, env.expires)
	}))
	t.Cleanup(as.Close)

	env.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.gotAuth = append(env.gotAuth, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer at-123" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"no"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(env.api.Close)

	// 端口：先占再放，拿一个空出来的（回调监听要真端口，不能 0）。
	ln, err := netListenLocal()
	if err != nil {
		t.Fatalf("拿空闲端口: %v", err)
	}
	env.port = ln

	env.h = loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	params := map[string]string{
		"base_url":      env.api.URL,
		"auth":          "oauth2-authcode",
		"authorize_url": as.URL + "/authorize",
		"token_url":     as.URL + "/token",
		"client_id":     "cid",
		"client_secret": "csecret",
		"scope":         "read",
		"redirect_port": strconv.Itoa(env.port),
		"token_file":    filepath.Join(env.dir, "token.json"),
	}
	if err := env.h.Connect(context.Background(), "ac", types.ConnConfig{Params: params}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	return env
}

func (e *authCodeEnv) invoke(t *testing.T, cap string, p map[string]any) map[string]any {
	t.Helper()
	res, err := e.h.Invoke(context.Background(), "ac", cap, p)
	if err != nil {
		t.Fatalf("%s: %v", cap, err)
	}
	obj, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("%s: result 不是对象（%T）", cap, res)
	}
	return obj
}

// TestAuthCodeStartPKCE：start 给出的 URL 必须带 S256 challenge / state / redirect_uri，
// 且 pending 文件是 0600——它虽然不含凭据，但换码能力等价于凭据。
func TestAuthCodeStartPKCE(t *testing.T) {
	env := newAuthCodeEnv(t)
	out := env.invoke(t, "http.auth", map[string]any{"action": "start"})

	raw, _ := out["authorize_url"].(string)
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("authorize_url 不可解析: %v", err)
	}
	q := u.Query()
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" {
		t.Fatalf("不是授权码+PKCE: %s", raw)
	}
	if len(q.Get("code_challenge")) == 0 || len(q.Get("state")) < 16 {
		t.Fatalf("challenge/state 缺失: %s", raw)
	}
	if q.Get("redirect_uri") != "http://127.0.0.1:"+strconv.Itoa(env.port)+"/callback" {
		t.Fatalf("redirect_uri 不对: %s", q.Get("redirect_uri"))
	}
	if q.Get("scope") != "read" || q.Get("client_id") != "cid" {
		t.Fatalf("scope/client_id 不对: %s", raw)
	}
	if strings.Contains(raw, "csecret") {
		t.Fatalf("授权 URL 里不该出现 client_secret: %s", raw)
	}

	pending := filepath.Join(env.dir, "token.json.pending")
	st, err := os.Stat(pending)
	if err != nil {
		t.Fatalf("pending 未落盘: %v", err)
	}
	// 0600 是 POSIX 语义；Windows 上 Go 的权限位由 ACL 继承决定（写了 0600 也不生效），
	// 所以只在非 Windows 断言它（Windows 只断言"文件在、内容对"）。
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("pending 权限 = %v，期望 0600", st.Mode().Perm())
	}
	if out["expires_at"] == "" || out["next"] == "" {
		t.Fatalf("start 出参缺 expires_at/next: %v", out)
	}
}

// TestAuthCodeFinishWithCode：粘贴授权码这条路（异地浏览器）——换码、落盘、随后请求带 Bearer。
func TestAuthCodeFinishWithCode(t *testing.T) {
	env := newAuthCodeEnv(t)
	pending := env.invoke(t, "http.auth", map[string]any{"action": "start"})
	au, _ := url.Parse(pending["authorize_url"].(string))

	fin := env.invoke(t, "http.auth", map[string]any{"action": "finish", "code": "the-code"})
	if fin["has_refresh"] != true {
		t.Fatalf("应带回 refresh_token: %v", fin)
	}
	if env.tokenReq.Get("code") != "the-code" || env.tokenReq.Get("client_id") != "cid" {
		t.Fatalf("换码表单不对: %v", env.tokenReq)
	}
	if env.tokenReq.Get("client_secret") != "csecret" {
		t.Fatalf("client_auth=body 应带 secret: %v", env.tokenReq)
	}
	if env.tokenReq.Get("redirect_uri") != au.Query().Get("redirect_uri") {
		t.Fatalf("换码的 redirect_uri 必须与授权时一致: %v", env.tokenReq)
	}

	tf := filepath.Join(env.dir, "token.json")
	st, err := os.Stat(tf)
	if err != nil {
		t.Fatalf("token_file 未落盘: %v", err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("token_file 权限 = %v，期望 0600", st.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(env.dir, "token.json.pending")); !os.IsNotExist(err) {
		t.Fatalf("finish 后 pending 应删除: %v", err)
	}
	if strings.Contains(fmt.Sprint(fin), "at-123") {
		t.Fatalf("finish 回显了令牌: %v", fin)
	}

	// 之后的普通请求带 Bearer（读 token_file，不做进程内缓存）。
	got := env.invoke(t, "http.get", map[string]any{"path": "/x"})
	if got["status"] != 200 {
		t.Fatalf("status=%v body=%v", got["status"], got["body"])
	}
	if len(env.gotAuth) != 1 || env.gotAuth[0] != "Bearer at-123" {
		t.Fatalf("Authorization 不对: %v", env.gotAuth)
	}

	st2 := env.invoke(t, "http.auth", map[string]any{"action": "status"})
	if st2["present"] != true || st2["expired"] != false || st2["pending"] != false {
		t.Fatalf("status 视图不对: %v", st2)
	}
}

// TestAuthCodeCallback：本机监听回调这条路——真发一个 GET 到 /callback。
func TestAuthCodeCallback(t *testing.T) {
	env := newAuthCodeEnv(t)
	env.invoke(t, "http.auth", map[string]any{"action": "start"})

	// finish 会先起监听再等回调：并发地打回调（真 TCP，不是直接调 handler）。
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := env.h.Invoke(ctx, "ac", "http.auth", map[string]any{"action": "finish"})
		done <- err
	}()

	state := pendingState(t, env)
	var resp *http.Response
	var err error
	for i := 0; i < 100; i++ { // 等监听起来（最多 ~5s）
		resp, err = http.Get("http://127.0.0.1:" + strconv.Itoa(env.port) + "/callback?code=cb-code&state=" + url.QueryEscape(state))
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("打回调失败: %v", err)
	}
	resp.Body.Close()

	if err := <-done; err != nil {
		t.Fatalf("finish: %v", err)
	}
	if env.tokenReq.Get("code") != "cb-code" {
		t.Fatalf("回调的 code 没被用上: %v", env.tokenReq)
	}
}

// pendingState 从 pending 文件里读 state（回调必须带对，否则会被拒）。
func pendingState(t *testing.T, env *authCodeEnv) string {
	t.Helper()
	p, err := readPending(filepath.Join(env.dir, "token.json.pending"))
	if err != nil {
		t.Fatalf("读 pending: %v", err)
	}
	return p.State
}

// TestAuthCodeStateMismatch：state 不对的回调必须拒，且不能去换码（那是串号/CSRF）。
func TestAuthCodeStateMismatch(t *testing.T) {
	env := newAuthCodeEnv(t)
	env.invoke(t, "http.auth", map[string]any{"action": "start"})

	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := env.h.Invoke(ctx, "ac", "http.auth", map[string]any{"action": "finish"})
		done <- err
	}()

	var err error
	for i := 0; i < 100; i++ {
		var resp *http.Response
		resp, err = http.Get("http://127.0.0.1:" + strconv.Itoa(env.port) + "/callback?code=x&state=wrong")
		if err == nil {
			resp.Body.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("打回调失败: %v", err)
	}
	err = <-done
	if err == nil {
		t.Fatal("state 不匹配却成功了")
	}
	pe, ok := err.(*types.PluginError) // types.PluginError 的 Error() 是指针接收者
	if !ok || pe.Code != types.ErrAuthorizationFailed {
		t.Fatalf("期望 AUTHORIZATION_FAILED，得到 %v", err)
	}
	if len(env.tokenReq) != 0 {
		t.Fatalf("state 不匹配还去换了码: %v", env.tokenReq)
	}
}

// TestAuthCodeTokenExpiredAndMissing：过期/缺失都是 AUTHORIZATION_FAILED + 可照做的修法。
func TestAuthCodeTokenExpiredAndMissing(t *testing.T) {
	env := newAuthCodeEnv(t)
	ctx := context.Background()

	// 缺失
	_, err := env.h.Invoke(ctx, "ac", "http.get", map[string]any{"path": "/x"})
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrAuthorizationFailed || !strings.Contains(pe.Message, "auth --action start") {
		t.Fatalf("缺令牌应给 AUTHORIZATION_FAILED + 修法，得到 %v", err)
	}
	if len(env.gotAuth) != 0 {
		t.Fatal("没有令牌时不该发请求")
	}

	// 过期（expires_at 已过）
	exp := tokenFile{AccessToken: "old", ExpiresAt: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)}
	if err := writeJSON0600(filepath.Join(env.dir, "token.json"), exp); err != nil {
		t.Fatalf("写 token: %v", err)
	}
	_, err = env.h.Invoke(ctx, "ac", "http.get", map[string]any{"path": "/x"})
	pe, ok = err.(*types.PluginError)
	if !ok || pe.Code != types.ErrAuthorizationFailed || !strings.Contains(pe.Message, "过期") {
		t.Fatalf("过期应给 AUTHORIZATION_FAILED + 过期提示，得到 %v", err)
	}
	if len(env.gotAuth) != 0 {
		t.Fatal("令牌过期时不该发请求")
	}
}

// TestAuthCodeLogout：清除凭据是一条命令，而不是"自己去 rm 那个文件"。
func TestAuthCodeLogout(t *testing.T) {
	env := newAuthCodeEnv(t)
	env.invoke(t, "http.auth", map[string]any{"action": "start"})
	env.invoke(t, "http.auth", map[string]any{"action": "finish", "code": "c1"})
	// 再开一次授权，让 pending 也在（logout 要把"令牌 + 未完成授权"一起清）
	env.invoke(t, "http.auth", map[string]any{"action": "start"})

	out := env.invoke(t, "http.auth", map[string]any{"action": "logout"})
	removed, _ := out["removed"].([]string)
	if len(removed) != 2 || out["present"] != false {
		t.Fatalf("logout 应删掉 token + pending 两个文件: %v", out)
	}
	for _, p := range removed {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s 还在: %v", p, err)
		}
	}
	// 删干净之后再调用：exit 7 且给出重跑哪两条（不静默退化成匿名请求）
	_, err := env.h.Invoke(context.Background(), "ac", "http.get", map[string]any{"path": "/x"})
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrAuthorizationFailed {
		t.Fatalf("logout 后应 AUTHORIZATION_FAILED，得到 %v", err)
	}
	if len(env.gotAuth) != 0 {
		t.Fatal("logout 后不该发出请求")
	}
	// 幂等：再 logout 一次不报错、removed 为空
	out2 := env.invoke(t, "http.auth", map[string]any{"action": "logout"})
	if r2, _ := out2["removed"].([]string); len(r2) != 0 {
		t.Fatalf("重复 logout 应幂等（removed 为空）: %v", out2)
	}
}

// TestAuthCodeRequiresConfig：没配授权码的实例调用 http.auth 要说清缺什么（不是 not implemented）。
func TestAuthCodeRequiresConfig(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	if err := h.Connect(context.Background(), "plain", types.ConnConfig{Params: map[string]string{"base_url": srv.URL}}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_, err := h.Invoke(context.Background(), "plain", "http.auth", map[string]any{"action": "start"})
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrBadArgument || !strings.Contains(pe.Message, "oauth2-authcode") {
		t.Fatalf("期望 BAD_ARGUMENT 指向 auth: oauth2-authcode，得到 %v", err)
	}
}

// TestAuthCodeBadConfig：token_file 必须绝对路径；公共客户端必须显式 client_auth=none。
func TestAuthCodeBadConfig(t *testing.T) {
	// token_file 用真实的绝对路径（`/tmp/x.json` 在 Windows 上不是绝对路径，会把
	// 每个用例都变成"token_file 必须绝对路径"，掩盖真正要验的那条）。
	base := map[string]string{
		"base_url": "https://api.example.com", "auth": "oauth2-authcode",
		"authorize_url": "https://as.example.com/a", "token_url": "https://as.example.com/t",
		"client_id": "cid", "client_secret": "s",
		"token_file": filepath.Join(t.TempDir(), "x.json"),
	}
	cases := []struct {
		name string
		mut  func(map[string]string)
		want string
	}{
		{"相对路径", func(m map[string]string) { m["token_file"] = "x.json" }, "绝对路径"},
		{"缺 authorize_url", func(m map[string]string) { delete(m, "authorize_url") }, "authorize_url"},
		{"无 secret 且非 none", func(m map[string]string) { delete(m, "client_secret") }, "client_secret"},
		{"none 却带 secret", func(m map[string]string) { m["client_auth"] = "none" }, "client_auth=none"},
		{"坏端口", func(m map[string]string) { m["redirect_port"] = "70000" }, "redirect_port"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := map[string]string{}
			for k, v := range base {
				m[k] = v
			}
			c.mut(m)
			_, _, err := buildAuthCode(m)
			pe, ok := err.(*types.PluginError)
			if !ok || pe.Code != types.ErrBadArgument || !strings.Contains(pe.Message, c.want) {
				t.Fatalf("期望 BAD_ARGUMENT 含 %q，得到 %v", c.want, err)
			}
		})
	}
	// 公共客户端（client_auth=none 且无 secret）合法
	m := map[string]string{}
	for k, v := range base {
		m[k] = v
	}
	delete(m, "client_secret")
	m["client_auth"] = "none"
	if _, _, err := buildAuthCode(m); err != nil {
		t.Fatalf("公共客户端应合法: %v", err)
	}
}

// netListenLocal 拿一个 127.0.0.1 上空出来的端口号（回调监听要真端口，不能 :0）。
func netListenLocal() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}
