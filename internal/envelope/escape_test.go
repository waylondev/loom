package envelope

import (
	"bytes"
	"encoding/json"
	"testing"
)

// TestBodyNotHTMLEscaped（ADR-090）：信封序列化不得把 < > & 写成 \u003c 转义。
//
// 默认 json.Marshal 会做 HTML 转义——语义不变但字节虚增：XML/HTML body 里每个
// 「<」多 5 字节（真机 138 KB XML 虚增约 28 KB），agent 读到的也是转义形态。
// 断言：① stdout 里不出现 \u003c；② 解码回来的 body 与原文逐字节一致（关掉
// 转义不得顺带改坏内容）；③ 单行约束不变。
func TestBodyNotHTMLEscaped(t *testing.T) {
	body := `<?xml version="1.0"?><root a="1"><x>a & b < c</x></root>`
	env := OK("http.get", "wb", "http:raw", map[string]any{"status": 200, "body": body}, 0)

	var b bytes.Buffer
	if err := Write(&b, env); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if bytes.Contains(b.Bytes(), []byte(`\u003c`)) || bytes.Contains(b.Bytes(), []byte(`\u0026`)) {
		t.Fatalf("信封仍做 HTML 转义：%s", b.String())
	}
	var got struct {
		Result struct {
			Body string `json:"body"`
		} `json:"result"`
	}
	if err := json.Unmarshal(b.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got.Result.Body != body {
		t.Fatalf("body 解码后与原文不一致：%q", got.Result.Body)
	}
	if bytes.Count(b.Bytes(), []byte("\n")) != 1 {
		t.Fatalf("stdout 必须恰好 1 行：%q", b.String())
	}
}
