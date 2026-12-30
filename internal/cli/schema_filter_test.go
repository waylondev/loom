// ADR-140：`loom schema --filter` —— 索引视图的过滤。
//
// 1307 个能力的索引一次全给会吃掉 agent 的上下文，而它真正想问的是"有没有跟附件
// 相关的接口"。所以过滤要满足三件事：**只看名字与说明**（不解释业务语义）、
// **永不谎报**（matched_total 恒为全量匹配数，截断用 truncated 自述）、
// **不与精确查询混用**（同给即报错，不猜）。
package cli

import (
	"strings"
	"testing"
)

func fakeServices() map[string]any {
	return map[string]any{
		"http.issues_add_assignees":       map[string]any{"capability": "http.issues_add_assignees", "description": "Adds up to 10 assignees"},
		"http.repos_upload_release_asset": map[string]any{"capability": "http.repos_upload_release_asset", "description": "Upload a release asset"},
		"db.query":                        map[string]any{"capability": "db.query"},
		"file.open":                       map[string]any{"capability": "file.open"},
	}
}

func TestFilterServicesMatchesNameAndDescription(t *testing.T) {
	// 名字命中：`release` 在能力名里。
	view, total := filterServices(fakeServices(), "release", 0)
	if total != 1 || len(view) != 1 {
		t.Fatalf("按能力名过滤不对: total=%d view=%v", total, view)
	}
	if _, ok := view["http.repos_upload_release_asset"]; !ok {
		t.Fatalf("应命中 release asset 那条: %v", view)
	}
	// 说明命中：`assignees` 只出现在 description 里（能力名里是下划线形态也会命中，
	// 所以这里用说明里独有的词 "adds up"）。
	view2, total2 := filterServices(fakeServices(), "adds up", 0)
	if total2 != 1 {
		t.Fatalf("按说明过滤不对: total=%d（%v）", total2, view2)
	}
	// 大小写不敏感：agent 不该被 GitHub 的 "Upload" 大小写绊住。
	_, total3 := filterServices(fakeServices(), "UPLOAD", 0)
	if total3 != 1 {
		t.Fatalf("过滤应不区分大小写: total=%d", total3)
	}
	// 空过滤 = 全量（命令行侧空串走的是"不带 --filter"的分支，这里只钉住函数行为）。
	_, totalAll := filterServices(fakeServices(), "", 0)
	if totalAll != 4 {
		t.Fatalf("空过滤应全量: total=%d", totalAll)
	}
}

func TestFilterServicesTruncationIsSelfDescribing(t *testing.T) {
	view, total := filterServices(fakeServices(), "http.", 1)
	if len(view) != 1 {
		t.Fatalf("--limit 1 应只给 1 条: %v", view)
	}
	// 关键：截断时 total 仍是**全量匹配数**。只给 1 条而不说总数，读者会以为只有 1 条命中。
	if total != 2 {
		t.Fatalf("matched_total 应为全量匹配数 2，实际 %d", total)
	}
}

func TestFilterServicesNoMatch(t *testing.T) {
	view, total := filterServices(fakeServices(), "zzz-nothing", 0)
	if total != 0 || len(view) != 0 {
		t.Fatalf("无匹配应给空视图: total=%d view=%v", total, view)
	}
}

// 排序可预测：同一份索引任何时候给出同一个顺序（按能力名字典序）。
func TestFilterServicesOrderIsStable(t *testing.T) {
	view, _ := filterServices(fakeServices(), "http.", 0)
	names := make([]string, 0, len(view))
	for n := range view {
		names = append(names, n)
	}
	if len(names) != 2 || !strings.HasPrefix(names[0], "http.issues") {
		t.Fatalf("顺序应按字典序: %v", names)
	}
}

// 空过滤、负 limit、无过滤却给 limit：三种"写了但没写对"都必须 fail-closed。
// 串默认值（空串=全量、负数=不截断）会让调用方以为自己过滤了，比报错更难查。
func TestSchemaFilterArgsFailClosed(t *testing.T) {
	home := t.TempDir()
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"空 filter", []string{"--filter", ""}, "--filter 需要一个非空子串"},
		{"负 limit", []string{"--filter", "x", "--limit", "-1"}, "--limit 不能为负"},
		{"只给 limit", []string{"--limit", "3"}, "--limit 只与 --filter 同用"},
	}
	for _, c := range cases {
		out, code := runCLI(append([]string{"--home", home, "schema"}, c.args...)...)
		if code != 2 {
			t.Fatalf("%s: exit=%d，应为 2（%s）", c.name, code, out)
		}
		if !strings.Contains(out, c.want) {
			t.Fatalf("%s: message 没说明怎么改（%s）", c.name, out)
		}
	}
}
