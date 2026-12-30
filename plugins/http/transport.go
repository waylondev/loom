// Command loom-plugin-http-raw 是 kind=http 的第一个驱动（ADR-059）：
// 通用 HTTP/REST 传输，**不依赖任何 OpenAPI 文档**。
//
// 能力面只有两个（写审计要能静态分类，见 ADR-059 §决策 1）：
//
//	http.get   只发 GET   → audit_class=read
//	http.send  任意方法    → audit_class=write（方法名是入参数据，不是编译期分支）
//
// 三条刻意的边界：
//
//   - **4xx/5xx/3xx 是数据不是错误**：信封 ok、result.status 如实返回，由 agent
//     决定下一步。把 404 当异常会让 Nexus 那类"用 404 遮掩未授权"的系统永远调不通，
//     而宿主没有能力判断"这个 404 意味着什么"（AGENTS §1.1）。
//   - **不重试、不跟随重定向、无 cookie jar**：一次调用一次请求（ADR-009/010）。
//     3xx 带 Location 原样返回，跳不跳由 agent 决定。
//     唯一例外是 preflight 的前置往返（ADR-067）：令牌与它所属的会话必须同行，
//     jar 只存在于本进程、只服务该 instance，不落盘、不跨调用。
//   - **凭据不许出现在任何 result/error 里**（I4 的唯一例外是密文→`***`）。
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/waylondev/loom/sdk/types"
)

const (
	kind    = "http"
	driver  = "raw"
	version = "0.9.0"
	// sdkVersion 取共享常量（ADR-057：manifest 的 sdk_version 不得手写，避免两处漂移）。
	sdkVersion = types.SDKVersion

	defaultMaxBytes = 1 << 20 // 1 MiB：单次信封能装下的合理上限

	// drainLimit 是"截断后仍愿读掉"的剩余字节上限：读干净才能复用连接，
	// 但不能因为对端发 10GB 就把内存/时间赔进去（超出就丢弃连接，下轮重连）。
	drainLimit = 256 << 10

	// maxResponseHeaderBytes 是响应头硬上限：body 有界、头也必须界内，
	// 否则一个恶意/异常的网关就能用巨量头把信封撑爆。
	maxResponseHeaderBytes = 256 << 10
)

// manifest 与 internal/registry.Manifest 的 json 标签一致（04 §3）。
type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"`
	OutputSchemas map[string]json.RawMessage `json:"output_schemas,omitempty"`
	// ADR-043：http.send 走任意方法（含 POST/PUT/PATCH/DELETE），是唯一的写能力。
	WriteCapabilities []string `json:"write_capabilities,omitempty"`
}

// ---- 实例（每个 instance 的连接、认证与前置策略） ----

// authPlan 是一条认证的最终形态：要么注入头，要么注入 query。
// 认证的"维度拆解"（材料/派生/位置/前置/失败语义）见 ADR-059；这里是位置与派生的结果。
type authPlan struct {
	header map[string]string
	query  map[string]string
}

// oauth2Plan 是 client_credentials 这一种授权的静态部分（ADR-065）。
//
// 只做一件事：拿一个 access_token，注入 `Authorization: Bearer <token>`。刷新、过期、
// 401 重取都由实例在进程内管；不落盘、不共享（loom 每 instance 一进程，进程即缓存域）。
type oauth2Plan struct {
	tokenURL     string
	clientID     string
	clientSecret string
	scope        string
	audience     string
	basicSecret  bool       // true = client_secret_basic（Authorization: Basic），false = 放在表单里
	extra        url.Values // token_params：允许任意附加表单字段（Auth0 audience、SAP resource 等）
}

// instance 是一个 http 实例的请求上下文（base_url + 认证 + 网络客户端）。
// 无连接语义（HTTP 是无状态协议），Connect 只做参数解析与客户端构造。
type instance struct {
	base       *url.URL
	client     *http.Client
	auth       authPlan
	preflight  string // "" | "jenkins-crumb"
	crumbField string
	crumb      string     // 已取得的前置令牌（进程内缓存，仅本 instance）
	crumbMu    sync.Mutex // 保护 crumb/crumbField：并发写会在 -race 下报数据竞争
	secrets    []string
	// defHeaders / defQuery 是 instance 级的默认请求头与查询参数（config 里声明，逐请求可覆盖）。
	// 存在的理由：GitHub 要 Accept + X-GitHub-Api-Version、内网网关常要 X-*，这类
	// "整站一致"的头不该让 agent 每次调用都手抄一遍；而写进 config 却不生效，
	// 属于最坏的一种——调用方以为声明过了。所以要么生效，要么连接期报错。
	defHeaders map[string]string
	defQuery   url.Values
	// spec 是 OpenAPI/Swagger 派生的 operation 索引（ADR-125）；未声明 spec 时为空。
	// 它在 Connect 时一次性建立：之后每个 `http.<operationId>` 调用只做"参数 → 请求"，
	// 不再碰磁盘（一次命令一个进程，本来也只需要读一次）。
	spec *specIndex
	// oauth2（client_credentials）的进程内令牌：只在 auth=oauth2 时非空。
	oauth *oauth2Plan
	// ac 是 auth=oauth2-authcode 的声明（ADR-143）；令牌按请求读 token_file，不做进程缓存——
	// 两段式授权随时可能在另一个进程里刷新，缓存只会让"刚授权却还是旧令牌"。
	ac     *authcodePlan
	tokMu  sync.Mutex
	tok    string
	tokExp time.Time
}

// impl 实现 types.Handler（ADR-041 唯一接口）。
type impl struct {
	mu    sync.Mutex
	insts map[string]*instance
}

func (h *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	in, err := newInstance(cfg)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.insts[instanceID] = in
	h.mu.Unlock()
	return nil
}

func (h *impl) Close(ctx context.Context, instanceID string) error {
	h.mu.Lock()
	in, ok := h.insts[instanceID]
	delete(h.insts, instanceID)
	h.mu.Unlock()
	if ok {
		// 释放 keep-alive 连接：进程不退出时不该一直挂着对端。
		in.client.CloseIdleConnections()
	}
	return nil
}

func (h *impl) get(instanceID string) (*instance, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	in, ok := h.insts[instanceID]
	if !ok {
		return nil, types.E(types.ErrUnknownInstance, "instance "+instanceID+" 未连接（Connect 未执行）")
	}
	return in, nil
}

