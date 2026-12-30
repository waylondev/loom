// Package cli 实现宿主命令树（03 §5 调用语法 + 08 §1 布局权威）。
// 所有命令的 stdout 输出只能是 JSON 信封（internal/envelope）；
// cobra 帮助文本、错误提示、人类可读信息一律走 stderr。
package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"errors"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/waylondev/loom/internal/config"
	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/internal/registry"
)

// rootCtx 是全部命令 ctx 的父（N14：收到 SIGINT/SIGTERM → 取消在途调用）。
var rootCtx = context.Background()

// Run 是入口：构建命令树并执行，返回进程退出码。
//
// **恒等规则（03 §2.3）**：进程退出码必等于信封 `exit_code`。命令以「发信封」
// 结束（stdout 是唯一载体），故退出码由 envelope.LastExit() 带出——不能靠
// RunE 的返回值推断（恒为 nil）。
func Run(args []string) int {
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return RunWith(sigCtx, args, os.Stdout, os.Stderr)
}

// RunWith 是同进程执行版入口（库化嵌入用，pkg/loomhost 的唯一依赖点）。
//
// 与 Run 的差别只有三处，且都不改变契约：
//  1. ctx 由调用方给——**不装信号处理器**（父进程的信号归父进程，库不许抢）；
//  2. 信封写到调用方给的 out（默认仍是 os.Stdout，一行 JSON 不变）；
//  3. 帮助/人类信息写到 errOut。
//
// 并发约束：命令树会改包级状态（rootCtx / envelope 投递状态 / 动态命令树），
// 因此**同一进程内不可并发调用**；需要并发请各建一个宿主进程，或在 pkg/loomhost
// 外层串行化（它已经替你做了）。
func RunWith(ctx context.Context, args []string, out, errOut io.Writer) int {
	if ctx == nil {
		ctx = context.Background()
	}
	rootCtx = ctx
	envelope.Reset() // 同进程内重复执行（集成测试 / 库化嵌入）时重置投递状态
	restore := envelope.SetOutput(out)
	defer restore()

	root, treeErr := newRootCmd(args)
	root.SetArgs(args)
	// 帮助与使用信息只进 stderr；stdout 只可能是信封
	root.SetOut(errOut)
	root.SetErr(errOut)

	root.SilenceUsage = true
	root.SilenceErrors = true

	if err := root.Execute(); err != nil {
		// 未发信封的错误路径（未知子命令 / flag 解析失败）→ 兜底失败信封。
		// 03 §1：失败绝不静默无输出（"stdout 恰好一个信封"对失败同样成立）。
		//
		// 这里**不再**往 stderr 复述错误（旧版打印 `loom: unknown flag: --max_rows`
		// 共 31 B）：message 已在信封里，复述只会污染"只读 stderr 判健康"的
		// agent harness，也让"stderr 恒 0 字节"这条口径在参数错误时失效。
		if !envelope.Emitted() {
			env := execFailure(root, args, treeErr, err)
			// 已给出根因级修正位（如插件缺失的 expected.drivers）时不再被
			// "子命令不存在"的通用提示覆盖：通用提示会把根因降级成手误。
			// 配置解析失败（命令树为空）时同理：此时任何能力名都会"不存在"，
			// 补"子命令拼错"会让 agent 去改调用名，而根因是配置（ADR-108）。
			if env != nil && env.Error != nil && env.Error.Hint == "" && treeErr == nil {
				applyArgHint(root, args, err, env)
			}
			envelope.Emit(env)
		}
	}
	// 被信号打断且未产生信封（空闲态）→ 优雅退出 0（03 §3.1 中断语义）
	return envelope.LastExit()
}

// execFailure 归因「cobra 还没进 RunE 就失败」的兜底信封。
//
// 两条互斥的根因，退出码同为 2（都属"调用方/环境输入错"），但 error.code 必须可分
// （09 §7 #13）：建树时 config 就解析失败 → 命令树为空，**此时**任何能力命令都表现为
// `unknown command`，报 BAD_ARGUMENT 是把**后果**说成**原因**；真实原因是配置
// 不可用，故记 CONFIG_INVALID。
//
// 但 config 坏掉不该掩盖与它无关的错误（ADR-074）：`--output yaml`、`--timeout 999s`
// 这类契约 flag 的错误在命令树为空时同样会先炸，它们的真实原因就是调用方传错了，
// 必须如实报 BAD_ARGUMENT。故只有"未知命令"这一类才归因到 config。
// errConfigTree 是"配置与声明面自相矛盾"的哨兵（ADR-126）：能力命令在 PreRun 就
// 停下，由 execFailure 归因成 CONFIG_INVALID——半棵命令树跑出来的结果不可信
// （某些能力被合成了互斥的 flag 表），不能让它照常执行。
var errConfigTree = errors.New("配置文件与声明面冲突（命令树不完整）")

