// Package runtime 管理插件子进程生命周期（ADR-010 进程模型 + 05 §3.2 环境最小化）。
//
// 本包是**宿主自研的 go-plugin v1.7.0 net/rpc 客户端**（agents.md §2.2）：
// 不依赖 hashicorp/go-plugin 客户端库（它会连带 grpc/protobuf 依赖树，
// 把宿主空载二进制推到 >10MB，破坏 N3）。通过复刻 go-plugin 的 wire 协议
// （协议行 → 按 network 段建连（tcp / unix socket）→ yamux 复用 → Dispenser.Dispense → broker.Dial → net/rpc），
// 与 sdk/plugin（插件端，仍用 go-plugin 官方 Serve）完全兼容、插件零改动。
//
// 安全要点（T9/05 §3.2）：
//   - SkipHostEnv=true：插件**不继承宿主环境变量**，宿主显式注入白名单；
//   - 宿主 LOOM_* 变量与凭据 env:VAR 的 VAR 值**绝不**作为环境变量名注入
//     （值只能经 config 传递；03 §4.2 侦察面）。
//   - 插件 stdout 经独立管道监听（ADR-006）：协议行之后的任何额外 stdout
//     输出 → 判 PLUGIN_CRASHED（由 CLI 在命令完成后查 StdoutOK）。
package runtime

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/rpc"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
	sdkclient "github.com/waylondev/loom/sdk/client"
	"github.com/waylondev/loom/sdk/types"
)

// ---- 握手与协议常量（必须与 go-plugin v1.7.0 服务端一致；types 为唯一来源） ----

const (
	coreProtocolVersion = types.CoreProtocolVersion // 协议行第 1 段
	apiProtocolVersion  = types.ProtocolVersion     // 协议行第 2 段（api 版本）
	pluginName          = types.PluginName          // Dispense 键："loom"
	startTimeout        = 15 * time.Second
)

