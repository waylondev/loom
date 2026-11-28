package policy

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// 说明：策略文件有两种可接受写法（ADR-019）
//   - 规范写法（05 §2）：顶层 `allow:` 列表，条目带 service/instance 维度；
//   - 旧写法：`instances: {<id>: {allow: {...}}}`（无 service 维度，解析时归一化）。
// 下列用例对两者都覆盖。

// ---- R3 fail-closed：缺失维度 → deny ----

func TestR3MissingDimensionsDeny(t *testing.T) {
	// 策略存在但没配 allow → 全 deny
	p, err := Parse([]byte("instances:\n  demo: {}\n"), "t.yaml")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if p.CanWriteOp("db.write", "demo", "INSERT") {
		t.Error("no allow → INSERT must be denied (R3)")
	}
	// 实例不在策略 → deny
	if p.CanWriteOp("db.write", "other", "INSERT") {
		t.Error("unlisted instance must be denied")
	}
	// operations 缺失（allow 存在但无 operations）→ deny
	p2, _ := Parse([]byte("instances:\n  demo:\n    allow: {}\n"), "t.yaml")
	if p2.CanWriteOp("db.write", "demo", "INSERT") {
		t.Error("empty operations must deny")
	}
	// 常规写法：dimension 缺失 → deny
	p3, err := Parse([]byte("allow:\n  - service: \"db.write\"\n    instance: demo\n"), "t.yaml")
	if err != nil {
		t.Fatalf("parse spec format: %v", err)
	}
	if p3.CanWriteOp("db.write", "demo", "INSERT") {
		t.Error("allow entry without operations must deny (R3)")
	}
	// 无策略 → 全只读（Load 返回 nil）
	if p4, err := Load("/nonexistent/policy.yaml"); err != nil || p4 != nil {
		t.Fatalf("missing policy should return nil,nil; got %v,%v", p4, err)
	}
}

// ---- R3 显式放行 ----

func TestR3ExplicitAllow(t *testing.T) {
	p, err := Parse([]byte("instances:\n  demo:\n    allow:\n      operations: [INSERT, \"*\"]\n"), "t.yaml")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !p.CanWriteOp("db.write", "demo", "INSERT") {
		t.Error("INSERT should be allowed")
	}
	if !p.CanWriteOp("db.write", "demo", "DELETE") {
		t.Error("* should allow any op")
	}
}

// ---- R3 + ADR-015：redis 写命令进策略词表（guard.WriteOps 单一来源） ----