// isAbilityCmd 判断该命令是否属于"动态能力树"（loom <kind> <capability>）。
func isAbilityCmd(cmd *cobra.Command) bool {
	for c := cmd; c != nil; c = c.Parent() {
		if _, ok := c.Annotations[annoKind]; ok {
			return true
		}
	}
	return false
}

func execFailure(root *cobra.Command, args []string, treeErr, execErr error) *envelope.Envelope {
	if treeErr != nil && errors.Is(execErr, errConfigTree) {
		return envelope.Fail(commandForArgs(root, args), "CONFIG_INVALID",
			treeErr.Error(), envelope.ExitBadArgs, 0)
	}
	if treeErr != nil && isUnknownCommandErr(execErr) {
		return envelope.Fail(commandForArgs(root, args), "CONFIG_INVALID",
			"配置文件无法解析（命令树为空，任何能力命令都会表现为未知命令）: "+treeErr.Error(),
			envelope.ExitBadArgs, 0)
	}
	// 插件缺失/损坏也会让命令树缺节点，表现为 `unknown command "http"`。若报 BAD_ARGUMENT，
	// agent 会去改调用名，而正确动作是装/修插件（与 CONFIG_INVALID 同一个道理，09 §7 #13）。
	if isUnknownCommandErr(execErr) {
		if msg, hint, expected, ok := pluginMissing(args, unknownCommandName(execErr.Error())); ok {
			e := envelope.Fail(commandForArgs(root, args), "PLUGIN_UNAVAILABLE", msg,
				envelope.ExitPluginUnavailable, 0)
			return e.WithHint(hint, expected)
		}
	}
	// 未发信封的错误路径（未知子命令 / flag 解析失败 / 契约 flag 校验）→ 兜底失败信封。
	// 03 §1：失败绝不静默无输出（"stdout 恰好一个信封"对失败同样成立）。
	return envelope.Fail(commandForArgs(root, args), "BAD_ARGUMENT", execErr.Error(), envelope.ExitBadArgs, 0)
}

// isUnknownCommandErr 判断 cobra 的报错是否属"命令不存在"（含子命令）。
func isUnknownCommandErr(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "unknown command")
}

// unknownCommandName 从 cobra 的 `unknown command "x" for "loom"` 里取出名字。
func unknownCommandName(msg string) string {
	rest, ok := strings.CutPrefix(msg, "unknown command ")
	if !ok {
		return ""
	}
	if i := strings.Index(rest, "\" "); i > 0 {
		return strings.Trim(rest[:i+1], "\"")
	}
	f := strings.Fields(rest)
	if len(f) == 0 {
		return ""
	}
	return strings.Trim(f[0], "\"")
}

