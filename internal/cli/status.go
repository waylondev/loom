package cli

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/audit"
	"github.com/waylondev/loom/internal/config"
	"github.com/waylondev/loom/internal/credentials"
	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/internal/registry"
	"github.com/waylondev/loom/sdk/types"
)

// newDoctorCmd: `loom doctor`（豁免命令）自检环境与集成。
// 不依赖插件运行；只检查宿主环境（config/plugin-dir/二进制发现/stdout 纪律）。
func newDoctorCmd() *cobra.Command {
	var checkSpec bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "自检宿主环境（不连目标系统）",
		Args:  noPositional,
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)

			checks := []map[string]any{}

			// 1. config 文件
			cfg, err := config.Load(env.cfgPath)
			cfgCheck := map[string]any{"name": "config", "ok": true}
			if err != nil {
				if os.IsNotExist(err) {
					cfgCheck["ok"] = false
					cfgCheck["detail"] = "config not found (run: loom init)"
				} else {
					cfgCheck["ok"] = false
					cfgCheck["detail"] = err.Error()
				}
			}
			checks = append(checks, cfgCheck)

			// 2. plugin dir
			pdirCheck := map[string]any{"name": "plugin_dir", "ok": true}
			if st, err := os.Stat(env.pluginDir); err != nil {
				pdirCheck["ok"] = false
				pdirCheck["detail"] = "plugin dir missing"
			} else if !st.IsDir() {
				pdirCheck["ok"] = false
				pdirCheck["detail"] = "plugin dir is not a directory"
			}
			checks = append(checks, pdirCheck)

			// 3. 实例 plugin 引用二进制可发现
			if cfg != nil {
				for _, inst := range cfg.Instances {
					kind, driver, perr := parseRef(inst.Plugin)
					if perr != nil {
						checks = append(checks, map[string]any{
							"name": "instance:" + inst.ID, "ok": false, "detail": perr.Error(),
						})
						continue
					}
					binPath, ferr := registry.Find(kind, driver, env.pluginDir)
					instanceCheck := map[string]any{
						"name": "instance_binary:" + inst.ID,
						// 这条检查只回答"二进制在不在、能不能执行"，**不代表连得上**。
						// 名字与 detail 必须把话说全，否则 doctor 全绿会被读成"实例可用"——
						// PG 没启动、broker 在 192.0.2.99 上也照样绿（09 §8.61 / ADR-104）。
						"verifies": "binary_present_and_executable",
					}
					if ferr != nil {
						instanceCheck["ok"] = false
						instanceCheck["detail"] = "plugin binary not found: " + registry.BinaryName(kind, driver)
					} else if !isExecutable(binPath) {
						// 06 §3：doctor 承诺检查"插件可执行"。只查到文件存在是不够的——Unix 上缺 +x 时
						// 每次 spawn 都会 permission denied，status 报 error 而 doctor 全绿（09 §8.48）。
						instanceCheck["ok"] = false
						instanceCheck["detail"] = "plugin binary not executable (chmod +x): " + binPath
					} else {
						// ok 必须显式给出（ADR-106）：机器读 `.ok` 时，字段缺席是 null，
						// 会被当成 false 或干脆忽略——"这条通过了"不能靠字段缺席表达。
						// ok:true 只表示 verifies 里那件事成立，不是"实例可用"。
						instanceCheck["ok"] = true
						instanceCheck["detail"] = "binary present; connectivity NOT verified (run a real capability to prove it)"
					}
					checks = append(checks, instanceCheck)
				}
			}

			// 5. 凭据可解析性（05 §3）：doctor 回答"环境能不能用"，凭据取不到就该在这里可见，
			// 而不是等真调用时才 CREDENTIAL_NOT_FOUND。只报引用名与失败原因，绝不回显解析出的值。
			if cfg != nil {
				for _, inst := range cfg.Instances {
					if len(inst.Credentials) == 0 {
						continue
					}
					checks = append(checks, credentialCheck(inst.ID, inst.Credentials))
				}
			}

			// 5b. spec 摘要对账（`--check-spec`，默认不跑）：只比"声明时记下的摘要"与"磁盘上这份文件"
			// 是否还是同一份，**不解析 spec、不判断 operation 是否还在**——宿主不认识 OpenAPI，
			// 那属于插件的事（`http:raw` 在调用期按 operation 索引 fail-closed）。
			if checkSpec && cfg != nil {
				checks = append(checks, specDigestChecks(cfg)...)
			}

			// 4. 插件目录内容
			dirEntries := []string{}
			if st, err := os.Stat(env.pluginDir); err == nil && st.IsDir() {
				entries, _ := os.ReadDir(env.pluginDir)
				for _, e := range entries {
					if !e.IsDir() {
						dirEntries = append(dirEntries, e.Name())
					}
				}
			}

			// 6. 审计可写性（05 §4 / 09 §8.44）：审计写失败不阻断调用，但必须在这里可见 ——
			// 否则"降级可观测"只是一句文档承诺。只探测可追加性，不写测试记录。
			auditPath := filepath.Join(env.home, "audit.jsonl")
			auditCheck := map[string]any{"name": "audit", "ok": true, "path": auditPath}
			if err := audit.Writable(auditPath); err != nil {
				auditCheck["ok"] = false
				auditCheck["detail"] = "audit 存储不可写（调用仍可用，但审计缺记录）: " + err.Error()
			} else if st, err := audit.New(auditPath); err == nil && !st.Healthy() {
				auditCheck["ok"] = false
				auditCheck["detail"] = "audit 存储写失败过（降级中）"
			}

			// 配对检查（ADR-114）：Healthy() 只是本进程内的状态，别的进程因锁等待
			// 跳过了记录，这里从文件里读出来才算"事后可观测"。链 valid ≠ 配对完整。
			//
			// 判红只按**最近 24h**（doctorAuditWindow）：0.5.12 留下的历史欠账不该让
			// 升级后的 doctor 永久红——那会让"当前是否健康"失去信息量。整份文件的总量
			// 仍作为读数给出（pairing_all），要看更长窗口用 `audit verify --since`。
			if st, err := audit.New(auditPath); err == nil {
				// 链本身 valid 吗（ADR-121）：配对统计与链校验是两件事。此前 doctor 只算配对，
				// 于是"链断了、verify 全线 GENERIC"的 home 在 doctor 里仍是绿——自检说好、
				// 校验说坏，比没检查更糟。这里把 valid 一并纳入 ok。
				if count, badLine, verr := st.Verify(); verr != nil {
					// 已经因为"不可写/曾降级"红了的，别把 detail 盖成泛泛的"链损坏"——
					// 那种 home 的链确实校验不了，但根因是存储不可用，说清楚更重要。
					if prevOK, _ := auditCheck["ok"].(bool); prevOK {
						auditCheck["detail"] = fmt.Sprintf(
							"审计链损坏：%v（`loom audit verify` 会整份失败；后续记录仍会追加，但校验不可信——换干净 home 或归档该文件后重建）", verr)
					}
					auditCheck["ok"] = false
					auditCheck["chain"] = map[string]any{"valid": false, "records": count, "bad_line": badLine}
				} else {
					auditCheck["chain"] = map[string]any{"valid": true, "records": count, "bad_line": 0}
				}
				recent, rerr := st.Pairing(time.Now().Add(-doctorAuditWindow))
				lifetime, lerr := st.Pairing(time.Time{})
				if rerr == nil {
					auditCheck["pairing"] = map[string]any{
						"window":       doctorAuditWindow.String(),
						"attempt":      recent.Attempt,
						"result":       recent.Result,
						"attempt_only": recent.AttemptOnly,
						"result_only":  recent.ResultOnly,
						"balanced":     recent.Balanced(),
					}
					if !recent.Balanced() && auditCheck["ok"] == true {
						auditCheck["ok"] = false
						auditCheck["detail"] = fmt.Sprintf(
							"最近 %s 的审计有 %d 条有尝试无结果、%d 条有结果无尝试（链本身 valid，按配对统计的调用方会少算）",
							doctorAuditWindow, recent.AttemptOnly, recent.ResultOnly)
					}
				}
				if lerr == nil {
					auditCheck["pairing_all"] = map[string]any{
						"attempt":      lifetime.Attempt,
						"result":       lifetime.Result,
						"attempt_only": lifetime.AttemptOnly,
						"result_only":  lifetime.ResultOnly,
						"balanced":     lifetime.Balanced(),
					}
				}
			}
			checks = append(checks, auditCheck)

			envelope.Emit(envelope.OK("doctor", "", "", map[string]any{
				"home":       env.home,
				"config":     env.cfgPath,
				"plugin_dir": env.pluginDir,
				// scope 说清 doctor 的射程：只查宿主侧（配置 / 文件 / 可执行位 / 凭据可解析 / 审计可写）。
				// 它不连目标系统，因此 `ok:true` 只等于"环境没毛病"，不等于"实例连得上"。
				"scope":        "host-only",
				"checks":       checks,
				"plugin_files": dirEntries,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}
	// `--check-spec` 是**可选加档**：默认的 doctor 不读任何 spec 文件（有些实例的 spec 在
	// 网络盘/共享目录上，默认跑会慢）。加了这一档也只做一件事——算摘要比字符串。
	cmd.Flags().BoolVar(&checkSpec, "check-spec", false,
		"额外核对每个实例的 config.spec 与 config.spec_sha256 是否仍是同一份文件（只算摘要，不解析 spec）")
	return cmd
}

// specDigestChecks 对声明了 `spec` + `spec_sha256` 的实例做摘要对账（ADR-144）。
//
// 为什么是这条粒度：`spec_sha256` 存在的意义就是"声明与 spec 是同一份"的**承诺**，
// 而漂移只在**下一次真调用**时才被插件 fail-closed 抓到——那时 agent 已经在跑任务了。
// 这里提前、一次、离线地把所有实例问一遍，且**只碰文件字节**：算 sha256 不需要懂 OpenAPI/proto，
// 所以薄包装没被破（宿主仍然不认识任何协议）。
//
// 对账不了的（路径是相对的、文件不在、没写 spec 键）都如实写在 detail 里，不假装通过。
func specDigestChecks(cfg *config.File) []map[string]any {
	out := []map[string]any{}
	for _, inst := range cfg.Instances {
		path := strings.TrimSpace(stringValue(inst.Config["spec"]))
		want := strings.TrimSpace(stringValue(inst.Config["spec_sha256"]))
		if path == "" {
			continue // 不是 spec 派生的实例（手写声明的 http 实例、db/mq/file 实例），没有可对的东西
		}
		c := map[string]any{
			"name":     "instance_spec:" + inst.ID,
			"verifies": "spec_file_digest_matches_declaration",
			"spec":     path,
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			c["ok"] = false
			c["detail"] = "spec 文件读不到（声明还在，文件已不可用）: " + err.Error()
			out = append(out, c)
			continue
		}
		got := fmt.Sprintf("%x", sha256.Sum256(raw))
		c["sha256"] = got
		if want == "" {
			// 没写摘要 = 漂移检测没开。这不是错误（合法配置），但 doctor 必须说出来，
			// 否则"检查过了"会被读成"对账过了"。
			c["ok"] = true
			c["detail"] = "未声明 spec_sha256，未做漂移对账（插件在调用期仍会按 operation 索引 fail-closed）"
			out = append(out, c)
			continue
		}
		c["declared_sha256"] = want
		if !strings.EqualFold(want, got) {
			c["ok"] = false
			c["detail"] = fmt.Sprintf("spec 与声明不是同一份：config.spec_sha256=%s，磁盘现在是 %s（重新生成声明：loom-plugin-http-raw spec --file %s，或把 config.spec_sha256 改成磁盘值）", want, got, path)
			out = append(out, c)
			continue
		}
		c["ok"] = true
		out = append(out, c)
	}
	return out
}

// stringValue 把 config 里的标量都读成字符串：YAML 里 `spec_sha256: 8039bfb7…` 可能被解析成字符串，
// 也可能是别的标量（数字/布尔）。这里不猜类型，只取"用户写下的那串字符"。
func stringValue(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	default:
		return fmt.Sprintf("%v", t)
	}
}

