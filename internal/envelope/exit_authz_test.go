package envelope

import "testing"

// TestCodeForExitAuthorization 钉死 AUTHORIZATION_FAILED → 7（ADR-066）。
//
// 单独码存在的前提是"不能退化回 1/5"：一旦有人把它并回 GENERIC，
// agent 的"换身份"分支就会变成"重试"，这条测试就是防线。
func TestCodeForExitAuthorization(t *testing.T) {
	if got := CodeForExit("AUTHORIZATION_FAILED"); got != ExitAuthorizationDenied {
		t.Fatalf("AUTHORIZATION_FAILED → %d，期望 %d", got, ExitAuthorizationDenied)
	}
	if ExitAuthorizationDenied == ExitOK || ExitAuthorizationDenied == ExitGeneric ||
		ExitAuthorizationDenied == ExitConnectFailed || ExitAuthorizationDenied == ExitTimeout {
		t.Fatalf("退出码 7 与既有码冲突")
	}

	// 相邻语义不得串台：认证失败仍是 CONNECT_FAILED(5)，未知 code 仍是 1。
	if got := CodeForExit("CONNECT_FAILED"); got != ExitConnectFailed {
		t.Errorf("CONNECT_FAILED → %d，期望 %d", got, ExitConnectFailed)
	}
	if got := CodeForExit(""); got != ExitOK {
		t.Errorf("空 code → %d，期望 0", got)
	}
	if got := CodeForExit("NOT_A_CODE"); got != ExitGeneric {
		t.Errorf("未知 code → %d，期望 1", got)
	}
}