// pluginMissing 判定"顶层子命令缺失"是否其实是**驱动插件不可用**（ADR-020 L3 归因）。
//
// 命令树由 config 声明的 driver 生成；插件没装（或二进制损坏、manifest 读不出）时该 kind
// 的节点根本不存在，cobra 只能报 `unknown command "http"`。这与"我把命令名打错了"是两件
// 事，处置动作不同（装/修插件 vs 改调用），所以必须在信封里分开。
//
// 只在以下条件同时成立时才归因：① 顶层名字等于 config 里某个实例声明的 kind；
// ② 该 kind 下所有实例的 driver 都不可用（任一可用则节点会在，走不到这里）。
func pluginMissing(args []string, given string) (msg, hint string, expected map[string]any, ok bool) {
	if given == "" {
		return "", "", nil, false
	}
	e := envFromArgs(args)
	cfg, err := config.Load(e.cfgPath)
	if err != nil {
		return "", "", nil, false
	}
	insts := map[string][]string{} // driver → 用它的实例
	for _, inst := range cfg.Instances {
		kind, driver, perr := parseRef(inst.Plugin)
		if perr != nil || kind != given {
			continue
		}
		insts[driver] = append(insts[driver], inst.ID)
	}
	if len(insts) == 0 {
		return "", "", nil, false
	}
	var broken []string
	states := map[string]string{} // driver 引用 → missing / manifest_unreadable
	for driver := range insts {
		ref := given + ":" + driver
		bin, ferr := registry.Find(given, driver, e.pluginDir)
		if ferr != nil {
			broken = append(broken, ref)
			states[ref] = "missing"
			continue
		}
		if _, merr := registry.ReadManifestCached(e.home, bin, []string{}); merr != nil {
			broken = append(broken, ref)
			states[ref] = "manifest_unreadable"
		}
	}
	if len(broken) != len(insts) {
		return "", "", nil, false
	}
	sort.Strings(broken)
	allInst := []string{}
	for _, ids := range insts {
		allInst = append(allInst, ids...)
	}
	sort.Strings(allInst)
	// message 只点名前 3 个实例，全量清单在 expected.instances 里——避免把 10 个
	// 实例名塞进一句话，agent 需要全量时读结构字段。
	instText := fmt.Sprintf("实例 %s", strings.Join(allInst, ","))
	if len(allInst) > 3 {
		instText = fmt.Sprintf("实例 %s 等 %d 个实例", strings.Join(allInst[:3], ","), len(allInst))
	}
	// 缺件原因（二进制没有 / manifest 读不出）不进 message 与 drivers（drivers 是
	// 稳定的驱动标识，混原因会让 agent 无法直接拿去比对手册），单独放 driver_states。
	return fmt.Sprintf("%s 能力不可用：%s 声明的驱动 %s 没有可用插件",
			given, instText, strings.Join(broken, ", ")),
		fmt.Sprintf("%s 不是命令名打错，是插件不可用；修复：loom plugin install / loom doctor 查插件目录 %s",
			given, e.pluginDir),
		map[string]any{
			"kind": given, "drivers": broken, "driver_states": states,
			"instances":       allInst,
			"plugin_dir":      e.pluginDir,
			"builtin_drivers": builtinDriverNames(),
		}, true
}

// builtinDriverNames 供 expected 用：哪些 kind 即使插件缺也保留了兜底命令（ADR-020 L2）。
func builtinDriverNames() []string {
	out := []string{}
	for kind := range builtinFallbacks {
		out = append(out, kind)
	}
	sort.Strings(out)
	return out
}

// commandForArgs 解析信封 command 字段（仅用于 cobra 未进入 RunE 时的错误兜底）。
//
// 交给 cobra 的 Find 解析，而不是自己扫参数：flag 的值（如 `--home .`）会被误当成
// 子命令名（曾产出 `"..db"`），自己写解析器等于复制一份 cobra 的规则（DRY/KISS）。
func commandForArgs(root *cobra.Command, args []string) string {
	c, _, err := root.Find(args)
	if err != nil || c == nil {
		return "loom"
	}
	path := strings.TrimSpace(strings.TrimPrefix(c.CommandPath(), c.Root().Name()))
	if path == "" {
		return "loom"
	}
	return strings.ReplaceAll(path, " ", ".")
}

// applyArgHint 为"cobra 还没进 RunE 就失败"的信封补机器可读修正位（03 §3.2）。
//
// 目标很具体：让 agent 一次读信封就能改对下一次调用，而不是拿 message 里的
// 自然语言去猜，或者再跑一遍 `loom schema`。只覆盖两类**调用方自己就能修**的错，
// 其余场景（配置坏、插件缺）保持无 hint——给不出可执行的修正就别给。
//
//	unknown flag: --max_rows   → 找到最近的合法 flag（含"下划线 vs 连字符"这一最常见手误）
//	unknown command "qery"    → 列出本层的可用子命令
func applyArgHint(root *cobra.Command, args []string, err error, env *envelope.Envelope) {
	if env == nil || err == nil {
		return
	}
	msg := err.Error()

	// 先判"动词拼错"：`loom db qery --max-rows 3` 在 cobra 里会先炸成
	// `unknown flag: --max-rows`（群组命令不认识子命令的 flag），真实错误却是
	// 子命令名不存在。只给 flag 提示会把 agent 引向"换个 flag"，越改越远（ADR-108）。
	//
	// message 也要同源（ADR-109）：只读 message 的调用方同样在错误因果上——cobra 的
	// `unknown flag` 是**后果**，根因是动词名。已经报 unknown command 的路径不动
	// （cobra 那句话本身就是根因）。
	if given, parent, ok := unknownVerb(root, args); ok {
		if _, isUnknownCmd := strings.CutPrefix(msg, "unknown command "); !isUnknownCmd {
			env.Error.Message = verbMessage(parent, given)
		}
		applyVerbHint(parent, given, env)
		return
	}

	if given, ok := strings.CutPrefix(msg, "unknown flag: "); ok {
		given = strings.TrimSpace(given)
		flags := knownFlags(root, args)
		if best, ok := nearestMatch(given, flags); ok {
			env.WithHint(
				fmt.Sprintf("%s 不是本命令的 flag；最接近的是 %s。宿主 flag 一律用连字符（--max-rows），不用下划线", given, best),
				map[string]any{"given": given, "flag": best})
			return
		}
		env.WithHint(fmt.Sprintf("%s 不是本命令的 flag；可用 flag 见 expected.flags，或运行 <命令> --help", given),
			map[string]any{"given": given, "flags": flags})
		return
	}

	// flag 值解析失败（`--max-rows abc`）此前只有 pflag 的英文原文、没有 hint、
	// 没有 expected.flags，而"越界"（`--max-rows -1`）却两样都有——同一个
	// "值不合法"的两面形状不一致（ADR-120）。这里补到同一副手段。
	if given, ok := invalidFlagValue(msg); ok {
		flags := knownFlags(root, args)
		env.WithHint(fmt.Sprintf("%s 的值解析失败；按该 flag 声明的类型改值（整数写十进制、浮点用 . 小数点）。可用 flag 见 expected.flags", given),
			map[string]any{"given": given, "flags": flags})
		return
	}

	if _, ok := strings.CutPrefix(msg, "unknown command "); ok {
		// cobra 的形态是 `unknown command "qery" for "loom"`。
		given := unknownCommandName(msg)
		c, _, ferr := root.Find(args)
		if ferr != nil || c == nil {
			c = root
		}
		applyVerbHint(c, given, env)
	}
}

