package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/internal/registry"
	"github.com/waylondev/loom/sdk/types"
)

// newPluginInstallCmd: `loom plugin install [--dir ./mydb]`（04 §7）。
//
// 校验 manifest（sdkVersion 匹配、二进制可执行、capabilities 合法）
// → 复制二进制到插件目录 → 计算 SHA-256 登记 index.json。
func newPluginInstallCmd() *cobra.Command {
	var dir string
	c := &cobra.Command{
		Use:   "install [--dir ./mydb]",
		Short: "校验并安装插件（登记 SHA-256 到 index.json）",
		Args:  noPositional,
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			abs := resolveDir(dir)

			p, err := loadPluginYAML(abs)
			if err != nil {
				emitToolFail("plugin.install", "BAD_ARGUMENT",
					"读 plugin.yaml 失败: "+err.Error(), start)
				return nil
			}
			if err := validatePluginYAML(p); err != nil {
				emitToolFail("plugin.install", "BAD_ARGUMENT", err.Error(), start)
				return nil
			}

			binName := registry.BinaryName(p.Kind, p.Driver)
			srcBin := filepath.Join(abs, binName)
			st, err := os.Stat(srcBin)
			if err != nil || st.IsDir() {
				emitToolFail("plugin.install", "BAD_ARGUMENT",
					"二进制未构建: "+srcBin+"（先 loom plugin build --dir "+abs+"）", start)
				return nil
			}

			// 1. 校验运行期 manifest（sdkVersion 匹配 + capabilities 合法）
			m, merr := registry.ReadManifest(srcBin, nil)
			if merr != nil {
				emitToolFail("plugin.install", "PLUGIN_UNAVAILABLE",
					"manifest 校验失败: "+merr.Error(), start)
				return nil
			}
			if m.SDKVersion != types.SDKVersion {
				emitToolFail("plugin.install", "SDK_VERSION_MISMATCH",
					fmt.Sprintf("sdkVersion=%q 但宿主要求 %q", m.SDKVersion, types.SDKVersion), start)
				return nil
			}
			// 1.1 对账：plugin.yaml 与二进制内 manifest 描述同一个插件的身份与能力面。
			// 不一致就是这个插件有两处互相矛盾的事实（ADR-048），装进去会让 index.json /
			// 命令树 / plugin.yaml 三份说法永久打架，所以在安装这一步拒绝。
			if rerr := reconcileManifest(p, m); rerr != nil {
				emitToolFail("plugin.install", string(types.ErrManifestMismatch), rerr.Error(), start)
				return nil
			}

			// 2. 复制二进制到插件目录
			if err := os.MkdirAll(env.pluginDir, 0o755); err != nil {
				emitToolFail("plugin.install", "GENERIC", err.Error(), start)
				return nil
			}
			dstBin := filepath.Join(env.pluginDir, binName)
			if err := copyFile(srcBin, dstBin, 0o755); err != nil {
				emitToolFail("plugin.install", "GENERIC", err.Error(), start)
				return nil
			}

			// 3. 计算 SHA-256 并登记 index.json
			sum, err := registry.SHA256File(dstBin)
			if err != nil {
				emitToolFail("plugin.install", "GENERIC", err.Error(), start)
				return nil
			}
			idxPath := filepath.Join(env.home, "index.json")
			idx, err := registry.LoadIndex(idxPath)
			if err != nil {
				emitToolFail("plugin.install", "GENERIC", "读 index.json 失败: "+err.Error(), start)
				return nil
			}
			idx.Plugins[p.Kind+":"+p.Driver] = registry.IndexEntry{
				Kind:        m.Kind,
				Driver:      m.Driver,
				Binary:      binName,
				Version:     m.Version,
				SDKVersion:  m.SDKVersion,
				SHA256:      sum,
				InstalledAt: nowUTCStr(),
			}
			if err := registry.SaveIndex(idxPath, idx); err != nil {
				emitToolFail("plugin.install", "GENERIC", "写 index.json 失败: "+err.Error(), start)
				return nil
			}

			envelope.Emit(envelope.OK("plugin.install", "", "", map[string]any{
				"plugin":      p.Kind + ":" + p.Driver,
				"binary":      dstBin,
				"version":     m.Version,
				"sdk_version": m.SDKVersion,
				"sha256":      sum,
				"index":       idxPath,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}
	pluginToolFlags(c, &dir)
	return c
}

// newPluginUninstallCmd: `loom plugin uninstall <plugin>`（04 §7）。
//
// 从插件目录与 index.json 移除。
func newPluginUninstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall <kind:driver|kind-driver>",
		Short: "卸载插件（移除二进制与 index 登记）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			env := loadEnv(cmd)
			kind, driver, perr := parseRef(args[0])
			if perr != nil {
				emitToolFail("plugin.uninstall", "BAD_ARGUMENT", perr.Error(), start)
				return nil
			}

			binName := registry.BinaryName(kind, driver)
			removed := []string{}

			// 移除二进制
			binPath := filepath.Join(env.pluginDir, binName)
			if _, err := os.Stat(binPath); err == nil {
				if rerr := os.Remove(binPath); rerr != nil {
					emitToolFail("plugin.uninstall", "GENERIC", rerr.Error(), start)
					return nil
				}
				removed = append(removed, binPath)
			}

			// 移除 index 登记
			idxPath := filepath.Join(env.home, "index.json")
			idx, err := registry.LoadIndex(idxPath)
			if err == nil {
				if _, ok := idx.Plugins[kind+":"+driver]; ok {
					delete(idx.Plugins, kind+":"+driver)
					_ = registry.SaveIndex(idxPath, idx)
					removed = append(removed, idxPath)
				}
			}

			envelope.Emit(envelope.OK("plugin.uninstall", "", "", map[string]any{
				"plugin":  kind + ":" + driver,
				"removed": removed,
			}, time.Since(start).Milliseconds()))
			return nil
		},
	}
}

