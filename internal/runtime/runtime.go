// Package runtime 管理插件子进程生命周期（ADR-010 进程模型 + 05 §3.2 环境最小化）。
//
// 本包**直接使用 hashicorp/go-plugin 官方客户端**（ADR-085）：
// 宿主不再自研 wire 兼容层。历史原因（N3「空载 <10MB」体积门禁）已在
// ADR-085 撤销——那条门禁逼着宿主复刻 go-plugin 的握手/流序/broker 协议，
// 与 §4「Library-First / 组合优于自研」直接冲突；门禁去掉后，宿主与其他
// Go 程序一样，用官方库说话。
//
// 保留的宿主侧职责（这些**不是**协议实现，是产品语义）：
//   - 环境最小化：SkipHostEnv=true + 白名单（T9/05 §3.2），插件看不到宿主 LOOM_* 与凭据变量；
//   - stdout 纪律（ADR-006）：插件 stdout 只允许 JSON 信封行，任何额外输出判 PLUGIN_CRASHED；
//   - SDK 版本握手（04 §3.3）：插件声明的 sdk_version 必须等于宿主常量。
package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/rpc"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	hplugin "github.com/hashicorp/go-plugin"
	sdkclient "github.com/waylondev/loom/sdk/client"
	"github.com/waylondev/loom/sdk/types"
)

const (
	apiProtocolVersion = types.ProtocolVersion // 握手协议版本（api）
	pluginName         = types.PluginName      // Dispenser 键："loom"
	startTimeout       = 15 * time.Second
)

// Client 包装一个插件进程实例（每 instance 独立进程；ADR-010）。
type Client struct {
	plugin string            // 日志/审计名（kind-driver）
	bin    string            // 插件二进制路径
	pc     *hplugin.Client   // 官方客户端（进程 + 连接生命周期）
	rpc    *sdkclient.Client // 业务 rpc 客户端（dispense 后）
	stop   *pluginStdout     // ADR-006 校验器（插件 stdout 全量）
	mu     sync.Mutex
	done   bool
}

// Options 是 spawn 选项。
type Options struct {
	// Bin 是插件二进制绝对路径。
	Bin string

	// PluginName 是 "kind-driver"（日志/审计用）。
	PluginName string

	// ExtraEnv 是注入插件的最小环境白名单（凭据 env:VAR 解析后注入，
	// 或以 KEY=VALUE 形式注入资产；绝不注入宿主的 os.Environ()）。
	ExtraEnv []string
}

// inheritEnvKeys 是唯一允许继承给插件进程的宿主环境变量名（T9 / 05 §3.2.M）。
//
// 原则：只保留**运行时必需**的定位类变量（可执行文件查找、临时目录、家目录），
// 与"业务/安全"相关的变量一律不透传——`LOOM_*`、
// `env:VAR` 凭据的 VAR 名、证书变量都不在表内。业务参数一律经
// ConnConfig（RPC）传递，不借道环境变量。
//
// 例外是**代理变量**（ADR-059）：企业内网的出站几乎都要经代理，剥掉它们
// 会让 http 插件的"未声明 proxy = 沿用环境"变成一句空话（只能直连，必然超时）。
// 这几个变量不含凭据——凭据在 URL 里的写法（user:pass@proxy）不会被 `env:` 引用，
// 因此不构成 T9 意义上的泄漏面。
var inheritEnvKeys = []string{
	"PATH", "PATHEXT", // 子进程查找工具链
	"SYSTEMROOT", "WINDIR", "SystemDrive", // Windows 系统目录（DLL 解析）
	"TEMP", "TMP", "TMPDIR", // 临时目录
	"HOME", "USERPROFILE", // 家目录（TLS 证书/known_hosts 等）
	"LANG", "LC_ALL", // 日志本地化（不影响语义）
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", // 出站代理（Go 的 ProxyFromEnvironment 约定）
	"http_proxy", "https_proxy", "no_proxy",
}

// MinimalEnv 构造插件进程的最小环境：白名单继承 + 调用方显式注入的 extra。
//
// 宿主自身的 `os.Environ()` **绝不**整体传递（M4/T9 验收：插件
// `/proc/<pid>/environ` 读不到 `env:VAR` 凭据与 `LOOM_*`）。
//
// 与 go-plugin 的分工：ClientConfig.SkipHostEnv=true 让库**不**追加
// os.Environ()，库自己追加的只有 magic cookie 与 PLUGIN_* 端口/版本变量。
func MinimalEnv(extra []string) []string {
	env := make([]string, 0, len(inheritEnvKeys)+len(extra))
	for _, k := range inheritEnvKeys {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			env = append(env, k+"="+v)
		}
	}
	env = append(env, extra...)
	return env
}

