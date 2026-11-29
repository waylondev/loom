package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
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