// isExecutable 判断插件二进制是否可执行。
//
// Windows 没有 +x 权限位（可执行性看扩展名），因此只在 Unix 上检查权限位；
// 这条检查的目的很具体：能发现"文件拷进去忘了 chmod +x"这种 doctor 全绿、
// 每次调用都 permission denied 的状态（09 §8.48）。
func isExecutable(path string) bool {
	if runtime.GOOS == "windows" {
		return true
	}
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	return st.Mode()&0o111 != 0
}

// credentialCheck 解析某个实例声明的全部凭据引用（env/file/keyring），只判断"取不取得到"。
//
// 不写盘、不缓存、不打印值：值只可能在调用期进入插件进程（05 §3.1 的 fail-closed 语义不变），
// 这里只回答"这份配置在这台机器上现在能不能用"。
func credentialCheck(instanceID string, refs map[string]string) map[string]any {
	check := map[string]any{"name": "credentials:" + instanceID, "ok": true}
	keys := make([]string, 0, len(refs))
	for k := range refs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var bad []string
	for _, k := range keys {
		src, err := credentials.Parse(refs[k])
		if err != nil {
			bad = append(bad, k+"（引用非法）")
			continue
		}
		if _, err := credentials.Resolve(src); err != nil {
			bad = append(bad, k+"："+err.Error())
		}
	}
	if len(bad) > 0 {
		check["ok"] = false
		check["detail"] = "凭据取不到（调用会 CREDENTIAL_NOT_FOUND）: " + strings.Join(bad, "; ")
	}
	return check
}

