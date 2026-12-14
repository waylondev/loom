package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestChainVerify 链路完整性：追加记录后可验证；篡改后 Verify 检出。
func TestChainVerify(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	s.Log(EventBoundaryDeny, "demo", "db-file", "db.query", "deleted denied")
	s.Log(EventWriteInvoke, "demo", "db-file", "db.write", "insert allowed")
	s.Log(EventWriteResult, "demo", "db-file", "db.write", "affected=1")
	if !s.Healthy() {
		t.Fatal("store should be healthy")
	}

	// 重新打开（找链尾）+ 校验
	s2, err := New(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	count, badLine, err := s2.Verify()
	if err != nil {
		t.Fatalf("verify chain: %v (line %d)", err, badLine)
	}
	if count != 3 {
		t.Errorf("expected 3 records, got %d", count)
	}
}

// TestVerifyDetectsTamper 篡改某条记录 → 哈希链断裂。
func TestVerifyDetectsTamper(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	s.Log(EventBoundaryDeny, "a", "db-file", "db.query", "x")
	s.Log(EventWriteInvoke, "a", "db-file", "db.write", "y")

	// 篡改第二条 detail
	b, _ := os.ReadFile(path)
	lines := splitLines(string(b))
	lines[1] = replaceDetail(lines[1], "ATTACKED")
	if err := os.WriteFile(path, []byte(joinLines(lines)), 0o600); err != nil {
		t.Fatal(err)
	}

	s2, err := New(path)
	if err != nil {
		t.Fatalf("reopen after tamper: %v", err)
	}
	_, badLine, err := s2.Verify()
	if err == nil {
		t.Fatal("verify must detect tampering")
	}
	if badLine != 2 {
		t.Errorf("expected tamper at line 2, got %d", badLine)
	}
}

// TestRejectSymlink 审计文件是符号链接 → 拒绝（防审计重定向）。
func TestRejectSymlink(t *testing.T) {
	if os.Getenv("CI") == "" { // Windows 建符号链接需管理员；CI 外跳过
		t.Skip("symlink creation needs privileges; skip locally")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target.jsonl")
	if err := os.WriteFile(target, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.jsonl")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink failed: %v", err)
	}
	if _, err := New(link); err == nil {
		t.Fatal("audit file symlink must be rejected")
	}
}

// TestFailClosedOnWriteError 审计写失败（父路径被文件占据 → 追加必失败）→ Healthy=false。
func TestFailClosedOnWriteError(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Join(dir, "occupied-as-file")
	if err := os.WriteFile(parent, []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 子路径在"文件"之下 → 打开/写必失败
	bad := filepath.Join(parent, "audit.jsonl")
	s := &Store{path: bad, ok: true}
	s.Log(EventWriteInvoke, "a", "b", "c", "d")
	if s.Healthy() {
		t.Fatal("store must be unhealthy after write failure (fail-closed)")
	}
}

// TestSanitize 脱敏：secret 形态替换 + 200 字符截断。
func TestSanitize(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain short", "affected=1", "affected=1"},
		{"password=", `dsn=postgres://u:password=secret123@h/db`, `dsn=postgres://u:***`},
		{"bearer", "Authorization: Bearer abc123xyz", "Authorization: ***"},
		{"sk-key", "token sk-abcdefghijklmnop", "token ***"},
		{"jwt", "jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.sg", "jwt ***"},
	}
	for _, c := range cases {
		if got := sanitize(c.in); got != c.want {
			t.Errorf("%s: sanitize(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
	// 200 字符截断
	long := ""
	for i := 0; i < 250; i++ {
		long += "x"
	}
	if got := sanitize(long); len(got) != 200 {
		t.Errorf("sanitize(long) len = %d, want 200", len(got))
	}
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return out
}

func joinLines(lines []string) string {
	out := ""
	for _, l := range lines {
		out += l + "\n"
	}
	return out
}

func replaceDetail(line, detail string) string {
	// 简化的篡改：把 detail 字段值换成 attack 标记（测试只关心链断裂）
	idx := 0
	for i := 0; i < len(line); i++ {
		if line[i] == ':' && i+1 < len(line) && line[i+1] == '"' {
			// 找第一个 "detail": 之后的引号值
			break
		}
		idx = i
	}
	_ = idx
	_ = detail
	// 用字符串替换：找 `"detail":"..."`
	out := line
	prefix := `"detail":"`
	if i := indexOf(out, prefix); i >= 0 {
		rest := out[i+len(prefix):]
		end := 0
		for end < len(rest) && rest[end] != '"' {
			end++
		}
		out = out[:i+len(prefix)] + detail + rest[end:]
	}
	return out
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// TestChainSurvivesReopen 跨进程续链：写完若干条后重新 New（模拟新进程），
// 新追加的记录必须接在旧链尾上，Verify 不得断链。
//
// 这是 tailHash 回归：审计文件恒以换行结尾，若从后找 '\n' 时不先剥掉尾换行，
// 链尾哈希恒为空，第二个进程起的每条记录 prev_hash 都是空串，链被切成多段。
func TestChainSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")

	s1, err := New(path)
	if err != nil {
		t.Fatalf("New#1: %v", err)
	}
	s1.Log(EventBoundaryDeny, "demo", "db-file", "db.query", "denied")
	s1.Log(EventWriteInvoke, "demo", "db-file", "db.write", "insert")
	if !s1.Healthy() {
		t.Fatal("store#1 should be healthy")
	}

	// 模拟新进程：重新打开文件，必须从文件里取到链尾。
	s2, err := New(path)
	if err != nil {
		t.Fatalf("New#2: %v", err)
	}
	s2.Log(EventWriteResult, "demo", "db-file", "db.write", "affected=1")
	if !s2.Healthy() {
		t.Fatal("store#2 should be healthy")
	}

	count, badLine, err := s2.Verify()
	if err != nil {
		t.Fatalf("verify chain across reopen: %v (line %d)", err, badLine)
	}
	if count != 3 {
		t.Errorf("expected 3 records, got %d", count)
	}
}

// TestLogOutcomeCarriesMetrics ADR-054：结果事件带 duration_ms / exit_code，且链仍完整。
func TestLogOutcomeCarriesMetrics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	s.Log(EventInvoke, "demo", "db-postgres", "db.query", "SELECT 1")
	s.LogOutcome(EventInvokeResult, "demo", "db-postgres", "db.query", "failed: syntax error", 42, 4)
	if !s.Healthy() {
		t.Fatal("store should be healthy")
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 lines, got %d", len(lines))
	}
	var rec Record
	if err := json.Unmarshal([]byte(lines[1]), &rec); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if rec.Event != EventInvokeResult {
		t.Errorf("event = %q, want invoke_result", rec.Event)
	}
	if rec.DurationMS == nil || *rec.DurationMS != 42 {
		t.Errorf("duration_ms = %v, want 42", rec.DurationMS)
	}
	if rec.ExitCode == nil || *rec.ExitCode != 4 {
		t.Errorf("exit_code = %v, want 4", rec.ExitCode)
	}
	if _, bad, err := s.Verify(); err != nil {
		t.Fatalf("verify: %v (line %d)", err, bad)
	}
}

// TestLegacyRecordStaysVerifiable 缺字段 ≠ 0：不带指标的记录不得因为新增字段而改变哈希。
//
// 这两行是用**旧版本**（无 duration_ms/exit_code）写出的真实记录格式；
// 升级后 Verify 必须原样通过，否则历史审计文件会一夜之间全部"被篡改"。
func TestLegacyRecordStaysVerifiable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	legacy := []string{
		`{"version":1,"time":"2026-11-01T00:00:00Z","event":"write_result","instance":"demo","plugin":"db-file","command":"db.write","detail":"ok","prev_hash":"","hash":"` + legacyHash(t, `{"version":1,"time":"2026-11-01T00:00:00Z","event":"write_result","instance":"demo","plugin":"db-file","command":"db.write","detail":"ok"}`) + `"}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(legacy, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write legacy audit: %v", err)
	}
	s, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if count, bad, err := s.Verify(); err != nil {
		t.Fatalf("legacy record must verify: %v (line %d)", err, bad)
	} else if count != 1 {
		t.Errorf("count = %d, want 1", count)
	}
	// 新记录也必须接在这条老链尾后面
	s.Log(EventInvoke, "demo", "db-file", "db.query", "SELECT 1")
	if count, bad, err := s.Verify(); err != nil {
		t.Fatalf("chain across legacy tail: %v (line %d)", err, bad)
	} else if count != 2 {
		t.Errorf("count = %d, want 2", count)
	}
}

// legacyHash 按"不含 hash / prev_hash"的载荷算一条记录的链哈希（与 compactJSON 同规）。
func legacyHash(t *testing.T, payload string) string {
	t.Helper()
	var r Record
	if err := json.Unmarshal([]byte(payload), &r); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	sum := sha256.Sum256([]byte(compactJSON(&r)))
	return hex.EncodeToString(sum[:])
}

// 中文 detail 超过 200 字节时，截断必须落在 rune 边界（ADR-121）。
// 按字节切会产生非法 UTF-8：同一段字节"写盘一次、参与哈希一次"，链在自己的截断处断裂，
// 且写进去就不可自愈（audit verify 全线 GENERIC）。
func TestLongChineseDetailKeepsChainValid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// 64 个汉字 = 192 字节；再加前缀让它越过 200 字节并停在三字节字符中间
	long := "第一行中文错误消息，params[0] 是嵌套对象："
	for i := 0; i < 64; i++ {
		long += "一"
	}
	if err := s.Log(EventBoundaryDeny, "demo", "db-file", "db.query", long); err != nil {
		t.Fatalf("Log: %v", err)
	}
	if err := s.Log(EventWriteInvoke, "demo", "db-file", "db.write", long); err != nil {
		t.Fatalf("Log: %v", err)
	}

	s2, err := New(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	count, badLine, err := s2.Verify()
	if err != nil {
		t.Fatalf("中文 detail 截断后链必须自洽，got %v（line %d）", err, badLine)
	}
	if count != 2 {
		t.Fatalf("expected 2 records, got %d", count)
	}

	// 落盘内容本身必须是合法 UTF-8，且不超过 200 字节
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if !utf8.Valid(b) {
		t.Fatal("审计文件必须是合法 UTF-8")
	}
	for _, line := range splitLines(string(b)) {
		var r Record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("unmarshal record: %v", err)
		}
		if len(r.Detail) > 200 {
			t.Fatalf("detail 超过 200 字节：%d", len(r.Detail))
		}
	}
}

func TestTruncBytesRuneBoundary(t *testing.T) {
	cases := []struct {
		in   string
		max  int
		want int
	}{
		{"abcdef", 3, 3},
		{"中中中", 4, 3}, // 4 落在第二个字符中间 → 回退到 3
		{"中中中", 5, 3}, // 5 落在第三个字符中间 → 回退到 3
		{"中中中", 6, 6}, // 正好边界
		{"a中中", 1, 1}, // ASCII 末尾
		{"中", 1, 0},   // 一个字符都放不下
	}
	for _, c := range cases {
		got := truncBytes(c.in, c.max)
		if len(got) != c.want {
			t.Fatalf("truncBytes(%q,%d) 长度应为 %d，got %d", c.in, c.max, c.want, len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("truncBytes(%q,%d) 产生了非法 UTF-8", c.in, c.max)
		}
	}
}
