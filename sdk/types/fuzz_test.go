package types

import (
	"encoding/json"
	"testing"
)

// FuzzCanonical 盯住"任何 JSON 值都能被规整成可再次序列化的线格式"这条不变量：
// Canonical 是失效安全层（ADR：数值/字节切片/NaN 等 gob 编不动的值都要在这里归一化），
// 它自己 panic 或返回编不动的东西，等于整个信封在插件侧就断了。
func FuzzCanonical(f *testing.F) {
	seeds := []string{
		`null`, `true`, `1`, `1.5`, `"s"`, `[]`, `{}`,
		`{"a":[1,2,{"b":null}]}`,
		`{"n":9007199254740993}`,
		`{"f":1e400}`,
		`[{"x":"\u0000"}]`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return // 非 JSON 输入不是本函数的输入域
		}
		got, cerr := Canonical(v)
		if cerr != nil {
			t.Fatalf("Canonical(%s) 报错：%v", raw, cerr)
		}
		if _, err := json.Marshal(got); err != nil {
			t.Fatalf("Canonical(%s) 结果无法 JSON 序列化：%v", raw, err)
		}
		// 规整必须幂等：再规整一次结果不变（否则"一次打击"不成立）。
		againVal, cerr2 := Canonical(got)
		if cerr2 != nil {
			t.Fatalf("二次 Canonical 报错：%v", cerr2)
		}
		if again, err := json.Marshal(againVal); err != nil {
			t.Fatalf("二次 Canonical 无法序列化：%v", err)
		} else if first, _ := json.Marshal(got); string(first) != string(again) {
			t.Fatalf("Canonical 不幂等：%s vs %s", first, again)
		}
		// NormalizeJSON 同理：不得 panic。
		dst := map[string]any{"v": got}
		NormalizeJSON(&dst)
	})
}