func (h *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	in, err := h.get(instanceID)
	if err != nil {
		return nil, err
	}
	switch capability {
	case "http.get":
		// GET 语义无 body（RFC 9110：GET 的 payload 无定义语义）。静默丢弃是最坏的选择：
		// agent 会以为发过了。要带 body 发 GET，就走 http.send --method GET（显式声明）。
		if b, _ := params["body"].(string); b != "" {
			return nil, types.E(types.ErrBadArgument,
				"http.get 不接受 body（GET 是读能力）；要带 body 发 GET 请用 http.send --method GET")
		}
		// 同一条规矩覆盖 form/multipart：GET 的 payload 无定义语义（RFC 9110），
		// 静默丢弃 = agent 以为文件已经传上去了。
		for _, k := range []string{"form", "multipart"} {
			if m, _ := params[k].(map[string]any); len(m) > 0 {
				return nil, types.E(types.ErrBadArgument,
					"http.get 不接受 --"+strings.ReplaceAll(k, "_", "-")+"（GET 是读能力）；要带请求体请用 http.send --method GET")
			}
			if raw, ok := params[k].(string); ok && strings.TrimSpace(raw) != "" {
				return nil, types.E(types.ErrBadArgument,
					"http.get 不接受 --"+strings.ReplaceAll(k, "_", "-")+"（GET 是读能力）；要带请求体请用 http.send --method GET")
			}
		}
		return in.do(ctx, http.MethodGet, params)
	case "http.auth":
		return in.authAction(ctx, params)
	case "http.send":
		method, err := methodOf(params)
		if err != nil {
			return nil, err
		}
		return in.do(ctx, method, params)
	default:
		// spec 派生的能力（ADR-125）：http.<operationId>。
		// 能力名与 operation 的对应关系写在**声明**里（config.capabilities），这里只按
		// 名字查表；查不到就是"这个实例没有这个能力"，不是"我们不支持"。
		if op, ok := in.specOp(capability); ok {
			return in.invokeOp(ctx, op, params)
		}
		if in.spec == nil {
			// 声明面说这个实例有该能力，但实例没配 config.spec：请求根本无从还原
			// （没有 method/path）。把"缺哪个键"说出来，比 not implemented 有用得多。
			return nil, types.E(types.ErrServiceNotAvailable, capability+
				" 需要实例配置 config.spec（spec 派生能力的请求参数只能来自 spec）")
		}
		return nil, types.E(types.ErrServiceNotAvailable,
			capability+" 不在 config.spec 的 operation 索引里（声明与 spec 可能不是同一份；重跑 spec 并同步 spec_sha256）")
	}
}

// specOp 按能力名查 operation（无 spec 或未命中返回 false）。
func (in *instance) specOp(capability string) (*specOp, bool) {
	if in.spec == nil {
		return nil, false
	}
	if !strings.HasPrefix(capability, "http.") {
		return nil, false
	}
	op, ok := in.spec.Ops[strings.TrimPrefix(capability, "http.")]
	return op, ok
}

// methodOf 取并校验方法名。
//
// 刻意不做方法白名单（§1.1：驱动支持什么，loom 就支持什么）；只做**格式校验**——
// 方法名必须是一个 HTTP token。这不是"替用户把关"，而是防止方法名里的 CRLF
// 把请求拆成两个（那是请求走私，不是能力边界）。
func methodOf(params map[string]any) (string, error) {
	raw, _ := params["method"].(string)
	m := strings.ToUpper(strings.TrimSpace(raw))
	if m == "" {
		return "", types.E(types.ErrBadArgument, "缺少 method")
	}
	for _, r := range m {
		if !(r >= 'A' && r <= 'Z') && r != '-' && r != '_' {
			return "", types.E(types.ErrBadArgument, "method 不是合法的 HTTP token: "+raw)
		}
	}
	return m, nil
}

// ---- 建连：参数 → 实例 ----

// instanceKeys 是本插件认的实例配置键（config: 下面那一层）。
//
// 宿主只校验 instance 顶层的键，`config:` 里的拼写错误会一路传到这里被静默忽略——而
// `spec_sha256` 拼错等于**漂移检测没开**。flag 层早已定过口径（ADR-118：拼错的键不会被
// 静默忽略），配置层不该更宽松（ADR-131）。
var instanceKeys = map[string]string{
	"base_url":      "目标地址（或顶层 dsn）",
	"headers":       "每次请求都带的头（JSON 对象）",
	"query":         "每次请求都带的查询参数（JSON 对象）",
	"preflight":     "请求前置动作（none|jenkins-crumb）",
	"insecure":      "true/false，跳过 TLS 校验（仅自签调试）",
	"spec":          "OpenAPI 文档路径（spec 派生能力的来源）",
	"spec_sha256":   "spec 摘要；与声明不一致即 fail-closed",
	"proxy":         "代理地址（支持 sock5/http）",
	"ca_file":       "私有 CA（PEM）",
	"client_cert":   "mTLS 客户端证书",
	"client_key":    "mTLS 客户端私钥",
	"auth":          "认证方式（basic/bearer/header/query/oauth2/oauth2-authcode）",
	"username":      "basic 用户名",
	"password":      "basic 密码",
	"token":         "bearer/header/query 令牌",
	"header_name":   "header 认证的字段名",
	"query_name":    "query 认证的参数名",
	"token_url":     "oauth2 token 端点",
	"client_id":     "oauth2 client id",
	"client_secret": "oauth2 client secret",
	"scope":         "oauth2 scope",
	"audience":      "oauth2 audience",
	"client_auth":   "oauth2 客户端认证方式",
	"token_params":  "oauth2 token 请求附加参数（JSON 对象）",
	// 授权码（ADR-143）：两段式人工授权，凭据落在 token_file。
	"authorize_url": "oauth2-authcode 授权端点（浏览器打开）",
	"token_file":    "oauth2-authcode 令牌落盘路径（绝对路径，0600）",
	"pending_file":  "oauth2-authcode 两段之间的 state/verifier 临时文件（默认 <token_file>.pending）",
	"redirect_port": "oauth2-authcode 本机回调端口（默认 8787，仅监听 127.0.0.1）",
}