// newStatusCmd: `loom status`（豁免命令）列出已配置实例与插件生命周期状态（04 §6/§7）。
//
// 状态机（04 §6 权威）：
//   - discovered：插件二进制已发现（manifest 未读取/校验）；
//   - ready：manifest 有效 + sdk_version 兼容宿主；未 spawn（status 是静态自省，不拉起进程）；
//   - error：二进制缺失 / manifest 损坏或校验失败 / 能力名缺失。
//
// 生命周期"spawned→serving"属于请求期（运行时拉起进程），
// status 只报告可判定部分（discovered/ready/error），04 §6 明示进程在宿主生命周期内保持。
func newStatusCmd() *cobra.Command {
	var check bool
	var onlyInstance string
	c := &cobra.Command{
		Use:   "status",
		Short: "列出实例与插件生命周期状态",
		Long: `列出实例与插件生命周期状态（静态自省：不拉起进程）。

加 --check 才会真的连一次目标系统：对每个实例拉起驱动、解析凭据、Connect，
报 connect 的毫秒数与失败分类。它只读、不改 config、不写密钥——回答的是
"上周接进来的那个系统现在还通不通"，而不是"配置合不合法"（那是 doctor）。

  loom status --check
  loom status --check --instance jira-prod`,
		Args: noPositional,
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			cfg, err := config.Load(env.cfgPath)
			if err != nil {
				envelope.Emit(envelope.Fail("status", "CONFIG_INVALID",
					err.Error(), envelope.ExitBadArgs, time.Since(start).Milliseconds()))
				return nil
			}
			// index.json 缺失/损坏不是 status 的致命错误（首次运行就是没有），
			// 但必须如实标注：此时 registry 段会显示 registered=0 + 全部 orphan。
			idxPath := filepath.Join(env.home, "index.json")
			idx, idxErr := registry.LoadIndex(idxPath)

			instances := []map[string]any{}
			// probes 缓存"同一插件只 spawn 一次"：多个实例引用同一插件时，manifest 是
			// 同一份事实，读第二遍只是多付一次进程启动（本机 12 实例 ≈ 12 次 validate）。
			// 同时它也是下面"登记元数据 ↔ manifest 自述"对账的数据源（ADR-053）。
			probes := map[string]*registry.Manifest{}
			for _, inst := range cfg.Instances {
				kind, driver, perr := parseRef(inst.Plugin)
				if perr != nil {
					instances = append(instances, map[string]any{
						"id": inst.ID, "plugin": inst.Plugin,
						"state": "error", "detail": perr.Error(),
					})
					continue
				}
				ref := kind + ":" + driver
				bin, ferr := registry.Find(kind, driver, env.pluginDir)
				entry := map[string]any{"id": inst.ID, "plugin": inst.Plugin}
				if ferr != nil {
					entry["state"] = "error"
					entry["detail"] = ferr.Error()
					instanceInfo(entry, bin)
					instances = append(instances, entry)
					continue
				}
				entry["binary"] = bin
				entry["state"] = "discovered"
				entry["detail"] = "binary found, manifest pending"

				m, cached := probes[ref]
				var merr error
				if !cached {
					m, merr = registry.ReadManifest(bin, []string{})
					if merr != nil {
						entry["state"] = "error"
						entry["detail"] = "manifest invalid: " + merr.Error()
						instances = append(instances, entry)
						continue
					}
					probes[ref] = m
				}
				// manifest 有效 → ready（版本/能力声明齐全）
				entry["state"] = "ready"
				entry["detail"] = ""
				entry["version"] = m.Version
				entry["sdk_version"] = m.SDKVersion
				entry["sdk_compatible"] = m.SDKVersion == types.SDKVersion
				entry["capabilities"] = m.Capabilities
				if entry["sdk_compatible"] != true {
					entry["state"] = "error"
					entry["detail"] = "sdk_version incompatible (host requires 0.1.0)"
				}
				instances = append(instances, entry)
			}

			// --check：真的连一次（只读）。
			// 放在"静态状态已经算出来"之后：连接失败的实例仍要能看见它的 ready/error 判定，
			// 否则"插件没问题、只是连不上"会被误读成"插件不可用"。
			checked, unhealthy := 0, []string{}
			if check && onlyInstance != "" && findInstance(cfg, onlyInstance) == nil {
				// 拼错实例名不该得到"检查了 0 个"这种无声结果（与能力命令的 UNKNOWN_INSTANCE 同一口径）：
				// agent 最需要的就是"这台机器上到底有哪些实例"。
				ids := make([]string, 0, len(cfg.Instances))
				for i := range cfg.Instances {
					ids = append(ids, cfg.Instances[i].ID)
				}
				sort.Strings(ids)
				env := envelope.FailFor("status", "UNKNOWN_INSTANCE",
					fmt.Sprintf("instance %q not configured", onlyInstance), time.Since(start).Milliseconds())
				if best, ok := nearestMatch(onlyInstance, ids); ok {
					env = env.WithHint(
						fmt.Sprintf("实例 %s 未配置；最接近的是 %s。可用实例清单见 expected.instances", onlyInstance, best),
						map[string]any{"given": onlyInstance, "instance": best, "instances": ids})
				} else {
					env = env.WithHint(
						fmt.Sprintf("实例 %s 未配置；可用实例清单见 expected.instances", onlyInstance),
						map[string]any{"given": onlyInstance, "instances": ids})
				}
				envelope.Emit(env)
				return nil
			}
			if check {
				for _, inst := range cfg.Instances {
					if onlyInstance != "" && inst.ID != onlyInstance {
						continue
					}
					kind, driver, perr := parseRef(inst.Plugin)
					if perr != nil {
						continue // 静态段已经把 error 写在条目里
					}
					view := loginProbe(cmd, kind, driver, inst.ID, "", nil)
					entry := findEntry(instances, inst.ID)
					if entry == nil {
						continue
					}
					chk := map[string]any{"ok": view.OK, "ms": view.MS}
					if !view.OK {
						chk["code"] = view.Code
						chk["message"] = view.Message
						unhealthy = append(unhealthy, inst.ID+"("+view.Code+")")
					}
					entry["check"] = chk
					checked++
				}
			}

			// 汇总
			readyC, discC, errC := 0, 0, 0
			for _, in := range instances {
				switch in["state"] {
				case "ready":
					readyC++
				case "discovered":
					discC++
				default:
					errC++
				}
			}

			// 登记事实 ↔ 物理事实（ADR-049）：index.json 说有哪些插件，目录里实际有什么，
			// 两者对账。偏差不改变 exit code（status 是自省，如实报告即可），但要进 warnings
			// 和 registry 字段——"手动删了 exe 但 index 还记着"必须能被 agent 看见。
			rec := registry.Reconcile(env.pluginDir, idx)
			recOut := map[string]any{
				"registered":      rec.Registered,
				"on_disk":         rec.OnDisk,
				"consistent":      rec.Consistent(),
				"missing":         rec.Missing,
				"orphan":          rec.Orphan,
				"sha256_mismatch": rec.SHA256Mismatch,
			}
			// 登记元数据 ↔ manifest 自述（ADR-053）：index 里的 version/sdk_version 是
			// install/adopt 那一刻抄下来的，插件后来被替换成另一个版本（哈希若未重登，
			// 上一项的 sha 校验会先拦住；但"重装后忘了重登版本"仍是静默漂移）。这里对
			// 已经为实例 spawn 过的插件顺手比一遍——不额外启动进程。
			drift := manifestDrift(idx, probes)
			recOut["manifest_drift"] = drift

			res := map[string]any{
				"instance_count":  len(instances),
				"plugins_summary": map[string]any{"ready": readyC, "discovered": discC, "error": errC},
				"instances":       instances,
				"registry":        recOut,
			}
			if check {
				res["check_summary"] = map[string]any{
					"checked":   checked,
					"unhealthy": len(unhealthy),
				}
			}
			out := envelope.OK("status", "", "", res, time.Since(start).Milliseconds())
			out.Warnings = append(out.Warnings, registryWarnings(rec)...)
			if len(drift) > 0 {
				out.Warnings = append(out.Warnings, fmt.Sprintf(
					"%d 个已引用插件的登记版本与 manifest 自述不符：%s（用 plugin install/adopt 重登）",
					len(drift), strings.Join(drift, "; ")))
			}
			if len(unhealthy) > 0 {
				// "连不上"是数据不是命令失败：status 本身成功了。但必须让 agent 一眼看到，
				// 否则一串 ready 会把它的注意力从"这个实例已经坏了"上带走。
				out.Warnings = append(out.Warnings, fmt.Sprintf(
					"%d 个实例连不上：%s（按 check.code 修：AUTHORIZATION_FAILED 改凭据、CONNECT_FAILED 看地址/服务端）",
					len(unhealthy), strings.Join(unhealthy, ", ")))
			}
			if idxErr != nil {
				out.Warnings = append(out.Warnings, "index.json 不可读（registry 段按空登记计算）: "+idxErr.Error())
			}
			envelope.Emit(out)
			return nil
		},
	}
	c.Flags().BoolVar(&check, "check", false, "对每个实例真的拉起驱动连一次（只读、不改 config、不写密钥）")
	c.Flags().StringVar(&onlyInstance, "instance", "", "只检查这一个实例（配合 --check）")
	return c
}

