// oauth2 授权码（authorization code + PKCE）的**两段式**实现（ADR-143）。
//
// 为什么是两段：授权码流程本质上有一次人在浏览器的往返，而 loom 是"一次调用一个进程"。
// 一段式（一条命令等回调）在终端里能用，但 headless/异地浏览器就断了。所以拆成：
//
//	loom http auth -i <id> --action start    → 给 URL（并把 state/verifier 落进 0600 pending 文件）
//	（人在浏览器里授权；回调打回 127.0.0.1:<redirect_port>）
//	loom http auth -i <id> --action finish   → 收 code、换令牌、写 token 文件（0600）
//	loom http auth -i <id> --action status    → 令牌在不在、什么时候过期
//
// finish 有两种收 code 的方式：本机监听回调（默认），或 `--code <粘贴的码>`（异地浏览器）。
// 之后所有请求按 `auth: oauth2-authcode` 读 token 文件加 `Authorization: Bearer`；
// **不做自动 refresh**（docs/13 的决策）：令牌过期就是 AUTHORIZATION_FAILED，重跑上面两条命令。
//
// 归属：OAuth 与 HTTP 是同一种协议家族的事实，放插件；宿主不认识 authorize_url / PKCE。
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/waylondev/loom/sdk/types"
)

// authcodePlan 是 instance 级的授权码声明（config 平铺键）。
type authcodePlan struct {
	authorizeURL string
	tokenURL     string
	clientID     string
	clientSecret string
	scope        string
	redirectPort int
	tokenFile    string
	pendingFile  string
	basicSecret  bool
}

// pendingAuth 是两段之间的**唯一**交接物：state 与 PKCE verifier。
//
// 它必须落盘（跨进程），因此和 token 文件同级对待：0600、原子替换、只在 start 写、
// finish 读后即删。里面没有任何"已签发的权限"，只有一次未完成的授权请求。
type pendingAuth struct {
	State       string `json:"state"`
	Verifier    string `json:"verifier"`
	RedirectURI string `json:"redirect_uri"`
	Authorize   string `json:"authorize_url"`
	CreatedAt   string `json:"created_at"`
	ExpiresAt   string `json:"expires_at"`
}

// tokenFile 是调用侧唯一读取的凭据载体（明文 access/refresh token，0600）。
type tokenFile struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type,omitempty"`
	Scope        string `json:"scope,omitempty"`
	ExpiresAt    string `json:"expires_at"`
	TokenURL     string `json:"token_url"`
}

// buildAuthCode 解析 auth=oauth2-authcode 的声明面。
//
// 必填：authorize_url / token_url / client_id / token_file；client_secret 可空
// （PKCE 公共客户端），但 client_auth=basic/body 时仍要求它——"配了却不生效"比"没配"难查。
func buildAuthCode(p map[string]string) (*authcodePlan, []string, error) {
	if strings.ToLower(strings.TrimSpace(p["auth"])) != "oauth2-authcode" {
		return nil, nil, nil
	}
	plan := &authcodePlan{
		authorizeURL: strings.TrimSpace(p["authorize_url"]),
		tokenURL:     strings.TrimSpace(p["token_url"]),
		clientID:     strings.TrimSpace(p["client_id"]),
		clientSecret: p["client_secret"],
		scope:        strings.TrimSpace(p["scope"]),
		tokenFile:    strings.TrimSpace(p["token_file"]),
	}
	plan.pendingFile = strings.TrimSpace(p["pending_file"])
	if plan.pendingFile == "" && plan.tokenFile != "" {
		plan.pendingFile = plan.tokenFile + ".pending"
	}

	for k, v := range map[string]string{
		"authorize_url": plan.authorizeURL, "token_url": plan.tokenURL,
		"client_id": plan.clientID, "token_file": plan.tokenFile,
	} {
		if v == "" {
			return nil, nil, types.E(types.ErrBadArgument, "auth=oauth2-authcode 需要 "+k)
		}
	}
	for k, v := range map[string]string{"authorize_url": plan.authorizeURL, "token_url": plan.tokenURL} {
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, nil, types.E(types.ErrBadArgument, k+" 必须是绝对的 http(s) URL: "+v)
		}
	}
	if !filepath.IsAbs(plan.tokenFile) {
		// 写在哪必须由用户说清：拿进程 cwd 拼相对路径会让"令牌写到了哪儿"取决于调用目录。
		return nil, nil, types.E(types.ErrBadArgument, "token_file 必须是绝对路径: "+plan.tokenFile)
	}

	port := 8787
	if raw := strings.TrimSpace(p["redirect_port"]); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > 65535 {
			return nil, nil, types.E(types.ErrBadArgument, "redirect_port 必须是 1-65535: "+raw)
		}
		port = n
	}
	plan.redirectPort = port

	clientAuth := strings.ToLower(strings.TrimSpace(p["client_auth"]))
	switch clientAuth {
	case "", "body", "post", "client_secret_post":
		clientAuth = "body"
	case "basic", "header", "client_secret_basic":
		plan.basicSecret = true
		clientAuth = "basic"
	case "none":
		// 公共客户端：只靠 PKCE。配了 secret 却又说 none 是自相矛盾的声明，直接拒。
		if plan.clientSecret != "" {
			return nil, nil, types.E(types.ErrBadArgument,
				"client_auth=none 但配了 client_secret：要么用 basic/body，要么把 secret 去掉（谁是事实源不能靠猜）")
		}
	default:
		return nil, nil, types.E(types.ErrBadArgument, "未知 client_auth: "+clientAuth+"（可用 body|basic|none）")
	}
	// body/basic 形态没有 secret 就是一次必然 401 的往返：提前说，别让用户以为在等浏览器。
	if plan.clientSecret == "" && clientAuth != "none" {
		return nil, nil, types.E(types.ErrBadArgument,
			"auth=oauth2-authcode 需要 client_secret（公共客户端请显式配 client_auth=none）")
	}

	var secrets []string
	if plan.clientSecret != "" {
		secrets = append(secrets, plan.clientSecret)
	}
	return plan, secrets, nil
}

