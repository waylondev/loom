package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func spec(id string) InstanceSpec {
	return InstanceSpec{
		ID:     id,
		Plugin: "db:file",
		Config: map[string]any{"dsn": "/tmp/" + id + ".db"},
	}
}

// 首次写入：文件不存在 → 自动创建，且能被 Load 读回来。
func TestUpsertInstanceCreatesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	created, replaced, err := UpsertInstance(path, spec("fresh"))
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if !created || replaced {
		t.Errorf("created=%v replaced=%v (want true/false)", created, replaced)
	}
	f, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(f.Instances) != 1 || f.Instances[0].ID != "fresh" || f.Instances[0].Plugin != "db:file" {
		t.Fatalf("instances = %+v", f.Instances)
	}
	if st, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && st.Mode().Perm() != 0o600) {
		t.Errorf("新建 config 必须是 0600（权限语义与凭据同口径）: %v %v", st, err)
	}
}

// 写入是"改一个节点"，不是"重写整份文件"：注释与别人的实例必须原样在。
func TestUpsertInstanceKeepsCommentsAndNeighbours(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	original := `# 头注释
version: 1
instances:
  keep:
    plugin: 'db:file'
    config:
      dsn: /tmp/keep.db   # 行内注释
`
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	created, replaced, err := UpsertInstance(path, spec("added"))
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if created || replaced {
		t.Errorf("created=%v replaced=%v (want false/false)", created, replaced)
	}
	b, _ := os.ReadFile(path)
	got := string(b)
	if !strings.Contains(got, "# 头注释") || !strings.Contains(got, "# 行内注释") {
		t.Errorf("注释被丢了：\n%s", got)
	}
	f, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(f.Instances) != 2 {
		t.Fatalf("实例数 = %d（want 2）：\n%s", len(f.Instances), got)
	}
	if f.Instances[0].ID != "keep" || f.Instances[0].Config["dsn"] != "/tmp/keep.db" {
		t.Errorf("原有实例被改了: %+v", f.Instances[0])
	}
}

// 同名实例 → 整条替换（凭据也一起换成新的，不留旧 ref）。
func TestUpsertInstanceReplacesSameID(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if _, _, err := UpsertInstance(path, InstanceSpec{
		ID: "pg", Plugin: "db:postgres",
		Config:      map[string]any{"dsn": "postgres://a"},
		Credentials: map[string]string{"password": "keyring:pg-password"},
	}); err != nil {
		t.Fatal(err)
	}
	_, replaced, err := UpsertInstance(path, InstanceSpec{
		ID: "pg", Plugin: "db:file", Config: map[string]any{"dsn": "/tmp/x.db"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !replaced {
		t.Error("同名实例必须报 replaced=true")
	}
	f, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Instances) != 1 {
		t.Fatalf("替换后不应留下第二条: %+v", f.Instances)
	}
	if f.Instances[0].Plugin != "db:file" || len(f.Instances[0].Credentials) != 0 {
		t.Errorf("替换不彻底（旧 plugin/按凭据还在）: %+v", f.Instances[0])
	}
}

// 早期数组形态 → 就地归一为映射形态（写入已经在改文件，没必要保留两套形态）。
func TestUpsertInstanceConvertsSequenceForm(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	original := `version: 1
instances:
  - id: old
    plugin: 'db:file'
    config:
      dsn: /tmp/old.db
`
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := UpsertInstance(path, spec("new")); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), "- id: old") {
		t.Errorf("数组形态没有被归一:\n%s", b)
	}
	f, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Instances) != 2 || f.Instances[0].ID != "old" || f.Instances[1].ID != "new" {
		t.Fatalf("归一时丢了实例: %+v", f.Instances)
	}
}

// 坏文件 / 写不出可读文件 → 拒绝，且**原文件一个字节都不动**。
func TestUpsertInstanceRefusesWithoutTouching(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	broken := "version: 1\ninstances: [oops\n"
	if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := UpsertInstance(path, spec("x")); err == nil {
		t.Fatal("坏 YAML 必须报错")
	}
	if b, _ := os.ReadFile(path); string(b) != broken {
		t.Error("失败路径不应改动原文件")
	}

	// 语义校验失败（plugin 引用不是 kind:driver）→ 也不能落地。
	good := "version: 1\ninstances: {}\n"
	if err := os.WriteFile(path, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	// ${VAR} 未定义 → Load 失败（ADR-105 不做静默降级），正好用来验"自检在 rename 之前"。
	bad := InstanceSpec{ID: "y", Plugin: "db:file",
		Config: map[string]any{"dsn": "${LOOM_TEST_UNDEFINED_VAR_FOR_UPSERT}"}}
	if _, _, err := UpsertInstance(path, bad); err == nil {
		t.Fatal("不可加载的实例必须被 Load 自检拦下")
	}
	if b, _ := os.ReadFile(path); string(b) != good {
		t.Error("自检失败时原文件不应被覆盖")
	}
}

// root 与凭据：写进去就是三种源的原样字符串（宿主不解释 ref）。
func TestUpsertInstanceWritesRootAndCredentials(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if _, _, err := UpsertInstance(path, InstanceSpec{
		ID: "sftp", Plugin: "file:sftp", Root: "/srv/data",
		Credentials: map[string]string{"password": "keyring:sftp-password"},
	}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	got := string(b)
	for _, want := range []string{"root: /srv/data", "password: keyring:sftp-password"} {
		if !strings.Contains(got, want) {
			t.Errorf("缺 %q：\n%s", want, got)
		}
	}
}
