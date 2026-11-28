package cli

import (
	"os"
	"time"

	"github.com/loom-cli/loom-sdk/types"
	"github.com/loom-cli/loom/internal/config"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/registry"
	"github.com/spf13/cobra"
)

// newDoctorCmd: `loom doctor`（豁免命令）自检环境与集成。
// 不依赖插件运行；只检查宿主环境（config/plugin-dir/二进制发现/stdout 纪律）。
func newDoctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "自检宿主环境与集成",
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
					_, ferr := registry.Find(kind, driver, env.pluginDir)
					instanceCheck := map[string]any{"name": "instance:" + inst.ID, "ok": true}
					if ferr != nil {
						instanceCheck["ok"] = false
						instanceCheck["detail"] = "plugin binary not found: " + registry.BinaryName(kind, driver)
					}
					checks = append(checks, instanceCheck)
				}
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

			envelope.Emit(envelope.OK("doctor", "", "", map[string]any{
				"home":         env.home,
				"config":       env.cfgPath,
				"plugin_dir":   env.pluginDir,
				"checks":       checks,
				"plugin_files": dirEntries,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}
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
	return &cobra.Command{
		Use:   "status",
		Short: "列出实例与插件生命周期状态",
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			cfg, err := config.Load(env.cfgPath)
			if err != nil {
				envelope.Emit(envelope.Fail("status", "BAD_ARGUMENT",
					"load config failed: "+err.Error(), envelope.ExitBadArgs, time.Since(start).Milliseconds()))
				return nil
			}

			instances := []map[string]any{}
			for _, inst := range cfg.Instances {
				kind, driver, perr := parseRef(inst.Plugin)
				if perr != nil {
					instances = append(instances, map[string]any{
						"id": inst.ID, "plugin": inst.Plugin,
						"state": "error", "detail": perr.Error(),
					})
					continue
				}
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

				m, merr := registry.ReadManifest(bin, []string{})
				if merr != nil {
					entry["state"] = "error"
					entry["detail"] = "manifest invalid: " + merr.Error()
					instances = append(instances, entry)
					continue
				}
				// manifest 有效 → ready（版本/能力/守卫声明齐全）
				entry["state"] = "ready"
				entry["detail"] = ""
				entry["version"] = m.Version
				entry["sdk_version"] = m.SDKVersion
				entry["sdk_compatible"] = m.SDKVersion == types.SDKVersion
				entry["capabilities"] = m.Capabilities
				entry["guard"] = map[string]any{
					"sql_param": m.Guard.SQLParam,
					"dialect":   m.Guard.Dialect,
				}
				if entry["sdk_compatible"] != true {
					entry["state"] = "error"
					entry["detail"] = "sdk_version incompatible (host requires 0.1.0)"
				}
				instances = append(instances, entry)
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

			envelope.Emit(envelope.OK("status", "", "", map[string]any{
				"instance_count":  len(instances),
				"plugins_summary": map[string]any{"ready": readyC, "discovered": discC, "error": errC},
				"instances":       instances,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}
}

// instanceInfo 给错误态实例补全 binary 字段（找不到时为空）。
func instanceInfo(entry map[string]any, bin string) {
	if bin != "" {
		entry["binary"] = bin
	}
}