// noPositional 拒绝一切位置参数，并说清"本命令的入参全是 flag"（ADR-110 D-12/D-15）。
//
// 为什么不用 cobra.NoArgs：它的报错是 `unknown command "extra" for "loom db query"`，
// 把"多给了一个位置参数"说成"命令名拼错"，agent 会去改命令名（D-12）。
// status/doctor/plugin list 这类**本来就没有位置参数**的叶子命令，此前多给的词
// 被 cobra 静默忽略、信封 ok:true——看起来成功，实际丢了输入（D-15）。
func noPositional(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return fmt.Errorf("unexpected argument %q for %q：本命令只接受 flag，不接受位置参数",
		args[0], cmd.CommandPath())
}

// attachGroupRunE 给"纯分组"命令装可运行语义（ADR-110 D-14）。
//
// cobra 对「不可运行的父命令 + 不认识的子命令」走 ErrHelp：只往 stderr 打用法、
// ExecuteC 把它吞成 nil、退出码 0、stdout 一个字节都没有。对 agent 来说，
// `loom plugin unistall` 就等于"成功且无输出"。动态分组（db/cache/…）早已这样处理，
// 但 plugin / config / audit 这三个静态分组漏了：
//
//	无子命令参数 → 用法（stderr，exit 0，与 `loom` 一致）
//	有但不认识   → BAD_ARGUMENT 信封 + exit 2，并列出可用子命令
func attachGroupRunE(c *cobra.Command) {
	c.Args = cobra.ArbitraryArgs
	c.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return cmd.Help()
		}
		command := strings.ReplaceAll(strings.TrimSpace(strings.TrimPrefix(cmd.CommandPath(), cmd.Root().Name())), " ", ".")
		if command == "" {
			command = cmd.Root().Name()
		}
		env := envelope.Fail(command, "BAD_ARGUMENT", verbMessage(cmd, args[0]),
			envelope.ExitBadArgs, 0)
		applyVerbHint(cmd, args[0], env)
		envelope.Emit(env)
		return nil
	}
}

// verbMessage 是"子命令/能力名不存在"的根因文案（message 与 hint 同源，ADR-109）。
//
// message 里的清单同样受 commandListLimit 约束（ADR-137）：hint 截了而 message 没截，
// 等于"信封里省下的字节"又原样从另一处漏回来——一个拼错的命令名不该自带 48 KB。
func verbMessage(c *cobra.Command, given string) string {
	names := childNames(c)
	avail := "（本层没有可用子命令）"
	if len(names) > 0 {
		list, total, trunc := capNames(names)
		if trunc {
			avail = fmt.Sprintf("（可用: %s … 共 %d 个，完整清单见 %s --help）",
				strings.Join(list, " "), total, c.CommandPath())
		} else {
			avail = fmt.Sprintf("（可用: %s）", strings.Join(list, " "))
		}
	}
	return fmt.Sprintf("unknown command %q for %q%s", given, c.CommandPath(), avail)
}

