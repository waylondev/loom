// Package pathroot 把文件类能力的路径约束到 instance 声明的 root 内。
//
// 这是 instance 的**边界描述**（root 是配置字段），不是规则引擎：
// 它只回答"这个路径是否在这个实例的 root 里"，不回答"允不允许写"。
// 写权限由目标系统自身的权限模型决定（SFTP 服务端 chroot/jail 是物理防线）。
package pathroot

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/waylondev/loom/sdk/types"
)

// Within 归一化目标路径并校验其落在 root 内，返回归一化后的路径。
//
// 归一化链：分隔符统一为 `/` → Clean（消解 `.`/`..`）→ 相对路径 join(root)
// → 前缀判定 → 本地可解析时再做一次 EvalSymlinks 复核。
//
// 关键点：root 既可能是本地目录（`D:/data`），也可能是远端目录（SFTP 的
// `/srv/uploads`）。因此归一化必须与平台无关——用 slash 语义而非 filepath
// 语义（Windows 上 filepath.Abs("/srv/uploads") 会拼成盘符路径，把远端 root
// 判错）。Windows 盘符形式的本地路径单独识别为绝对路径。
//
// 越界 → PATH_VIOLATION(3)；root/path 缺失或格式非法 → BAD_ARGUMENT(2)。
//
// 已知边界：远端符号链接由服务端在 open 时解析，宿主本地复核对其无效——
// 本校验只保证语法层不越界，远端安全依赖服务端 jail。
func Within(root, p string) (string, error) {
	if root == "" {
		return "", types.E(types.ErrBadArgument, "instance 未配置 root（file 能力要求 root）")
	}
	if strings.TrimSpace(p) == "" {
		return "", types.E(types.ErrBadArgument, "path 不能为空")
	}

	rootNorm := normalizeSlash(root)
	target := normalizeSlash(p)
	if !isAbs(target) {
		target = path.Join(rootNorm, target)
	}
	target = path.Clean(target)

	// 本地存在时解析符号链接复核（远端路径在本机不存在 → 跳过，保持语法层结论）
	if resolved, err := filepath.EvalSymlinks(filepath.FromSlash(target)); err == nil {
		rt := normalizeSlash(resolved)
		if !hasPrefixPath(rootNorm, rt) {
			return "", types.E(types.ErrPathViolation,
				"path 经符号链接越界（root="+rootNorm+" resolved="+rt+"）")
		}
		target = rt
	}

	if !hasPrefixPath(rootNorm, target) {
		return "", types.E(types.ErrPathViolation,
			"path 越界（root="+rootNorm+" target="+target+"）")
	}
	return target, nil
}

// normalizeSlash 统一分隔符并 Clean（保留尾部无分隔）。
func normalizeSlash(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if p == "" {
		return "/"
	}
	return path.Clean(p)
}

// isAbs 判定路径是否是绝对路径：`/x`（POSIX/远端）或 Windows 盘符 `C:/x`。
func isAbs(p string) bool {
	if strings.HasPrefix(p, "/") {
		return true
	}
	if len(p) >= 2 && p[1] == ':' && isLetter(p[0]) {
		return true
	}
	return false
}

// isLetter 判断 ASCII 字母（盘符）。
func isLetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// hasPrefixPath 段边界感知的前缀判定（`/a/bc` 不算 `/a/b` 的子路径）。
func hasPrefixPath(root, p string) bool {
	r := strings.ToLower(root)
	q := strings.ToLower(p)
	if q == r {
		return true
	}
	if !strings.HasPrefix(q, r) {
		return false
	}
	if strings.HasSuffix(r, "/") {
		return true
	}
	return q[len(r)] == '/'
}