// findEntry 按实例名找已组装的条目（--check 要把结果贴回同一条）。
func findEntry(entries []map[string]any, id string) map[string]any {
	for _, e := range entries {
		if e["id"] == id {
			return e
		}
	}
	return nil
}

// manifestDrift 对账 index 登记的版本元数据与插件 manifest 自述（ADR-053）。
//
// 只比 status 已经 spawn 过的 ref（probes 里有的）——**不为对账而额外启动进程**：
// 未被任何实例引用的插件，其真实版本无从轻量获得，硬要读就得为 12 个插件各起一次
// validate（ADR-049 已明确拒绝这种开销）。所以这里的覆盖率是"被引用的插件"，
// 报告里也只列这部分偏差，不假装覆盖全部。
//
// 比两个字段：Version（index 是 install/adopt 写在登记表里的快照）与 SDKVersion
// （握手前提）。差异形态是"登记表说 A、二进制说 B"，agent 两个都要知道。
func manifestDrift(idx *registry.Index, probes map[string]*registry.Manifest) []string {
	drift := []string{}
	if idx == nil {
		return drift
	}
	refs := make([]string, 0, len(idx.Plugins))
	for k := range idx.Plugins {
		refs = append(refs, k)
	}
	sort.Strings(refs)
	for _, ref := range refs {
		m, ok := probes[ref]
		if !ok {
			continue
		}
		e := idx.Plugins[ref]
		if e.Version == m.Version && e.SDKVersion == m.SDKVersion {
			continue
		}
		drift = append(drift, fmt.Sprintf("%s index=%s/%s manifest=%s/%s",
			ref, e.Version, e.SDKVersion, m.Version, m.SDKVersion))
	}
	return drift
}

