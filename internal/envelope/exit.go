package envelope

// 退出码（08 §4 / 03 §3.1 权威；与 error.code → exit_code 映射）。
// Agent 按 exit_code 分支；exit_code 恒出现在所有信封。

const (
	// ExitOK 成功。
	ExitOK = 0

	// ExitGeneric 通用/策略无效/取消（含 CANCELLED 默认，08 §4）。
	ExitGeneric = 1

	// ExitBadArgs 参数错误。
	ExitBadArgs = 2

	// ExitGuardDenied 守卫拒绝：只读违规或路径越界（READONLY_VIOLATION / PATH_VIOLATION）。
	ExitGuardDenied = 3

	// ExitPluginUnavailable 插件不可用/版本不匹配/写能力未装配/凭据不可用/插件崩溃。
	ExitPluginUnavailable = 4

	// ExitConnectFailed 连接失败（CONNECT_FAILED）。
	ExitConnectFailed = 5

	// ExitTimeout 命令超时（TIMEOUT）。
	ExitTimeout = 6
)

// CodeForExit 给定 error.code 返回进程退出码（08 §4 映射表）。
func CodeForExit(code string) int {
	switch code {
	case "", "OK":
		return ExitOK
	case "GENERIC", "POLICY_INVALID", "CANCELLED":
		return ExitGeneric
	case "BAD_ARGUMENT", "UNKNOWN_INSTANCE":
		// 03 §3.1：实例未配置同属"参数/用法错误"（exit 2），
		// 不是 GENERIC(1)——agent 需要区分"我传错了"与"环境坏了"。
		return ExitBadArgs
	case "READONLY_VIOLATION", "PATH_VIOLATION":
		return ExitGuardDenied
	case "PLUGIN_UNAVAILABLE", "SDK_VERSION_MISMATCH", "SERVICE_NOT_AVAILABLE",
		"CREDENTIAL_NOT_FOUND", "CREDENTIAL_VERSION_MISMATCH", "PLUGIN_CRASHED":
		return ExitPluginUnavailable
	case "CONNECT_FAILED":
		return ExitConnectFailed
	case "TIMEOUT":
		return ExitTimeout
	default:
		return ExitGeneric
	}
}

// ExitForError 是 CodeForExit 的错误版便捷入口。
func ExitForError(code string) int { return CodeForExit(code) }