func TestR3RedisWriteOps(t *testing.T) {
	p, err := Parse([]byte("instances:\n  demo:\n    allow:\n      operations: [SET, DEL]\n"), "t.yaml")
	if err != nil {
		t.Fatalf("parse redis ops: %v", err)
	}
	if !p.CanWriteOp("db.write", "demo", "SET") {
		t.Error("SET should be allowed on demo (redis write cmd in WriteOps)")
	}
	if !p.CanWriteOp("db.write", "demo", "DEL") {
		t.Error("DEL should be allowed on demo")
	}
	// 读命令不作为写词表：operations 声明 TTL 解析失败（fail-closed）
	if _, err := Parse([]byte("instances:\n  demo:\n    allow:\n      operations: [TTL]\n"), "t.yaml"); err == nil {
		t.Error("TTL (read-only redis cmd) must not be a valid write operation (ADR-015)")
	}
	// 大小写不敏感放行（SET 与 set 等价）
	p2, err := Parse([]byte("instances:\n  demo:\n    allow:\n      operations: [set]\n"), "t.yaml")
	if err != nil {
		t.Fatalf("parse lowercase set: %v", err)
	}
	if !p2.CanWriteOp("db.write", "demo", "SET") {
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
	// 非法 operation（不在词表）。ADR-023 后 DDL 动词已入词表，故用 VACUUM（边界动词，永不在写词表）
	if _, err := Parse([]byte("instances:\n  demo:\n    allow:\n      operations: [VACUUM]\n"), "t.yaml"); err == nil {
		t.Error("operation outside WriteOps must fail")
	}
	// ADR-023：DDL 动词在写词表内，应可被策略声明（正向）
	if _, err := Parse([]byte("allow:\n  - service: db.write\n    instance: demo\n    operations: [CREATE, DROP, ALTER, TRUNCATE]\n"), "t.yaml"); err != nil {
		t.Errorf("DDL verbs must be allowed in operations (ADR-023): %v", err)
	}
	// 非法 service 名（规范写法）
	if _, err := Parse([]byte("allow:\n  - service: \"dbwrite\"\n    operations: [INSERT]\n"), "t.yaml"); err == nil {
		t.Error("malformed service name must fail (want <kind>.<name>)")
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
		if got := p.CanWritePath("file.write", "demo", c.path); got != c.want {
			t.Errorf("CanWritePath(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

// R4：中缀 glob 在解析期即被拒绝（R1），不是"静默不匹配"。
func TestR4InfixGlobRejected(t *testing.T) {
	if _, err := Parse([]byte("instances:\n  demo:\n    allow:\n      paths: [\"/data/*/x\"]\n"), "t.yaml"); err == nil {
		t.Error("infix glob must be rejected at parse time (R4)")
	}
	if _, err := Parse([]byte("allow:\n  - service: \"mq.publish\"\n    topics: [\"a.*.b\"]\n"), "t.yaml"); err == nil {
		t.Error("infix topic glob must be rejected at parse time (R4)")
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
	if !rl.Current().CanWriteOp("db.write", "demo", "INSERT") {
		t.Fatal("initial INSERT allowed")
	}
	// 覆盖为非法内容 → Reload 拒绝，保留旧策略
	if err := os.WriteFile(path, []byte("instances: [bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rl.Reload(); err == nil {
		t.Fatal("reload of invalid policy must error")
	}
	if !rl.Current().CanWriteOp("db.write", "demo", "INSERT") {
		t.Fatal("bad reload must keep last good policy (R6)")
	}
	// 更新为合法新策略 → 生效
	if err := os.WriteFile(path, []byte("instances:\n  demo:\n    allow:\n      operations: [DELETE]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rl.Reload(); err != nil {
		t.Fatalf("good reload: %v", err)
	}
	if rl.Current().CanWriteOp("db.write", "demo", "INSERT") {
		t.Error("after reload, INSERT should be gone")
	}
	if !rl.Current().CanWriteOp("db.write", "demo", "DELETE") {
		t.Error("after reload, DELETE allowed")
	}
}

// ---- CanPublishTopic 维度（mq） ----

func TestCanPublishTopic(t *testing.T) {
	p, _ := Parse([]byte("instances:\n  demo:\n    allow:\n      topics: [\"orders.*\"]\n"), "t.yaml")
	if !p.CanPublishTopic("mq.publish", "demo", "orders.new") {
		t.Error("orders.new should match orders.*")
	}
	if p.CanPublishTopic("mq.publish", "demo", "orders.new.nested") {
		t.Error("single * must not match multi-segment")
	}
	if p.CanPublishTopic("mq.publish", "demo", "payments.new") {
		t.Error("unlisted topic denied")
	}
	// 跨能力不可借用（§2.4 service 维度）——规范写法带 service 时成立
	// （旧写法无 service 维度，天然对任意能力生效，见 TestLegacyInstancesNormalized）
	ps, err := Parse([]byte("allow:\n  - service: \"mq.publish\"\n    instance: demo\n    topics: [\"orders.*\"]\n"), "t.yaml")
	if err != nil {
		t.Fatalf("parse spec: %v", err)
	}
	if ps.CanPublishTopic("file.write", "demo", "orders.new") {
		t.Error("topic allow must not leak into another service")
	}
	// 无策略 → deny
	var nilP *Policy
	if nilP.CanPublishTopic("mq.publish", "demo", "x") {
		t.Error("nil policy must deny")
	}
}

// ---- BroadWildcard 审计标记 ----

func TestBroadWildcardFlagged(t *testing.T) {
	p, _ := Parse([]byte("instances:\n  demo:\n    allow:\n      paths: [\"*\"]\n      topics: [\"all\"]\n"), "t.yaml")
	// 旧写法额外带一条 service:* 宽泛标记（无 service 维度 = 任意能力）
	want := map[string]bool{"allow[0]:service:*": true, "allow[0]:path:*": true, "allow[0]:topic:all": true}
	if len(p.BroadWildcard) != len(want) {
		t.Fatalf("expected %d broad-wildcard markers, got %v", len(want), p.BroadWildcard)
	}
	for _, m := range p.BroadWildcard {
		if !want[m] {
			t.Errorf("unexpected marker %q (have %v)", m, p.BroadWildcard)
		}
	}
}

// ---- ADR-019：规范写法（05 §2）的 service 维度 ----

func TestSpecFormatServiceDimension(t *testing.T) {
	body := []byte(`
allow:
  - service: "db.write"
    instance: "prod-pg"
    operations: ["INSERT", "UPDATE"]
  - service: "mq.publish"
    instance: "events"
    topics: ["events.*"]
  - service: "file.write"
    instance: "uploads"
    paths: ["/data/upload/**"]
`)
	p, err := Parse(body, "t.yaml")
	if err != nil {
		t.Fatalf("parse spec format: %v", err)
	}
	if !p.CanWriteOp("db.write", "prod-pg", "INSERT") {
		t.Error("db.write INSERT should be allowed")
	}
	if p.CanWriteOp("db.write", "prod-pg", "DELETE") {
		t.Error("DELETE not listed → deny")
	}
	if p.CanWriteOp("db.write", "events", "INSERT") {
		t.Error("instance dimension must not leak")
	}
	if p.CanWriteOp("mq.publish", "prod-pg", "INSERT") {
		t.Error("service dimension must not leak")
	}
	if !p.CanPublishTopic("mq.publish", "events", "events.new") {
		t.Error("topic allow via spec format")
	}
	if !p.CanWritePath("file.write", "uploads", "/data/upload/a/b.txt") {
		t.Error("path ** allow via spec format")
	}
	if p.CanWritePath("file.write", "uploads", "/data/upload") {
		t.Error("** pattern requires the prefix + at least the literal prefix")
	}
}

// ---- 旧写法归一化（向后兼容） ----

func TestLegacyInstancesNormalized(t *testing.T) {
	p, err := Parse([]byte("instances:\n  demo:\n    allow:\n      operations: [SET]\n"), "t.yaml")
	if err != nil {
		t.Fatalf("parse legacy: %v", err)
	}
	if len(p.Allow) != 1 || p.Allow[0].Instance != "demo" {
		t.Fatalf("legacy entry must be normalized into Allow: %+v", p.Allow)
	}
	// 旧写法没有 service 维度 → 对任意 service 生效（宽泛，审计标记）
	if !p.CanWriteOp("db.write", "demo", "SET") {
		t.Error("legacy entry should match any service")
	}
	found := false
	for _, m := range p.BroadWildcard {
		if m == "allow[0]:service:*" {
			found = true
		}
	}
	if !found {
		t.Errorf("legacy entry must be flagged as broad service dimension: %v", p.BroadWildcard)
	}
}