func checkInstanceKeys(p map[string]string) error {
	var bad []string
	for k := range p {
		if _, ok := instanceKeys[k]; !ok {
			bad = append(bad, k)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	known := make([]string, 0, len(instanceKeys))
	for k := range instanceKeys {
		known = append(known, k)
	}
	sort.Strings(known)
	return types.E(types.ErrBadArgument, "config 里有本插件不认识的键: "+strings.Join(bad, ", ")+
		"（认识的有: "+strings.Join(known, ", ")+"）；拼错的键不会被静默忽略")
}

func newInstance(cfg types.ConnConfig) (*instance, error) {
	p := cfg.Params
	if err := checkInstanceKeys(p); err != nil {
		return nil, err
	}

	raw := strings.TrimSpace(p["base_url"])
	if raw == "" {
		raw = strings.TrimSpace(cfg.DSN) // dsn 与 base_url 同义（04 §4.3 的 DSN 惯例）
	}
	if raw == "" {
		return nil, types.E(types.ErrConnectFailed, "instance 缺少 base_url（config.base_url 或 dsn）")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, types.E(types.ErrConnectFailed, err.Error()) // 原文透传（I4）
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, types.E(types.ErrConnectFailed, "base_url 必须是 http(s)://host[:port][/prefix]")
	}

	auth, secrets, err := buildAuth(p)
	if err != nil {
		return nil, err
	}
	oauth, osecrets, err := buildOAuth2(p)
	if err != nil {
		return nil, err
	}
	ac, asecrets, err := buildAuthCode(p)
	if err != nil {
		return nil, err
	}
	if ac != nil {
		oauth = nil // auth 只有一个值，两者不可能同时成立；保留显式互斥，避免双来源
	}
	if oauth != nil {
		// auth=oauth2 时不再叠加，否则会出现两个 Authorization 来源（后者静默覆盖前者）。
		if len(auth.header) > 0 || len(auth.query) > 0 {
			return nil, types.E(types.ErrBadArgument, "auth=oauth2 不能与 basic/bearer/header/query 同时声明")
		}
		secrets = append(secrets, osecrets...)
	}

	// instance 级默认头/查询参数：config 里的嵌套结构被宿主序列化成 JSON 字符串
	// （session.connConfig 的平面化约定），这里解回来。声明错就连接期报错，不静默丢弃。
	defHeaders, err := headerMapFromConfig(p["headers"])
	if err != nil {
		return nil, err
	}
	defQuery, err := queryFromConfig(p["query"])
	if err != nil {
		return nil, err
	}

	pre := strings.ToLower(strings.TrimSpace(p["preflight"]))
	switch pre {
	case "", "none":
		pre = ""
	case "jenkins-crumb":
	default:
		return nil, types.E(types.ErrBadArgument, "未知 preflight: "+pre+"（可用 none|jenkins-crumb）")
	}

	insecure := false
	if v := strings.TrimSpace(p["insecure"]); v != "" {
		b, perr := strconv.ParseBool(v)
		if perr != nil {
			return nil, types.E(types.ErrBadArgument, "insecure 只接受 true/false: "+v)
		}
		insecure = b
	}

	tr := http.DefaultTransport.(*http.Transport).Clone()
	// 不自动协商 gzip（与 curl 默认一致，ADR-099）：Go 传输层默认会偷偷加
	// `Accept-Encoding: gzip` 并自动解压，然后抹掉 Content-Encoding——agent 看到的
	// 字节与请求头都对不上"服务端到底返回了什么"。要压缩就由调用方在 headers 里
	// 显式传 Accept-Encoding，那时响应体按字节原样返回（压缩流不是合法 UTF-8，
	// 会走 encoding=base64）。
	tr.DisableCompression = true

	// 响应头有界（与 body 的 max_bytes 同构：都不给对端放大信封的机会）。
	tr.MaxResponseHeaderBytes = maxResponseHeaderBytes
	if err := applyProxy(tr, p); err != nil {
		return nil, err
	}

	tc := tr.TLSClientConfig
	if tc == nil {
		tc = &tls.Config{}
	} else {
		tc = tc.Clone()
	}
	touched, err := applyTLS(tc, p, insecure)
	if err != nil {
		return nil, err
	}
	if touched {
		tr.TLSClientConfig = tc
	}
	secrets = append(secrets, asecrets...)
	in := &instance{
		base: u,
		client: &http.Client{
			Transport: tr,
			Timeout:   cfg.Timeout, // 0 = 无客户端超时，由宿主 ctx deadline 兜底
			// 不跟随重定向：3xx 是数据，跳不跳归 agent（ADR-059）。
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			// 只有需要前置往返时才带 jar：Jenkins 的 crumb 绑在 JSESSIONID 上，
			// 两次往返必须同会话，否则真机一律 "No valid crumb"（ADR-067）。
			Jar: preflightJar(pre),
		},
		auth:       auth,
		oauth:      oauth,
		ac:         ac,
		preflight:  pre,
		secrets:    secrets,
		defHeaders: defHeaders,
		defQuery:   defQuery,
	}
	// spec（ADR-125）：声明了才读；读不到/摘要不符都在 Connect 期报错——
	// 这里不是"调用参数错了"，而是"这个实例的声明与磁盘上的 spec 不是同一份"，
	// 越早说越好（agent 拿到的是一条能照做的修法，而不是之后某个 404）。
	if err := in.loadSpec(p); err != nil {
		return nil, err
	}
	return in, nil
}

// loadSpec 按 instance.config 读 spec 并校验摘要。
//
//	config.spec         spec 文件路径（绝对路径最稳；相对路径按插件进程当前目录解析）
//	config.spec_sha256  生成声明时的摘要；给了就必须相符（防止 spec 换了、声明没换）
func (in *instance) loadSpec(p map[string]string) error {
	path := strings.TrimSpace(p["spec"])
	if path == "" {
		return nil
	}
	idx, err := loadSpec(path)
	if err != nil {
		return err
	}
	if want := strings.TrimSpace(p["spec_sha256"]); want != "" && !strings.EqualFold(want, idx.SHA256) {
		return types.E(types.ErrGeneric, fmt.Sprintf(
			"spec 与能力声明不是同一份：config.spec_sha256=%s，磁盘上 %s 的摘要是 %s；请重新生成能力声明（loom-plugin-http-raw spec --file %s）",
			want, path, idx.SHA256, path))
	}
	in.spec = idx
	return nil
}

// applyProxy 决定出站走不走代理（三态，全部显式，不靠猜）。
//
//	未声明            → 沿用环境变量（企业内网 http_proxy/https_proxy 的通行惯例）
//	none|off|direct   → 直连（即使环境里有 proxy 变量也不理）
//	http://host:port  → 固定代理（连企业的 PAC/固定网关）
func applyProxy(tr *http.Transport, p map[string]string) error {
	switch v := strings.ToLower(strings.TrimSpace(p["proxy"])); v {
	case "":
		// DefaultTransport 的 Proxy 就是 ProxyFromEnvironment，保持不动。
		tr.Proxy = http.ProxyFromEnvironment
	case "none", "off", "direct":
		tr.Proxy = nil
	default:
		u, err := url.Parse(p["proxy"])
		if err != nil {
			return types.E(types.ErrBadArgument, "proxy 不是合法 URL: "+err.Error()) // 原文透传（I4）
		}
		if u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" {
			return types.E(types.ErrBadArgument, "proxy 只接受 http/https/socks5: "+u.Scheme)
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return nil
}

// applyTLS 处理"证书信任"这一层：私有 CA、客户端证书（mTLS）、以及显式 insecure。
//
// 三者是正交的，但都落在同一个 *tls.Config 上；返回值表示是否动过它（没动就不覆盖默认）。
// 文件读不到 / PEM 里没有证书 → CONNECT_FAILED + 原始报错（不是"猜一个更友好的错误"）。
func applyTLS(tc *tls.Config, p map[string]string, insecure bool) (bool, error) {
	touched := false

	if ca := strings.TrimSpace(p["ca_file"]); ca != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool() // Windows/精简容器上可能取不到系统池，退化为只信这张 PEM
		}
		pemBytes, rerr := os.ReadFile(ca)
		if rerr != nil {
			return false, types.E(types.ErrConnectFailed, rerr.Error())
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			return false, types.E(types.ErrConnectFailed,
				"ca_file 里没有可用的 PEM 证书: "+ca)
		}
		tc.RootCAs = pool
		touched = true
	}

	certFile, keyFile := strings.TrimSpace(p["client_cert"]), strings.TrimSpace(p["client_key"])
	if certFile != "" || keyFile != "" {
		if certFile == "" || keyFile == "" {
			return false, types.E(types.ErrBadArgument, "mTLS 需要 client_cert 与 client_key 同时给出")
		}
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return false, types.E(types.ErrConnectFailed, err.Error())
		}
		tc.Certificates = append(tc.Certificates, pair)
		tc.MinVersion = maxVersion(tc.MinVersion, tls.VersionTLS12) // 带客户端证书的连接不允许降级
		touched = true
	}

	if insecure {
		// 只关证书校验，不连基线一起丢：否则"自签实例可用"会顺带把 TLS 1.0 放进来。
		tc.InsecureSkipVerify = true
		tc.MinVersion = maxVersion(tc.MinVersion, tls.VersionTLS12)
		touched = true
	}
	return touched, nil
}

