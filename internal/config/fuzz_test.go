package config

import (
	"strings"
	"testing"
)

// FuzzParsePluginRef 盯住"插件引用解析永不放行半成品"这条不变量：
// 它决定宿主去找哪个二进制、报错时给 agent 什么类别。所以任意字节串下：
//   - 不得 panic；
//   - 成功返回的 kind 必须非空且过得了 ValidKind（它直接变成 cobra 子命令名与二进制名前缀），
//     driver 必须非空；
//   - 失败返回必须带非空 message（I4：信封里的 message 是唯一诊断，空消息等于没有）。
func FuzzParsePluginRef(f *testing.F) {
	for _, s := range []string{
		"db:postgres", "db-postgres", ":echo", "db:", ":", "-", "db-mysql--x",
		"db:post:gres", "  db:sftp  ", "中文:驱动", "db:/abs", "DB:postgres",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, ref string) {
		kind, driver, err := ParsePluginRef(ref)
		if err != nil {
			if strings.TrimSpace(err.Error()) == "" {
				t.Fatalf("ParsePluginRef(%q) 失败但 message 为空", ref)
			}
			return
		}
		if kind == "" || driver == "" {
			t.Fatalf("ParsePluginRef(%q) 成功却返回空段：kind=%q driver=%q", ref, kind, driver)
		}
		if !ValidKind(kind) {
			t.Fatalf("ParsePluginRef(%q) 返回了非法 kind %q", ref, kind)
		}
		// 冒号形态优先：只要原文带 ':'，kind 里就不该再出现裸写形态的首个 '-' 切分残渣。
		if i := strings.IndexByte(strings.TrimSpace(ref), ':'); i > 0 && kind != strings.TrimSpace(ref)[:i] {
			t.Fatalf("ParsePluginRef(%q) 含 ':' 却按 '-' 切出 kind=%q", ref, kind)
		}
	})
}
