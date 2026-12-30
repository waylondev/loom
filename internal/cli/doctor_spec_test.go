package cli

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 09 §8.116 / ADR-144：`loom doctor --check-spec` 只做**摘要对账**——
// 它不解析 spec、不判断 operation 还在不在（那是插件的事），只回答
// "config.spec_sha256 与磁盘上这份文件是不是同一份"。
//
// 三格：对得上（绿）、对不上（红且给两个摘要）、文件没了（红）；
// 外加两格边界：没写 spec_sha256（绿但必须说明没对账）、默认不带 flag 时
// 完全不出现这类 check（可选加档，不能悄悄改变默认行为）。

func specHome(t *testing.T, specBody string, declared string) (string, string) {
	t.Helper()
	home := newTestHome(t)
	dir := t.TempDir()
	specPath := filepath.Join(dir, "openapi.json")
	if specBody != "" {
		if err := os.WriteFile(specPath, []byte(specBody), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := fmt.Sprintf("version: 1\ninstances:\n  api:\n    plugin: http:raw\n    config:\n      base_url: http://127.0.0.1:1\n      spec: %q\n      spec_sha256: %q\n", specPath, declared)
	writeConfig(t, home, cfg)
	return home, specPath
}

func specCheck(t *testing.T, out string) map[string]any {
	t.Helper()
	res := loginResultOf(t, out)
	checks, _ := res["checks"].([]any)
	for _, c := range checks {
		m, _ := c.(map[string]any)
		if m == nil {
			continue
		}
		if name, _ := m["name"].(string); strings.HasPrefix(name, "instance_spec:") {
			return m
		}
	}
	t.Fatalf("--check-spec 没有产出 instance_spec 检查: %s", out)
	return nil
}

func digest(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

func TestDoctorCheckSpecMatches(t *testing.T) {
	body := `{"openapi":"3.0.0","paths":{}}`
	home, _ := specHome(t, body, digest(body))
	out, code := runCLI("doctor", "--check-spec", "--home", home)
	if code != 0 {
		t.Fatalf("doctor 不该失败(%d): %s", code, out)
	}
	c := specCheck(t, out)
	if c["ok"] != true {
		t.Fatalf("摘要一致应绿: %v", c)
	}
	if c["verifies"] != "spec_file_digest_matches_declaration" {
		t.Errorf("verifies 必须把射程写死: %v", c["verifies"])
	}
	if c["sha256"] != digest(body) {
		t.Errorf("sha256=%v", c["sha256"])
	}
}

func TestDoctorCheckSpecMismatchIsRed(t *testing.T) {
	body := `{"openapi":"3.0.0","paths":{}}`
	home, _ := specHome(t, body, digest("something else entirely"))
	out, code := runCLI("doctor", "--check-spec", "--home", home)
	if code != 0 {
		t.Fatalf("checks 红不等于命令失败(%d): %s", code, out)
	}
	c := specCheck(t, out)
	if c["ok"] != false {
		t.Fatalf("摘要不一致必须红: %v", c)
	}
	detail, _ := c["detail"].(string)
	if !strings.Contains(detail, "不是同一份") {
		t.Errorf("detail 要说清是同一份的问题: %q", detail)
	}
	if c["declared_sha256"] == nil || c["sha256"] == nil {
		t.Errorf("两个摘要都要报出来，否则 agent 无从修复: %v", c)
	}
}

func TestDoctorCheckSpecMissingFileIsRed(t *testing.T) {
	home, specPath := specHome(t, "", digest("x"))
	if err := os.RemoveAll(filepath.Dir(specPath)); err != nil {
		t.Fatal(err)
	}
	out, code := runCLI("doctor", "--check-spec", "--home", home)
	if code != 0 {
		t.Fatalf("doctor 不该失败(%d): %s", code, out)
	}
	c := specCheck(t, out)
	if c["ok"] != false {
		t.Fatalf("spec 读不到必须红: %v", c)
	}
	if detail, _ := c["detail"].(string); !strings.Contains(detail, "读不到") {
		t.Errorf("detail 要说清文件不可用: %q", detail)
	}
}

// 没声明 spec_sha256：合法配置，但 doctor 必须写明"没对账"，不能绿得让人误读。
func TestDoctorCheckSpecNoDigestSaysNotVerified(t *testing.T) {
	home, _ := specHome(t, `{"openapi":"3.0.0"}`, "")
	out, code := runCLI("doctor", "--check-spec", "--home", home)
	if code != 0 {
		t.Fatalf("doctor 不该失败(%d): %s", code, out)
	}
	c := specCheck(t, out)
	if c["ok"] != true {
		t.Fatalf("合法配置不该红: %v", c)
	}
	if detail, _ := c["detail"].(string); !strings.Contains(detail, "未做漂移对账") {
		t.Errorf("必须自述没对账: %q", detail)
	}
}

// 默认 doctor 不能因为多了这一档就改变行为：不带 flag 时一个 instance_spec 都不出现
// （有些实例的 spec 在网络盘上，默认去读会慢）。
func TestDoctorWithoutFlagSkipsSpec(t *testing.T) {
	body := `{"openapi":"3.0.0"}`
	home, _ := specHome(t, body, "not-the-digest")
	out, code := runCLI("doctor", "--home", home)
	if code != 0 {
		t.Fatalf("doctor 不该失败(%d): %s", code, out)
	}
	res := loginResultOf(t, out)
	checks, _ := res["checks"].([]any)
	for _, c := range checks {
		m, _ := c.(map[string]any)
		if name, _ := m["name"].(string); strings.HasPrefix(name, "instance_spec:") {
			t.Fatalf("不带 --check-spec 不该出现 spec 检查: %v", m)
		}
	}
}
