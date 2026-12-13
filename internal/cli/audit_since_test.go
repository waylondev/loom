package cli

import (
	"testing"
	"time"
)

// ADR-114：--since 只接受"相对时长"与"RFC3339"两种写法，不猜自然语言。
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
		{"昨天", 0, true},
		{"2026-12-13T00:00:00Z", 0, false},
	}
	for _, c := range cases {
		got, err := parseSince(c.in, now)
		if c.wantErr {
			if err == nil {
				t.Fatalf("%q 应被拒", c.in)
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