// redirectURI 是回调地址：固定 127.0.0.1（监听只在环回口，不对外暴露）。
func (a *authcodePlan) redirectURI() string {
	return "http://127.0.0.1:" + strconv.Itoa(a.redirectPort) + "/callback"
}

// loadToken 读 token 文件。缺失/损坏/过期都是**调用侧**的错，不是连接错。
func (a *authcodePlan) loadToken() (tokenFile, error) {
	var tf tokenFile
	b, err := os.ReadFile(a.tokenFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return tf, types.E(types.ErrAuthorizationFailed,
				"没有令牌："+a.tokenFile+"（先 loom http auth --action start 再 --action finish）")
		}
		return tf, types.E(types.ErrAuthorizationFailed, "读 token_file 失败: "+err.Error())
	}
	if err := json.Unmarshal(b, &tf); err != nil {
		return tf, types.E(types.ErrAuthorizationFailed, "token_file 不是合法 JSON: "+err.Error())
	}
	if strings.TrimSpace(tf.AccessToken) == "" {
		return tf, types.E(types.ErrAuthorizationFailed, "token_file 里没有 access_token")
	}
	return tf, nil
}

// expired 按 expires_at 判定（留 30s 余量：跳过期的令牌等于没发）。
func (tf tokenFile) expired(now time.Time) bool {
	if tf.ExpiresAt == "" {
		return false // 没给有效期就不猜（OAuth2 允许无 expires_in）
	}
	t, err := time.Parse(time.RFC3339, tf.ExpiresAt)
	if err != nil {
		return false
	}
	return now.Add(30 * time.Second).After(t)
}

// authAction 是 capability `http.auth` 的实现（start / finish / status）。
func (in *instance) authAction(ctx context.Context, params map[string]any) (any, error) {
	if in.ac == nil {
		return nil, types.E(types.ErrBadArgument,
			"http.auth 需要实例 config 配 auth: oauth2-authcode（当前不是授权码模式）")
	}
	action := strings.ToLower(strings.TrimSpace(str(params["action"])))
	switch action {
	case "start":
		return in.authStart()
	case "finish":
		return in.authFinish(ctx, strings.TrimSpace(str(params["code"])))
	case "status":
		return in.authStatus(), nil
	case "logout":
		return in.authLogout()
	default:
		return nil, types.E(types.ErrBadArgument, "action 必须是 start|finish|status|logout，收到 "+action)
	}
}