// Client 包装一个插件进程实例（每 instance 独立进程；ADR-010）。
type Client struct {
	plugin string            // 日志/审计名（kind-driver）
	bin    string            // 插件二进制路径
	cmd    *exec.Cmd         // 子进程（Kill 用）
	conn   net.Conn          // tcp / unix socket（yamux 底层）
	mux    *yamux.Session    // 复用会话
	ctrl   *rpc.Client       // control 流 rpc（Control.Ping/Quit）
	rpc    *sdkclient.Client // 业务 rpc 客户端（dispense 后）
	stop   *pluginStdout     // ADR-006 校验器（进程 fd1 直写 + mux 流 0）
	// stdoutDone 在 mux 流 0 排空（EOF）后关闭；StdoutOK 以此消除竞态。
	stdoutDone chan struct{}
	mu         sync.Mutex
	done       bool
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

// ---- 协议行解析 ----

// protocolLine 是 go-plugin 服务端写到 stdout 的第一行：
//
//	<core>|<api>|<network>|<address>|<protoType>[|<serverCert>]
//
// 无 TLS 时第 6 段为空（AutoMTLS 关闭）。服务端只在 stdout 输出这一行，
// 随后把 os.Stdout 替换为 mux stdstream[0] 写端（server.go）。
type protocolLine struct {
	coreProto int
	apiProto  int
	network   string
	addr      string
	protoType string
}

func parseProtocolLine(line string) (*protocolLine, error) {
	line = strings.TrimSpace(line)
	parts := strings.Split(line, "|")
	if len(parts) < 4 {
		return nil, fmt.Errorf("unrecognized remote plugin message: %q", line)
	}
	coreProto, err := strconv.Atoi(parts[0])
	if err != nil {
		return nil, fmt.Errorf("parse core protocol version: %w", err)
	}
	apiProto, err := strconv.Atoi(parts[1])
	if err != nil {
		return nil, fmt.Errorf("parse api protocol version: %w", err)
	}
	return &protocolLine{
		coreProto: coreProto,
		apiProto:  apiProto,
		network:   parts[2],
		addr:      parts[3],
		protoType: parts[4],
	}, nil
}

// ---- stdio 监听（ADR-006） ----

// pluginStdout 监听两条路径的插件 stdout，校验"只允许 JSON 信封行"：
//  1. mux stdstream[0]：SDK 把 os.Stdout swap 后的插件直写输出（含信封）；
//  2. 进程 fd1 管道尾部：协议行之后理论上不再有数据，但插件若绕过 go-plugin
//     直写 fd1（如 echo 混沌 LOOM_ECHO_CHAOS=1），仍会被捕获判污染。
type pluginStdout struct {
	mu      sync.Mutex
	invalid bool
	pollute string
	buf     strings.Builder
}

// Write 实现 io.Writer（按行校验，容忍任意分片）。
func (m *pluginStdout) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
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

// ---- Spawn：自研 go-plugin net/rpc 客户端握手 ----

// Spawn 启动插件进程并完成握手（环境最小化；协议与 go-plugin v1.7.0 兼容）。
//
// 握手序列（与 go-plugin client.go newRPCClient / NewRPCClient 一致）：
//
//  1. 注入 cookie 环境变量，spawn 子进程，StdoutPipe 读第一行（协议行）；
//  2. 校验 core/api 协议版本 + 协议类型（仅 tcp|unix / netrpc）；
//  3. 按 network 段建连（tcp / unix socket）→ yamux.Client（复用会话）；
//  4. 依次 Open control / stdout / stderr 三条流（服务端按此顺序 Accept）；
//  5. rpc.NewClient(control)，调 "Control.Ping" 验证存活；
//  6. 调 "Dispenser.Dispense"("loom") 拿 broker id；
//  7. broker.OpenStream + 写 id(LE32) + 读 ack(==id) → 业务 rpc.Client；
//  8. 起 goroutine 把 stdstream[0]（插件 stdout）与 fd1 管道尾部 copy 进
//     pluginStdout 校验器（ADR-006）。
func Spawn(ctx context.Context, opt Options) (*Client, error) {
	if err := validateOptions(opt); err != nil {
		return nil, err
	}

	stdout := &pluginStdout{}

	// 1. 环境最小化（SkipHostEnv 等价）：只注入白名单 + cookie
	cmd := exec.Command(opt.Bin)
	extra := make([]string, 0, len(opt.ExtraEnv)+2)
	extra = append(extra, opt.ExtraEnv...)
	extra = append(extra,
		fmt.Sprintf("%s=%s", types.MagicCookieKey, types.MagicCookieValue),
		// 告诉服务端我们支持的 api 协议版本（go-plugin 版本协商；共一个版本）
		fmt.Sprintf("PLUGIN_PROTOCOL_VERSIONS=%d", apiProtocolVersion),
	)
	cmd.Env = MinimalEnv(extra)
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, types.E(types.ErrPluginUnavailable,
			fmt.Sprintf("start plugin %s: stdout pipe: %v", opt.PluginName, err))
	}
	cmd.Stderr = os.Stderr // 插件 stderr 直通宿主 stderr（统一日志；不污染信封）

	if err := cmd.Start(); err != nil {
		return nil, types.E(types.ErrPluginUnavailable,
			fmt.Sprintf("start plugin %s: %v", opt.PluginName, err))
	}

	cl := &Client{plugin: opt.PluginName, bin: opt.Bin, cmd: cmd, stop: stdout, stdoutDone: make(chan struct{})}
	cleanup := func(step string, err error) (*Client, error) {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		return nil, types.E(types.ErrPluginUnavailable,
			fmt.Sprintf("plugin %s: %s: %v", opt.PluginName, step, err))
	}

	// 2. 读协议行（第一行 stdout；StartTimeout 内完成）。
	//    协议行之后的管道数据由 readProtocolLine 内 goroutine 持续喂给校验器。
	proto, err := readProtocolLine(ctx, stdoutPipe, stdout, opt.PluginName)
	if err != nil {
		return cleanup("handshake", err)
	}
	if proto.coreProto != coreProtocolVersion {
		return cleanup("handshake",
			fmt.Errorf("incompatible core protocol: plugin=%d host=%d", proto.coreProto, coreProtocolVersion))
	}
	if proto.apiProto != apiProtocolVersion {
		return cleanup("handshake",
			fmt.Errorf("incompatible api protocol: plugin=%d host=%d", proto.apiProto, apiProtocolVersion))
	}
	if proto.protoType != "netrpc" {
		return cleanup("handshake",
			fmt.Errorf("unsupported protocol %s/%s (want tcp|unix/netrpc)", proto.network, proto.protoType))
	}

	// 3. 传输层 + yamux。
	//    go-plugin 服务端按平台选监听器（v1.7.0 server.go:528）：Windows 用 tcp，
	//    其余平台用 unix socket。宿主两种都必须能拨通——只认 tcp 会让 Linux/macOS
	//    上的每个插件都停在握手（PLUGIN_UNAVAILABLE "unsupported transport unix/netrpc"）。
	var conn net.Conn
	switch proto.network {
	case "tcp":
		tcpAddr, err := net.ResolveTCPAddr("tcp", proto.addr)
		if err != nil {
			return cleanup("resolve", err)
		}
		conn, err = net.DialTCP("tcp", nil, tcpAddr)
		if err != nil {
			return cleanup("dial", err)
		}
		_ = conn.(*net.TCPConn).SetKeepAlive(true)
	case "unix":
		var err error
		conn, err = net.Dial("unix", proto.addr)
		if err != nil {
			return cleanup("dial", err)
		}
	default:
		return cleanup("handshake",
			fmt.Errorf("unsupported transport %s/%s", proto.network, proto.protoType))
	}
	cl.conn = conn
	mux, err := yamux.Client(conn, nil)
	if err != nil {
		_ = conn.Close()
		return cleanup("yamux", err)
	}
	cl.mux = mux

	// 4. 依次 Open control / stdout / stderr 三条流（服务端按此顺序 Accept）
	control, err := mux.Open()
	if err != nil {
		return cleanup("open control stream", err)
	}
	stdoutStream, err := mux.Open()
	if err != nil {
		_ = control.Close()
		return cleanup("open stdout stream", err)
	}
	stderrStream, err := mux.Open()
	if err != nil {
		_ = control.Close()
		_ = stdoutStream.Close()
		return cleanup("open stderr stream", err)
	}

	// stderr 流：go-plugin 服务端把插件 stderr 转发到这（s.Stderr 管道读端
	// → stdstream[1]）。非 test 模式下 os.Stderr 已被 swap 成 stderr_w，
	// 插件 stderr 也会进这里。我们直通宿主 stderr。
	go func() {
		_, _ = io.Copy(os.Stderr, stderrStream)
	}()

	// 5. control rpc
	ctrl := rpc.NewClient(control)
	cl.ctrl = ctrl
	var empty struct{}
	if err := ctrl.Call("Control.Ping", true, &empty); err != nil {
		_ = control.Close()
		return cleanup("control ping", err)
	}

	// 6. Dispense
	var id uint32
	if err := ctrl.Call("Dispenser.Dispense", pluginName, &id); err != nil {
		_ = control.Close()
		return cleanup("dispense", err)
	}

	// 7. broker.Dial(id)：开新流，写 id(LE32)，读 ack(==id)
	biz, err := brokerDial(mux, id)
	if err != nil {
		_ = control.Close()
		return cleanup("broker dial", err)
	}
	cl.rpc = sdkclient.NewClient(rpc.NewClient(biz))

	// 8. stdout 监听：mux 流 0（信封主通道）。fd1 管道尾部已由
	//    readProtocolLine 启动的 goroutine 持续排空并喂给同一校验器。
	go func() {
		_, _ = io.Copy(stdout, stdoutStream)
		close(cl.stdoutDone)
	}()

	// SDK 版本握手（04 §3.3）：插件声明的 SDK 版本必须等于宿主常量
	var ver string
	if err := cl.rpc.SdkVersion(ctx, &ver); err != nil {
		cl.Close()
		return nil, types.E(types.ErrSdkVersionMismatch,
			fmt.Sprintf("plugin %s: sdk version handshake failed: %v", opt.PluginName, err))
	}
	if ver != types.SDKVersion {
		cl.Close()
		return nil, types.E(types.ErrSdkVersionMismatch,
			fmt.Sprintf("plugin %s sdk_version=%q but host requires %q",
				opt.PluginName, ver, types.SDKVersion))
	}

	return cl, nil
}