// instanceInfo 给错误态实例补全 binary 字段（找不到时为空）。
func instanceInfo(entry map[string]any, bin string) {
	if bin != "" {
		entry["binary"] = bin
	}
}

// registryWarnings 把对账偏差翻成 warnings 文本（ADR-049）。
//
// 一句话一条、带修复动作提示：status 的读者是 agent 与人，它们下一步要么
// `plugin install`（补登记/刷新哈希），要么 `plugin uninstall`（清孤儿登记）。
// 不写"建议"之外的推断——谁删的、为什么删，宿主不知道也不猜。
func registryWarnings(rec registry.ReconcileReport) []string {
	ws := []string{}
	if len(rec.Missing) > 0 {
		ws = append(ws, fmt.Sprintf(
			"index 登记了 %d 个插件但磁盘上没有文件：%s（重新 plugin install，或 plugin uninstall 清登记）",
			len(rec.Missing), strings.Join(rec.Missing, "; ")))
	}
	if len(rec.Orphan) > 0 {
		ws = append(ws, fmt.Sprintf(
			"磁盘上有 %d 个插件二进制未登记在 index（手工拷入？）：%s（走 plugin install 让宿主登记哈希）",
			len(rec.Orphan), strings.Join(rec.Orphan, "; ")))
	}
	if len(rec.SHA256Mismatch) > 0 {
		ws = append(ws, fmt.Sprintf(
			"%d 个插件二进制的 sha256 与安装时登记不符（被重编译覆盖？）：%s（重新 plugin install 刷新登记）",
			len(rec.SHA256Mismatch), strings.Join(rec.SHA256Mismatch, "; ")))
	}
	return ws
}

// doctorAuditWindow 是 doctor 判"审计当前健康"的窗口（ADR-114）。
// 24h 是一个可解释的默认：覆盖"今天用过、昨天升级过"的常见情形，又不至于把三个月前的
// 历史欠账算成当下的病。要看更长/更短窗口用 `loom audit verify --since`。
const doctorAuditWindow = 24 * time.Hour
