// index.json ↔ 插件目录 的对账（ADR-049）。
//
// 一个插件的"存在"有两处登记事实：index.json（宿主登记：kind/driver/version/sha256）
// 与插件目录里的实际文件（物理事实）。两者都有不可替代的理由——index 提供脱敏的
// 版本/哈希元数据，目录提供执行体与本机可删除性（用户手拷/手删都很自然）——所以
// DRY 的处置不是删掉一份，而是在自省时对账：谁被删了、谁没登记、谁的哈希对不上。
//
// 这里只做"读与比"，不改任何东西：修复动作属于 `plugin install` / `plugin uninstall`，
// 由人（或 agent）决定，宿主不擅自清理（与 AGENTS §1.1「不替用户决策」同源）。
package registry

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
)

// ReconcileReport 是 index.json（登记事实）与插件目录（物理事实）的对账结果。
//
// 三个偏差列表都是「可直接给人看的一行描述」，不是结构体：status 的消费端是 agent
// 与人，它们要的是"哪个插件、哪个文件、差在哪"，再结构化一层只会增加无用的嵌套。
type ReconcileReport struct {
	// Registered 是 index.json 里的条目数。
	Registered int `json:"registered"`
	// OnDisk 是目录里"看起来是插件二进制"的文件数（按命名规则过滤）。
	OnDisk int `json:"on_disk"`
	// Missing：index 登记了，但目录里没有对应文件（"file:sk loom-plugin-file-sk.exe"）。
	// 典型成因：手动删了 exe、或从别的机器同步了 index。
	Missing []string `json:"missing"`
	// Orphan：目录里有一个插件二进制，但 index 没有登记（"loom-plugin-x-y.exe"）。
	// 典型成因：手动拷入、或 index.json 被删/回滚。
	Orphan []string `json:"orphan"`
	// SHA256Mismatch：文件存在且 index 有哈希，但两者不同
	// （"loom-plugin-db-file.exe index=ab12… disk=cd34…"）。
	// 典型成因：重编译后直接覆盖了插件目录里的 exe（没走 plugin install）。
	SHA256Mismatch []string `json:"sha256_mismatch"`
}

// Consistent 表示三处偏差全为空。
func (r ReconcileReport) Consistent() bool {
	return len(r.Missing) == 0 && len(r.Orphan) == 0 && len(r.SHA256Mismatch) == 0
}

// pluginFilePattern 匹配插件二进制命名（registry.BinaryName 的产物）。
//
// 用正则而不是"文件存在就算"，但字符集刻意比 plugin.yaml 的 driver 规则**更窄**：
// kind/driver 段不允许出现 `.`。理由是插件目录是用户可写的普通目录，"loom-plugin-x-y.exe.bak"
// 这类副本几乎必然出现，而 `.` 是唯一能区分"名字的一部分"与"我加了后缀"的信号。
// 把非插件文件算进 orphan 会让对账结果永远不干净——噪声会训练人忽略告警，比不告警更糟。
var pluginFilePattern = regexp.MustCompile(`^loom-plugin-[a-z0-9_-]+-[a-z0-9_-]+` + platformExtPattern() + `$`)

// platformExtPattern 返回当前平台的后缀正则：Windows 要求 .exe，其他平台不要求。
func platformExtPattern() string {
	if runtime.GOOS == "windows" {
		return `\.exe`
	}
	return ""
}

// Reconcile 对账 index 与目录 dir。dir 不存在不算错（首次安装前就是空的）：
// 此时所有登记项都会落进 Missing，如实反映"登记了但还没装"。
//
// 哈希只在文件存在且 index 有登记值时计算——这是本函数唯一有 I/O 成本的部分，
// 且它回答的是"这个 exe 还是 install 时那个吗"，不问就没法答。
func Reconcile(dir string, idx *Index) ReconcileReport {
	r := ReconcileReport{Missing: []string{}, Orphan: []string{}, SHA256Mismatch: []string{}}
	if idx != nil {
		r.Registered = len(idx.Plugins)
	}

	// 盘上的插件文件（相对名 → 绝对路径）
	onDisk := map[string]string{}
	for _, p := range PluginBinaries(dir) {
		onDisk[filepath.Base(p)] = p
	}
	r.OnDisk = len(onDisk)

	// 方向一：登记 → 盘（缺失 / 哈希不符）
	if idx != nil {
		for _, ref := range sortedRefs(idx) {
			e := idx.Plugins[ref]
			path, present := onDisk[e.Binary]
			if !present {
				r.Missing = append(r.Missing, ref+" "+e.Binary)
				continue
			}
			if e.SHA256 == "" {
				continue // 未登记哈希（旧条目/手工放置）：不校验，向下兼容
			}
			got, err := SHA256File(path)
			if err != nil || got == e.SHA256 {
				continue
			}
			r.SHA256Mismatch = append(r.SHA256Mismatch,
				e.Binary+" index="+shortSHA(e.SHA256)+" disk="+shortSHA(got))
		}
	}

	// 方向二：盘 → 登记（孤儿）
	registeredBinary := map[string]bool{}
	if idx != nil {
		for _, e := range idx.Plugins {
			registeredBinary[e.Binary] = true
		}
	}
	names := make([]string, 0, len(onDisk))
	for n := range onDisk {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if !registeredBinary[n] {
			r.Orphan = append(r.Orphan, n)
		}
	}
	return r
}

// PluginBinaries 返回目录里"看起来是插件二进制"的文件绝对路径（按文件名排序）。
//
// 与 Reconcile 共用同一条命名规则：识别插件文件是**一处事实**，`status` 的对账与
// `plugin adopt` 的补登记必须用同一把尺子，否则两边会各自认为对方是孤儿。
// 目录不存在 → 空列表 + nil（首次运行前就是空的，不是错误）。
func PluginBinaries(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !pluginFilePattern.MatchString(e.Name()) {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, filepath.Join(dir, n))
	}
	return out
}

// sortedRefs 返回稳定顺序的 "kind:driver" 键（map 迭代顺序随机，报告要可 diff）。
func sortedRefs(idx *Index) []string {
	refs := make([]string, 0, len(idx.Plugins))
	for k := range idx.Plugins {
		refs = append(refs, k)
	}
	sort.Strings(refs)
	return refs
}

// shortSHA 截取哈希前 12 位用于人读；完整值仍在 index.json 与审计里可查。
func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
