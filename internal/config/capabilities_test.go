package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---- ADR-125 实例级能力声明 ----

const petstoreCaps = `capabilities:
  http.list_pets:
    input:
      type: object
      properties:
        limit:
          type: integer
      required: []
    output:
      type: object
  http.create_pet:
    write: true
    input:
      type: object
`

// TestLoadInlineCapabilities 内联 capabilities 必须原样进 Instance。
func TestLoadInlineCapabilities(t *testing.T) {
	f, err := write(t, `version: 1
instances:
  pets:
    plugin: http:raw
    config:
      base_url: "http://127.0.0.1:1"
    capabilities:
      http.list_pets:
        input:
          type: object
          properties:
            limit:
              type: integer
      http.create_pet:
        write: true
`)
	if err != nil {
		t.Fatalf("内联声明应可加载: %v", err)
	}
	inst := f.Instances[0]
	if len(inst.Capabilities) != 2 {
		t.Fatalf("应解析出 2 条声明，实际 %d: %v", len(inst.Capabilities), inst.Capabilities)
	}
	if !inst.Capabilities["http.create_pet"].Write {
		t.Fatalf("write: true 未生效: %+v", inst.Capabilities["http.create_pet"])
	}
	if got := inst.Capabilities["http.list_pets"].Input["type"]; got != "object" {
		t.Fatalf("input schema 未保留: %+v", inst.Capabilities["http.list_pets"])
	}
}

// TestLoadCapabilitiesFile 声明文件按 **config 所在目录**解析，且结果与内联等价。
func TestLoadCapabilitiesFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "caps.yaml"), []byte(petstoreCaps), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "config.yaml")
	body := `version: 1
instances:
  pets:
    plugin: http:raw
    config:
      base_url: "http://127.0.0.1:1"
    capabilities_file: caps.yaml
`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := Load(p)
	if err != nil {
		t.Fatalf("声明文件应可加载: %v", err)
	}
	if len(f.Instances[0].Capabilities) != 2 {
		t.Fatalf("声明文件未读入: %+v", f.Instances[0].Capabilities)
	}
}

// TestCapabilitiesFileMissingFailsClosed 读不到声明文件必须报错，不能当"没有能力"。
func TestCapabilitiesFileMissingFailsClosed(t *testing.T) {
	_, err := write(t, `version: 1
instances:
  pets:
    plugin: http:raw
    capabilities_file: nope.yaml
`)
	if err == nil || !strings.Contains(err.Error(), "capabilities_file") {
		t.Fatalf("缺文件应报错并点名 capabilities_file，实际 %v", err)
	}
}

// TestCapabilitiesAndFileConflict 两者同时给 → 解析期报错（事实源不能靠猜）。
func TestCapabilitiesAndFileConflict(t *testing.T) {
	_, err := write(t, `version: 1
instances:
  pets:
    plugin: http:raw
    capabilities_file: caps.yaml
    capabilities:
      http.list_pets:
        input:
          type: object
`)
	if err == nil || !strings.Contains(err.Error(), "二选一") {
		t.Fatalf("两者同时给应报错，实际 %v", err)
	}
}

// TestCapabilityDeclNameMustMatchKind 能力名前缀必须等于实例 kind。
func TestCapabilityDeclNameMustMatchKind(t *testing.T) {
	_, err := write(t, `version: 1
instances:
  pets:
    plugin: http:raw
    capabilities:
      db.query:
        input:
          type: object
`)
	if err == nil || !strings.Contains(err.Error(), "必须是") {
		t.Fatalf("前缀与 kind 不一致应报错，实际 %v", err)
	}
}

// TestCapabilityDeclLeafCharset 后半段字符集与 registry.validCapability 一致（全小写）。
func TestCapabilityDeclLeafCharset(t *testing.T) {
	for _, bad := range []string{"http.ListPets", "http.list pets", "http.list/pets", "http."} {
		body := `version: 1
instances:
  pets:
    plugin: http:raw
    capabilities:
      "` + bad + `":
        input:
          type: object
`
		if _, err := write(t, body); err == nil {
			t.Fatalf("能力名 %q 应被拒绝", bad)
		}
	}
	// 允许的形态：小写 + 数字 + _ -
	for _, ok := range []string{"http.list_pets", "http.pet-v2", "http.a1"} {
		body := `version: 1
instances:
  pets:
    plugin: http:raw
    capabilities:
      "` + ok + `":
        input:
          type: object
`
		if _, err := write(t, body); err != nil {
			t.Fatalf("能力名 %q 应被接受，实际 %v", ok, err)
		}
	}
}

// TestCapabilityDeclInputMustBeObject input 若给必须是 object schema：
// 宿主靠它推导 flag 表，"不是对象的入参"没有命令面可表达。
func TestCapabilityDeclInputMustBeObject(t *testing.T) {
	_, err := write(t, `version: 1
instances:
  pets:
    plugin: http:raw
    capabilities:
      http.list_pets:
        input:
          type: string
`)
	if err == nil || !strings.Contains(err.Error(), "object") {
		t.Fatalf("非 object 入参应报错，实际 %v", err)
	}
}

// TestCapabilityDeclNoRuntimeJudgement 只校验形状：声明了但插件没实现，
// 不是解析期错误（I6：声明 vs 实现，运行时才见分晓）。
func TestCapabilityDeclNoRuntimeJudgement(t *testing.T) {
	if _, err := write(t, `version: 1
instances:
  pets:
    plugin: http:raw
    capabilities:
      http.whatever_unimplemented:
        input:
          type: object
`); err != nil {
		t.Fatalf("未实现的能力不应在解析期被拒: %v", err)
	}
}
