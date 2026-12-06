package registry

import (
	"encoding/json"
	"testing"
)

// FuzzManifestValidate 盯住"坏 manifest 只会得到错误，不会得到 panic 或半个插件"：
// manifest 是插件自述的唯一事实源（能力、入参/出参 schema、写路径、边界），
// 它的解析与校验跑在宿主里、输入来自任意第三方插件进程，因此必须是纯函数式的拒绝。
func FuzzManifestValidate(f *testing.F) {
	for _, s := range []string{
		`{}`,
		`{"kind":"db","driver":"file","version":"0.1.0","sdk_version":"0.2.0","capabilities":["db.query"]}`,
		`{"kind":"DB","driver":"file","version":"","sdk_version":"","capabilities":[]}`,
		`{"kind":"db","driver":"file","capabilities":["db.query"],"output_schemas":{"db.query":{"type":"object"}}}`,
		`{"kind":"db","driver":"file","capabilities":["db.query"],"output_schemas":{"db.query":{"required":["a","a"]}}}`,
		`{"kind":"db","driver":"file","capabilities":["db.query"],"config_schemas":{"db.query":{"properties":{"x":{"enum":[]}}}}}`,
		`{"kind":"db","driver":"file","capabilities":["db.query"],"boundaries":[{"param":"path","source":"root"}]}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		var m Manifest
		if err := json.Unmarshal(raw, &m); err != nil {
			return // 非对象/类型不符：解析层已经拒绝，不在本函数输入域
		}
		if err := m.Validate(); err != nil {
			if err.Error() == "" {
				t.Fatalf("Validate 失败但 message 为空（输入 %s）", raw)
			}
			return
		}
		// Validate 通过 = 宿主会把这个 manifest 当成"可用的插件"：它得能被审计而不炸，
		// 且声明的每个能力都必须落在 capabilities 里（否则命令面会出现调用即不可用的能力）。
		for _, issue := range m.Audit() {
			_ = issue.Check
		}
		for _, cap := range m.Capabilities {
			if !validCapability(m.Kind, cap) {
				t.Fatalf("Validate 放过了非法能力名 %q（kind=%q，输入 %s）", cap, m.Kind, raw)
			}
		}
	})
}
