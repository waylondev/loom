package runtime

import (
	"errors"
	"strings"
	"testing"

	"github.com/waylondev/loom/sdk/types"
)

// ADR-113：握手超时必须是 TIMEOUT(6)，不能穿"版本不匹配"的外衣（D-09/D-10 同类）。
func TestSdkVersionErrPassesTimeoutThrough(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want types.ErrorCode
	}{
		{"timeout", types.E(types.ErrTimeout, "rpc call SdkVersion cancelled (soft cancel honoured)"), types.ErrTimeout},
		{"cancelled", types.E(types.ErrCancelled, "rpc call SdkVersion cancelled"), types.ErrCancelled},
		{"other", errors.New("version mismatch"), types.ErrSdkVersionMismatch},
	}
	for _, c := range cases {
		got := sdkVersionErr("echo", c.err)
		pe := types.FromError(got)
		if pe == nil || pe.Code != c.want {
			t.Fatalf("%s: want code %s, got %v", c.name, c.want, got)
		}
		if c.want == types.ErrTimeout || c.want == types.ErrCancelled {
			// 原样透传：message 不能被打上 "sdk version handshake failed" 前缀
			if strings.Contains(pe.Message, "sdk version handshake failed") {
				t.Fatalf("%s: message 被改写: %q", c.name, pe.Message)
			}
		}
	}
}