// childNames 列出本层可见子命令（按名字排序，供 hint/msg 共用）。
func childNames(c *cobra.Command) []string {
	var names []string
	for _, sub := range c.Commands() {
		if sub.Hidden || sub.Name() == "help" {
			continue
		}
		names = append(names, sub.Name())
	}
	sort.Strings(names)
	return names
}

// applyVerbHint 为"子命令/能力名不存在"补机器可读修正位：候选清单 + 最近匹配。
//
// 两条纯结构规则，不维护别名表——命令树就是能力名（db.query → `loom db query`）：
// 编辑距离最近（`qery` → `query`）；唯一前缀（`q` → `query`）。
// commandListLimit 是 expected.commands 的条数上限（ADR-137）。
//
// 一份 GitHub 官方 spec 能长出 1307 条命令，把它们全塞进**一个写错名字的错误信封**里
// 就是 56 KB——agent 的上下文被一个拼写错误占满。候选清单的用途是"指出最接近的那几个"，
// 不是"证明我全都知道"，所以只列前 40 个，并给出 commands_total 与完整清单的入口。
const commandListLimit = 40

// capNames 截断候选清单并回报总数（commands_total / commands_truncated）。
//
// 截断是**如实标注**的截断：总数与"被截了"都在信封里，调用方不会把 40 当成全部。
func capNames(names []string) ([]string, int, bool) {
	if len(names) <= commandListLimit {
		return names, len(names), false
	}
	return names[:commandListLimit], len(names), true
}

// withCommandList 把（可能被截断的）候选清单写进 expected，并在截断时改 hint 尾巴。
func withCommandList(expected map[string]any, names []string, tail string) (map[string]any, string, bool) {
	list, total, trunc := capNames(names)
	expected["commands"] = list
	if trunc {
		expected["commands_total"] = total
		expected["commands_truncated"] = true
		tail = fmt.Sprintf("；expected.commands 只列前 %d 个（共 %d 个，见 commands_total），完整清单用 <命令> --help",
			commandListLimit, total)
	}
	return expected, tail, trunc
}

func applyVerbHint(c *cobra.Command, given string, env *envelope.Envelope) {
	names := childNames(c)
	// 没有子命令可列时，"不是子命令"这句话本身就是错的（叶子上给位置参数、或
	// 命令树为空）：不给 hint，避免 `expected.commands:null` 这种悬空指针。
	if len(names) == 0 {
		return
	}
	kind := ""
	if f := strings.Fields(strings.TrimPrefix(c.CommandPath(), c.Root().Name())); len(f) > 0 {
		kind = strings.Join(f, ".")
	}
	where := "本层"
	if kind != "" {
		where = kind
	}

	if best, ok := nearestMatch(given, names); ok {
		exp, _, _ := withCommandList(map[string]any{"given": given, "command": best}, names, "")
		hint := fmt.Sprintf("%s 不是 %s 下的子命令；最接近的是 %s", given, where, best)
		env.WithHint(hint, exp)
		return
	}
	if uniq := uniquePrefix(given, names); uniq != "" {
		exp, _, _ := withCommandList(map[string]any{"given": given, "command": uniq}, names, "")
		hint := fmt.Sprintf("%s 不是 %s 下的子命令；你是不是指 %s（唯一前缀匹配）", given, where, uniq)
		env.WithHint(hint, exp)
		return
	}
	exp, tail, _ := withCommandList(map[string]any{"given": given}, names, "")
	env.WithHint(fmt.Sprintf("%s 不是 %s 下的子命令；可用子命令见 expected.commands%s", given, where, tail), exp)
}

