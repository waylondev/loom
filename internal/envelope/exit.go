package envelope

// 退出码（error.code → exit_code 映射）。Agent 按 exit_code 分支；
// exit_code 恒出现在所有信封，且与进程退出码一致。

const (
	// ExitOK 成功。
	ExitOK = 0

	// ExitGeneric 通用错误/取消。
	ExitGeneric = 1

	// ExitBadArgs 参数错误或实例未配置。
	ExitBadArgs = 2

	// ExitPathDenied 路径越界（PATH_VIOLATION）：目标路径不在 instance root 内。
	ExitPathDenied = 3

	// ExitPluginUnavailable 插件不可用/版本不匹配/能力未声明/凭据不可用/插件崩溃。
	ExitPluginUnavailable = 4

	// ExitConnectFailed 连接失败（CONNECT_FAILED）。
	ExitConnectFailed = 5

	// ExitTimeout 命令超时（TIMEOUT）。
	ExitTimeout = 6

	// ExitAuthorizationDenied 目标系统拒绝该身份的权限（AUTHORIZATION_FAILED，ADR-066）。
	//
	// 单独一个码的理由：这是唯一一类"重试永远不会好、换身份就会好"的失败。
	// 混在 CONNECT_FAILED(5) 里会让 agent 反复重连，混在 GENERIC(1) 里则无从区分。
	ExitAuthorizationDenied = 7
)

// CodeForExit 给定 error.code 返回进程退出码。
func CodeForExit(code string) int {
	switch code {
	case "", "OK":
		return ExitOK
	case "GENERIC", "CANCELLED":
		return ExitGeneric
	case "BAD_ARGUMENT", "UNKNOWN_INSTANCE", "CONFIG_INVALID":
		// 实例未配置同属"参数/用法错误"（exit 2），不是 GENERIC(1)——
		// agent 需要区分"我传错了"与"环境坏了"。
		// CONFIG_INVALID 是配置文件不可解析（09 §7 #13）：仍属"环境输入"一层，
		// 但 code 与 BAD_ARGUMENT 分开，别让"配置坏了"伪装成"命令不存在"。
		return ExitBadArgs
	case "PATH_VIOLATION":
		return ExitPathDenied
	case "PLUGIN_UNAVAILABLE", "SDK_VERSION_MISMATCH", "SERVICE_NOT_AVAILABLE",
		"CREDENTIAL_NOT_FOUND", "CREDENTIAL_VERSION_MISMATCH", "PLUGIN_CRASHED",
		"MANIFEST_MISMATCH":
		return ExitPluginUnavailable
	case "CONNECT_FAILED":
		return ExitConnectFailed
	case "TIMEOUT":
		return ExitTimeout
	case "AUTHORIZATION_FAILED":
		return ExitAuthorizationDenied
	default:
		return ExitGeneric
	}
}

// ExitForError 是 CodeForExit 的错误版便捷入口。
func ExitForError(code string) int { return CodeForExit(code) }
