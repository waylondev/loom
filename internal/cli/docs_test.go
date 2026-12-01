package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestDocsConsistentWithTree 是"文档与实现不打架"的机械门禁（09 §8.10）。
//
// 只断言三件可从文件系统直接判定的事实，不做任何语义判断：
//  1. 07 §2 目录树里列出的 `internal/{...}` 包必须真实存在；
//  2. 真实存在的 `plugins/*` 必须出现在 07 §2 目录树与 README 目录结构里；
//  3. 文档里出现的已删除宿主包名（guard / policy）必须与"没有/已随/删除/矛盾"同句——
//     即只允许作为否定陈述存在，不允许被当成现存组件引用。
//
// 它挡的是"改完代码忘改文档"这一类漂移，不是文档措辞风格。
func TestDocsConsistentWithTree(t *testing.T) {
	root := filepath.Join("..", "..")
	docs := filepath.Join(root, "docs")

	doc07 := readDoc(t, filepath.Join(docs, "07-engineering-baseline.md"))
	readme := readDoc(t, filepath.Join(root, "README.md"))

	// 1. internal 目录 → 07 §2 的 internal/{...} 列表
	want := parseBracedList(t, doc07, "internal/{")
	have := dirNames(t, filepath.Join(root, "internal"))
	for _, name := range have {
		if !want[name] {
			t.Errorf("internal/%s 真实存在，但 07 §2 目录树未列出", name)
		}
	}
	for name := range want {
		if _, err := os.Stat(filepath.Join(root, "internal", name)); err != nil {
			t.Errorf("07 §2 目录树列了 internal/%s，但该目录不存在", name)
		}
	}

	// 2. plugins/* → 07 §2 与 README 的插件清单
	pluginTree := section(doc07, "├── plugins/", "└──")
	readmeTree := section(readme, "├─ plugins/", "\n")
	for _, name := range dirNames(t, filepath.Join(root, "plugins")) {
		if !strings.Contains(pluginTree, name) {
			t.Errorf("plugins/%s 真实存在，但 07 §2 目录树未列出", name)
		}
		if !strings.Contains(readmeTree, name) {
			t.Errorf("plugins/%s 真实存在，但 README 目录结构未列出", name)
		}
	}

	// 3. 已删除的宿主包名只允许以否定句出现
	matches, err := filepath.Glob(filepath.Join(docs, "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range matches {
		for i, line := range strings.Split(readDoc(t, f), "\n") {
			if !strings.Contains(line, "internal/guard") && !strings.Contains(line, "internal/policy") {
				continue
			}
			if !containsAny(line, "没有", "已随", "已删除", "删除", "矛盾", "仍列") {
				t.Errorf("%s:%d 引用了已删除的宿主包，但句子不是否定陈述：%s",
					filepath.Base(f), i+1, strings.TrimSpace(line))
			}
		}
	}

	// 4. docs 内部链接不得 404（07 §5 第 2 条）
	for _, f := range matches {
		src := readDoc(t, f)
		for _, m := range linkRe.FindAllStringSubmatch(src, -1) {
			link := strings.TrimSpace(m[1])
			if link == "" || strings.HasPrefix(link, "http://") ||
				strings.HasPrefix(link, "https://") || strings.HasPrefix(link, "mailto:") {
				continue
			}
			// 相对文档目录解析；文档里的链接都是仓库内路径
			if _, err := os.Stat(filepath.Join(docs, filepath.FromSlash(link))); err != nil {
				t.Errorf("%s: 链接目标不存在 %q", filepath.Base(f), link)
			}
		}
	}
}

// linkRe 抓取 markdown 行内链接目标（去掉 #锚点）。
var linkRe = regexp.MustCompile(`\]\(([^)]+)\)`)

// parseBracedList 取 "internal/{" 之后到 "}" 之间的逗号分隔名字。
func parseBracedList(t *testing.T, src, marker string) map[string]bool {
	t.Helper()
	i := strings.Index(src, marker)
	if i < 0 {
		t.Fatalf("文档中没有 %q 段（07 §2 目录树被改写了？请同步本测试）", marker)
	}
	rest := src[i+len(marker):]
	j := strings.Index(rest, "}")
	if j < 0 {
		t.Fatalf("%q 段缺少收尾 }", marker)
	}
	out := map[string]bool{}
	for _, s := range strings.Split(rest[:j], ",") {
		if s = strings.TrimSpace(s); s != "" {
			out[s] = true
		}
	}
	return out
}

// section 取 from 之后第一行到 to 之间（不含端点）的文本；找不到就返回空串。
func section(src, from, to string) string {
	i := strings.Index(src, from)
	if i < 0 {
		return ""
	}
	rest := src[i:]
	if j := strings.Index(rest, to); j >= 0 {
		return rest[:j]
	}
	return rest
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读目录 %s: %v", dir, err)
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}

func readDoc(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s: %v", path, err)
	}
	return string(b)
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// TestDocsBackendStatus 是"后端状态只有一份事实源"的机械门禁（09 §8.32）。
//
// 背景：同一件事（哪个后端有真实闭环）曾在 README 能力表、README 里程碑、09 §1、09 §5、
// 09 §7 五处各写一遍；v0.1.2 把 e2e-mq / e2e-backends 接进 CI 后有两处没跟上，外部按文档
// 得出"只有三条可信链路"的错误结论。此处只断言可从 ci.yml 与磁盘直接判定的四件事：
//
//  1. ci.yml 的每个 job 都必须写进 07 §3.1 的门禁表（新增 CI job 不能只活在 workflow 里）；
//  2. e2e-* job 存在时，README 与 09 §5 里对应后端的行必须引用该 job，且不得再写"待环境"；
//  3. e2e-file 存在时 09 必须有 §8.31（防止跨文档引用悬空）；
//  4. 文档里"N 个插件 module"/"构建 N 个插件"的数字必须等于 plugins/*/go.mod 的真实数量。
//
// 它挡的是机械漂移（job 增删、计数、状态措辞），不判断文案好坏。
func TestDocsBackendStatus(t *testing.T) {
	root := filepath.Join("..", "..")
	ci := readDoc(t, filepath.Join(root, ".github", "workflows", "ci.yml"))
	jobs := ciJobNames(t, ci)

	doc07 := readDoc(t, filepath.Join(root, "docs", "07-engineering-baseline.md"))
	doc09 := readDoc(t, filepath.Join(root, "docs", "09-acceptance.md"))
	readme := readDoc(t, filepath.Join(root, "README.md"))

	// 1. CI job ↔ 07 §3.1 门禁表
	for _, job := range sortedKeys(jobs) {
		if !strings.Contains(doc07, "| `"+job+"` |") {
			t.Errorf("ci.yml 有 job %q，但 07 §3.1 的门禁表未记录", job)
		}
	}

	// 2/3. e2e job ↔ 能力表行
	links := []struct {
		job  string
		keys []string
	}{
		{"e2e-backends", []string{"`db-mysql`", "`db-redis`"}},
		{"e2e-mq", []string{"`mq-kafka`", "`mq-mqtt`"}},
		// 安全层另有一条证据线：SASL_SSL / MQTT 带凭据的真跑记录必须被能力表引用，
		// 否则"协议形态已验"只活在 09 §8.38 里，外部读表仍会以为只管 PLAINTEXT。
		{"e2e-mq-security", []string{"`mq-kafka`", "`mq-mqtt`"}},
		{"e2e-file", []string{"`file-sftp`"}},
		{"e2e-oracle", []string{"`db-oracle`"}},
	}
	// 09 的插件清单在 §2 也出现过一行（"全部 N 个 module：…"），故状态行只在 §5 表内找。
	doc09Sec5 := section(doc09, "## 5. M3 第一方插件", "\n## 6.")

	// README 的命令面表也提到 `db-redis`（"插件可追加 scan/pipeline"），故只扫能力表这一段。
	readmeCaps := section(readme, "| 能力 | 插件 | 引擎 | 状态 |", "\n**result 的形状")

	docs := []struct{ name, src string }{
		{"README.md 能力表", readmeCaps},
		{"docs/09 §5", doc09Sec5},
	}
	for _, l := range links {
		if !jobs[l.job] {
			continue
		}
		for _, doc := range docs {
			for _, key := range l.keys {
				row, ok := tableRow(doc.src, key)
				if !ok {
					t.Errorf("%s 里找不到 %s 所在的能力表行（表被改写？）", doc.name, key)
					continue
				}
				if !strings.Contains(row, l.job) {
					t.Errorf("%s 的 %s 行未引用 CI job %q（证据丢了）：%s", doc.name, key, l.job, row)
				}
				if containsAny(row, "待服务环境", "待环境") {
					t.Errorf("%s 的 %s 行仍标「待环境」，但 CI job %q 存在：%s", doc.name, key, l.job, row)
				}
			}
		}
	}

	// e2e-file / e2e-oracle 的跨文档引用不能悬空（07 §3.1 指向 09 §8.31 / §8.33）
	if jobs["e2e-file"] && !strings.Contains(doc09, "### 8.31") {
		t.Errorf("07 §3.1 / 04 引用了 09 §8.31，但 09 没有这一节")
	}
	if jobs["e2e-oracle"] && !strings.Contains(doc09, "### 8.33") {
		t.Errorf("07 §3.1 的 e2e-oracle 行引用了 09 §8.33，但 09 没有这一节")
	}
	if jobs["e2e-mq-security"] && !strings.Contains(doc09, "### 8.38") {
		t.Errorf("07 §3.1 的 e2e-mq-security 行引用了 09 §8.38，但 09 没有这一节")
	}
	// 一旦 §8.31 记下绿 run，状态行就不能再写"待补"——两批改动合并后最容易漏的一步。
	if jobs["e2e-file"] && strings.Contains(section(doc09, "### 8.31", "\n### 8.32"), "十 job 全绿") {
		for _, doc := range docs {
			if row, ok := tableRow(doc.src, "`file-sftp`"); ok && strings.Contains(row, "待补") {
				t.Errorf("%s 的 file-sftp 行仍写「待补」，但 §8.31 已记录绿 run：%s", doc.name, row)
			}
		}
	}

	// 4. 插件 module 计数与磁盘一致
	want := countPluginModules(t, filepath.Join(root, "plugins"))
	for _, doc := range []struct{ name, src string }{
		{"README.md", readme},
		{"docs/07", doc07},
		{"docs/09", doc09},
	} {
		for _, re := range []*regexp.Regexp{reModuleCount, reBuildCount} {
			for _, m := range re.FindAllStringSubmatch(doc.src, -1) {
				if m[1] != strconv.Itoa(want) {
					t.Errorf("%s 写了 %q 个插件，磁盘上是 %d 个（plugins/*/go.mod）", doc.name, m[1], want)
				}
			}
		}
	}
	// 5. 审计事件数只有一处事实源（ADR-054 = 6 事件）
	for _, doc := range []struct{ name, src string }{
		{"README.md", readme},
		{"docs/README.md", readDoc(t, filepath.Join(root, "docs", "README.md"))},
		{"docs/09 §1", section(doc09, "## 1. 结论摘要", "\n## 2.")},
	} {
		for _, m := range reAuditEvents.FindAllStringSubmatch(doc.src, -1) {
			if m[1] != "6" {
				t.Errorf("%s 写了 %q 事件接线，ADR-054 定的是 6 事件", doc.name, m[1])
			}
		}
	}
}

// TestCIWorkflowIsValidYAML 把 ci.yml 真解析一遍，并与文本解析出的 job 名交叉比对。
//
// 它挡的是"workflow 缩进/引号写坏、GitHub 上才红"这一类事故（09 §8.18 记过一次）：
// YAML 解析出的 job 集合必须与 ciJobNames 的文本结果一致，否则说明要么 YAML 坏了，
// 要么本测试的文本解析器与真实结构脱节。
func TestCIWorkflowIsValidYAML(t *testing.T) {
	root := filepath.Join("..", "..")
	path := filepath.Join(root, ".github", "workflows", "ci.yml")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 ci.yml: %v", err)
	}
	text := string(b)
	fromText := ciJobNames(t, text)

	var doc struct {
		Jobs map[string]any `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("ci.yml 不是合法 YAML：%v", err)
	}
	if len(doc.Jobs) == 0 {
		t.Fatalf("ci.yml 的 jobs 解析为空")
	}
	if len(doc.Jobs) != len(fromText) {
		t.Errorf("YAML 解析出 %d 个 job，文本解析出 %d 个——workflow 结构或解析器有一边脱节",
			len(doc.Jobs), len(fromText))
	}
	for name := range doc.Jobs {
		if !fromText[name] {
			t.Errorf("YAML 里有 job %q，但文本解析没识别（缩进被改坏？）", name)
		}
	}
}

var (
	reModuleCount = regexp.MustCompile(`(\d+) 个插件 module`)
	reBuildCount  = regexp.MustCompile(`构建 (\d+) 个插件`)
	reAuditEvents = regexp.MustCompile(`(\d+) 事件接线`)
)

// ciJobNames 取 ci.yml `jobs:` 段里顶格两空格的 job 名。
func ciJobNames(t *testing.T, src string) map[string]bool {
	t.Helper()
	i := strings.Index(src, "\njobs:")
	if i < 0 {
		t.Fatalf("ci.yml 里没有 jobs: 段（workflow 被改写？请同步本测试）")
	}
	jobRe := regexp.MustCompile(`^  ([a-z][a-z0-9-]*):$`)
	out := map[string]bool{}
	for _, line := range strings.Split(src[i:], "\n") {
		line = strings.TrimRight(line, "\r")
		if m := jobRe.FindStringSubmatch(line); m != nil {
			out[m[1]] = true
		}
	}
	if len(out) == 0 {
		t.Fatalf("ci.yml 的 jobs: 段没有解析出任何 job")
	}
	return out
}

// tableRow 返回第一行"以 | 开头且含 key"的 markdown 表行。
func tableRow(src, key string) (string, bool) {
	for _, line := range strings.Split(src, "\n") {
		if strings.HasPrefix(line, "| ") && strings.Contains(line, key) {
			return line, true
		}
	}
	return "", false
}

func countPluginModules(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	for _, name := range dirNames(t, dir) {
		if _, err := os.Stat(filepath.Join(dir, name, "go.mod")); err == nil {
			n++
		}
	}
	return n
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
