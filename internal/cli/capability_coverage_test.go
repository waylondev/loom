package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// capabilityExempt 是"这个能力**不该**出现在 acceptance 脚本里"的豁免表，每条必须写清理由。
//
// 为什么要有理由字段：一个没有理由的豁免项，半年后没人知道它当初是"设计如此"还是
// "忘了做"——那正是 09 里那五格过期记录（把 CI 覆盖写成"真机"）的同一种腐烂。
var capabilityExempt = map[string]string{
	"cache.get": "进程内实现，没有目标系统；get/set/del 回环与 TTL 由 plugins/cache-memory 的单测覆盖",
	"cache.set": "同上（进程内，无外部系统）",
	"cache.del": "同上（进程内，无外部系统）",
	"echo.echo": "协议骨架（plugin init 的模板产物），无目标系统；由 plugins/echo 单测覆盖",
}

// TestCapabilityCoverage 是"声明即承诺"的机器版：
// 每个第一方插件在 plugin.yaml 里声明的能力，都必须在某个 acceptance 脚本里被**真正调用过一次**
// （形如 `L http send --instance …`），否则要么补断言，要么进 capabilityExempt 并写明理由。
//
// 粒度与边界（写清以免误读）：
//   - 只到 **kind + 能力名**。同一 kind 下多个驱动共用一个脚本时（`db query` 服务四个 DSN 驱动），
//     文本命中不能区分是哪个驱动跑过——那件事由 `TestErrorCodeMatrix` 的后端级标签负责，
//     两者是互补的：这里问"这个能力有没有被调用过"，那里问"这个后端的这个错误码有没有证据"。
//   - 只认 acceptance 脚本（`scripts/acceptance-*.sh`），不认插件自己的单测：单测覆盖的是映射函数，
//     脚本覆盖的是"经宿主、真进程、真目标系统走完一遍"。
//   - 豁免项必须是**现存**能力，否则报错（防止能力改名后留下僵尸豁免）。
func TestCapabilityCoverage(t *testing.T) {
	root := filepath.Join("..", "..")

	scripts, err := filepath.Glob(filepath.Join(root, "scripts", "acceptance-*.sh"))
	if err != nil || len(scripts) == 0 {
		t.Fatalf("没找到 acceptance 脚本：%v", err)
	}
	var all strings.Builder
	for _, s := range scripts {
		all.WriteString(readDoc(t, s))
		all.WriteString("\n")
	}
	body := all.String()

	dirs, err := filepath.Glob(filepath.Join(root, "plugins", "*"))
	if err != nil {
		t.Fatalf("列不出 plugins/: %v", err)
	}

	declared := map[string]string{} // capability -> plugin dir（用于报错定位）
	var ordered []string
	for _, d := range dirs {
		if fi, err := os.Stat(filepath.Join(d, "plugin.yaml")); err != nil || fi.IsDir() {
			continue // 只有源码子包会把 plugin.yaml 放在非目录位置；这里只认目录里的那份
		}
		p, err := loadPluginYAML(d)
		if err != nil {
			t.Fatalf("%s: 读 plugin.yaml 失败: %v", d, err)
		}
		for _, cap := range p.Capabilities {
			declared[cap] = filepath.Base(d)
			ordered = append(ordered, cap)
		}
	}
	if len(declared) == 0 {
		t.Fatal("没有从任何 plugin.yaml 里读到能力声明")
	}
	sort.Strings(ordered)

	for _, cap := range ordered {
		if _, ok := capabilityExempt[cap]; ok {
			continue
		}
		cli := strings.Replace(cap, ".", " ", 1) // db.query -> "db query"
		re := regexp.MustCompile(`(?m)(^|[\s"'(])` + regexp.QuoteMeta(cli) + `[ ]`)
		if !re.MatchString(body) {
			t.Errorf("能力 %s（%s）在任何 acceptance 脚本里都没有被调用过：补一条断言，或进 capabilityExempt 写明理由",
				cap, declared[cap])
		}
	}

	// 僵尸豁免：能力已经不存在（改名/删除），豁免条目就成了误导后来人的噪声。
	for cap := range capabilityExempt {
		if _, ok := declared[cap]; !ok {
			t.Errorf("capabilityExempt 里的 %q 不再被任何插件声明，删掉这条豁免", cap)
		}
	}
}
