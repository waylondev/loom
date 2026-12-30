// Package credentials 解析实例命名凭据（05 §3 权威）。
//
// 语法（05 §3.1）：
//   - env:<VAR>       从宿主环境变量读取（值**不**进入插件进程；只在宿主组装配置）
//   - file:<path>     从文件读取（要求 0600；$HOME / ${XDG_RUNTIME_DIR} 可展开）
//   - keyring:<name>  系统凭据环（`zalando/go-keyring`，AGENTS.md §6.2：用成熟库）
//
// fail-closed：解析失败 → CREDENTIAL_NOT_FOUND（退出码 4）；**任何源都不得自动降级**（ADR-003）。
package credentials

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/zalando/go-keyring"
)

// keyringService 是系统凭据环中的服务名（`keyring:<name>` 的 name 作为账号）。
const keyringService = "loom"

// 凭据环读写走两个可替换的函数变量：CI 的 Linux runner 上没有 D-Bus / Secret Service，
// keyring.Set 会直接失败，而"写进去再读回来"是这条命令的核心语义——不注入就没法验
// （真机上的可用性由 09 §8.109 的手工记录覆盖，不在 CI 里假装验过）。
var (
	keyringGet = keyring.Get
	keyringSet = keyring.Set
)

// Source 是一个命名凭据的源字符串（如 "env:PROD_PG_DSN"）。
type Source struct {
	Raw  string
	Kind string // env | file | keyring
	Ref  string // 变量名 / 文件路径 / keyring 名
}

// Parse 解析凭据源字符串。
func Parse(raw string) (Source, error) {
	if raw == "" {
		return Source{}, errors.New("empty credential source")
	}
	idx := strings.Index(raw, ":")
	if idx <= 0 {
		return Source{}, fmt.Errorf("invalid credential source %q (want env:/file:/keyring:)", raw)
	}
	kind, ref := raw[:idx], raw[idx+1:]
	if ref == "" {
		return Source{}, fmt.Errorf("credential source %q: empty ref", raw)
	}
	switch kind {
	case "env", "file", "keyring":
	default:
		return Source{}, fmt.Errorf("credential source %q: unknown kind %q", raw, kind)
	}
	return Source{Raw: raw, Kind: kind, Ref: ref}, nil
}

// Resolve 读取凭据值。
// env:  从宿主环境变量取值（缺 → CREDENTIAL_NOT_FOUND）。
// file: 读文件并校验权限（非 0600 → 拒绝；ADR-003 fail-closed）。
// keyring: 经系统凭据环读取（`zalando/go-keyring`，服务名 loom）；
// 取不到 → 显式报错，**绝不**降级到 env/file（ADR-003）。
func Resolve(src Source) (string, error) {
	switch src.Kind {
	case "env":
		v, ok := os.LookupEnv(src.Ref)
		if !ok {
			return "", fmt.Errorf("credential env:%s not set", src.Ref)
		}
		return v, nil

	case "file":
		p := expandPath(src.Ref)
		return readSecretFile(p)

	case "keyring":
		v, err := keyringGet(keyringService, src.Ref)
		if err != nil {
			if errors.Is(err, keyring.ErrNotFound) {
				return "", fmt.Errorf("credential keyring:%s not found in system keyring (service %s)",
					src.Ref, keyringService)
			}
			return "", fmt.Errorf("credential keyring:%s: %w", src.Ref, err)
		}
		if v == "" {
			return "", fmt.Errorf("credential keyring:%s is empty", src.Ref)
		}
		return v, nil
	}
	return "", fmt.Errorf("credential source %q: unknown kind", src.Raw)
}

// expandPath 展开 $HOME 与 ${XDG_RUNTIME_DIR}（05 §3.1 file: 语义）。
func expandPath(p string) string {
	p = os.ExpandEnv(p)
	// 单变量展开后仍含 ~ 的显式处理（Windows 不常见，但保留）
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(h, p[2:])
		}
	}
	return p
}