// unknownVerb 在参数序列里找出"第一个无法匹配命令树的词"。
//
// 为什么需要它：cobra 只认当前命令自己的 flag 集，`loom db qery --max-rows 3`
// 会在解析 flag 时先失败（--max-rows 属于 db query，不属于群组 db），于是
// RunE 里那段"能力名拼错"的修正位根本没机会跑起来。这里用命令树本身重走一遍
// 参数：认识的子命令往下走，flag 连同它的值一起跳过，第一个既不是子命令、
// 也不是 flag 值的词才是拼错的动词。
//
// 值要按"这个 flag 到底吃不吃值"来判断，不能只看有没有 `--` 前缀：
// `-i pg` 里的 pg 是 --instance 的值，早先只跳 `--flag value` 的版本会把 pg
// 当成"多余的子命令"，于是任何解析期报错（`--output yaml`、未知 flag、
// 类型转换失败）都附带一句"pg 不是 db.query 下的子命令"，还指向 commands:null
// （ADR-109 的 D-09 回归）。布尔 flag 不吃值；查不到的未知 flag 按值型处理。
func unknownVerb(root *cobra.Command, args []string) (string, *cobra.Command, bool) {
	cur := root
	eatValue := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if eatValue {
			eatValue = false
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			// `--name=value` / `-i=pg` 自带值，不占下一个词。
			if strings.Contains(a, "=") {
				continue
			}
			if takesValue(cur, a) && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				eatValue = true
			}
			continue
		}
		matched := false
		for _, sub := range cur.Commands() {
			if sub.Name() == a {
				cur = sub
				matched = true
				break
			}
		}
		if !matched {
			// 叶子命令的剩余词是它自己的位置参数（`echo <message>`），不是拼错的动词。
			// 早先这里无条件返回"未知动词"，于是 `echo -i mem hello --bogus` 的真实报错
			// 被改写成 `unknown command hello`，还指向一个空清单（ADR-110 D-11）。
			if len(childNames(cur)) == 0 {
				return "", cur, false
			}
			return a, cur, true
		}
	}
	return "", cur, false
}

// takesValue 判断一个 flag 词是否需要一个独立的值。
//
// 认识的 flag 看 pflag 的类型与 `NoOptDefVal`（布尔/带默认值的不吃值）；
// 不认识的 flag 不能假定它是布尔——`--max-rows 3` 这种形态里 3 就是它的值。
func takesValue(c *cobra.Command, token string) bool {
	name := strings.TrimLeft(token, "-")
	var f *pflag.Flag
	for _, fs := range []*pflag.FlagSet{c.Flags(), c.InheritedFlags(), c.Root().PersistentFlags()} {
		if fs == nil {
			continue
		}
		if f = fs.Lookup(name); f == nil && len(name) == 1 {
			// pflag 的 ShorthandLookup 对多字符名直接 panic，只在一字符时用。
			f = fs.ShorthandLookup(name)
		}
		if f != nil {
			break
		}
	}
	if f == nil {
		return true
	}
	if f.NoOptDefVal != "" {
		return false
	}
	return f.Value.Type() != "bool"
}

// invalidFlagValue 从 pflag 的两条取值错误里取出 flag 名（ADR-120）：
//
//	invalid argument "abc" for "--max-rows" flag: strconv.ParseInt: ...
//	flag needs an argument: --max-rows
//
// 只认这两种形态；取不出就返回 false（宁可不给 hint，也不猜）。
func invalidFlagValue(msg string) (string, bool) {
	if rest, ok := strings.CutPrefix(msg, "invalid argument "); ok {
		const mid, tail = `" for "`, `" flag`
		if i := strings.Index(rest, mid); i >= 0 {
			after := rest[i+len(mid):]
			if j := strings.Index(after, tail); j > 0 {
				return after[:j], true
			}
		}
		return "", false
	}
	if rest, ok := strings.CutPrefix(msg, "flag needs an argument: "); ok {
		return strings.TrimSpace(rest), true
	}
	return "", false
}

// knownFlags 收集目标命令可用的一级 flag（本地 + 继承），形如 `--max-rows`。
func knownFlags(root *cobra.Command, args []string) []string {
	c, _, err := root.Find(args)
	if err != nil || c == nil {
		c = root
	}
	return cmdFlags(c)
}

// cmdFlags 列出某条命令可见的全部 flag（本地 + 继承，带 `--` 前缀，已排序）。
//
// 唯一的"可用 flag 集合"口径：unknown flag 的 expected.flags 与"给了兄弟插件的
// 参数"的 expected.flags 都从这里出——同一个字段名不能有两种格式（ADR-119）。
func cmdFlags(c *cobra.Command) []string {
	seen := map[string]bool{}
	var out []string
	add := func(fs *pflag.FlagSet) {
		fs.VisitAll(func(f *pflag.Flag) {
			if f.Hidden {
				return
			}
			n := "--" + f.Name
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		})
	}
	add(c.Flags())
	add(c.InheritedFlags())
	sort.Strings(out)
	return out
}