// readProtocolLine 从进程 stdout 管道读第一行（协议行），带超时。
// 返回协议行的同时，把 bufio 缓冲区里的残余数据继续喂给校验器 m，
// 并用 goroutine 持续排空管道（cmd.Wait 关闭管道后自然退出），
// 避免阻塞握手、也不漏掉协议行之后的直写污染（ADR-006）。
func readProtocolLine(ctx context.Context, r io.Reader, m *pluginStdout, name string) (*protocolLine, error) {
	type res struct {
		line string
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		br := bufio.NewReader(r)
		line, err := br.ReadString('\n')
		if err != nil && line == "" {
			ch <- res{err: fmt.Errorf("read protocol line: %w (plugin exited early?)", err)}
			return
		}
		ch <- res{line: line}
		// 协议行拿到后：残余缓冲 + 后续管道数据都喂给校验器（不阻塞握手）
		_, _ = io.Copy(m, br)
	}()
	select {
	case <-ctx.Done():
		return nil, types.E(types.ErrTimeout, "plugin handshake timed out (ctx deadline)")
	case <-time.After(startTimeout):
		return nil, types.E(types.ErrTimeout, "plugin handshake timed out")
	case r := <-ch:
		if r.err != nil {
			return nil, r.err
		}
		// 行内可能带换行符；parse 会 TrimSpace
		return parseProtocolLine(r.line)
	}
}

