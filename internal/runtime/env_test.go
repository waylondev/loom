package runtime

import (
	"strings"
	"testing"
)

// TestMinimalEnvExcludesSecrets T9 / 05 §3.2.M：插件进程环境不得携带
// `LOOM_WRITE_POLICY` 与 `env:VAR` 凭据的 VAR 名。
func TestMinimalEnvExcludesSecrets(t *testing.T) {
	t.Setenv("LOOM_WRITE_POLICY", "/secret/write-policy.yaml")
	t.Setenv("PROD_PG_DSN", "postgres://u:p@h/db")
	t.Setenv("LOOM_HOME", "/secret/home")

	env := MinimalEnv(nil)
	joined := strings.Join(env, "\n")
	for _, forbidden := range []string{"LOOM_WRITE_POLICY", "PROD_PG_DSN", "LOOM_HOME"} {
		for _, line := range env {
			if strings.HasPrefix(line, forbidden+"=") {
				t.Fatalf("%s must not leak into plugin env (T9); env=%v", forbidden, env)
			}
		}
	}
	if strings.Contains(joined, "secret") {
		t.Fatalf("secret value leaked: %v", env)
	}
}

// TestMinimalEnvKeepsWhitelistAndExtra 白名单继承 + 显式注入（cookie 等）必须保留。
func TestMinimalEnvKeepsWhitelistAndExtra(t *testing.T) {
	t.Setenv("PATH", "/usr/bin")
	env := MinimalEnv([]string{"LOOM_AGENT_PLUGIN=loom-plugin-1", "PLUGIN_PROTOCOL_VERSIONS=1"})
	var hasPath, hasCookie bool
	for _, kv := range env {
		if kv == "PATH=/usr/bin" {
			hasPath = true
		}
		if kv == "LOOM_AGENT_PLUGIN=loom-plugin-1" {
			hasCookie = true
		}
	}
	if !hasPath {
		t.Errorf("PATH whitelist missing: %v", env)
	}
	if !hasCookie {
		t.Errorf("explicit extra env missing: %v", env)
	}
}
