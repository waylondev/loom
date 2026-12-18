// 宿主 stderr 的库噪音过滤（ADR-127）。
//
// 与 stderr_noise.go 的分工：那一处过滤**插件进程**的 stderr（我们拿得到 writer，随便换）；
// 这一处过滤**宿主进程自己**的 stderr —— go-plugin 在 `yamux.Client(conn, nil)` 里让 yamux
// 自己 `log.New(os.Stderr, …)`，日志器落在宿主进程，收尾期偶发一行
// `yamux: Failed to write header`（ADR-125 记为已知缺口，实测 60 次 1 次）。
//
// ADR-125 当初判断"要修就得换掉 os.Stderr，会连带吞掉别的真实 stderr，代价大于收益"。
// 那条判断错在一个前提：以为接管整条流就得**丢**或**改写**。实际只需一条**只做转发的管道**：
// `os.Stderr = 管道的写端`，另一头由 goroutine 按行读，命中 allowlist 的那行丢掉，其余
// **原样、按序**写给真正的 stderr。
//
// 为什么必须用管道而不是包一层 io.Writer：`os.Stderr` 是 `*os.File` 类型的包级变量
// （`os.Stderr = wrapper` 编译不过），而 yamux 在**建会话那一刻**读这个变量并永久持有它。
// 管道是唯一能在"变量类型不变"的前提下让 yamux 抓到过滤器的做法。
//
// 为什么由 CLI 入口显式装而不是 init：这一层把 stderr 变成"异步转发"，进程退出时管道里
// 还没被读走的内容会随之消失。CLI 能在退出前 Flush（见 FlushHostStderr，标记同步、确定性）；
// `go test` 与被别的程序当库用时没人调 Flush，装上去等于悄悄吞掉最后的诊断输出。
// 所以只由 `cmd/loom/main.go` 在第一行调用 InstallHostStderrFilter()。
//
// 已知边界（不假称已修）：
//   - 直接用 write(2) 系统调用的写者绕过这一层（Go runtime 的 fatal error/panic 头、
//     部分 -race 输出）。它们的价值恰恰是"不能被吞"，因此不算缺口。
//   - 进程被 SIGKILL 时管道里未读走的字节丢失（SIGINT 走正常退出路径，会 Flush）。
package runtime

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

// flushPrefix 是 FlushHostStderr 写的标记行前缀。forward 看到它只回报、不回放。
const flushPrefix = "__loom_stderr_flush_"

// hostNoise 是宿主侧允许丢弃的**完整特征串**。必须窄：一行里含这些串才丢。
// 加条目等于宣布"宿主流里这行一定是库噪音"，要能在 ADR 里说清来源。
var hostNoise = []string{
	"yamux: Failed to write header",
}

// stderrFilter 按行判定：命中 allowlist 的整行丢弃，其余原样转发。
// 抽成纯函数是为了能测（真跑管道会把测试进程的 stderr 也卷进来）。
type stderrFilter struct {
	buf    []byte
	tokens []string // 读到的 Flush 标记（forward 逐个回报）
}

// feed 喂入一段字节，返回**完整行**中应当转发的部分（含换行符）。
// 未以换行结尾的尾巴留在内部，等下一次 feed 补齐——否则一行会被切成两半、
// 特征串恰好落在缝里就漏判（yamux 那行确实会被 8KB 读边界切开）。
func (f *stderrFilter) feed(p []byte) []byte {
	f.buf = append(f.buf, p...)
	var out bytes.Buffer
	for {
		i := bytes.IndexByte(f.buf, '\n')
		if i < 0 {
			break
		}
		line := f.buf[:i+1]
		f.buf = f.buf[i+1:]
		line = f.stripMarker(line, &out)
		if len(line) > 0 && !isHostNoise(line) {
			out.Write(line)
		}
	}
	// 防止"永远不带换行"的写者把内存撑爆：超过 256KB 直接把尾巴当一行处理。
	if len(f.buf) > 256<<10 {
		f.buf = f.stripMarker(f.buf, &out)
		if len(f.buf) > 0 && !isHostNoise(f.buf) {
			out.Write(f.buf)
		}
		f.buf = f.buf[:0]
	}
	return out.Bytes()
}