// brokerDial 复刻 go-plugin MuxBroker.Dial：
// 开新 yamux 流，写 id（LE32），读 ack（LE32）并校验 == id。
func brokerDial(mux *yamux.Session, id uint32) (net.Conn, error) {
	stream, err := mux.OpenStream()
	if err != nil {
		return nil, err
	}
	if err := binary.Write(stream, binary.LittleEndian, id); err != nil {
		_ = stream.Close()
		return nil, err
	}
	var ack uint32
	if err := binary.Read(stream, binary.LittleEndian, &ack); err != nil {
		_ = stream.Close()
		return nil, err
	}
	if ack != id {
		_ = stream.Close()
		return nil, fmt.Errorf("bad broker ack %d (expected %d)", ack, id)
	}
	return stream, nil
}

func validateOptions(opt Options) error {
	if opt.Bin == "" {
		return types.E(types.ErrPluginUnavailable, "plugin binary path is empty")
	}
	return nil
}

// RPC 返回业务客户端。
func (c *Client) RPC() *sdkclient.Client { return c.rpc }

// StdoutOK 报告插件 stdout 是否纯净（ADR-006；命令完成后宿主检查）。
// 有残余未刷出的行、或检测到污染 → false。
func (c *Client) StdoutOK() (bool, string) {
	// ADR-006：等 stdout 监听 goroutine 把流 0 排空到 EOF 再判。
	// 否则"RPC 先返回、yamux 流上的污染字节还没被 wr 读走"在快机器上是个真实竞态
	// （macOS runner 上 TestEchoChaos 就是这样偶发判成成功）。
	if c.stdoutDone != nil {
		select {
		case <-c.stdoutDone:
		case <-time.After(2 * time.Second):
		}
	}
	if c.stop.EnvelopeOnly() {
		return true, ""
	}
	return false, "plugin stdout polluted: " + c.stop.RejectReason()
}

// Kill 结束插件进程（优雅 Quit → 兜底 Kill；幂等）。
func (c *Client) Kill() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return
	}
	c.done = true

	// 优雅退出：control.Quit（go-plugin server 收到后关闭 doneCh，进程退出）
	if c.ctrl != nil {
		var empty struct{}
		_ = c.ctrl.Call("Control.Quit", true, &empty)
	}
	// 先把 stdout 流排空到 EOF，再关 mux（ADR-071）。
	// 顺序反了就会丢 in-flight 字节：Quit 之后插件已经结束、流上还有没被
	// io.Copy 读走的行，此时 mux.Close() 直接把这行**丢掉**，污染判定看到的是
	// "干净"——macOS runner 上 TestEchoChaos 偶发通过就是这么来的。
	// EOF 随插件退出到来，所以等待是有界的；StdoutOK 里那次等待依然保留（幂等），
	// 让"先 Kill 再判"的老调用点也不受这个顺序影响。
	if c.stdoutDone != nil {
		select {
		case <-c.stdoutDone:
		case <-time.After(2 * time.Second):
		}
	}
	if c.mux != nil {
		_ = c.mux.Close()
	}
	if c.conn != nil {
		_ = c.conn.Close()
	}

	// 进程回收：先给一段退出时间，再兜底 Kill
	if c.cmd != nil && c.cmd.Process != nil {
		done := make(chan struct{})
		go func() {
			_, _ = c.cmd.Process.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = c.cmd.Process.Kill()
			<-done
		}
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
