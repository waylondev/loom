package cli

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// testimonialTag 是"这一格有 CI 断言"的机械标记：acceptance 脚本里的断言描述带上
// `[E<exit_code>]`（如 `assert "[E7] 4.5.3 授权拒绝 → exit 7"`）。
//
// 为什么要有它：09 的「错误码 × 后端」矩阵是手写的，而手写的东西会过期——
// 本轮之前已经发生过两次"矩阵写着 CI、脚本里其实没有这条断言"（一次是 ci.yml
// 新增 job 没登记 07 §3.1，一次是 5.3 换成不给 --group）。矩阵过期比代码出错更危险：
// 它让读者相信一个不存在的证据。所以这里把"说过"和"跑过"对起来。
var testimonialTag = regexp.MustCompile(`\[E([0-9])\]`)

// matrixBackendScript 把矩阵的列名映射到真正承载断言的脚本。
// 同一个脚本服务多个后端（PG/MySQL/Oracle/Redis 共用一个），这是脚本的组织方式，
// 不是对账的漏洞：标记只需证明"这条断言在这个脚本里存在"。
var matrixBackendScript = map[string]string{
	"PG":     "acceptance-backend.sh",
	"MySQL":  "acceptance-backend.sh",
	"Oracle": "acceptance-backend.sh",
	"Redis":  "acceptance-backend.sh",
	"Kafka":  "acceptance-mq.sh",
	"MQTT":   "acceptance-mq.sh",
	"SFTP":   "acceptance-file.sh",
	"HTTP":   "acceptance-http.sh",
}

// TestErrorCodeMatrix 双向对账 docs/09 的证据矩阵与 acceptance 脚本：
//
//  1. 矩阵说某后端某码是 "CI" → 该后端的脚本里必须有对应的 [E<码>] 断言；
//  2. 脚本里出现 [E<码>] → 矩阵里该脚本对应的后端中，至少有一个把该码标成 "CI"。
//
// 只认 "CI" 起头的格；"真机""单测""未做断言""—" 不参与（真机是本地记录，CI 无法核实）。
func TestErrorCodeMatrix(t *testing.T) {
	root := filepath.Join("..", "..")
	doc09 := readDoc(t, filepath.Join(root, "docs", "09-acceptance.md"))

	rows, order := errorMatrix(t, doc09)
	if len(rows) == 0 {
		t.Fatal("09 里没找到错误码矩阵（表头应以 | 错误码 | PG | 开头）")
	}

	// 反向索引：脚本 → 该脚本里声明的码集合。
	tagged := map[string]map[string]bool{}
	for _, script := range uniqueValues(matrixBackendScript) {
		src := readDoc(t, filepath.Join(root, "scripts", script))
		set := map[string]bool{}
		for _, m := range testimonialTag.FindAllStringSubmatch(src, -1) {
			set[m[1]] = true
		}
		tagged[script] = set
	}

	// 方向一：矩阵的 CI 主张必须有标签兜底。
	for _, code := range order {
		for backend, cell := range rows[code] {
			if !strings.HasPrefix(cell, "CI") {
				continue
			}
			script, ok := matrixBackendScript[backend]
			if !ok {
				t.Errorf("矩阵列 %q 没有对应的 acceptance 脚本映射（码 %s）", backend, code)
				continue
			}
			if !tagged[script][code] {
				t.Errorf("矩阵说 %s 的 %s 是 CI，但 scripts/%s 里没有 [E%s] 断言",
					backend, code, script, code)
			}
		}
	}

	// 方向二：脚本里的标签必须在矩阵里被承认，否则就是"脚本在验一个矩阵不认的格"。
	for script, codes := range tagged {
		for code := range codes {
			claimed := false
			for backend, want := range matrixBackendScript {
				if want != script {
					continue
				}
				if strings.HasPrefix(rows[code][backend], "CI") {
					claimed = true
					break
				}
			}
			if !claimed {
				t.Errorf("scripts/%s 有 [E%s] 断言，但矩阵里没有任何后端把 %s 标成 CI", script, code, code)
			}
		}
	}
}

// errorMatrix 解析 09 里那张「错误码 | PG | MySQL | …」表。
// 返回 码 → (列名 → 单元格文本)，以及码的出现顺序（错误信息里可读）。
func errorMatrix(t *testing.T, doc string) (map[string]map[string]string, []string) {
	t.Helper()
	lines := strings.Split(doc, "\n")
	header := -1
	for i, ln := range lines {
		if strings.HasPrefix(strings.TrimSpace(ln), "| 错误码 | PG |") {
			header = i
			break
		}
	}
	if header < 0 {
		return nil, nil
	}
	cols := tableCells(lines[header])
	if len(cols) < 2 || cols[0] != "错误码" {
		t.Fatalf("矩阵表头解析失败：%v", cols)
	}

	rows := map[string]map[string]string{}
	var order []string
	for _, ln := range lines[header+1:] {
		trimmed := strings.TrimSpace(ln)
		if !strings.HasPrefix(trimmed, "|") {
			break
		}
		cells := tableCells(ln)
		if len(cells) != len(cols) {
			continue // 分隔行 |---|---|
		}
		code := strings.Fields(cells[0])[0]
		if len(code) != 1 || code < "0" || code > "9" {
			continue
		}
		row := map[string]string{}
		for j, col := range cols[1:] {
			row[col] = cells[j+1]
		}
		rows[code] = row
		order = append(order, code)
	}
	return rows, order
}

// tableCells 按 `|` 切一行表格，去掉首尾空单元与两侧空白。
func tableCells(line string) []string {
	parts := strings.Split(strings.TrimSpace(line), "|")
	if len(parts) >= 2 {
		parts = parts[1 : len(parts)-1]
	}
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func uniqueValues(m map[string]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range m {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