// readSecretFile 读取凭据文件并校验权限（05 §3.1）。
// 非 Windows：要求 0600（owner rw）；Windows：warning 已由 05 §3.1 说明（无 POSIX 权限语义）。
func readSecretFile(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("credential file %s: %w", path, err)
	}
	if st.IsDir() {
		return "", fmt.Errorf("credential file %s is a directory", path)
	}
	if runtime.GOOS != "windows" {
		if perm := st.Mode().Perm(); perm != 0o600 {
			return "", fmt.Errorf("credential file %s must be 0600 (got %o)", path, perm)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read credential file %s: %w", path, err)
	}
	// 去掉尾随换行（凭据文件常见单行值）
	v := strings.TrimRight(string(b), "\r\n")
	if v == "" {
		return "", fmt.Errorf("credential file %s is empty", path)
	}
	return v, nil
}

// ResolveAll 解析实例的凭据 map（name -> 值）。
// 任一失败 → 整体失败（fail-closed：实例缺任一凭据不可用）。
func ResolveAll(m map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for name, raw := range m {
		src, err := Parse(raw)
		if err != nil {
			return nil, err
		}
		v, err := Resolve(src)
		if err != nil {
			return nil, fmt.Errorf("credential %s: %w", name, err)
		}
		out[name] = v
	}
	return out, nil
}

// Write 把凭据值写入**可写**的源（file / keyring）。env: 不可写。
//
// 为什么需要写：`credentials:` 的三种源此前只有**读**（Resolve）。于是"登录一次、之后所有调用复用"
// 这件事在 loom 侧只完成了一半——值得用户自己塞进钥匙串或文件。这条路径把"塞"也接过来，
// 且**从标准输入读**（不经命令行参数，避免进 shell history 与进程列表）。
//
// fail-closed（与读取同一口径）：
//   - env: 明确报错——它由运行环境提供，写它等于改别人的环境，不是本命令的职责；
//   - 值是空串或含换行 → 报错（单行 secret 是唯一被支持的形态；多行会让文件/钥匙串语义含糊）；
//   - file: 目标若是符号链接 → 拒绝（与审计文件同一条防线，防止写到 link 指向的别处）；
//     父目录不存在时按 0700 建（默认落在 home 下的 loom 目录里），写入走临时文件 + rename，
//     落盘权限恒 0600（不受 umask 影响）。
func Write(src Source, value string) error {
	if value == "" {
		return fmt.Errorf("credential value is empty")
	}
	if strings.ContainsAny(value, "\r\n") {
		return fmt.Errorf("credential value must be a single line (got %d bytes with a newline)", len(value))
	}
	switch src.Kind {
	case "env":
		return fmt.Errorf("credential source %q: env: 由运行环境提供，不能用它写入（改环境变量或换 file:/keyring:）", src.Raw)
	case "file":
		return writeSecretFile(expandPath(src.Ref), value)
	case "keyring":
		if err := keyringSet(keyringService, src.Ref, value); err != nil {
			return fmt.Errorf("credential keyring:%s: write failed: %w（无桌面会话/无 Secret Service 时请改用 file:）", src.Ref, err)
		}
		return nil
	}
	return fmt.Errorf("credential source %q: unknown kind", src.Raw)
}

// writeSecretFile 原子写一个 0600 的凭据文件（拒绝符号链接目标）。
func writeSecretFile(path, value string) error {
	if st, err := os.Lstat(path); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("credential file %s is a symlink；拒绝写入（目标可能在你以为之外）", path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("credential file %s: %w", path, err)
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("credential file %s: create dir: %w", path, err)
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".loom-cred-*")
	if err != nil {
		return fmt.Errorf("credential file %s: temp: %w", path, err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // rename 成功后这里删不到东西；失败路径不会留残骸
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("credential file %s: chmod: %w", path, err)
	}
	if _, err := tmp.WriteString(value); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("credential file %s: write: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("credential file %s: close: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("credential file %s: rename: %w", path, err)
	}
	return nil
}
