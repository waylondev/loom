package types

import "testing"

func TestCountStatements(t *testing.T) {
	cases := []struct {
		sql  string
		want int
	}{
		{"select 1", 1},
		{"select 1;", 1},
		{"select 1; select 2", 2},
		{"select 1;;; select 2;", 2},
		{"select ';' as a", 1},
		{"select 'a;b' as a; select 2", 2},
		{"-- c;\nselect 1", 1},
		{"/* a; b */ select 1; select 2", 2},
		{"insert into t values(1);\nupdate t set a=2;\ndelete from t", 3},
		{"select \"x;y\" from t", 1},
		{"select 'it''s; here'; select 2", 2},
	}
	for _, c := range cases {
		if got := CountStatements(c.sql); got != c.want {
			t.Errorf("CountStatements(%q) = %d, want %d", c.sql, got, c.want)
		}
	}
}
