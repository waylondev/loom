package cli

import (
	"os"
	"path/filepath"
	"time"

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

// newStatusCmd: `loom status`（豁免命令）列出已配置实例与插件发现状态。
func newStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "列出实例与插件状态",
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
				kind, driver, _ := parseRef(inst.Plugin)
				bin, ferr := registry.Find(kind, driver, env.pluginDir)
				state := "ok"
				detail := ""
				if ferr != nil {
					state = "missing"
					detail = ferr.Error()
				}
				instances = append(instances, map[string]any{
					"id":     inst.ID,
					"plugin": inst.Plugin,
					"state":  state,
					"binary": bin,
					"detail": detail,
				})
			}

			_ = filepath.Base // 保留导入
			envelope.Emit(envelope.OK("status", "", "", map[string]any{
				"instance_count": len(instances),
				"instances":      instances,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}
}