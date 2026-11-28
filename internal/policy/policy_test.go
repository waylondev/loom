package policy

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// ---- R3 fail-closed：缺失维度 → deny ----

func TestR3MissingDimensionsDeny(t *testing.T) {
	// 策略存在但实例没配 allow → 全 deny
	p, err := Parse([]byte("instances:\n  demo: {}\n"), "t.yaml")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.CanWriteOp("demo", "INSERT") {
		t.Error("no allow → INSERT must be denied (R3)")
	}
	// 实例不在策略 → deny
	if p.CanWriteOp("other", "INSERT") {
		t.Error("unlisted instance must be denied")
	}
	// operations 缺失（allow 存在但无 operations）→ deny
	p2, _ := Parse([]byte("instances:\n  demo:\n    allow: {}\n"), "t.yaml")
	if p2.CanWriteOp("demo", "INSERT") {
		t.Error("empty operations must deny")
	}
	// 无策略 → 全只读（Load 返回 nil）
	if p3, err := Load("/nonexistent/policy.yaml"); err != nil || p3 != nil {
		t.Fatalf("missing policy should return nil,nil; got %v,%v", p3, err)
	}
}

// ---- R3 显式放行 ----

func TestR3ExplicitAllow(t *testing.T) {
	p, err := Parse([]byte("instances:\n  demo:\n    allow:\n      operations: [INSERT, \"*\"]\n"), "t.yaml")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !p.CanWriteOp("demo", "INSERT") {
		t.Error("INSERT should be allowed")
	}
	if !p.CanWriteOp("demo", "DELETE") {
		t.Error("* should allow any op")
	}
}

// ---- R3 + ADR-015：redis 写命令进策略词表（guard.WriteOps 单一来源） ----

func TestR3RedisWriteOps(t *testing.T) {
	// operations: [SET] 解析通过（ADR-015：redis 写命令在 WriteOps 内）
	p, err := Parse([]byte("instances:\n  demo:\n    allow:\n      operations: [SET, DEL]\n"), "t.yaml")
	if err != nil {
		t.Fatalf("parse redis ops: %v", err)
	}
	if !p.CanWriteOp("demo", "SET") {
		t.Error("SET should be allowed on demo (redis write cmd in WriteOps)")
	}
	if !p.CanWriteOp("demo", "DEL") {
		t.Error("DEL should be allowed on demo")
	}
	// 读命令不作为写词表：operations 声明 TTL 解析失败（fail-closed，grep 读/写表 disjoint）
	if _, err := Parse([]byte("instances:\n  demo:\n    allow:\n      operations: [TTL]\n"), "t.yaml"); err == nil {
		t.Error("TTL (read-only redis cmd) must not be a valid write operation (ADR-015)")
	}
	// 大小写不敏感放行（SET 与 set 等价）
	p2, err := Parse([]byte("instances:\n  demo:\n    allow:\n      operations: [set]\n"), "t.yaml")
	if err != nil {
		t.Fatalf("parse lowercase set: %v", err)
	}
	if !p2.CanWriteOp("demo", "SET") {
		t.Error("lowercase set should allow SET (case-insensitive op match)")
	}
}

// ---- R1：空 / 解析失败 → 错误（拒绝启动） ----

func TestR1EmptyOrInvalid(t *testing.T) {
	if _, err := Parse([]byte("   \n  \n"), "t.yaml"); err == nil {
		t.Error("empty policy must fail (R1)")
	}
	if _, err := Parse([]byte("instances: [unclosed"), "t.yaml"); err == nil {
		t.Error("invalid yaml must fail (R1)")
	}
	// 非法 operation（不在词表）
	if _, err := Parse([]byte("instances:\n  demo:\n    allow:\n      operations: [DROP]\n"), "t.yaml"); err == nil {
		t.Error("operation outside INSERT/UPDATE/DELETE/MERGE must fail")
	}
}

// ---- R4：通配符语义（仅尾部 * / **） ----

