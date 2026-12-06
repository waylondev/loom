package cli

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// testimonialTag 是"这个后端的这个码有 CI 断言"的机械标记，形如：
//
//	assert "[E7:pg] 4.5.3 授权拒绝 → exit 7"        单个后端
//	assert "[E6:$BACKEND] 4.5.2 慢语句 … → exit 6"   脚本按驱动参数化跑的那几条
//
// 为什么要有它：09 的「错误码 × 后端」矩阵是手写的，而手写的东西会过期——
// 本轮之前已经发生过两次"矩阵写着 CI、脚本里其实没有这条断言"。矩阵过期比代码出错
// 更危险：它让读者相信一个不存在的证据。所以这里把"说过"和"跑过"对起来。
//
// 为什么标到后端粒度、而不是脚本粒度：`acceptance-backend.sh` 一个脚本服务四个后端，
// 脚本级标签只能说"这个脚本里有这条断言"，说不了"postgres 那一格真的跑过"。
// `$BACKEND` 是显式的例外——那一行本来就是按驱动参数化跑的，脚本用
// `# matrix-backends:` 自述它会以哪些后端身份运行，对账时展开成那几个后端。
var testimonialTag = regexp.MustCompile(`\[E([0-9]):([a-z]+|\$BACKEND)\]`)

// scriptBackendsDecl 是脚本自述：`# matrix-backends: pg mysql oracle redis`。
var scriptBackendsDecl = regexp.MustCompile(`(?m)^# matrix-backends: ([a-z ]+)$`)

// matrixBackendScript 把矩阵列名（小写后端键）映射到真正承载断言的脚本。
var matrixBackendScript = map[string]string{
	"pg":     "acceptance-backend.sh",
	"mysql":  "acceptance-backend.sh",
	"oracle": "acceptance-backend.sh",
	"redis":  "acceptance-backend.sh",
	"mongo":  "acceptance-mongo.sh",
	"kafka":  "acceptance-mq.sh",
	"mqtt":   "acceptance-mq.sh",
	"sftp":   "acceptance-file.sh",
	"http":   "acceptance-http.sh",
}

// TestErrorCodeMatrix 双向对账 docs/09 的证据矩阵与 acceptance 脚本：
//
//  1. 矩阵说某后端某码是 "CI" → 该后端的脚本里必须有 [E<码>:<该后端>] 断言；
//  2. 脚本里出现 [E<码>:<后端>] → 矩阵该格必须以 "CI" 起头。
//
// 只认 "CI" 起头的格；"真机""单测""未做断言""—" 不参与（真机是本地记录，CI 无法核实）。
// 两个方向都做过变异验证：删掉某个标签 → 方向一红；把某一列降级成"真机" → 方向二红。
func TestErrorCodeMatrix(t *testing.T) {
	root := filepath.Join("..", "..")
	doc09 := readDoc(t, filepath.Join(root, "docs", "09-acceptance.md"))

	rows, order := errorMatrix(t, doc09)
	if len(rows) == 0 {
		t.Fatal("09 里没找到错误码矩阵（表头应以 | 错误码 | PG | 开头）")
	}

	// claims：脚本 → 后端 → 该后端被断言过的码集合。
	claims := map[string]map[string]map[string]bool{}
	for _, script := range uniqueScripts() {
		src := readDoc(t, filepath.Join(root, "scripts", script))
		m := scriptBackendsDecl.FindStringSubmatch(src)
		if m == nil {
			t.Errorf("scripts/%s 没有 `# matrix-backends:` 自述行，标签的后端身份无从核对", script)
			continue
		}
		backends := strings.Fields(m[1])
		claims[script] = map[string]map[string]bool{}
		for _, tag := range testimonialTag.FindAllStringSubmatch(src, -1) {
			code, who := tag[1], tag[2]
			targets := []string{who}
			if who == "$BACKEND" {
				targets = backends
			} else if !containsString(backends, who) {
				t.Errorf("scripts/%s 里出现 [E%s:%s]，但该脚本自述的后端只有 %v（拼错了？）",
					script, code, who, backends)
				continue
			}
			for _, b := range targets {
				if claims[script][b] == nil {
					claims[script][b] = map[string]bool{}
				}
				claims[script][b][code] = true
			}
		}
	}

	// 方向一：矩阵的 CI 主张必须有对应后端的标签兜底。
	for _, code := range order {
		for backend, cell := range rows[code] {
			if !strings.HasPrefix(cell, "CI") {
				continue
			}
			key := strings.ToLower(backend)
			script, ok := matrixBackendScript[key]
			if !ok {
				t.Errorf("矩阵列 %q 没有对应的 acceptance 脚本映射（码 %s）", backend, code)
				continue
			}
			if !claims[script][key][code] {
				t.Errorf("矩阵说 %s 的 %s 是 CI，但 scripts/%s 里没有 [E%s:%s] 断言（该后端现有标签：%s）",
					backend, code, script, code, key, describeClaims(claims[script][key]))
			}
		}
	}

	// 方向二：脚本里的标签必须在矩阵里被承认，否则就是"脚本在验一个矩阵不认的格"。
	for script, perBackend := range claims {
		for backend, codes := range perBackend {
			for code := range codes {
				cell := rows[code][backend]
				if !strings.HasPrefix(cell, "CI") {
					t.Errorf("scripts/%s 有 [E%s:%s] 断言，但矩阵里 %s 的 %s 不是 CI（现状：%q）",
						script, code, backend, strings.ToUpper(backend), code, cell)
				}
			}
		}
	}
}

func uniqueScripts() []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range matrixBackendScript {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func describeClaims(m map[string]bool) string {
	if len(m) == 0 {
		return "一条都没有"
	}
	var codes []string
	for c := range m {
		codes = append(codes, c)
	}
	return "只有 " + strings.Join(codes, ",")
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
			row[strings.ToLower(col)] = cells[j+1]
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
