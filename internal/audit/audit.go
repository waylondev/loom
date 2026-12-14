// Package audit 记录边界拒绝、写调用与凭据装载审计（05 §4 权威）。
//
// 设计（05 §4）：
//   - 审计文件 ~/.loom/audit.jsonl（0600，宿主可写）；
//   - 每条记录含 prev_hash（SHA-256 链）：篡改可被 loom audit verify 检出；
//   - 拒绝符号链接目标（防审计重定向）；
//   - 审计写失败 → Healthy()=false（可观测信号；不用于拦截调用——loom 不做授权）。
package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// EventType 审计事件类型（05 §4）。
type EventType string

const (
	EventBoundaryDeny   EventType = "boundary_deny"   // 声明式边界拒绝（如 PATH_VIOLATION）
	EventWriteInvoke    EventType = "write_invoke"    // 写调用（结果由目标系统决定）
	EventWriteResult    EventType = "write_result"    // 写结果
	EventInvoke         EventType = "invoke"          // 非写能力调用（db.query / mq.consume / file.open…，ADR-054）
	EventInvokeResult   EventType = "invoke_result"   // 非写能力调用的结果（含 duration_ms / exit_code，ADR-054）
	EventCredentialLoad EventType = "credential_load" // 凭据装载
)

// Record 审计记录（05 §4.1）。
type Record struct {
	Version  int       `json:"version"`
	Time     time.Time `json:"time"`
	Event    EventType `json:"event"`
	Instance string    `json:"instance,omitempty"`
	Plugin   string    `json:"plugin,omitempty"`
	Command  string    `json:"command,omitempty"`
	Detail   string    `json:"detail,omitempty"`
	// DurationMS / ExitCode 只出现在**结果**事件（write_result / invoke_result）；
	// 用指针是为了让"没有这两项"的老记录在链式哈希里保持原样（缺字段 ≠ 0），
	// 否则历史审计文件在升级后会全部校验失败（ADR-054）。
	DurationMS *int64 `json:"duration_ms,omitempty"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	PrevHash   string `json:"prev_hash,omitempty"`
	Hash       string `json:"hash,omitempty"`
}

// Store 审计存储。
type Store struct {
	mu       sync.Mutex
	path     string
	lastHash string // 链尾 prev_hash
	ok       bool   // 审计通道健康（失败后不可写放行）
	lockMiss bool   // 跨进程锁没取到过（记录被跳过，Healthy 会反映）

	// LockWait 是单次跨进程锁的等待上限（ADR-112）；零值用 DefaultLockWait。
	// 只供测试缩短等待；生产路径不暴露为命令行参数——它是宿主自保参数，不是契约。
	LockWait time.Duration
}

// New 打开审计存储（创建目录、校验文件不存在符号链接）。
func New(path string) (*Store, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// 拒绝符号链接目标（05 §4.2）：若审计文件已存在且是符号链接 → 拒绝
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("audit file must not be a symlink")
	}
	// 找链尾
	last, err := tailHash(path)
	if err != nil {
		return nil, err
	}
	return &Store{path: path, lastHash: last, ok: true}, nil
}

// tailHash 读文件末尾一条记录的 hash（空文件 → 空串）。
func tailHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	defer f.Close()
	// 读最后一块
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	size := st.Size()
	if size == 0 {
		return "", nil
	}
	chunk := int64(64 * 1024)
	if size > chunk {
		if _, err := f.Seek(size-chunk, 0); err != nil {
			return "", err
		}
	}
	buf := make([]byte, chunk)
	n, err := f.Read(buf)
	if err != nil && n == 0 {
		return "", err
	}
	last := string(buf[:n])
	// 审计文件恒以 '\n' 结尾（每条记录写完即换行）。不先剥掉尾换行，
	// 下面"从后找 '\n'"的第一个命中就是最后一个字节本身，i+1 取到空串 →
	// lastHash 恒为空 → 每个新进程追加的首条记录 prev_hash 为空，链被切断。
	// 单进程内写完再校验看不到这个 bug（链尾由内存维护），只有跨进程续写才暴露。
	last = strings.TrimRight(last, "\r\n")
	// 定位最后一行。**文件里只有一条记录时没有内部换行**——此时整段就是那条记录，
	// 必须按整段解析；否则 assert 单条记录的场景（第一次运行只写了一行）
	// 会让下一个进程的链尾取空、链被切断。
	line := last
	if i := strings.LastIndex(last, "\n"); i >= 0 {
		line = last[i+1:]
	} else if size > chunk {
		// 尾部块内无换行且文件大于一块：最后一条记录跨出了块，无法安全解析。
		return "", nil
	}
	var r Record
	if err := json.Unmarshal([]byte(line), &r); err == nil && r.Hash != "" {
		return r.Hash, nil
	}
	return "", nil
}

// lockedAppend 追加记录（已持进程内锁）。
//
// **跨进程链完整性（09 §8.46）**：一次 loom 调用是一个进程，Agent 并发调用时
// 多个进程会同时追加同一 audit.jsonl。仅靠 sync.Mutex + O_APPEND 不够——各进程
// New 时读到的链尾可能相同，于是写出相同 prev_hash，`audit verify` 直接红
// （实测 6 个真进程并发 → `line 3: prev_hash mismatch`）。
//
// 所以：打开审计文件 → 在**这个句柄上**取 OS 级排他锁（lockExclusive，区间在
// 文件末尾之外，读方不受影响）→ 持锁后重读链尾 → 算 hash → 追加 → 解锁关文件。
// 锁最多等 DefaultLockWait（ADR-112）：等不到就跳过本条记录并返回错误，
// 调用方在信封 warnings 里告知——审计不是授权层，不能把调用变成串行队列。
func (s *Store) lockedAppend(r *Record) error {
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	if unlock, lerr := lockExclusive(f, s.wait()); lerr != nil {
		// 降级：本条记录跳过（不写就不会产生分支，链仍 valid），由调用方告知。
		s.lockMiss = true
		return lerr
	} else {
		defer unlock()
		// 持锁后以文件真实链尾为准：内存里的 lastHash 可能已被其它进程推进。
		if last, herr := tailHash(s.path); herr == nil {
			s.lastHash = last
		}
	}

	r.Version = 1
	r.Time = time.Now().UTC()
	r.PrevHash = s.lastHash
	// payload（不含自身 hash/prev_hash）做链式哈希；写入文件的是**完整**记录（含链字段）
	sum := sha256.Sum256([]byte(compactJSON(r)))
	r.Hash = hex.EncodeToString(sum[:])

	line := string(mustMarshal(r)) + "\n"
	if _, err := f.WriteString(line); err != nil {
		return err
	}
	s.lastHash = r.Hash
	return nil
}

// wait 返回本 Store 的单次锁等待上限。
func (s *Store) wait() time.Duration {
	if s.LockWait > 0 {
		return s.LockWait
	}
	return DefaultLockWait
}

// Log 写一条审计记录；返回错误表示本条没有落盘（调用方应在信封 warnings 里告知）。
// detail 自动脱敏（sanitize：200 字符截断 + secret 形态替换），调用方无需预清洗。
func (s *Store) Log(ev EventType, instance, plugin, command, detail string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := &Record{Event: ev, Instance: instance, Plugin: plugin, Command: command, Detail: sanitize(detail)}
	if err := s.lockedAppend(r); err != nil {
		s.ok = false // 审计通道降级：Healthy() 反映，供 doctor/审计自检
		return err
	}
	return nil
}

// LogOutcome 写一条**带结果指标**的审计记录（结果事件：耗时 + 进程退出码，ADR-054）。
//
// 与 Log 的唯一差别是多两个结构化字段；exit_code 与信封的 exit_code 同源
// （envelope.ExitForError 的映射），因此审计里的一次结果可以和三处对账：
// 信封、进程退出码、审计记录。
func (s *Store) LogOutcome(ev EventType, instance, plugin, command, detail string, durationMS int64, exitCode int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dur := durationMS
	code := exitCode
	r := &Record{
		Event: ev, Instance: instance, Plugin: plugin, Command: command, Detail: sanitize(detail),
		DurationMS: &dur, ExitCode: &code,
	}
	if err := s.lockedAppend(r); err != nil {
		s.ok = false
		return err
	}
	return nil
}

// Healthy 报告审计通道是否健康（供 doctor/自检观察；不参与调用授权）。
// 写失败（ok=false）与"没取到跨进程锁"（lockMiss，链可能有分支）都算降级。
func (s *Store) Healthy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ok && !s.lockMiss
}

// PairStats 是"一次调用一对记录"的读数（ADR-114）。
//
// 用**按记录顺序的栈式配对**而不是净差：净差（|attempt-result|）会被历史欠账吃掉——
// 150 并发那轮 result 原本多 57 条，新增 25 条"有尝试无结果"后净差反而变小、方向也指反。
// 逐条配对后，`AttemptOnly` / `ResultOnly` 各自独立累加，不受旧账影响。
type PairStats struct {
	Attempt     int `json:"attempt"`      // 窗口内 invoke + write_invoke
	Result      int `json:"result"`       // 窗口内 invoke_result + write_result
	AttemptOnly int `json:"attempt_only"` // 有尝试、没有对应结果（调用发生了但结局没记上）
	ResultOnly  int `json:"result_only"`  // 有结果、没有对应尝试（正常路径不应出现）
}

// Balanced 报告窗口内是否每条记录都配对上了。
func (p PairStats) Balanced() bool { return p.AttemptOnly == 0 && p.ResultOnly == 0 }

// Pairing 统计"尝试事件 ↔ 结果事件"的配对（ADR-114 / ADR-115）。
//
// 链校验只证明"没被改过"，不证明"有 invoke 就有 invoke_result"。跳过是**逐条**发生的
// （ADR-112）：invoke 落盘失败、结果随后也不写，就丢一对；invoke 成功而结果落盘失败，
// 就留下"有尝试、无结果"。两种缺口都让按配对做统计/回放的下游算错，所以这里如实数出来。
//
// since 为零值表示统计整份文件；否则只统计 time >= since 的记录（让"升级之后是否健康"
// 可以脱离历史欠账判断）。
func (s *Store) Pairing(since time.Time) (PairStats, error) {
	var p PairStats
	f, err := os.Open(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return p, nil
		}
		return p, err
	}
	defer f.Close()
	// 栈式配对：记录按写入顺序排列，一次调用的 attempt 必在它的 result 之前。
	// **读/写各一条独立未闭合计数**（ADR-115）：并发下读结果会紧跟在写 attempt 后面，
	// 只有一条带标记的栈时"读结果撞上写 attempt"会被判成 ResultOnly，对面那条 write_invoke
	// 又永远留在栈里变成 AttemptOnly——一次错配在两侧各记一笔（40 写+40 读实测假缺口 55+55）。
	// 分两条序列后，读结果只回填读 attempt，写结果只回填写 attempt。
	var openRead, openWrite int
	dec := json.NewDecoder(f)
	for {
		var r Record
		if err := dec.Decode(&r); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return p, fmt.Errorf("decode: %w", err)
		}
		if !since.IsZero() && r.Time.Before(since) {
			continue
		}
		switch r.Event {
		case EventInvoke:
			p.Attempt++
			openRead++
		case EventWriteInvoke:
			p.Attempt++
			openWrite++
		case EventInvokeResult:
			p.Result++
			if openRead > 0 {
				openRead--
			} else {
				p.ResultOnly++
			}
		case EventWriteResult:
			p.Result++
			if openWrite > 0 {
				openWrite--
			} else {
				p.ResultOnly++
			}
		}
	}
	p.AttemptOnly = openRead + openWrite
	return p, nil
}

// Verify 校验整条哈希链；返回 (记录数, 坏记录行号, 错误)。
//
// **文件不存在 = 空链 valid**（ADR-115）：新装机 / CI 首跑还没写过审计，不是"链断了"。
// 0 字节文件本来就是这个口径，两者必须一致。
func (s *Store) Verify() (int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.Open(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	defer f.Close()

	prev := ""
	count := 0
	lineNo := 0
	dec := json.NewDecoder(f)
	for {
		var r Record
		if err := dec.Decode(&r); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return count, lineNo, fmt.Errorf("line %d: decode: %w", lineNo+1, err)
		}
		count++
		lineNo++
		if r.PrevHash != prev {
			return count, lineNo, fmt.Errorf("line %d: prev_hash mismatch", lineNo)
		}
		sum := sha256.Sum256([]byte(compactJSON(&r)))
		if r.Hash != hex.EncodeToString(sum[:]) {
			return count, lineNo, fmt.Errorf("line %d: hash mismatch", lineNo)
		}
		prev = r.Hash
	}
	return count, 0, nil
}

// compactJSON 序列化记录（hash/prev_hash 自指排除：payload 不含自身 hash 与 prev_hash）。
func compactJSON(r *Record) string {
	clone := *r
	clone.Hash = ""     // 载荷不含自身 hash
	clone.PrevHash = "" // 也不含 prev_hash（链条来自上一记录）
	b, _ := json.Marshal(clone)
	return string(b)
}

// mustMarshal 序列化**完整**记录（含 hash/prev_hash，写盘格式）。
func mustMarshal(r *Record) []byte {
	b, err := json.Marshal(r)
	if err != nil {
		// 字段均为基础类型，序列化不应失败；失败即 bug，直接暴露
		panic("audit marshal: " + err.Error())
	}
	return b
}

// sanitize 把 detail 脱敏成可落盘的摘要（05 §3.3）：
// 200 **字节**上限（按 rune 边界截断，见下）+ 常见 secret 形态（sk-*、password=、Bearer、JWT、
// authorization 头）替换为 ***。
// 只作用于审计 detail；错误消息本身（信封 message）不做脱敏（05 §2.4）。
func sanitize(detail string) string {
	detail = truncBytes(detail, 200)
	// 兜底：detail 的**每一个字节**都会进入哈希载荷与写盘内容（见 truncBytes 注释）。
	// 只要它含非法 UTF-8，两条路径的表达就不一致：写盘侧 json.Marshal 走"转义"分支
	// （`\ufffd` 六个字节），校验侧解码回来是真正的 U+FFFD 字符、再序列化时按非 ASCII
	// 原样输出（`\xEF\xBF\xBD` 三个字节）——同一事实两种字节，链必断。所以这里的出口
	// 必须是合法 UTF-8，且两条路径看到的是同一个字符串。
	detail = strings.ToValidUTF8(detail, "")
	// 常见 secret 形态（值侧替换；键名保留以便事后定位）
	secretRe := regexp.MustCompile(`(?i)(sk-[A-Za-z0-9_-]{6,}|password\s*=\s*\S+|passwd\s*=\s*\S+|Bearer\s+\S+|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+)`)
	return secretRe.ReplaceAllString(detail, "***")
}

// truncBytes 按 UTF-8 rune 边界把 s 截到不超过 max 字节（ADR-121）。
//
// 为什么不能直接 `s[:max]`：字节切片会落在多字节字符中间，产生非法 UTF-8。而这个切片
// 同时是**写盘内容**与**参与哈希的载荷**，一旦两者对同一段字节的理解不一致（写盘走
// 一次编码、校验走另一次），链就被自己的截断打断——中文 detail 一超 200 字节即自毁，
// 且写入后不可自愈（audit verify 全线 GENERIC）。所以截断点必须是 rune 起点。
func truncBytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}