// authStart 生成 state + PKCE，落盘 pending，返回可直接打开的 URL。
func (in *instance) authStart() (any, error) {
	state, err := randHex(16)
	if err != nil {
		return nil, types.E(types.ErrBadArgument, "生成 state 失败: "+err.Error())
	}
	verifier, err := randB64(32)
	if err != nil {
		return nil, types.E(types.ErrBadArgument, "生成 PKCE verifier 失败: "+err.Error())
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	au, err := url.Parse(in.ac.authorizeURL)
	if err != nil {
		return nil, types.E(types.ErrBadArgument, err.Error())
	}
	q := au.Query()
	q.Set("response_type", "code")
	q.Set("client_id", in.ac.clientID)
	q.Set("redirect_uri", in.ac.redirectURI())
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	if in.ac.scope != "" {
		q.Set("scope", in.ac.scope)
	}
	au.RawQuery = q.Encode()

	now := time.Now()
	p := pendingAuth{
		State: state, Verifier: verifier, RedirectURI: in.ac.redirectURI(),
		Authorize: au.String(), CreatedAt: now.UTC().Format(time.RFC3339),
		ExpiresAt: now.Add(10 * time.Minute).UTC().Format(time.RFC3339),
	}
	if err := writeJSON0600(in.ac.pendingFile, p); err != nil {
		return nil, types.E(types.ErrBadArgument, "写 pending 文件失败: "+err.Error())
	}
	return map[string]any{
		"action":        "start",
		"authorize_url": au.String(), // 明文 URL（只含 state/challenge，不含凭据）
		"redirect_uri":  in.ac.redirectURI(),
		"pending_file":  in.ac.pendingFile,
		"expires_at":    p.ExpiresAt,
		"next": "先执行 loom http auth -i <id> --action finish（它在本机 redirect_uri 上等回调），" +
			"再在浏览器打开 authorize_url 完成授权；浏览器不在本机时，改用 --action finish --code <授权码>",
	}, nil
}

// authFinish 收 code → 换令牌 → 写 token 文件（0600）。code 为空则本机监听回调。
func (in *instance) authFinish(ctx context.Context, code string) (any, error) {
	p, err := readPending(in.ac.pendingFile)
	if err != nil {
		return nil, err
	}
	if exp, perr := time.Parse(time.RFC3339, p.ExpiresAt); perr == nil && time.Now().After(exp) {
		return nil, types.E(types.ErrAuthorizationFailed,
			"pending 已过期（"+p.ExpiresAt+"）：重新跑 --action start（授权请求不跨窗口复用）")
	}
	if code == "" {
		got, lerr := in.waitCallback(ctx, p)
		if lerr != nil {
			return nil, lerr
		}
		code = got
	}
	tf, terr := in.exchange(ctx, p, code)
	if terr != nil {
		return nil, terr
	}
	if err := writeJSON0600(in.ac.tokenFile, tf); err != nil {
		return nil, types.E(types.ErrBadArgument, "写 token_file 失败: "+err.Error())
	}
	_ = os.Remove(in.ac.pendingFile) // 一次授权只换一次码：pending 用完即删
	res := map[string]any{
		"action":      "finish",
		"token_file":  in.ac.tokenFile,
		"expires_at":  tf.ExpiresAt,
		"scope":       tf.Scope,
		"token_type":  tf.TokenType,
		"has_refresh": tf.RefreshToken != "",
		"note":        "令牌已落盘（0600），之后按 auth: oauth2-authcode 直接调用；过期不会自动续（重跑 start/finish）",
	}
	return res, nil
}

// waitCallback 在本机环回口等一次回调（只接受 /callback 且 state 对得上）。
func (in *instance) waitCallback(ctx context.Context, p pendingAuth) (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(in.ac.redirectPort))
	if err != nil {
		return "", types.E(types.ErrBadArgument,
			"无法监听 127.0.0.1:"+strconv.Itoa(in.ac.redirectPort)+"（端口被占用？可用 redirect_port 换一个，或改用 --code 粘贴授权码）: "+err.Error())
	}
	defer ln.Close()

	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second}
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		if e := q.Get("error"); e != "" {
			msg := e
			if d := q.Get("error_description"); d != "" {
				msg += ": " + d
			}
			fmt.Fprint(w, "授权失败："+msg+"（可以关闭本页，回到终端看原因）")
			select {
			case done <- result{err: types.E(types.ErrAuthorizationFailed, "授权端点返回 "+msg)}:
			default:
			}
			return
		}
		// state 必须与 start 时一致：否则这是别人构造的回调（CSRF/串号）。
		if q.Get("state") != p.State {
			fmt.Fprint(w, "state 不匹配，已拒绝（可以关闭本页）")
			select {
			case done <- result{err: types.E(types.ErrAuthorizationFailed,
				"回调的 state 与 start 时不一致（可能不是本次授权的回调）；重新跑 --action start")}:
			default:
			}
			return
		}
		if c := q.Get("code"); c != "" {
			fmt.Fprint(w, "授权完成，可以关闭本页回到终端。")
			select {
			case done <- result{code: c}:
			default:
			}
			return
		}
		http.Error(w, "缺少 code", http.StatusBadRequest)
	})

	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	select {
	case r := <-done:
		return r.code, r.err
	case <-ctx.Done():
		return "", types.E(types.ErrTimeout,
			"等回调超时（"+in.ac.redirectURI()+"）：可加大 --timeout，或改用 --code <授权码> 粘贴")
	}
}