// maxVersion 取两者中更高的一档（0 表示"未设置"，视为最低）。
func maxVersion(a, b uint16) uint16 {
	if a > b {
		return a
	}
	return b
}

// buildAuth 把声明式认证参数翻译成"注入哪、注什么"。
//
// 支持 none|basic|bearer|header|query 五种位置/派生组合；不需要任何产品名分支。
func buildAuth(p map[string]string) (authPlan, []string, error) {
	plan := authPlan{header: map[string]string{}, query: map[string]string{}}
	scheme := strings.ToLower(strings.TrimSpace(p["auth"]))
	var secrets []string

	switch scheme {
	case "", "none":
	case "oauth2":
		// 令牌由 oauth2Plan 负责（buildOAuth2 解析、token() 取用），这里不产生静态头。
	case "oauth2-authcode":
		// 令牌由 authcodePlan 负责（两段式授权、token_file 落盘），这里不产生静态头。
	case "basic":
		user, pass := p["username"], p["password"]
		if user == "" || pass == "" {
			return plan, nil, types.E(types.ErrBadArgument, "auth=basic 需要 username 与 password")
		}
		plan.header["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
		secrets = append(secrets, pass)
	case "bearer":
		tok := p["token"]
		if tok == "" {
			return plan, nil, types.E(types.ErrBadArgument, "auth=bearer 需要 token")
		}
		plan.header["Authorization"] = "Bearer " + tok
		secrets = append(secrets, tok)
	case "header":
		tok := p["token"]
		if tok == "" {
			return plan, nil, types.E(types.ErrBadArgument, "auth=header 需要 token")
		}
		name := strings.TrimSpace(p["header_name"])
		if name == "" {
			name = "X-Api-Key"
		}
		if !validHeaderName(name) {
			return plan, nil, types.E(types.ErrBadArgument, "header_name 不是合法的 HTTP 头名: "+name)
		}
		plan.header[name] = tok
		secrets = append(secrets, tok)
	case "query":
		tok := p["token"]
		if tok == "" {
			return plan, nil, types.E(types.ErrBadArgument, "auth=query 需要 token")
		}
		name := strings.TrimSpace(p["query_name"])
		if name == "" {
			name = "api_key"
		}
		plan.query[name] = tok
		secrets = append(secrets, tok)
	default:
		return plan, nil, types.E(types.ErrBadArgument, "未知 auth: "+scheme+"（可用 none|basic|bearer|header|query）")
	}
	return plan, secrets, nil
}

// buildOAuth2 解析 client_credentials 的声明面（ADR-065）。
//
// 只在 auth=oauth2 时返回非 nil：其余 auth 值一律返回 nil，不解析、不生效。
// 必填项缺失 → BAD_ARGUMENT（fail-closed，不猜不退化，I8）。
func buildOAuth2(p map[string]string) (*oauth2Plan, []string, error) {
	if strings.ToLower(strings.TrimSpace(p["auth"])) != "oauth2" {
		return nil, nil, nil
	}
	plan := &oauth2Plan{extra: url.Values{}}
	// oauth2 只认 client_credentials 的四个键：混着 static token / 用户名密码 → 拒绝，
	// 否则"配了却没生效"就会变成最难查的一类问题（ADR-059 的同一理由）。
	if p["token"] != "" || p["username"] != "" || p["password"] != "" {
		return nil, nil, types.E(types.ErrBadArgument,
			"auth=oauth2 不接受 token / username / password（令牌由 token_url 派生）")
	}
	plan.tokenURL = strings.TrimSpace(p["token_url"])
	plan.clientID = strings.TrimSpace(p["client_id"])
	plan.clientSecret = p["client_secret"]
	plan.scope = strings.TrimSpace(p["scope"])
	plan.audience = strings.TrimSpace(p["audience"])

	if plan.tokenURL == "" {
		return nil, nil, types.E(types.ErrBadArgument, "auth=oauth2 需要 token_url")
	}
	if u, err := url.Parse(plan.tokenURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, nil, types.E(types.ErrBadArgument, "token_url 必须是绝对的 http(s) URL: "+plan.tokenURL)
	}
	if plan.clientID == "" || plan.clientSecret == "" {
		return nil, nil, types.E(types.ErrBadArgument, "auth=oauth2 需要 client_id 与 client_secret")
	}

	switch v := strings.ToLower(strings.TrimSpace(p["client_auth"])); v {
	case "", "body", "post", "client_secret_post":
	case "basic", "header", "client_secret_basic":
		plan.basicSecret = true
	default:
		return nil, nil, types.E(types.ErrBadArgument, "未知 client_auth: "+v+"（可用 body|basic）")
	}

	extra, err := queryFromConfig(p["token_params"])
	if err != nil {
		return nil, nil, err
	}
	plan.extra = extra

	return plan, []string{plan.clientSecret}, nil
}

// token 返回可用的 access_token：缓存有效就复用，过期或为空就取一次。
//
// 过期判定留 30s 余量：在网络往返里过期的令牌等于没取（服务端时钟还不一定一致）。
// 没有 expires_in 的响应按 300s 处理，并在下一条 401 时立刻重取（见 do）。
func (in *instance) token(ctx context.Context) (string, error) {
	in.tokMu.Lock()
	defer in.tokMu.Unlock()
	if in.tok != "" && time.Now().Before(in.tokExp) {
		return in.tok, nil
	}
	tok, ttl, err := in.fetchToken(ctx)
	if err != nil {
		return "", err
	}
	in.tok = tok
	in.tokExp = time.Now().Add(ttl)
	return tok, nil
}

// invalidateToken 作废指定令牌（只当作废的正是当前那个时才清，避免并发下把别人刚取的新令牌丢掉）。
func (in *instance) invalidateToken(used string) {
	in.tokMu.Lock()
	defer in.tokMu.Unlock()
	if in.tok == used {
		in.tok, in.tokExp = "", time.Time{}
	}
}

// fetchToken 走一次 token 端点。返回明文 token（**不进任何出参**）与有效期。
//
// 失败语义：非 2xx → CONNECT_FAILED + 端点原始响应体（OAuth2 的 error/error_description
// 就是最好的文档，I4）；网络错误 → CONNECT_FAILED 原文。都不做重试（ADR-009）。
func (in *instance) fetchToken(ctx context.Context) (string, time.Duration, error) {
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", in.oauth.clientID)
	if in.oauth.scope != "" {
		form.Set("scope", in.oauth.scope)
	}
	if in.oauth.audience != "" {
		form.Set("audience", in.oauth.audience)
	}
	for k, vs := range in.oauth.extra {
		for _, v := range vs {
			form.Set(k, v)
		}
	}
	if !in.oauth.basicSecret {
		form.Set("client_secret", in.oauth.clientSecret)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, in.oauth.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, types.E(types.ErrBadArgument, err.Error())
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if in.oauth.basicSecret {
		req.SetBasicAuth(in.oauth.clientID, in.oauth.clientSecret)
	}

	resp, err := in.client.Do(req)
	if err != nil {
		return "", 0, types.E(in.errCode(ctx), in.redact(err.Error()))
	}
	defer resp.Body.Close()
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if rerr != nil {
		return "", 0, types.E(in.errCode(ctx), in.redact(rerr.Error()))
	}
	text := in.redact(string(raw))

	var payload struct {
		AccessToken string          `json:"access_token"`
		TokenType   string          `json:"token_type"`
		ExpiresIn   json.RawMessage `json:"expires_in"`
		Error       string          `json:"error"`
		ErrorDesc   string          `json:"error_description"`
	}
	_ = json.Unmarshal(raw, &payload) // 解析失败交给下面的分支报错，不吞

	if resp.StatusCode/100 != 2 {
		return "", 0, types.E(types.ErrConnectFailed,
			"token_url 返回 "+strconv.Itoa(resp.StatusCode)+": "+text)
	}
	if payload.AccessToken == "" {
		return "", 0, types.E(types.ErrConnectFailed,
			"token_url 响应缺少 access_token: "+text)
	}
	// token_type 只用于校验：OAuth2 规定 Bearer，给了别的类型说明不是我们理解的接口。
	if payload.TokenType != "" && !strings.EqualFold(payload.TokenType, "bearer") {
		return "", 0, types.E(types.ErrConnectFailed,
			"token_url 返回了非 Bearer 令牌（token_type="+payload.TokenType+"）")
	}

	ttl := 300 * time.Second
	if len(payload.ExpiresIn) > 0 {
		var secs float64
		if err := json.Unmarshal(payload.ExpiresIn, &secs); err == nil && secs > 0 {
			ttl = time.Duration(secs) * time.Second
		}
	}
	if ttl > 30*time.Second {
		ttl -= 30 * time.Second // 提前作废，避免"送出时刚好过期"
	}
	return payload.AccessToken, ttl, nil
}

// ---- 请求执行 ----
// stdinBodyLimit 是 `--body -` 允许读入的上限：16 MiB。
// 比它大还走 stdin 的，通常是"把响应体又喂给下一个请求"的链式用法，那种场景应该落到文件。
const stdinBodyLimit = 16 << 20

func (in *instance) do(ctx context.Context, method string, params map[string]any) (any, error) {
	maxBytes, err := maxBytesOf(params)
	if err != nil {
		return nil, err
	}
	// --dry-run 必须在**取凭据之前**决定：oauth2 的令牌与 Jenkins crumb 都是真网络往返，
	// 先 build 再截住会让"不发网络"变成一句谎话（ADR-135 第一条教训的同型问题）。
	dry := truthy(params["dry_run"])

	req, redacted, skipped, err := in.buildRequest(ctx, method, params, dry)
	if err != nil {
		return nil, err
	}

	// 把"将要发出的请求"当结果返回，不碰网络。
	// 为什么不是宿主的事：只有驱动知道 method/URL/body 是怎么拼出来的；宿主对协议零认知。
	if dry {
		return in.dryRun(req, redacted, maxBytes, skipped), nil
	}

	retried := false // OAuth2 的 401 只允许重取+重发各一次

	resp, err := in.client.Do(req)
	if err != nil {
		return nil, types.E(in.errCode(ctx), in.redact(err.Error()))
	}
	// 401 的 OAuth2 语义是"令牌不被接受"（过期/被吊销/发错受众）。只重取一次、只重发一次：
	// 不重试的话，长驻进程里一个短寿命令牌就把后续所有调用锁死；循环重试则是另一个极端
	// （对端一直 401 时会打成 DoS，ADR-009 的一次性语义也不允许）。
	if resp.StatusCode == http.StatusUnauthorized && in.oauth != nil && !retried {
		used := req.Header.Get("Authorization")
		_, _ = io.CopyN(io.Discard, resp.Body, drainLimit)
		_ = resp.Body.Close()
		if len(used) > len("Bearer ") {
			in.invalidateToken(strings.TrimPrefix(used, "Bearer "))
		}
		req2, redacted2, _, berr := in.buildRequest(ctx, method, params, false)
		if berr != nil {
			return nil, berr
		}
		resp, err = in.client.Do(req2)
		if err != nil {
			return nil, types.E(in.errCode(ctx), in.redact(err.Error()))
		}
		redacted, retried = redacted2, true
	}
	defer resp.Body.Close()

	var raw []byte
	truncated := false
	if maxBytes == 0 { // 0 = 不截断（ADR-090）
		raw, err = io.ReadAll(resp.Body)
		if err != nil {
			return nil, types.E(in.errCode(ctx), in.redact(err.Error()))
		}
	} else {
		raw, err = io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
		if err != nil {
			return nil, types.E(in.errCode(ctx), in.redact(err.Error()))
		}
		truncated = len(raw) > maxBytes
		if truncated {
			raw = raw[:maxBytes]
			// 读掉有界剩余：body 没读干净，Transport 只能丢弃这条连接，于是每次截断都重
			// 新握手（TLS 下最贵）。超出 drainLimit 就放弃这条连接，语义不受影响。
			_, _ = io.CopyN(io.Discard, resp.Body, drainLimit)
		}
	}

	body, encoding := bodyOf(raw, truncated)

	// bytes_total：整份响应的字节数。-1 = 未知（chunked 且未读完时对端不给长度）。
	// 没有它，agent 只能看到 size=1048576 和一个合法 JSON 前缀，无法判断"这是残卷"。
	bytesTotal := -1
	if resp.ContentLength >= 0 {
		bytesTotal = int(resp.ContentLength)
	}

	res := map[string]any{
		"status":      resp.StatusCode,
		"headers":     flatHeaders(resp.Header),
		"body":        body,
		"encoding":    encoding,
		"size":        len(raw),
		"truncated":   truncated,
		"bytes_total": bytesTotal,
		"request":     map[string]any{"method": method, "url": redacted},
	}
	// 截断必须自己说出来。宿主会把 result.warnings 提升进信封 warnings（ADR-090）；
	// 不说的话，agent 拿半截 JSON 当完整数据——真机 R4（PyPI orjson，4.5 MB 被切在
	// sha256 中间）就是这么给出错答案的。
	if truncated {
		msg := fmt.Sprintf("响应体被截断：只返回前 %d 字节；对端未声明长度（chunked），总量未知", len(raw))
		if bytesTotal >= 0 {
			msg = fmt.Sprintf("响应体被截断：共 %d 字节，只返回前 %d 字节", bytesTotal, len(raw))
		}
		msg += fmt.Sprintf("（--max-bytes=%d）；要完整内容请提高 --max-bytes，0 表示不截断", maxBytes)
		res["warnings"] = []string{msg}
	} else if bytesTotal < 0 {
		// bytes_total=-1 是"对端没给长度"（chunked/未读完），不是 0 字节。
		// 两个字段并列时最容易读错的就是这一格，所以按 ADR-090 的老规矩自己说出来。
		res["warnings"] = []string{fmt.Sprintf("对端未声明响应长度（chunked），bytes_total=-1；本次实际收到 %d 字节（见 size）", len(raw))}
	}
	// set_cookie 单独给：headers 是 string 映射，多值按 RFC 7230 用 ", " 合并是合法的，
	// 但 Set-Cookie 恰恰不允许合并（值里含 Expires 的逗号），合并后再也拆不回来。
	// 需要 cookie 串联的 agent（登录 → 带 cookie 再调）只看这一个字段。
	if sc := resp.Header.Values("Set-Cookie"); len(sc) > 0 {
		res["set_cookie"] = sc
	}
	return res, nil
}

// dryRun 组装"将要发出的请求"的描述。
//
// 头只给名字与脱敏值：`--dry-run` 是给 agent 与人在**执行前**核对用的，
// 顺手把 Authorization 原文吐出来等于给凭据多开一条泄露路径。
func (in *instance) dryRun(req *http.Request, redacted string, maxBytes int, skipped []string) map[string]any {
	names := make([]string, 0, len(req.Header))
	for k := range req.Header {
		names = append(names, k)
	}
	sort.Strings(names)
	hdr := map[string]any{}
	for _, k := range names {
		hdr[k] = "***"
	}
	// body_bytes 取自请求本身：构造时已把真实字节长度写进 ContentLength（干跑没有
	// Reader，但长度是**已构造**的精确值），不是"再读一遍 body 数出来"。
	bodyLen := 0
	if req.ContentLength > 0 {
		bodyLen = int(req.ContentLength)
	}
	out := map[string]any{
		"dry_run":    true,
		"sent":       false,
		"request":    map[string]any{"method": req.Method, "url": redacted},
		"headers":    hdr,
		"body_bytes": bodyLen,
		"max_bytes":  maxBytes,
		"note":       "--dry-run 只计算请求、不发网络；去掉该 flag 才会真的调用（凭据值一律不回显）",
	}
	if ct := req.Header.Get("Content-Type"); ct != "" {
		out["content_type"] = ct
	}
	// body_kind 让预演能说清"这次发的是哪一份"（原文 / 表单 / multipart），
	// 否则 412 字节的 body 在预演里只是一串数字。
	if ct := req.Header.Get("Content-Type"); ct != "" && bodyLen > 0 {
		switch {
		case strings.HasPrefix(ct, "multipart/form-data"):
			out["body_kind"] = "multipart"
		case strings.HasPrefix(ct, "application/x-www-form-urlencoded"):
			out["body_kind"] = "form"
		default:
			out["body_kind"] = "text"
		}
	}
	if len(skipped) > 0 {
		// 凭据类前置往返在 --dry-run 下**没做**：这是事实，必须说出来，否则预演里少一个
		// Authorization 头会被误读成"这个实例没配认证"。
		out["credentials_skipped"] = skipped
	}
	return out
}

// buildRequest 把能力入参拼成 *http.Request，同时返回**脱敏后**的 URL 供结果回显。
func (in *instance) buildRequest(ctx context.Context, method string, params map[string]any, dry bool) (*http.Request, string, []string, error) {
	path, _ := params["path"].(string)
	if strings.TrimSpace(path) == "" {
		return nil, "", nil, types.E(types.ErrBadArgument, "缺少 path")
	}
	// base_url 是声明式边界（ADR-043/059）：path 只能拼在它后面，不允许自带 scheme 逃逸。
	if strings.Contains(path, "://") {
		return nil, "", nil, types.E(types.ErrBadArgument, "path 必须是相对 base_url 的路径（不能包含 scheme）: "+path)
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	// path 里的查询串：curl 语义（`/createItem?name=x` 是日常写法），在这里切开。
	// 不切的话 "?" 会被当成路径字符编码成 %3F，请求打到另一个资源上——
	// 失败得还很安静（真实 Jenkins 上表现为 404）。fragment 同理必须拒绝：
	// 它永远不会发给服务端，留着只会让"我明明写了"变成一句空话（ADR-068）。
	if i := strings.IndexByte(path, '#'); i >= 0 {
		return nil, "", nil, types.E(types.ErrBadArgument, "path 不能包含 fragment（# 后的内容不会发给服务端）: "+path)
	}
	pathQuery := url.Values{}
	if i := strings.IndexByte(path, '?'); i >= 0 {
		parsed, perr := url.ParseQuery(path[i+1:])
		if perr != nil {
			return nil, "", nil, types.E(types.ErrBadArgument, "path 里的查询串无法解析: "+perr.Error())
		}
		pathQuery = parsed
		path = path[:i]
	}

	q, err := encodeQuery(params["query"])
	if err != nil {
		return nil, "", nil, err
	}
	// 两处都写了同一个键：不猜哪个优先，直接报错（静默覆盖等于替 agent 做决定）。
	for k := range q {
		if _, dup := pathQuery[k]; dup {
			return nil, "", nil, types.E(types.ErrBadArgument,
				"查询参数 "+k+" 同时出现在 path 与 --query 里（请只写一处）")
		}
	}
	for k, vs := range pathQuery {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	for k, vs := range in.defQuery { // instance 默认参数：逐请求声明优先
		if _, exists := q[k]; exists {
			continue
		}
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	for k, v := range in.auth.query { // 认证参数覆盖同名业务参数
		q.Set(k, v)
	}

	u := *in.base
	u.Path = strings.TrimSuffix(u.Path, "/") + path
	u.RawPath = ""
	u.RawQuery = q.Encode()

	// body 归属由能力决定（http.get 在 Invoke 处已拒绝 body）；能走到这里就照发，
	// 不再按方法名静默丢弃 —— "驱动支持什么就发什么"。
	bodyText, _ := params["body"].(string)
	if bodyText == "-" {
		// `--body -` 读标准输入（curl/-F - 的老约定）：管道里的大 JSON 不用先落盘再
		// 拼成一行，agent 侧也少一次转义。上限 16 MiB，超了报错而不是截断发送——
		// 发半截 JSON 换成"对端 400"更难查（ADR-088 同一条口径）。
		raw, rerr := io.ReadAll(io.LimitReader(os.Stdin, stdinBodyLimit+1))
		if rerr != nil {
			return nil, "", nil, types.E(types.ErrBadArgument, "读标准输入失败: "+rerr.Error())
		}
		if len(raw) > stdinBodyLimit {
			return nil, "", nil, types.E(types.ErrBadArgument, fmt.Sprintf(
				"--body - 读到的标准输入超过 %d 字节上限（不在 stdin 里发大文件，用 --body 路径外的办法）", stdinBodyLimit))
		}
		bodyText = string(raw)
	}

	// 三种请求体形态（原文 / urlencoded / multipart）在这里定稿：互斥关系与文件读取都在
	// buildBody 里判（ADR-138）。干跑也要**先构造**——body_bytes 与 Content-Type 是预演
	// 的两条核心读数，靠"大概算一下"对不上真实发送。
	shape, berr := buildBody(params, bodyText)
	if berr != nil {
		return nil, "", nil, berr
	}

	var body io.Reader
	if !dry && len(shape.bytes) > 0 {
		body = bytes.NewReader(shape.bytes)
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, "", nil, types.E(types.ErrBadArgument, err.Error())
	}
	if len(shape.bytes) > 0 {
		// 干跑时没有 Reader，也要把长度写进请求：预演的 body_bytes 由它派生，
		// 而不是"再读一遍 body"（那会把 dry-run 变成一次真实的文件读取 + 计数）。
		req.ContentLength = int64(len(shape.bytes))
	}

	hdr, err := headerMap(params["headers"])
	if err != nil {
		return nil, "", nil, err
	}
	for k, v := range in.defHeaders { // instance 默认头：逐请求声明优先（请求后写覆盖）
		req.Header.Set(k, v)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	ct, _ := params["content_type"].(string)
	if shape.contentType != "" {
		// form/multipart 的 Content-Type 由编码方式决定（boundary 就在里面），
		// 不接受调用方再给一个（buildBody 已拒）。
		ct = shape.contentType
	} else if ct == "" && len(shape.bytes) > 0 {
		ct = "application/json" // 有 body 无声明时按 JSON：绝大多数 REST 的默认
	}
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	for k, v := range in.auth.header { // 认证头覆盖 agent 传入的同名头（凭据归插件）
		req.Header.Set(k, v)
	}
	var skipped []string
	if in.oauth != nil {
		if dry {
			skipped = append(skipped, "oauth2 令牌（--dry-run 不取令牌：那是一次真网络往返）")
		} else {
			// 令牌在这里取（懒取 + 进程内缓存）；取不到就是本次调用的失败，绝不发一个没有凭据的请求。
			tok, terr := in.token(ctx)
			if terr != nil {
				return nil, "", nil, terr
			}
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}

	if in.ac != nil {
		if dry {
			skipped = append(skipped, "oauth2 授权码令牌（--dry-run 不读 token_file：它可能已过期）")
		} else {
			// 每次请求读一次 token_file（ADR-143）：过期/缺失都当"还没授权"，不偷偷用旧令牌。
			tf, terr := in.ac.loadToken()
			if terr != nil {
				return nil, "", nil, terr
			}
			if tf.expired(time.Now()) {
				return nil, "", nil, types.E(types.ErrAuthorizationFailed,
					"令牌已于 "+tf.ExpiresAt+" 过期（不自动续）：重跑 --action start 与 --action finish")
			}
			req.Header.Set("Authorization", "Bearer "+tf.AccessToken)
		}
	}

	if in.preflight == "jenkins-crumb" && method != http.MethodGet && method != http.MethodHead {
		if dry {
			skipped = append(skipped, "Jenkins CSRF crumb（--dry-run 不取 crumb）")
		} else if err := in.ensureCrumb(ctx, req); err != nil {
			return nil, "", nil, err
		}
	}
	return req, in.redact(u.String()), skipped, nil
}

// preflightJar 决定本次 instance 的客户端是否带 cookie 容器（ADR-067）。
//
// 只有 preflight 才需要：令牌与它所属的会话是同一条链上的两半，
// 分开就只剩"令牌看起来对、但服务端说无效"。其余路径保持无 jar——
// 无状态的默认面不为一个前置往返让步。
func preflightJar(pre string) http.CookieJar {
	if pre != "jenkins-crumb" {
		return nil
	}
	jar, err := cookiejar.New(nil) // nil = 不落盘的纯内存实现
	if err != nil {
		return nil // cookiejar.New(nil) 不会失败；真失败时退回无 jar 的行为
	}
	return jar
}

// ensureCrumb 取得 Jenkins CSRF token 并附加到本次请求（ADR-059 的"前置往返"维度）。
//
// 只在需要时取一次，并在本进程内缓存；GET/HEAD 不触发（它们不需要 crumb）。
// 加锁是因为 RPC 可以并发进来：两个写请求同时首取会都去打 crumbIssuer，
// 并且对 crumb/crumbField 构成数据竞争（-race 会直接报）。
func (in *instance) ensureCrumb(ctx context.Context, req *http.Request) error {
	in.crumbMu.Lock()
	defer in.crumbMu.Unlock()
	if in.crumb == "" {
		u := *in.base
		u.Path = strings.TrimSuffix(u.Path, "/") + "/crumbIssuer/api/json"
		u.RawQuery = ""
		cr, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return types.E(types.ErrBadArgument, err.Error())
		}
		for k, v := range in.auth.header {
			cr.Header.Set(k, v)
		}
		resp, err := in.client.Do(cr)
		if err != nil {
			return types.E(in.errCode(ctx), in.redact(err.Error()))
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return types.E(types.ErrConnectFailed,
				"crumbIssuer 返回 "+strconv.Itoa(resp.StatusCode)+"（Jenkins 要求 API token 且未关闭 CSRF 时才会走到这里）")
		}
		var payload struct {
			Crumb             string `json:"crumb"`
			CrumbRequestField string `json:"crumbRequestField"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&payload); err != nil {
			return types.E(types.ErrConnectFailed, in.redact(err.Error()))
		}
		if payload.Crumb == "" || payload.CrumbRequestField == "" {
			return types.E(types.ErrConnectFailed, "crumbIssuer 响应缺少 crumb/crumbRequestField")
		}
		in.crumb, in.crumbField = payload.Crumb, payload.CrumbRequestField
	}
	req.Header.Set(in.crumbField, in.crumb)
	return nil
}

// ---- 入参归一 ----

// decodeConfigJSON 解 config 里的 JSON 字符串值（宿主把嵌套结构平面化成 JSON）。
// 空值 → nil（未声明）；解析失败 → BAD_ARGUMENT + 原始语法错误（I4）。
func decodeConfigJSON(raw string) (any, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil, types.E(types.ErrBadArgument, err.Error())
	}
	return v, nil
}

func headerMapFromConfig(raw string) (map[string]string, error) {
	v, err := decodeConfigJSON(raw)
	if err != nil {
		return nil, err
	}
	return headerMap(v)
}

func queryFromConfig(raw string) (url.Values, error) {
	v, err := decodeConfigJSON(raw)
	if err != nil {
		return nil, err
	}
	return encodeQuery(v)
}

// maxBytesOf 解析响应体读取上限。
//
// `0` = 不截断（ADR-090）：agent 要下载资产/校验摘要时必须能拿全整份，而旧语义
// 「必须 > 0」让它没有任何办法表达"别截断"——真机试 `--max-bytes 0` 直接
// BAD_ARGUMENT。负数仍是参数错误（不是"无限"的另一种写法）。
func maxBytesOf(params map[string]any) (int, error) {
	v, ok := params["max_bytes"]
	if !ok || v == nil {
		return defaultMaxBytes, nil
	}
	n, ok := asInt(v)
	if !ok {
		return 0, types.E(types.ErrBadArgument, "max_bytes 必须是整数（0 表示不截断）")
	}
	if n < 0 {
		return 0, types.E(types.ErrBadArgument, "max_bytes 必须是整数（0 表示不截断）")
	}
	return n, nil
}

func asInt(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case int64:
		return int(t), true
	case float64:
		return int(t), true
	case json.Number:
		n, err := t.Int64()
		return int(n), err == nil
	}
	return 0, false
}

// encodeQuery 把 object 入参转成有序 query（url.Values.Encode 按键排序，确定性）。
func encodeQuery(v any) (url.Values, error) {
	q := url.Values{}
	obj, ok := v.(map[string]any)
	if !ok || obj == nil {
		return q, nil
	}
	for k, raw := range obj {
		vals, err := scalarStrings(raw)
		if err != nil {
			return nil, types.E(types.ErrBadArgument, "query."+k+": "+err.Error())
		}
		for _, s := range vals {
			q.Add(k, s)
		}
	}
	return q, nil
}

func scalarStrings(v any) ([]string, error) {
	switch t := v.(type) {
	case nil:
		return nil, nil
	case string:
		return []string{t}, nil
	case bool:
		return []string{strconv.FormatBool(t)}, nil
	case float64:
		return []string{strconv.FormatFloat(t, 'f', -1, 64)}, nil
	case int:
		return []string{strconv.Itoa(t)}, nil
	case int64:
		return []string{strconv.FormatInt(t, 10)}, nil
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			ss, err := scalarStrings(e)
			if err != nil {
				return nil, err
			}
			out = append(out, ss...)
		}
		return out, nil
	}
	return nil, fmt.Errorf("不支持的值类型 %T（只接受字符串/数字/布尔或它们的数组）", v)
}

func headerMap(v any) (map[string]string, error) {
	obj, ok := v.(map[string]any)
	if !ok || obj == nil {
		return map[string]string{}, nil
	}
	out := map[string]string{}
	for k, raw := range obj {
		if !validHeaderName(k) {
			return nil, types.E(types.ErrBadArgument, "不是合法的 HTTP 头名: "+k)
		}
		ss, err := scalarStrings(raw)
		if err != nil {
			return nil, types.E(types.ErrBadArgument, "headers."+k+": "+err.Error())
		}
		for _, s := range ss {
			if strings.ContainsAny(s, "\r\n") {
				return nil, types.E(types.ErrBadArgument, "headers."+k+" 含 CR/LF")
			}
		}
		out[k] = strings.Join(ss, ", ")
	}
	return out, nil
}

// validHeaderName 按 RFC 7230 token 判定头名（防止 CRLF 注入）。
func validHeaderName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("!#$%&'*+-.^_`|~", r):
		default:
			return false
		}
	}
	return true
}

// ---- 出参构造 ----

// flatHeaders 把响应头摊成小写键的字符串表（多值以 ", " 连接，与 HTTP 语义一致）。
func flatHeaders(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k, vs := range h {
		out[strings.ToLower(k)] = strings.Join(vs, ", ")
	}
	return out
}

// bodyOf 决定 body 的编码：UTF-8 合法就给原文，否则 base64（不丢字节、不猜）。
func bodyOf(raw []byte, truncated bool) (string, string) {
	if utf8.Valid(raw) {
		if truncated { // 截断可能切在多字节字符中间，回退到最后一个完整字符
			raw = trimToValidUTF8(raw)
		}
		return string(raw), "utf8"
	}
	return base64.StdEncoding.EncodeToString(raw), "base64"
}

func trimToValidUTF8(b []byte) []byte {
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return b
}

// ---- 错误与脱敏 ----

func (in *instance) errCode(ctx context.Context) types.ErrorCode {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return types.ErrTimeout
	case errors.Is(ctx.Err(), context.Canceled):
		return types.ErrCancelled
	}
	return types.ErrConnectFailed
}

// redact 把凭据明文替换为 ***（I4 的唯一例外）。Result 与 error 都必须过一遍。
func (in *instance) redact(s string) string {
	for _, secret := range in.secrets {
		if len(secret) < 3 { // 太短的值（如 "a"）替换会污染正常文本，跳过
			continue
		}
		s = strings.ReplaceAll(s, secret, "***")
		s = strings.ReplaceAll(s, url.QueryEscape(secret), "***")
	}
	return s
}