// nearestMatch 在候选里找最接近的名字。
//
// 归一化后再比：把 `_` 视为 `-`、忽略大小写——"`--max_rows` 应为 `--max-rows`"
// 这类手误在编辑距离上差 1 个字符，但语义上其实是同一个 flag，必须命中。
// 门槛：归一化后相等，或编辑距离 ≤ 2 且不超过候选长度的 1/3（避免乱认）。
func nearestMatch(given string, candidates []string) (string, bool) {
	g := normalizeName(given)
	best := ""
	bestDist := 1 << 30
	for _, c := range candidates {
		nc := normalizeName(c)
		if nc == g {
			return c, true
		}
		d := editDistance(g, nc)
		if d < bestDist {
			bestDist, best = d, c
		}
	}
	if best != "" && bestDist <= 2 && bestDist <= len(g)/3 {
		return best, true
	}
	return "", false
}

// uniquePrefix 返回 given 作为前缀唯一命中的候选；命中 0 个或多个返回空串。
// 只做主前缀匹配，不做同义/别名映射——命令树由能力名生成，这是它唯一的"命名规则"。
func uniquePrefix(given string, candidates []string) string {
	g := strings.ToLower(given)
	if g == "" {
		return ""
	}
	hit := ""
	for _, c := range candidates {
		if strings.HasPrefix(strings.ToLower(c), g) {
			if hit != "" {
				return "" // 多个候选，不猜
			}
			hit = c
		}
	}
	return hit
}

func normalizeName(s string) string {
	s = strings.TrimLeft(s, "-")
	s = strings.ReplaceAll(s, "_", "-")
	return strings.ToLower(s)
}

// editDistance 是标准 Levenshtein（名字都很短，O(n*m) 足够）。
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min3(cur[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

func min3(a, b, c int) int {
	if b < a {
		a = b
	}
	if c < a {
		a = c
	}
	return a
}

// env 收集宿主运行环境。
type env struct {
	cfgPath   string
	pluginDir string
	home      string // ~/.loom
}

// loadEnv 解析持久 flag 与默认路径。
func loadEnv(cmd *cobra.Command) env {
	cfgPath, _ := cmd.Flags().GetString("config")
	pluginDir, _ := cmd.Flags().GetString("plugin-dir")
	home, _ := cmd.Flags().GetString("home")
	if home == "" {
		home = defaultHome()
	}
	if cfgPath == "" {
		cfgPath = filepath.Join(home, "config.yaml")
	}
	if pluginDir == "" {
		pluginDir = filepath.Join(home, "plugins")
	}
	return env{cfgPath: cfgPath, pluginDir: pluginDir, home: home}
}

func defaultHome() string {
	if h := os.Getenv("LOOM_HOME"); h != "" {
		return h
	}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "loom")
	}
	hd, err := os.UserHomeDir()
	if err != nil {
		return ".loom"
	}
	return filepath.Join(hd, ".loom")
}

// newRootCmd 构建命令树（03 §5：loom <kind> <capability> --instance <name>）。
//
// ADR-041（元驱动）：能力命令（loom <kind> <capability>）不再静态枚举，
// 而是从 config 实例 + 插件 manifest **动态生成**（见 dynamic.go）。元命令
// （version/init/config/doctor/status/schema/plugin/audit/echo）仍是静态的——
// 它们是宿主自身的操作面，不是能力面。
func newRootCmd(args []string) (*cobra.Command, error) {
	// 先读 config + manifest：命令树与树是否可信必须同源（ADR-126 的 PreRun 守卫
	// 要在闭包里看到这份结论，故提前到建树之前）。
	cmds, treeErr := dynamicCommands(args)

	root := &cobra.Command{
		Use:   "loom",
		Short: "loom: Agent-First 插件化协议 CLI",
		Long: `loom 是一个 Agent-First 的插件化命令行协议工具：极简 Go 宿主 + 子进程插件，
把 DB、MQ、文件等协议编织成 Agent 可直接消费的 JSON 信封 CLI。

stdout 只输出 JSON 信封；人类可读信息经 LOOM_HUMAN=1 走 stderr。`,
		// 没有参数时打印用法（stderr）并返回 0：无信封、无失败
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
		// 契约 flag 的取值在**所有命令**上统一校验（ADR-074）：--output 只认 json。
		// 放在 PreRun 而不是各 RunE 里，是为了元命令（version/status/schema…）与
		// 能力命令共用同一条规则——一份事实只有一处表达。
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if err := validateOutput(cmd); err != nil {
				return err
			}
			// 只有**能力命令**（动态树标记过的 kind 子树）在命令树不完整时停手
			// （ADR-126）：audit/plugin/config 这些嵌套元命令与能力面无关，
			// 配置坏了也该照常工作（否则一个坏 config 会让排障工具全部失效）。
			if treeErr != nil && isAbilityCmd(cmd) {
				return errConfigTree
			}
			return nil
		},
	}

	pf := root.PersistentFlags()
	pf.String("config", "", "配置文件路径（默认 $LOOM_HOME/config.yaml 或 ~/.loom/config.yaml）")
	pf.String("plugin-dir", "", "插件目录（默认 $LOOM_HOME/plugins）")
	pf.String("home", "", "loom 主目录（默认 $LOOM_HOME 或 ~/.loom）")
	pf.String("timeout", "30s", "命令超时（上限 300s；03 §5。只约束目标系统调用：审计落盘不占窗口，墙钟最多可多超约 8s=2×3s 锁等待+≤2s 回收）")
	pf.StringP("instance", "i", "", "实例名（必须指定一个已配置实例）")
	pf.String("output", "json", "输出格式（本版本仅 json）")

	root.AddCommand(
		newVersionCmd(),
		newInitCmd(),
		newConfigCmd(),
		newLoginCmd(),
		newDoctorCmd(),
		newStatusCmd(),
		newSchemaCmd(),
		newPluginCmd(),
		newAuditCmd(),
		newEchoCmd(),
	)

	// 动态能力命令：读 config + manifest 生成 loom <kind> <capability>。
	// 读不到 config 时返回空树 + 错误：错误留给 Run 归因（CONFIG_INVALID，
	// 09 §7 #13），在这里吞掉会让调用方看到误导性的 unknown command。
	for _, c := range cmds {
		root.AddCommand(c)
	}
	return root, treeErr
}