func TestR4WildcardMatch(t *testing.T) {
	p, _ := Parse([]byte(`
instances:
  demo:
    allow:
      paths: ["/data/app/*", "/logs/**", "/exact/file.txt"]
`), "t.yaml")

	cases := []struct {
		path string
		want bool
	}{
		{"/data/app/a.txt", true},      // 单段 *
		{"/data/app/sub/b.txt", false}, // * 不配多段
		{"/logs/a.log", true},          // ** 单段
		{"/logs/2026/01/a.log", true},  // ** 多段
		{"/exact/file.txt", true},      // 精确
		{"/exact/file2.txt", false},    // 不精确
		{"/other/x", false},            // 不在白名单
	}
	for _, c := range cases {
		if got := p.CanWritePath("demo", c.path); got != c.want {
			t.Errorf("CanWritePath(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

// R4 中缀 glob 应被 normalize 拒绝? 注：当前 normalize 不做中缀校验，
// 但 wildcardMatch 只支持尾通配，中缀模式自然不匹配（fail-closed）。
func TestR4NoInfixGlob(t *testing.T) {
	p, _ := Parse([]byte("instances:\n  demo:\n    allow:\n      paths: [\"/data/*/x\"]\n"), "t.yaml")
	if p.CanWritePath("demo", "/data/any/x") {
		t.Error("infix glob must not match (only tail wildcard)")
	}
}

// ---- R5：0600 权限检查（Windows best-effort，06 §5.4） ----

func TestR5PermCheck(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.yaml")
	// 0600 → OK
	if err := os.WriteFile(path, []byte("instances: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewReloader(path, true); err != nil {
		t.Fatalf("0600 policy must load: %v", err)
	}
	// 0644 → strict 下拒绝启动（Windows 无真 0600，best-effort 跳过）
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		// Windows 恒 0666：严格模式也不拒（06 §5.4 best-effort）
		if _, err := NewReloader(path, true); err != nil {
			t.Fatalf("windows best-effort perm must load: %v", err)
		}
	} else {
		if _, err := NewReloader(path, true); err == nil {
			t.Error("0644 policy must fail under strict perms (R5)")
		}
		// strict_perms=false → 放宽为告警（可加载）
		if _, err := NewReloader(path, false); err != nil {
			t.Fatalf("0644 with strict=false should load: %v", err)
		}
	}
}

// ---- R6：热重载保良旧 ----

func TestR6ReloadKeepsLastGood(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.yaml")
	if err := os.WriteFile(path, []byte("instances:\n  demo:\n    allow:\n      operations: [INSERT]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rl, err := NewReloader(path, true)
	if err != nil {
		t.Fatalf("NewReloader: %v", err)
	}
	if !rl.Current().CanWriteOp("demo", "INSERT") {
		t.Fatal("initial INSERT allowed")
	}
	// 覆盖为非法内容 → Reload 拒绝，保留旧策略
	if err := os.WriteFile(path, []byte("instances: [bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rl.Reload(); err == nil {
		t.Fatal("reload of invalid policy must error")
	}
	if !rl.Current().CanWriteOp("demo", "INSERT") {
		t.Fatal("bad reload must keep last good policy (R6)")
	}
	// 更新为合法新策略 → 生效
	if err := os.WriteFile(path, []byte("instances:\n  demo:\n    allow:\n      operations: [DELETE]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rl.Reload(); err != nil {
		t.Fatalf("good reload: %v", err)
	}
	if rl.Current().CanWriteOp("demo", "INSERT") {
		t.Error("after reload, INSERT should be gone")
	}
	if !rl.Current().CanWriteOp("demo", "DELETE") {
		t.Error("after reload, DELETE allowed")
	}
}

// ---- CanPublishTopic 维度（mq） ----

func TestCanPublishTopic(t *testing.T) {
	p, _ := Parse([]byte("instances:\n  demo:\n    allow:\n      topics: [\"orders.*\"]\n"), "t.yaml")
	if !p.CanPublishTopic("demo", "orders.new") {
		t.Error("orders.new should match orders.*")
	}
	if p.CanPublishTopic("demo", "orders.new.nested") {
		t.Error("single * must not match multi-segment")
	}
	if p.CanPublishTopic("demo", "payments.new") {
		t.Error("unlisted topic denied")
	}
	// 无策略 → deny
	var nilP *Policy
	if nilP.CanPublishTopic("demo", "x") {
		t.Error("nil policy must deny")
	}
}

// ---- BroadWildcard 审计标记 ----

func TestBroadWildcardFlagged(t *testing.T) {
	p, _ := Parse([]byte("instances:\n  demo:\n    allow:\n      paths: [\"*\"]\n      topics: [\"all\"]\n"), "t.yaml")
	if len(p.BroadWildcard) != 2 {
		t.Errorf("expected 2 broad-wildcard markers, got %v", p.BroadWildcard)
	}
}