// stripMarker 把行内的 Flush 标记摘出来：标记左侧原样保留（写进 out），
// 标记及右侧丢弃，并把标记记到 f.tokens 等 forward 回报。
//
// 标记可能**接在一行没收尾的写后面**（前一个写者没打换行，Flush 的标记就落在同一行）。
// 这条路径实测漏过一次：按"行首"匹配时标记原样漏到真实 stderr，还让 Flush 白等两次 2s。
func (f *stderrFilter) stripMarker(line []byte, out *bytes.Buffer) []byte {
	idx := bytes.Index(line, []byte(flushPrefix))
	if idx < 0 {
		return line
	}
	if idx > 0 {
		out.Write(line[:idx])
	}
	f.tokens = append(f.tokens, string(bytes.TrimSuffix(line[idx:], []byte("\n"))))
	return nil
}

// takeTokens 交出本批读到的标记（forward 读完一批后逐个回报）。
func (f *stderrFilter) takeTokens() []string {
	if len(f.tokens) == 0 {
		return nil
	}
	ts := f.tokens
	f.tokens = nil
	return ts
}

// flush 交出剩余尾巴（读端 EOF 时用）。
func (f *stderrFilter) flush() []byte {
	if len(f.buf) == 0 {
		return nil
	}
	rest := f.buf
	f.buf = nil
	var out bytes.Buffer
	rest = f.stripMarker(rest, &out)
	if len(rest) > 0 && !isHostNoise(rest) {
		out.Write(rest)
	}
	return out.Bytes()
}

func isHostNoise(line []byte) bool {
	s := string(line)
	for _, n := range hostNoise {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

// pipeStderr 把 os.Stderr 换成"管道写端"，返回读端与真正的 stderr。
// 失败时（拿不到 pipe）退回原样：噪音比"stderr 消失"可接受得多。
func pipeStderr() (io.Reader, *os.File, bool) {
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		return nil, orig, false
	}
	os.Stderr = w
	return r, orig, true
}

var (
	installOnce sync.Once
	flushMu     sync.Mutex
	// pending 只由 forward 单方向写入（Flush 的回报）。缓冲 1：Flush 只在退出前调，
	// 丢一个回报的后果是"多等 2s"，不会死锁。
	pending chan string
)

// InstallHostStderrFilter 装上宿主 stderr 的噪音过滤。幂等；必须在 main 的第一行调用
// （之后才有并发，替换 os.Stderr 不会与读竞争）。LOOM_PLUGIN_DEBUG 下不装（排障要看到库在说什么）。
func InstallHostStderrFilter() {
	installOnce.Do(func() {
		if os.Getenv("LOOM_PLUGIN_DEBUG") != "" {
			return
		}
		r, out, ok := pipeStderr()
		if !ok {
			return
		}
		pending = make(chan string, 1)
		go forwardStderr(r, out)
	})
}

// FlushHostStderr 把管道里还没转发的内容全部送出再返回。
//
// 做法是往 stderr 写一行**唯一标记**，等 forward 读到它再回报：读到标记意味着它之前的
// 所有字节都已处理（管道 FIFO），于是"最后一行会不会随 os.Exit 丢"不是概率问题。
//
// 教训（本实现第一版踩的坑，留档）：**不能**先把标记塞进回报信道再写——select 会立刻拿到
// 命中自己的那一个，Flush 变成空转（实测返回用 185µs，stderr 一个字都没出来）。
// 回报只能由 forward 单方向产生。
func FlushHostStderr() {
	if pending == nil {
		return
	}
	flushMu.Lock()
	defer flushMu.Unlock()
	token := fmt.Sprintf("%s%d__", flushPrefix, time.Now().UnixNano())
	token += "\n"
	if _, err := os.Stderr.WriteString(token); err != nil {
		return
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case got := <-pending:
			if got == strings.TrimSuffix(token, "\n") {
				return
			}
		case <-deadline:
			// 真卡住也不能让进程退不出去：此时丢的是几行人类摘要，不是信封。
			return
		}
	}
}

func forwardStderr(r io.Reader, out *os.File) {
	f := &stderrFilter{}
	buf := make([]byte, 8192)
	emit := func(f *stderrFilter, chunk []byte) {
		if len(chunk) > 0 {
			_, _ = out.Write(chunk)
		}
		for _, tok := range f.takeTokens() {
			select {
			case pending <- tok:
			default:
			}
		}
	}
	for {
		n, err := r.Read(buf)
		if n > 0 {
			emit(f, f.feed(buf[:n]))
		}
		if err != nil {
			emit(f, f.flush())
			return
		}
	}
}