// reconcileManifest 对账 plugin.yaml（作者写的构建期声明）与二进制内 manifest
// （运行期唯一事实源）。
//
// 为什么要有这一步：plugin.yaml 是**构建**需要的（二进制文件名由 kind/driver 决定），
// manifest 是**运行**需要的（命令树、schema、对账都读它）。两者描述同一个插件的身份，
// 一旦作者改了 main.go 里的能力却忘了 plugin.yaml（或反过来），宿主装进去之后
// index.json、命令树、作者手里的 yaml 会各说一套，且没有任何地方会报错——这正是
// "同一事实两处表达"的典型形态。DRY 的处置不是删掉一份（构建需要 yaml，运行需要
// manifest，两份都有存在理由），而是在它们必须一致的那一刻（安装）对账。
//
// 比较项固定为四项身份事实 + 能力集合：kind/driver（二进制命名与路由）、version
// （index 登记）、sdkVersion（握手）、capabilities（命令树）。description/binary/apiVersion
// 是构建期元数据，manifest 里没有对应字段，不参与对账。
func reconcileManifest(p *pluginYAML, m *registry.Manifest) error {
	if p.Kind != m.Kind || p.Driver != m.Driver {
		return fmt.Errorf("kind/driver: plugin.yaml=%s:%s manifest=%s:%s",
			p.Kind, p.Driver, m.Kind, m.Driver)
	}
	if p.Version != m.Version {
		return fmt.Errorf("version: plugin.yaml=%q manifest=%q", p.Version, m.Version)
	}
	if p.SDKVersion != m.SDKVersion {
		return fmt.Errorf("sdkVersion: plugin.yaml=%q manifest=%q", p.SDKVersion, m.SDKVersion)
	}
	if diff := capsDiff(p.Capabilities, m.Capabilities); diff != "" {
		return fmt.Errorf("capabilities: %s", diff)
	}
	return nil
}

// capsDiff 返回两处能力声明的不对称差集（顺序无关；空串表示完全一致）。
// 用差集而不是"相等/不相等"，是因为作者最需要知道的是"哪一边多了哪个能力"。
func capsDiff(a, b []string) string {
	seenA, seenB := map[string]bool{}, map[string]bool{}
	for _, c := range a {
		seenA[c] = true
	}
	for _, c := range b {
		seenB[c] = true
	}
	var onlyYAML, onlyManifest []string
	for c := range seenA {
		if !seenB[c] {
			onlyYAML = append(onlyYAML, c)
		}
	}
	for c := range seenB {
		if !seenA[c] {
			onlyManifest = append(onlyManifest, c)
		}
	}
	sort.Strings(onlyYAML)
	sort.Strings(onlyManifest)
	parts := []string{}
	if len(onlyYAML) > 0 {
		parts = append(parts, "仅在 plugin.yaml "+strings.Join(onlyYAML, ","))
	}
	if len(onlyManifest) > 0 {
		parts = append(parts, "仅在 manifest "+strings.Join(onlyManifest, ","))
	}
	return strings.Join(parts, "; ")
}

// copyFile 复制文件并设权限。
func copyFile(src, dst string, mode os.FileMode) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, mode)
}

// nowUTCStr 返回 RFC3339 UTC 时间戳（与 registry 内部一致）。
func nowUTCStr() string { return time.Now().UTC().Format(time.RFC3339) }
