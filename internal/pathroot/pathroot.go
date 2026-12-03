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

	// 本机存在 root 时才做符号链接复核（远端 root 在本机不存在 → 保持语法层结论）。
	//
	// 复核必须覆盖"目标尚不存在"的写路径：`root/link/new.txt` 里 link 是指向外部的
	// 符号链接时，EvalSymlinks(整个目标) 必然失败（new.txt 不存在），旧实现因此跳过复核、
	// 放行了一个真实写入会落到 root 外的路径（§7 #18）。所以改为解析**最近的已存在祖先**
	// （`root/link`）再把剩余段拼回，符号链接在这一步被展开。
	if resolvedRoot, err := filepath.EvalSymlinks(filepath.FromSlash(rootNorm)); err == nil {
		rtRoot := normalizeSlash(resolvedRoot)
		if resolved, ok := resolveExisting(filepath.FromSlash(target)); ok {
			rt := normalizeSlash(resolved)
			if !hasPrefixPath(rtRoot, rt) {
				return "", types.E(types.ErrPathViolation,
					"path 经符号链接越界（root="+rootNorm+" resolved="+rt+"）")
			}
			// 复核通过后两侧都换成**真实形态**再做最终前缀判定：root 自身可能被
			// 解析成另一种写法（macOS `/var`→`/private/var`；Windows 8.3 短名
			// `RUNNER~1`→`runneradmin`），拿原 root 比真实 target 会误判越界。
			rootNorm, target = rtRoot, rt
		}
	} else if resolved, rerr := filepath.EvalSymlinks(filepath.FromSlash(target)); rerr == nil {
		// root 本机不存在但目标恰好可解析（少见）：保持原有的目标级复核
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

// resolveExisting 解析符号链接：目标不存在（写新文件）时解析最近的已存在祖先，
// 再把剩余段拼回。全部都不存在（如远端 root 的语法路径）→ ok=false。
func resolveExisting(p string) (string, bool) {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved, true
	}
	parent := filepath.Dir(p)
	if parent == p {
		return "", false
	}
	rp, ok := resolveExisting(parent)
	if !ok {
		return "", false
	}
	return filepath.Join(rp, filepath.Base(p)), true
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