// ---- stdout 监听（ADR-006） ----

// pluginStdout 是插件 stdout 的校验器：只允许 JSON 信封行。
//
// go-plugin 客户端把插件 stdout（协议行之后被 swap 成 mux stdstream[0]）
// 转发到 ClientConfig.SyncStdout，本类型即该 writer：按行校验、容忍任意分片。
// 非 `{` 开头的一律记污染（首个污染行原文用于报错）。
type pluginStdout struct {
	mu      sync.Mutex
	invalid bool
	pollute string
	buf     strings.Builder
	n       int64     // 累计写入次数（静默判定用）
	last    time.Time // 最后一次写入时刻
}

// Write 实现 io.Writer（按行校验，容忍任意分片）。
func (m *pluginStdout) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.n++
	m.last = time.Now()
	m.buf.Write(p)
	// 逐行取出校验（保留剩余在 buf）
	for {
		raw := m.buf.String()
		idx := strings.IndexByte(raw, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimRight(raw[:idx], "\r")
		rest := raw[idx+1:]
		m.buf.Reset()
		m.buf.WriteString(rest)
		if strings.TrimSpace(line) == "" {
			continue
		}
		// 插件 stdout 只能是信封 JSON 行；任何非 JSON 文本 = 污染（ADR-006）
		if !strings.HasPrefix(strings.TrimSpace(line), "{") {
			if !m.invalid {
				m.invalid = true
				m.pollute = line
			}
		}
	}
	return len(p), nil
}

// EnvelopeOnly 报告是否检测到非信封 stdout。
func (m *pluginStdout) EnvelopeOnly() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.invalid
}

// RejectReason 返回污染内容（脱敏后）。
func (m *pluginStdout) RejectReason() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pollute
}

// waitQuiet 等待写入静默 idle（最多 max）。
//
// 为什么不用"等 EOF"：官方客户端的 stdout 转发是 RPCClient 内部的 copy
// goroutine，宿主拿不到"流已排空"的信号（旧自研客户端靠 io.Copy 的 EOF，
// 那段代码已随 ADR-085 删除）。真正的排空由 DrainStdout 在 Kill **之前**做，
// 这里的静默窗口只兜"Kill 期间还在到的尾字节"（ADR-124）。
func (m *pluginStdout) Count() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.n
}

