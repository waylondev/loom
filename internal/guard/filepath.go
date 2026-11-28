package guard

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/loom-cli/loom-sdk/types"
)

// PathWithinRoot 校验 file 能力的目标路径是否落在 instance root 内（05 §1.7）。
//
// 归一化链（宿主侧，**语法层**）：
//
//	分隔符统一为 `/` → Clean（消解 `.`/`..`）→ 相对路径 join(root)
//	→ 前缀判定（root 内？）→ 本地可解析时再做一次 EvalSymlinks 复核
//
// 关键点：root 既可能是**本地目录**（`D:/data`），也可能是**远端目录**
// （SFTP 的 `/srv/uploads`）。因此归一化必须与平台无关——用 slash 语义而非
// filepath 语义（Windows 上 filepath.Abs("/srv/uploads") 会拼成盘符路径，把
// 远端 root 判错）。Windows 盘符形式的本地路径单独识别为"绝对路径"。
//
// 返回**归一化后的路径**（策略 paths 匹配必须用它，05 §2.4）；
// 越界 → PATH_VIOLATION(3)；参数缺失/格式非法 → BAD_ARGUMENT(2)（08 §4）。
//
// 已知边界（M11，05 §1.7）：远端符号链接由服务端在 open 时解析，宿主本地
// 复核对其无效——本校验只保证**语法层**不越界，远端安全依赖服务端 chroot/jail。
func PathWithinRoot(root, p string) (string, error) {
	if root == "" {
		// root 是 instance 必填字段（04 §4.3）；缺失时无法判定边界 → 拒绝。
		return "", types.E(types.ErrBadArgument, "guard: instance 未配置 root（file 能力要求 root，05 §1.7）")
	}
	if strings.TrimSpace(p) == "" {
		// 路径为空是参数错误，不是越界（08 §4）
		return "", types.E(types.ErrBadArgument, "guard: path 不能为空")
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
				"guard: path 经符号链接越界（root="+rootNorm+" resolved="+rt+"，05 §1.7）")
		}
		target = rt
	}

	if !hasPrefixPath(rootNorm, target) {
		return "", types.E(types.ErrPathViolation,
			"guard: path 越界（root="+rootNorm+" target="+target+"，05 §1.7）")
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

// PolicyPath 返回 root 内的**相对路径**（以 `/` 开头），供策略 paths 匹配（05 §2.4）。
func PolicyPath(root, normalized string) string {
	rootNorm := normalizeSlash(root)
	p := normalizeSlash(normalized)
	if p == rootNorm {
		return "/"
	}
	if hasPrefixPath(rootNorm, p) {
		rel := strings.TrimPrefix(p, rootNorm)
		rel = strings.TrimPrefix(rel, "/")
		return "/" + rel
	}
	return p
}

// CleanRemotePath 归一化**远端**路径（SFTP）：不触碰本地文件系统，
// 只做 `..`/`.` 消解与绝对化（05 §1.7：远端路径安全依赖服务端 jail）。
func CleanRemotePath(root, p string) string {
	rootClean := path.Clean("/" + strings.ReplaceAll(root, "\\", "/"))
	t := strings.ReplaceAll(p, "\\", "/")
	if !strings.HasPrefix(t, "/") {
		t = path.Join(rootClean, t)
	}
	return path.Clean(t)
}
