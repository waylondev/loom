package audit

import (
	"os"
	"path/filepath"
	"testing"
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