func (m *pluginStdout) waitQuiet(idle, max time.Duration) bool {
	deadline := time.Now().Add(max)
	var seen int64
	quietSince := time.Now()
	for {
		time.Sleep(20 * time.Millisecond)
		m.mu.Lock()
		n := m.n
		m.mu.Unlock()
		if n != seen {
			seen = n
			quietSince = time.Now()
		}
		if time.Since(quietSince) >= idle {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// stdout 排空的三个窗口（ADR-124）。
//
// 字节从插件到校验器要跨**两段异步 copyStream**：插件侧 `io.Copy(muxStream, os.Stdout管道)`
// 与宿主侧 `io.Copy(SyncStdout, muxStream)`（go-plugin 的两处实现）。RPC 一返回就 Kill，
// 库会立刻关 mux，流缓冲区里没被读走的字节随流丢弃 —— 同一行污染在 Linux/Windows
// 上被判成 PLUGIN_CRASHED，在 macOS runner 上却拿到正常信封（ADR-071 的 EOF 排空随
// ADR-085 换库失效）。
const (
	// stdoutDrainFirst 是"等第一字节"的窗口：RPC 返回后给两段转发各一次调度机会。
	stdoutDrainFirst = 10 * time.Millisecond
	// stdoutDrainIdle 是"出现过字节后，连续多久无新字节即视为排空"。
	stdoutDrainIdle = 2 * time.Millisecond
	// stdoutDrainMax 是排空总上限：插件持续刷屏时不无限等待。
	stdoutDrainMax = 300 * time.Millisecond
)

// drain 等到 stdout 转发排空（ADR-006 / ADR-124）：出现字节后连续 idle 无新字节即返回；
// 始终没有字节则最多等 first，不让正常调用白付一整个静默窗口；整段不超过 max。
func (m *pluginStdout) drain(first, idle, max time.Duration) {
	start := time.Now()
	firstUntil := start.Add(first)
	deadline := start.Add(max)
	var seen int64
	var lastChange time.Time
	for {
		time.Sleep(time.Millisecond)
		m.mu.Lock()
		n := m.n
		m.mu.Unlock()
		if n != seen {
			seen, lastChange = n, time.Now()
		}
		if seen > 0 && time.Since(lastChange) >= idle {
			return
		}
		if seen == 0 && time.Now().After(firstUntil) {
			return
		}
		if time.Now().After(deadline) {
			return
		}
	}
}

// ---- 宿主侧 plugin.Plugin 适配 ----

// hostPlugin 把官方客户端 dispense 回来的 *rpc.Client 包成 sdk/client.Client。
//
// net/rpc 协议下 Dispense 会调用本类型的 Client()，宿主拿到业务客户端；
// Server() 只在插件侧有意义（宿主侧永不被调用）。
type hostPlugin struct{ c *sdkclient.Client }

func (p *hostPlugin) Server(*hplugin.MuxBroker) (any, error) {
	return nil, errors.New("host side has no server implementation")
}

func (p *hostPlugin) Client(_ *hplugin.MuxBroker, rc *rpc.Client) (any, error) {
	p.c = sdkclient.NewClient(rc)
	return p.c, nil
}

// Spawn 启动插件进程并完成握手（官方客户端；环境最小化）。
//
// 序列（由 go-plugin 负责，宿主只配置）：
//  1. MagicCookie + PLUGIN_* 注入，spawn 子进程，读协议行；
//  2. 协议/传输协商（仅 netrpc；tcp 或 unix 由服务端按平台选择）；
//  3. 建 yamux、开 control/stdout/stderr 三条流、Dispenser.Dispense；
//  4. 宿主再做 SDK 版本握手（04 §3.3）。
func Spawn(ctx context.Context, opt Options) (*Client, error) {
	if err := validateOptions(opt); err != nil {
		return nil, err
	}

	stdout := &pluginStdout{}

	// 环境最小化：SkipHostEnv 让库不追加 os.Environ()，
	// cmd.Env 只是白名单 + 调用方显式注入。
	cmd := exec.Command(opt.Bin)
	cmd.Env = MinimalEnv(opt.ExtraEnv)

	hp := &hostPlugin{}
	pc := hplugin.NewClient(&hplugin.ClientConfig{
		HandshakeConfig: hplugin.HandshakeConfig{
			ProtocolVersion:  apiProtocolVersion,
			MagicCookieKey:   types.MagicCookieKey,
			MagicCookieValue: types.MagicCookieValue,
		},
		Plugins: map[string]hplugin.Plugin{
			pluginName: hp,
		},
		Cmd:              cmd,
		AllowedProtocols: []hplugin.Protocol{hplugin.ProtocolNetRPC},
		SkipHostEnv:      true,
		StartTimeout:     startTimeout,
		Stderr:           PluginStderr(), // 插件原始 stderr → 过噪音过滤（ADR-087，兼容老插件）
		SyncStdout:       stdout,         // 插件 stdout → ADR-006 校验器
		SyncStderr:       PluginStderr(), // swap 后的 stderr 同样过滤
		// 库的默认日志会把"每插件启动/退出"打成 hclog JSON 到 stderr，
		// 对使用者只是噪音：信封承载全部可观测信息，故静默。
		Logger: hclog.NewNullLogger(),
	})

	// 握手在 goroutine 里跑，让 ctx（--timeout 下传）能打断启动等待。
	type startResult struct {
		c   hplugin.ClientProtocol
		err error
	}
	ch := make(chan startResult, 1)
	go func() {
		c, err := pc.Client()
		ch <- startResult{c: c, err: err}
	}()

	var pc0 hplugin.ClientProtocol
	select {
	case <-ctx.Done():
		pc.Kill()
		return nil, types.E(types.ErrTimeout, "plugin handshake timed out (ctx deadline)")
	case r := <-ch:
		if r.err != nil {
			pc.Kill()
			return nil, types.E(types.ErrPluginUnavailable,
				fmt.Sprintf("plugin %s: handshake: %v", opt.PluginName, r.err))
		}
		pc0 = r.c
	}

	// Dispense：官方客户端内部走 broker.Dial + p.Client()（见 hostPlugin）。
	raw, err := pc0.Dispense(pluginName)
	if err != nil {
		pc.Kill()
		return nil, types.E(types.ErrPluginUnavailable,
			fmt.Sprintf("plugin %s: dispense: %v", opt.PluginName, err))
	}
	biz, ok := raw.(*sdkclient.Client)
	if !ok || biz == nil {
		pc.Kill()
		return nil, types.E(types.ErrPluginUnavailable,
			fmt.Sprintf("plugin %s: dispense returned %T", opt.PluginName, raw))
	}

	cl := &Client{plugin: opt.PluginName, bin: opt.Bin, pc: pc, rpc: biz, stop: stdout}

	// SDK 版本握手（04 §3.3）：插件声明的 SDK 版本必须等于宿主常量
	var ver string
	if err := cl.rpc.SdkVersion(ctx, &ver); err != nil {
		cl.Close()
		return nil, sdkVersionErr(opt.PluginName, err)
	}
	if ver != types.SDKVersion {
		cl.Close()
		return nil, types.E(types.ErrSdkVersionMismatch,
			fmt.Sprintf("plugin %s sdk_version=%q but host requires %q",
				opt.PluginName, ver, types.SDKVersion))
	}

	return cl, nil
}

// sdkVersionErr 把握手 RPC 的错误翻成信封错误码（ADR-113）。
// ctx 到期时 SdkVersion 只会返回 `TIMEOUT: rpc call SdkVersion cancelled`——
// 把它说成"版本不匹配"会让 agent 去重装插件（同 D-09/D-10）。所以先认底层
// 的 TIMEOUT/CANCELLED，原样透传；其余才落 SDK_VERSION_MISMATCH。
func sdkVersionErr(plugin string, err error) error {
	// 先看错误是否**已经被判过**（SDK 客户端返回的就是 types.E(ErrTimeout, …)），
	// 再看是否裹着 ctx 结局；两者任一都原样透传。
	if pe := types.FromError(err); pe != nil && (pe.Code == types.ErrTimeout || pe.Code == types.ErrCancelled) {
		return err
	}
	if code := types.CtxCodeOf(err); code == types.ErrTimeout || code == types.ErrCancelled {
		return err
	}
	return types.E(types.ErrSdkVersionMismatch,
		fmt.Sprintf("plugin %s: sdk version handshake failed: %v", plugin, err))
}

func validateOptions(opt Options) error {
	if opt.Bin == "" {
		return types.E(types.ErrPluginUnavailable, "plugin binary path is empty")
	}
	return nil
}

// RPC 返回业务客户端。
func (c *Client) RPC() *sdkclient.Client { return c.rpc }

// DrainStdout 在回收进程**之前**等 stdout 转发排空（ADR-006 / ADR-124）。
//
// 顺序不能反：Kill 会关掉 mux，流上还在途的字节随之丢弃，污染漏判（macOS
// runner 上 TestEchoChaos 偶发拿到正常信封，run 49290299663）。排空有界
// （stdoutDrainMax），正常调用只付 stdoutDrainFirst。
func (c *Client) DrainStdout() {
	if c.stop == nil {
		return
	}
	c.stop.drain(stdoutDrainFirst, stdoutDrainIdle, stdoutDrainMax)
}

// StdoutOK 报告插件 stdout 是否纯净（ADR-006；命令完成后宿主检查）。
//
// 必须在 Kill 之后调用：先等 stdout 转发静默（最多 2s），再判污染。
func (c *Client) StdoutOK() (bool, string) {
	// 只有在**真收到过字节**时才需要等排空（ADR-006 的实现成本，2026-12-09 基准）：
	// Kill 之后管道已 EOF，静默窗口对"零字节"是纯等待——每次成功调用白付 ~80ms
	// （占单次耗时的 82%，97ms→18ms）。有字节才走 waitQuiet，污染判定不变：
	// 仍要求"信封之外无任何字节"，只是不再为没发生的竞态付费。
	if c.stop != nil && c.stop.Count() > 0 {
		c.stop.waitQuiet(80*time.Millisecond, 2*time.Second)
	}
	if c.stop.EnvelopeOnly() {
		return true, ""
	}
	return false, "plugin stdout polluted: " + c.stop.RejectReason()
}

// Kill 结束插件进程（优雅 Quit → 兜底 Kill；幂等）。
//
// 全权交给官方客户端：它先发 Control.Quit 等 2s，超时再强杀。
func (c *Client) Kill() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return
	}
	c.done = true
	if c.pc != nil {
		c.pc.Kill()
	}
}

// Close 关闭连接并回收（host 退出时）。与 Kill 语义一致。
func (c *Client) Close() { c.Kill() }

// ContextWithTimeout 构造命令 ctx（--timeout 解析；默认 30s 上限 300s，03 §5）。
func ContextWithTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		d = 30 * time.Second
	}
	if d > 300*time.Second {
		d = 300 * time.Second
	}
	return context.WithTimeout(parent, d)
}
