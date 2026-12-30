package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/config"
	"gopkg.in/yaml.v3"

	"github.com/waylondev/loom/internal/credentials"
	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/internal/registry"
	"github.com/waylondev/loom/internal/runtime"
	"github.com/waylondev/loom/sdk/types"
)

// newLoginCmd: `loom login <id>`（豁免命令）——把一个**新系统**接进 loom 的唯一入口。
//
// 这件事此前要三步手工：写 config.yaml、把密码塞进钥匙串/文件、再自己拼一条调用
// 验证。三步里任何一步写错，报错都出现在**另一步**（config 写对了但凭据 ref 拼错 →
// 调用时报 CREDENTIAL_NOT_FOUND，看起来像"密码不对"）。ADR-141 把它收成一条命令：
//
//	一次说清"哪个系统 + 连它要什么 + 密钥从哪来"，剩下的（写声明、存密钥、自检连接）
//	由命令完成，并回一条"接下来该敲什么"。
//
// 边界（不变量仍然成立）：
//   - 宿主**不认识协议**：`--set k=v` 只是键值，原样落进 instance.config；哪个键叫
//     `dsn`、哪个叫 `brokers` 是驱动的事，宿主不解释（02 §1.1）。
//   - 密钥**只从标准输入**读（`--secret <name>`），永不出现在 argv / shell history /
//     进程列表里；也永不回显（result 只报字节数与 ref）。
//   - 自检只用插件自己的 Connect（可选再调一次真实能力）：验证"这个实例现在能用"，
//     而不是宿主猜它能用。
func newLoginCmd() *cobra.Command {
	var (
		pluginFlag  string
		sets        []string
		credRefs    []string
		secrets     []string
		secretFiles []string
		storeFlag   string
		force       bool
		noProbe     bool
		probeCap    string
		probeArgs   []string
		rootFlag    string
		capsFlag    string
		attaches    []string
	)
	c := &cobra.Command{
		Use:   "login <id>",
		Short: "接入一个新系统：写实例声明、存密钥、自检连接（一次调用完成）",
		Long: `接入一个新系统（数据库、消息队列、HTTP API…），一条命令完成三件事：

  1. 把实例声明写进 config.yaml（保留你原有的注释与顺序）；
  2. 把密钥写进系统钥匙串或 0600 文件，config 里只留引用；
  3. 拉起驱动做一次真实连接自检，回一条"接下来该敲什么"。

密钥只从标准输入读，绝不走命令行参数：

  printf '%s' "$PGPASS" | loom login prod-pg --plugin db:postgres \
    --set dsn=postgres://app@db.internal:5432/app --secret password

之后所有调用复用这次登录的结果（无需再给密码）：

  loom db query -i prod-pg --sql 'select 1'`,
		// 位置参数就是实例名；多给一个词只可能是拼错，由 RunE 统一回 BAD_ARGUMENT 信封。
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			fail := func(code, msg string, exit int, hint string, expected any) {
				e := envelope.Fail("login", code, msg, exit, time.Since(start).Milliseconds())
				if hint != "" {
					e = e.WithHint(hint, expected)
				}
				envelope.Emit(e)
			}

			if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
				fail("BAD_ARGUMENT", "必须给一个实例名：loom login <id>", envelope.ExitBadArgs,
					"实例名就是以后 --instance 用的名字（建议 <系统>-<环境>，如 jira-prod）", nil)
				return nil
			}
			id := strings.TrimSpace(args[0])
			if pluginFlag == "" {
				fail("BAD_ARGUMENT", "--plugin 必须指定（形如 db:postgres、mq:kafka、file:sftp）",
					envelope.ExitBadArgs, "plugin 引用决定用哪个驱动连这个系统：kind:driver", nil)
				return nil
			}
			kind, driver, perr := config.ParsePluginRef(pluginFlag)
			if perr != nil {
				fail("BAD_ARGUMENT", perr.Error(), envelope.ExitBadArgs,
					"plugin 引用形如 kind:driver（kind ∈ db/mq/file，echo 仅测试）", nil)
				return nil
			}

			// 1) 参数面：先把这次要写的东西全部解析干净，再动任何磁盘/钥匙串。
			cfgVals, aerr := parseKVList(sets)
			if aerr != nil {
				fail("BAD_ARGUMENT", aerr.Error(), envelope.ExitBadArgs,
					"--set k=v 可重复；值原样写进 instance.config（数组/嵌套请登录后手工编辑 config）", nil)
				return nil
			}
			// --attach key=<本地文件>：把"这份实例要读的文件"（OpenAPI spec、证书、schema…）
			// 拷进 loom 主目录，config 里写拷贝后的路径。键名由调用方给，宿主不认识它的语义。
			if len(attaches) > 0 {
				for _, raw := range attaches {
					k, src, ok := strings.Cut(raw, "=")
					k, src = strings.TrimSpace(k), strings.TrimSpace(src)
					if !ok || k == "" || src == "" {
						fail("BAD_ARGUMENT", fmt.Sprintf("--attach %q 不是 key=<文件路径> 形态", raw), envelope.ExitBadArgs,
							"例：--attach spec=/path/api.json（键名就是驱动读的那个 config 键）", nil)
						return nil
					}
					if _, dup := cfgVals[k]; dup {
						fail("BAD_ARGUMENT", fmt.Sprintf("--set 与 --attach 同时给了 %q（谁是事实源不能靠猜）", k), envelope.ExitBadArgs, "", nil)
						return nil
					}
					dst, aerr := attachFile(env.home, id, k, src)
					if aerr != nil {
						fail("BAD_ARGUMENT", "attach 失败: "+aerr.Error(), envelope.ExitBadArgs,
							"文件必须存在且可读；拷进 loom 主目录后 config 只留拷贝后的路径", nil)
						return nil
					}
					cfgVals[k] = dst
				}
			}
			creds, cvErr, cvCode := parseCredRefs(credRefs)
			if cvCode != "" {
				fail(cvCode, cvErr, envelope.ExitBadArgs,
					"--cred name=ref 的 ref 必须是 env:/file:/keyring:（05 §3）", nil)
				return nil
			}
			if len(secrets) > 1 {
				fail("BAD_ARGUMENT", "一条命令最多读一个来自标准输入的密钥（--secret 出现 "+fmt.Sprint(len(secrets))+" 次）；"+
					"其余请用 --cred name=keyring:... 指向已有条目", envelope.ExitBadArgs, "", nil)
				return nil
			}

			// 凭据名字面：同一个名字给两次（含 --secret 与 --secret-file 之间、与 --cred 之间）
			// 必须在**写任何东西之前**就报——否则先写的那个已经落进钥匙串，第二次才发现冲突。
			if dup := duplicateCredName(secrets, secretFiles, credRefs); dup != "" {
				fail("BAD_ARGUMENT", fmt.Sprintf("凭据 %q 给了两次（--secret / --secret-file / --cred）", dup),
					envelope.ExitBadArgs, "一个名字只能有一个来源：谁是事实源不能靠猜", nil)
				return nil
			}

			// 2) 已存在的实例：默认不动（login 是接入，不是覆盖工具）。
			existing, lerr := loadConfig(env.cfgPath)
			if lerr != nil {
				fail("CONFIG_INVALID", lerr.Error(), envelope.ExitBadArgs,
					"现有 config 本身读不了；先修好它（loom doctor 可定位），再登录新实例", nil)
				return nil
			}
			if findInstance(existing, id) != nil && !force {
				fail("BAD_ARGUMENT", fmt.Sprintf("instance %q 已存在", id), envelope.ExitBadArgs,
					"要么换一个实例名，要么加 --force 覆盖（会用本次给的键值重写这条实例）",
					map[string]any{"instance": id, "existing_plugin": findInstance(existing, id).Plugin})
				return nil
			}

			// 3) 密钥先落地：config 里引用的 ref 必须已经能取到值，否则写出来的实例
			//    在"下次调用"时才炸——那正是本命令要消除的那类错位。
			credViews := []loginCredView{}
			var warnings []string
			if len(secrets) == 1 {
				name := strings.TrimSpace(secrets[0])
				if name == "" {
					fail("BAD_ARGUMENT", "--secret 需要名字（如 --secret password）", envelope.ExitBadArgs,
						"这个名字就是驱动读取的键名，会被写进 credentials.<name>", nil)
					return nil
				}
				secret, serr := readSecretStdin(cmd)
				if serr != nil {
					fail("BAD_ARGUMENT", serr.Error(), envelope.ExitBadArgs,
						"密钥从标准输入读：printf '%s' \"$TOKEN\" | loom login ... --secret <name>", nil)
					return nil
				}
				ref, rerr := secretRef(id, name, storeFlag, env.home)
				if rerr != nil {
					fail("BAD_ARGUMENT", rerr.Error(), envelope.ExitBadArgs,
						"--secret-store 取 keyring（默认）或 file（无桌面会话/无 Secret Service 的机器用它）", nil)
					return nil
				}
				src, _ := credentials.Parse(ref)
				if werr := credentials.Write(src, secret); werr != nil {
					fail("SERVICE_NOT_AVAILABLE", "密钥写入失败: "+werr.Error(), envelope.ExitPluginUnavailable,
						"这台机器写不进系统钥匙串时改用 --secret-store file（0600 文件，落在 loom 主目录下）",
						map[string]any{"ref": ref, "store": storeKind(storeFlag)})
					return nil
				}
				creds[name] = ref
				credViews = append(credViews, loginCredView{
					Name: name, Source: ref, Written: true, Bytes: len(secret),
				})
			}
			// --secret-file name=<文件>：同一个"写进去"的语义，只是值从文件来（多密钥场景：
			// stdin 只有一个，第二个起就得靠文件或已有条目）。
			for _, raw := range secretFiles {
				name, src, ok := strings.Cut(raw, "=")
				name, src = strings.TrimSpace(name), strings.TrimSpace(src)
				if !ok || name == "" || src == "" {
					fail("BAD_ARGUMENT", fmt.Sprintf("--secret-file %q 不是 name=<文件路径> 形态", raw),
						envelope.ExitBadArgs, "例：--secret-file passphrase=$HOME/.secrets/pg-pass", nil)
					return nil
				}
				if _, dup := creds[name]; dup {
					fail("BAD_ARGUMENT", fmt.Sprintf("凭据 %q 给了两次", name), envelope.ExitBadArgs, "", nil)
					return nil
				}
				value, rerr := readSecretFromFile(src)
				if rerr != nil {
					fail("BAD_ARGUMENT", rerr.Error(), envelope.ExitBadArgs,
						"文件里的密钥必须是单行非空；也会被拷进钥匙串或 0600 文件", nil)
					return nil
				}
				ref, rerr := secretRef(id, name, storeFlag, env.home)
				if rerr != nil {
					fail("BAD_ARGUMENT", rerr.Error(), envelope.ExitBadArgs, "", nil)
					return nil
				}
				parseSrc, _ := credentials.Parse(ref)
				if werr := credentials.Write(parseSrc, value); werr != nil {
					fail("SERVICE_NOT_AVAILABLE", "密钥写入失败: "+werr.Error(), envelope.ExitPluginUnavailable,
						"这台机器写不进系统钥匙串时改用 --secret-store file", map[string]any{"ref": ref})
					return nil
				}
				creds[name] = ref
				credViews = append(credViews, loginCredView{Name: name, Source: ref, Written: true, Bytes: len(value)})
			}
			for name, ref := range creds {
				if !hasCredView(credViews, name) {
					credViews = append(credViews, loginCredView{Name: name, Source: ref, Written: false})
				}
				warnings = appendMissingCredWarnings(warnings, name, ref)
			}
			sort.Slice(credViews, func(i, j int) bool { return credViews[i].Name < credViews[j].Name })

			// 3.5) spec 派生的能力声明：拷进 loom 主目录，config 里只留一行引用。
			//      这一步替掉的是本仓库踩过的坑——`capabilities_file:` 是实例的**同级键**，
			//      写进 `config:` 里不生效（只显示内建能力，而且不报错）。
			capsRef := ""
			if capsFlag != "" {
				rel, cerr := installCapabilitiesFile(env.home, env.cfgPath, id, capsFlag)
				if cerr != nil {
					fail("BAD_ARGUMENT", "capabilities 安装失败: "+cerr.Error(), envelope.ExitBadArgs,
						"传的是 `spec --file <文档>` 生成的声明文件（含 capabilities:），登录会把它拷到 loom 主目录并在实例里留一行引用", nil)
					return nil
				}
				capsRef = rel
			}

			// 3.6) URL 里带明文口令是最常见的泄漏形态（`postgres://u:p@h/db` 会被原样写进
			//      config.yaml，也会进 shell history）。宿主不认识协议，只认 URI userinfo 这个
			//      通用形态，给一句警告而不是拒绝——拒绝会挡住"我就是想这么写"的合法场景。
			for _, k := range sortedCopy(cfgVals) {
				if creds[k] != "" {
					continue
				}
				if sv, ok := cfgVals[k].(string); ok && userinfoHasPassword(sv) {
					warnings = append(warnings, fmt.Sprintf(
						"config 的 %s 里带了明文口令（`user:pass@` 或 URL userinfo），它会落进 %s；"+
							"口令可改用 --secret password，驱动会用 DSN 里的地址与用户名去连", k, env.cfgPath))
				}
			}

			// 4) 声明落地（保留注释/顺序；写入前自检可读回）。
			created, replaced, werr := config.UpsertInstance(env.cfgPath, config.InstanceSpec{
				ID: id, Plugin: pluginFlag, Config: cfgVals, Credentials: creds,
				Root: rootFlag, CapabilitiesFile: capsRef,
			})
			if werr != nil {
				fail("CONFIG_INVALID", "实例声明写入失败: "+werr.Error(), envelope.ExitBadArgs,
					"配置未改动（写入走临时文件 + 校验 + rename）；修掉上面这条再试", nil)
				return nil
			}

			res := loginResult{
				Instance:       id,
				Plugin:         pluginFlag,
				ConfigPath:     env.cfgPath,
				ConfigCreated:  created,
				ConfigReplaced: replaced,
				ConfigKeys:     sortedCopy(cfgVals),
				Capabilities:   capsRef,
				Credentials:    credViews,
			}

			// 5) 自检：真实拉起驱动并建连（`--no-probe` 可跳过；`--probe <capability>`
			//    再补一次真实能力调用——"能连"与"能查"是两件事）。
			if !noProbe {
				pv := loginProbe(cmd, kind, driver, id, probeCap, probeArgs)
				if !pv.OK {
					// 配置已写（这不是失败的一半），把这条事实交给 agent，别让它以为要重登录。
					e := envelope.Fail("login", pv.Code, pv.Message,
						envelope.ExitForError(pv.Code), time.Since(start).Milliseconds())
					e = e.WithHint(
						"实例已写入 config，失败的是连接自检：先按上面这条修凭据/地址，再 `loom login <id> --force ...` 重跑或直接调用验证",
						map[string]any{
							"instance": id, "config_path": env.cfgPath, "written": true,
							"probe_code": pv.Code,
						})
					envelope.Emit(e)
					return nil
				}
				if probeCap != "" {
					res.Probe = &pv
				}
				res.Connect = &pv
			}

			// 6) 下一步：优先挑**本实例声明的**读能力（spec 派生的业务命令才是用户要的，
			//    `http.get` 只是兜底），再退化到驱动 manifest 的第一条读能力。
			//    两步都是数据驱动（声明/自述），不是宿主在猜协议。
			next, nerr := "", error(nil)
			if capsRef != "" {
				next, nerr = nextFromCapabilities(env.cfgPath, capsRef, kind, id)
			}
			if next == "" {
				next, nerr = nextCommandFor(kind, driver, id, env.pluginDir)
			}
			if nerr == nil {
				res.Next = next
			} else {
				warnings = append(warnings, "next hint unavailable: "+nerr.Error())
			}

			out := envelope.OK("login", "", "", res, time.Since(start).Milliseconds())
			out.Warnings = warnings
			envelope.Emit(out)
			return nil
		},
	}
	c.Flags().StringVar(&pluginFlag, "plugin", "", "插件引用（kind:driver，如 db:postgres）")
	c.Flags().StringArrayVar(&sets, "set", nil, "实例参数 k=v（可重复；原样写进 instance.config）")
	c.Flags().StringArrayVar(&credRefs, "cred", nil, "已有凭据引用 name=env:|file:|keyring:（可重复，不写入）")
	c.Flags().StringArrayVar(&secretFiles, "secret-file", nil, "从文件读取的密钥 name=<文件路径>（可重复，用于第二个及以后的密钥）")
	c.Flags().StringArrayVar(&secrets, "secret", nil, "从标准输入读取的密钥名（最多一个；写入钥匙串或 0600 文件）")
	c.Flags().StringVar(&storeFlag, "secret-store", "keyring", "密钥存放位置：keyring（默认）或 file")
	c.Flags().StringVar(&rootFlag, "root", "", "file 类实例的工作根（声明式边界，05 §2）")
	c.Flags().StringArrayVar(&attaches, "attach", nil, "把实例要读的文件拷进 loom 主目录并写进 config：key=<文件路径>（可重复，如 spec=/path/api.json）")
	c.Flags().StringVar(&capsFlag, "capabilities", "", "能力声明文件（`spec --file` 的产物）：拷进 loom 主目录并在实例里留引用（ADR-125）")
	c.Flags().BoolVar(&force, "force", false, "实例已存在时覆盖它")
	c.Flags().BoolVar(&noProbe, "no-probe", false, "跳过连接自检（只写声明与密钥）")
	c.Flags().StringVar(&probeCap, "probe", "", "自检时额外调用的能力名（如 db.query）；不给则只建连")
	c.Flags().StringArrayVar(&probeArgs, "probe-arg", nil, "自检能力参数 k=v（可重复）")
	return c
}