// dynamicCommands 预解析 args 里的 --config/--home/--plugin-dir，读 config，
// 扫描 manifest，返回动态生成的能力命令（读不到 config 则返回空——命令树
// 仍可执行元命令与 schema，错误交回调用方归因）。
func dynamicCommands(args []string) ([]*cobra.Command, error) {
	e := envFromArgs(args)
	cfg, err := config.Load(e.cfgPath)
	if err != nil {
		return nil, err
	}
	cat := buildCatalog(cfg, e)
	if cat.err != nil {
		// 配置与声明面自相矛盾（ADR-126）：命令树照常返回（元命令仍可用），
		// 但错误必须归因成 CONFIG_INVALID——静默留一半命令树才是真正的问题。
		return cat.dynamicKindCmds(), cat.err
	}
	return cat.dynamicKindCmds(), nil
}

// envFromArgs 从 args 预解析 --config/--home/--plugin-dir（动态命令树生成前用）。
// 不做完整 flag 解析（那是 cobra Execute 的事），只扫这三个宿主路径 flag。
func envFromArgs(args []string) env {
	e := env{}
	home := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--config" && i+1 < len(args):
			i++
			e.cfgPath = args[i]
		case a == "--plugin-dir" && i+1 < len(args):
			i++
			e.pluginDir = args[i]
		case a == "--home" && i+1 < len(args):
			i++
			home = args[i]
		}
	}
	if home == "" {
		home = defaultHome()
	}
	e.home = home
	if e.cfgPath == "" {
		e.cfgPath = filepath.Join(home, "config.yaml")
	}
	if e.pluginDir == "" {
		e.pluginDir = filepath.Join(home, "plugins")
	}
	return e
}

// maxTimeout 是 --timeout 的声明上限（03 §5）。
const maxTimeout = 300 * time.Second

// parseTimeout 解析 --timeout（默认 30s，上限 300s，03 §5）。
//
// 越界与非正值**不截断、不回落默认值**（ADR-074）：静默把 900s 改成 300s，
// 或把 "abc" 改成 30s，都是替调用方改写它的输入——agent 会以为自己拿到了
// 900s 的窗口。契约参数写错就报错，让调用方看见。
func parseTimeout(v string) (time.Duration, error) {
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("--timeout 不是合法的 Go duration（如 30s/500ms）：%v", err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("--timeout 必须为正持续时间，收到 %q", v)
	}
	if d > maxTimeout {
		return 0, fmt.Errorf("--timeout 上限 %s（03 §5），收到 %s", maxTimeout, v)
	}
	return d, nil
}

// validateOutput 校验 --output（本版本仅 json）。
//
// 同样不静默：要求 yaml 却拿到 json，是"表面成功、语义错位"，比报错更危险。
func validateOutput(cmd *cobra.Command) error {
	v, _ := cmd.Flags().GetString("output")
	if v == "" || v == "json" {
		return nil
	}
	return fmt.Errorf("--output 本版本仅支持 json，收到 %q", v)
}
