package cli

import (
	"strings"
	"testing"
	"time"
)

// ADR-114/115：--since 只接受"相对时长"与"RFC3339"两种写法，不猜自然语言；
// 非法值只有一条文案模板（值不对与值不合法都从同一句话读懂）。
func TestParseSince(t *testing.T) {
	now := time.Date(2026, 12, 13, 21, 0, 0, 0, time.Local)
	cases := []struct {
		in      string
		wantOff time.Duration
		wantErr bool
	}{
		{"2h", 2 * time.Hour, false},
		{"30m", 30 * time.Minute, false},
		{"0s", 0, true},
		{"-1h", 0, true},
		{"2H", 0, true},
		{"昨天", 0, true},
		{"2026-12-13T00:00:00Z", 0, false},
	}
	for _, c := range cases {
		got, err := parseSince(c.in, now)
		if c.wantErr {
			if err == nil {
				t.Fatalf("%q 应被拒", c.in)
			}
			if !strings.HasPrefix(err.Error(), "--since 需要一个正值：") {
				t.Fatalf("%q 的文案应走同一模板，得到 %q", c.in, err.Error())
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q 被误拒：%v", c.in, err)
		}
		if c.wantOff != 0 && !got.Equal(now.Add(-c.wantOff)) {
			t.Fatalf("%q 起算点错：%v", c.in, got)
		}
	}
}

// ADR-115：还没写过审计 = 空链 valid（不是"链断了"）；显式 `--since ""` 必须被拒。
func TestAuditVerifyEmptyHomeAndEmptySince(t *testing.T) {
	home := t.TempDir()

	out, code := runCLI("--home", home, "audit", "verify")
	if code != 0 {
		t.Fatalf("空 home 的 verify 应成功，exit=%d：%s", code, out)
	}
	if !strings.Contains(out, `"records":0`) || !strings.Contains(out, `"balanced":true`) {
		t.Fatalf("空 home 应报 0 条且配对平衡：%s", out)
	}

	out, code = runCLI("--home", home, "audit", "verify", "--since", "")
	if code != 2 || !strings.Contains(out, `"code":"BAD_ARGUMENT"`) {
		t.Fatalf("--since 传空串应 BAD_ARGUMENT/2，exit=%d：%s", code, out)
	}
}