// expandHomePath 只展开 `~/`（与 credentials 的 file: 语义一致，但不在密钥路径上做变量替换：
// 变量名打错时就该报"文件不存在"，而不是安静地指到别处）。
func expandHomePath(p string) string {
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

// loginResult 是 `loom login` 的结果（03 §2.3 豁免命令 → instance/plugin 字段留空，
// 真实名字都落在 result 里，避免与"这次调用用的是哪个实例"混淆）。
type loginResult struct {
	Instance       string          `json:"instance"`
	Plugin         string          `json:"plugin"`
	ConfigPath     string          `json:"config_path"`
	ConfigCreated  bool            `json:"config_created"`
	ConfigReplaced bool            `json:"config_replaced"`
	ConfigKeys     []string        `json:"config_keys"`
	Capabilities   string          `json:"capabilities_file,omitempty"`
	Credentials    []loginCredView `json:"credentials"`
	Connect        *loginProbeView `json:"connect,omitempty"`
	Probe          *loginProbeView `json:"probe,omitempty"`
	Next           string          `json:"next,omitempty"`
}

type loginCredView struct {
	Name    string `json:"name"`
	Source  string `json:"source"`
	Written bool   `json:"written"`
	Bytes   int    `json:"bytes,omitempty"`
}

type loginProbeView struct {
	OK      bool   `json:"ok"`
	MS      int64  `json:"ms"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// parseKVList 解析 --set / --probe-arg 的 k=v 列表（重复键 → 报错，不静默取最后一个）。
func parseKVList(list []string) (map[string]any, error) {
	out := map[string]any{}
	seen := map[string]bool{}
	for _, raw := range list {
		k, v, ok := strings.Cut(raw, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("参数 %q 不是 k=v 形态", raw)
		}
		if seen[k] {
			return nil, fmt.Errorf("参数 %q 重复给了两次（谁是事实源不能靠猜）", k)
		}
		seen[k] = true
		out[k] = v
	}
	return out, nil
}

// parseCredRefs 解析 --cred 列表并校验 ref 语法（坏 ref 在写盘前就报）。
func parseCredRefs(list []string) (map[string]string, string, string) {
	out := map[string]string{}
	for _, raw := range list {
		name, ref, ok := strings.Cut(raw, "=")
		name, ref = strings.TrimSpace(name), strings.TrimSpace(ref)
		if !ok || name == "" || ref == "" {
			return nil, fmt.Sprintf("凭据 %q 不是 name=ref 形态", raw), "BAD_ARGUMENT"
		}
		if _, err := credentials.Parse(ref); err != nil {
			return nil, err.Error(), "BAD_ARGUMENT"
		}
		out[name] = ref
	}
	return out, "", ""
}

// secretRef 决定本次密钥存哪、config 里写什么 ref。
//
// 默认 keyring：值不进磁盘，且一次写入对所有后续调用生效。`file:` 是退路：
// 无桌面会话的服务器（CI、容器、云主机）没有 Secret Service，写钥匙串会失败。
// 文件名固定为 <id>-<name>，落在 <home>/secrets/ 下（home 本身已是 0700 语境）。
func secretRef(id, name, store, home string) (string, error) {
	switch storeKind(store) {
	case "keyring":
		return "keyring:" + id + "-" + name, nil
	case "file":
		return "file:" + filepath.Join(home, "secrets", id+"-"+name), nil
	}
	return "", fmt.Errorf("未知的 --secret-store %q（keyring|file）", store)
}

func storeKind(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "keyring":
		return "keyring"
	case "file":
		return "file"
	}
	return ""
}

// readSecretStdin 从标准输入读一个单行密钥（最多 64 KiB）。
//
// 为什么不吃 argv：argv 会进 shell history、会出现在 ps 里、会被 agent 的日志
// 原样带走。stdin 是唯一"给了但没留痕"的通道。
// userinfoHasPassword 判断值里是否出现"地址里带明文口令"的形态（不解析、不联网）：
//   - URI：`<scheme>://<user>:<pass>@host`
//   - MySQL 的 DSN：`<user>:<pass>@tcp(host:port)/db`（没有 scheme，所以单列一条）
func userinfoHasPassword(v string) bool {
	if at := strings.Index(v, "@tcp("); at > 0 && strings.Contains(v[:at], ":") {
		return true
	}
	if at := strings.Index(v, "@unix("); at > 0 && strings.Contains(v[:at], ":") {
		return true
	}
	i := strings.Index(v, "://")
	if i <= 0 || !isScheme(v[:i]) {
		return false
	}
	rest := v[i+3:]
	at := strings.IndexByte(rest, '@')
	if at <= 0 {
		return false
	}
	userinfo := rest[:at]
	j := strings.IndexByte(userinfo, ':')
	return j >= 0 && j < len(userinfo)-1 // 用户名可空（`redis://:pass@h` 也是明文口令）
}

// isScheme 判 URI scheme（字母开头、字母数字与 +-.）。
func isScheme(s string) bool {
	if s == "" || !(s[0] >= 'a' && s[0] <= 'z' || s[0] >= 'A' && s[0] <= 'Z') {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '+' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

// duplicateCredName 返回第一个重复给出的凭据名（没有则空串）。
func duplicateCredName(secrets, secretFiles, credRefs []string) string {
	seen := map[string]bool{}
	add := func(entry string) string {
		name := entry
		if k, _, ok := strings.Cut(entry, "="); ok {
			name = k
		}
		name = strings.TrimSpace(name)
		if name == "" {
			return "" // 空名字由各自的解析分支报更具体的错
		}
		if seen[name] {
			return name
		}
		seen[name] = true
		return ""
	}
	for _, e := range secrets {
		if d := add(e); d != "" {
			return d
		}
	}
	for _, list := range [][]string{secretFiles, credRefs} {
		for _, e := range list {
			if d := add(e); d != "" {
				return d
			}
		}
	}
	return ""
}

func readSecretFromFile(path string) (string, error) {
	b, err := os.ReadFile(expandHomePath(path))
	if err != nil {
		return "", fmt.Errorf("读密钥文件失败: %v", err)
	}
	v := strings.TrimRight(string(b), "\r\n")
	if v == "" {
		return "", fmt.Errorf("密钥文件 %s 是空的", path)
	}
	if strings.ContainsAny(v, "\r\n") {
		return "", fmt.Errorf("密钥文件 %s 含多行：只支持单行值", path)
	}
	return v, nil
}

func readSecretStdin(cmd *cobra.Command) (string, error) {
	const maxSecret = 64 << 10
	b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxSecret+1))
	if err != nil {
		return "", fmt.Errorf("读标准输入失败: %w", err)
	}
	if len(b) > maxSecret {
		return "", fmt.Errorf("标准输入超过 %d 字节，拒绝（密钥不该这么大）", maxSecret)
	}
	v := strings.TrimRight(string(b), "\r\n")
	if v == "" {
		return "", errors.New("标准输入是空的（密钥为空不是合法状态）")
	}
	if strings.ContainsAny(v, "\r\n") {
		return "", errors.New("密钥里含换行：只支持单行值")
	}
	return v, nil
}

// loginProbe 自检：拉起驱动 → Connect →（可选）调一次真实能力。
// 返回的 view.OK=false 表示自检没通过（code/message 来自插件原文）。
func loginProbe(cmd *cobra.Command, kind, driver, instance, capability string, probeArgs []string) loginProbeView {
	if capability == "" {
		s, env := newSession(cmd, kind, "", instance)
		if env != nil {
			return loginProbeView{OK: false, Code: env.Error.Code, Message: env.Error.Message}
		}
		defer s.cancel()
		start := time.Now()
		if err := s.connectOnly(); err != nil {
			return loginProbeView{OK: false, Code: connectCode(err), Message: typesMsg(err)}
		}
		return loginProbeView{OK: true, MS: time.Since(start).Milliseconds()}
	}

	params, perr := parseKVList(probeArgs)
	if perr != nil {
		return loginProbeView{OK: false, Code: "BAD_ARGUMENT", Message: perr.Error()}
	}
	s, env := newSession(cmd, kind, capability, instance)
	if env != nil {
		return loginProbeView{OK: false, Code: env.Error.Code, Message: env.Error.Message}
	}
	defer s.cancel()
	if e := s.bind(); e != nil {
		return loginProbeView{OK: false, Code: e.Error.Code, Message: e.Error.Message}
	}
	out := s.runInvoke(params, false, "login probe "+capability+" -i "+instance)
	if out.Error != nil {
		return loginProbeView{OK: false, Code: out.Error.Code, Message: out.Error.Message}
	}
	return loginProbeView{OK: true, MS: out.Metrics.DurationMS}
}

// connectOnly 只做 L3+L4 前半段：定位插件 → 校验完整性 → 拉起 → Connect。
// 不调用能力，也不做能力声明检查（登录时关心的是"连得上"，不是"这条能力存在"）。
func (s *session) connectOnly() error {
	bin, err := registry.Find(s.kind, s.driver, s.env.pluginDir)
	if err != nil {
		return &types.PluginError{Code: types.ErrPluginUnavailable, Message: err.Error()}
	}
	if err := verifyInstalledIntegrity(s.env.home, s.kind, s.driver, bin); err != nil {
		return &types.PluginError{Code: types.ErrPluginUnavailable, Message: err.Error()}
	}
	connCfg, cerr := s.connConfig()
	if cerr != nil {
		return &types.PluginError{Code: types.ErrCredentialNotFound, Message: cerr.Error()}
	}
	ctx, cancel := runtime.ContextWithTimeout(s.ctx, s.timeout)
	defer cancel()
	cl, serr := runtime.Spawn(ctx, runtime.Options{Bin: bin, PluginName: s.kind + "-" + s.driver})
	if serr != nil {
		return serr
	}
	defer func() {
		cl.DrainStdout()
		cl.Kill()
	}()
	return cl.RPC().Connect(ctx, s.instance, connCfg)
}

// nextFromCapabilities 从本实例的能力声明里挑第一条读能力，拼成一条能跑的命令。
//
// 有 spec 的实例，用户要的是"业务命令"（`http.list-pets`），不是兜底的 `http.get`；
// 而"哪条是读"就写在声明里（`write: true`），不用宿主去猜名字后缀。
func nextFromCapabilities(cfgPath, capsRef, kind, instance string) (string, error) {
	p := capsRef
	if !filepath.IsAbs(p) {
		p = filepath.Join(filepath.Dir(cfgPath), filepath.FromSlash(p))
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	var doc struct {
		Capabilities map[string]config.CapabilityDecl `yaml:"capabilities"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return "", err
	}
	names := make([]string, 0, len(doc.Capabilities))
	for name, decl := range doc.Capabilities {
		if decl.Write {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return "", errors.New("声明里没有读能力")
	}
	sort.Strings(names)
	leaf := flagName(strings.TrimPrefix(names[0], kind+"."))
	path := "loom " + kind
	if leaf != kind {
		path += " " + leaf
	}
	cmd := path + " -i " + instance
	for _, f := range requiredFlagsOf(doc.Capabilities[names[0]].Input) {
		cmd += " " + f
	}
	return cmd, nil
}

// requiredFlagsOf 与 requiredFlags 同义，只是输入已经是解好的 map（声明文件路径）。
func requiredFlagsOf(input map[string]any) []string {
	if len(input) == 0 {
		return nil
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return nil
	}
	return requiredFlags(raw)
}

// attachFile 把外部文件拷到 <home>/files/<id>-<key><ext>，返回绝对路径。
//
// 为什么拷：config 里写绝对路径指向用户的工程目录，那个目录一被移动/清理，实例就悄悄失效；
// 拷进 loom 主目录意味着 `--home` 跟着走。也不做"路径不存在就留原样"的降级——第一次就用不了
// 比第一次能跑、下次才炸要好查。
func attachFile(home, id, key, src string) (string, error) {
	b, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, "files")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := id + "-" + key + filepath.Ext(src)
	dst := filepath.Join(dir, name)
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		return "", err
	}
	return dst, nil
}

// installCapabilitiesFile 把生成的能力声明拷到 <home>/caps/<id>.yaml，返回相对 config 的引用路径。
//
// 为什么拷而不是原地引用：声明是**生成物**，与 config 同属一份材料；放进 loom 主目录意味着
// `--home` 装到别处时整份配置跟着走，而不是留一个指回原工程目录的绝对路径（那份目录迟早会被删）。
// 为什么不改用户原文件：生成器（`spec --file --yaml`）的产物是用户的，改它等于替用户决定。
func installCapabilitiesFile(home, cfgPath, id, src string) (string, error) {
	b, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	var doc struct {
		Capabilities map[string]any `yaml:"capabilities"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return "", fmt.Errorf("%s 不是合法 YAML: %w", src, err)
	}
	if len(doc.Capabilities) == 0 {
		return "", fmt.Errorf("%s 里没有 capabilities 声明（这不像 spec 生成物）", src)
	}
	dir := filepath.Join(home, "caps")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, id+".yaml")
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		return "", err
	}
	// 引用写成相对 config 文件的路径：config 与 caps/ 一起搬，不依赖进程当前目录（ADR-125）。
	rel, err := filepath.Rel(filepath.Dir(cfgPath), dst)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

// nextCommandFor 用驱动 manifest 的第一条读能力拼"接下来该敲什么"。
// 拿不到 manifest（插件未安装）不报错中断登录：声明与密钥已经写好了。
func nextCommandFor(kind, driver, instance, pluginDir string) (string, error) {
	bin, err := registry.Find(kind, driver, pluginDir)
	if err != nil {
		return "", err
	}
	m, err := registry.ReadManifestCached("", bin, nil)
	if err != nil {
		return "", err
	}
	var caps []string
	for _, name := range m.Capabilities {
		// 写能力不当"第一条示例"：登录后的第一条命令应该是安全可重放的读。
		if hasCap(m.WriteCapabilities, name) || strings.Contains(strings.ToLower(name), ".write") {
			continue
		}
		caps = append(caps, name)
	}
	if len(caps) == 0 {
		return "", errors.New("manifest 没有声明读能力")
	}
	sort.Strings(caps)
	leaf := flagName(strings.TrimPrefix(caps[0], kind+"."))
	// 叶子名与 kind 同名时（echo.echo），命令树就是 `loom echo`——再补一个 echo
	// 会被当成位置参数。这里按命令树的实际解析结果拼，不按字符串直觉拼。
	path := "loom " + kind
	if leaf != kind {
		path += " " + leaf
	}
	cmd := fmt.Sprintf("%s -i %s", path, instance)
	// 必填入参补成占位：一条"少了必填项就报 BAD_ARGUMENT"的示例不算示例。
	for _, f := range requiredFlags(m.ConfigSchemas[caps[0]]) {
		cmd += " " + f
	}
	return cmd, nil
}

// requiredFlags 从能力入参 schema 里读出必填项，拼成 `--flag <占位>` 形态。
// 只读 required 与 type，不做任何语义解释（协议细节仍然在插件侧）。
func requiredFlags(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var sch struct {
		Required   []string       `json:"required"`
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(raw, &sch); err != nil {
		return nil
	}
	sort.Strings(sch.Required)
	out := make([]string, 0, len(sch.Required))
	for _, name := range sch.Required {
		flag := "--" + flagName(name)
		typ := ""
		if prop, ok := sch.Properties[name].(map[string]any); ok {
			typ, _ = prop["type"].(string)
		}
		if typ == "boolean" {
			out = append(out, flag)
			continue
		}
		out = append(out, flag+" <"+name+">")
	}
	return out
}

// sortedCopy 返回 config 键的有序副本（信封里给人看，顺序稳定才便于对比）。
func sortedCopy(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func hasCredView(list []loginCredView, name string) bool {
	for _, v := range list {
		if v.Name == name {
			return true
		}
	}
	return false
}

// appendMissingCredWarnings：--cred 指向的 ref 现在取不到值 → 提前告警。
// 这不是错误（值可能稍后才生成、或由 CI 注入 env:），但必须说出来：
// 否则下一次调用报 CREDENTIAL_NOT_FOUND，人还得回头翻 login 的输出。
func appendMissingCredWarnings(warnings []string, name, ref string) []string {
	src, err := credentials.Parse(ref)
	if err != nil {
		return append(warnings, fmt.Sprintf("credential %s: %v", name, err))
	}
	if _, err := credentials.Resolve(src); err != nil {
		return append(warnings, fmt.Sprintf("credential %s 现在取不到值（%s）：%v", name, ref, err))
	}
	return warnings
}