// exchange 用 code + verifier 换令牌（PKCE 的 verifier 必须与 start 时同一个）。
func (in *instance) exchange(ctx context.Context, p pendingAuth, code string) (tokenFile, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", p.RedirectURI)
	form.Set("client_id", in.ac.clientID)
	form.Set("code_verifier", p.Verifier)
	if !in.ac.basicSecret && in.ac.clientSecret != "" {
		form.Set("client_secret", in.ac.clientSecret)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, in.ac.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenFile{}, types.E(types.ErrBadArgument, err.Error())
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if in.ac.basicSecret {
		req.SetBasicAuth(in.ac.clientID, in.ac.clientSecret)
	}
	resp, err := in.client.Do(req)
	if err != nil {
		return tokenFile{}, types.E(in.errCode(ctx), in.redact(err.Error()))
	}
	defer resp.Body.Close()
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if rerr != nil {
		return tokenFile{}, types.E(in.errCode(ctx), in.redact(rerr.Error()))
	}
	text := in.redact(string(raw))
	if resp.StatusCode/100 != 2 {
		// token 端点的 error/error_description 就是最好的文档（与 client_credentials 同一口径）。
		return tokenFile{}, types.E(types.ErrAuthorizationFailed,
			"token 端点返回 "+strconv.Itoa(resp.StatusCode)+": "+text)
	}
	var payload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		Scope        string `json:"scope"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return tokenFile{}, types.E(types.ErrAuthorizationFailed,
			"token 端点回的不是 JSON: "+err.Error()+" | "+text)
	}
	if payload.AccessToken == "" {
		return tokenFile{}, types.E(types.ErrAuthorizationFailed, "token 端点没有返回 access_token: "+text)
	}
	tf := tokenFile{
		AccessToken: payload.AccessToken, RefreshToken: payload.RefreshToken,
		TokenType: payload.TokenType, Scope: payload.Scope, TokenURL: in.ac.tokenURL,
	}
	if payload.ExpiresIn > 0 {
		tf.ExpiresAt = time.Now().Add(time.Duration(payload.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
	}
	if tf.Scope == "" {
		tf.Scope = in.ac.scope
	}
	return tf, nil
}

// authLogout 删掉令牌（和未完成授权）。凭据的"清除"必须是一条命令而不是"你自己去 rm 那个文件"——
// 文件路径是实现细节，让调用方去删它等于把实现细节写进使用者的大脑（也是删错的开始）。
func (in *instance) authLogout() (any, error) {
	removed := []string{}
	for _, p := range []string{in.ac.tokenFile, in.ac.pendingFile} {
		if p == "" {
			continue
		}
		if err := os.Remove(p); err == nil {
			removed = append(removed, p)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, types.E(types.ErrBadArgument, "删除 "+p+" 失败: "+err.Error())
		}
	}
	return map[string]any{
		"action":     "logout",
		"token_file": in.ac.tokenFile,
		"removed":    removed,
		"present":    false,
		"pending":    false,
		"note":       "令牌已删除；下次调用需要重新 --action start / --action finish",
	}, nil
}

// authStatus 是只读视图：令牌在不在、什么时候过期、pending 还开着吗。**不回显令牌**。
func (in *instance) authStatus() any {
	out := map[string]any{
		"action":       "status",
		"token_file":   in.ac.tokenFile,
		"redirect_uri": in.ac.redirectURI(),
	}
	if tf, err := in.ac.loadToken(); err == nil {
		out["present"] = true
		out["expires_at"] = tf.ExpiresAt
		out["expired"] = tf.expired(time.Now())
		out["has_refresh"] = tf.RefreshToken != ""
		if tf.Scope != "" {
			out["scope"] = tf.Scope
		}
	} else {
		out["present"] = false
		out["reason"] = err.Error() // 只说"为什么没有"，不给令牌
	}
	if p, err := readPending(in.ac.pendingFile); err == nil {
		out["pending"] = true
		out["pending_expires_at"] = p.ExpiresAt
		out["authorize_url"] = p.Authorize
	} else {
		out["pending"] = false
	}
	return out
}

// ---- 小工具（都在本文件：授权码流程的私有约定不该扩散） ----

func randHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", b), nil
}

func randB64(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// writeJSON0600 原子写 + 0600：令牌与 pending 都是"只能本人读"的文件。
func writeJSON0600(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readPending(path string) (pendingAuth, error) {
	var p pendingAuth
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return p, types.E(types.ErrBadArgument,
				"没有待完成的授权（"+path+"）：先跑 --action start")
		}
		return p, types.E(types.ErrBadArgument, "读 pending 失败: "+err.Error())
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, types.E(types.ErrBadArgument, "pending 不是合法 JSON: "+err.Error())
	}
	if p.State == "" || p.Verifier == "" {
		return p, types.E(types.ErrBadArgument, "pending 缺 state/verifier（重新跑 --action start）")
	}
	return p, nil
}
