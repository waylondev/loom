// Package guard 实现宿主守卫（05 §1 权威 + H2 锁定语义）。
//
// 职责（守卫在宿主内、插件外；凭据与策略永不落入插件）：
//   - SQL 语句切分 + 分类（select/insert/update/delete/merge/reject）；
//   - 读/写二元判定（H9：SELECT 家族 → 读；写词表 → 写；其余 ALWAYS reject）；
//   - Redis 命令白名单（05 §1.3 deny list：写/执行/管理命令拒绝）；
//   - guard.sqlParam 提取与 fail-closed（H2：缺失/未声明/非字符串 → 拒绝）。
package guard

import (
	"strings"
	"unicode"
)

// SplitSQL 把批 SQL 切成单语句（忽略字符串/注释内分号；空语句丢弃）。
// 支持 '...' 与 "..." 引号、$$...$$ / $tag$...$tag$ dollar-quote、-- 行注释、/* */ 块注释。
func SplitSQL(input string) []string {
	var stmts []string
	var cur strings.Builder
	i, n := 0, len(input)
	flush := func() {
		t := strings.TrimSpace(cur.String())
		if t != "" {
			stmts = append(stmts, t)
		}
		cur.Reset()
	}
	for i < n {
		c := input[i]
		switch {
		case c == '\'' || c == '"':
			start := i
			i = skipQuoted(input, i)
			cur.WriteString(input[start:i])
		case c == '$' && startsDollarQuote(input, i):
			start := i
			i = skipDollarQuote(input, i)
			cur.WriteString(input[start:i])
		case c == '-' && i+1 < n && input[i+1] == '-':
			for i < n && input[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && input[i+1] == '*':
			i += 2
			for i+1 < n && !(input[i] == '*' && input[i+1] == '/') {
				i++
			}
			i += 2
		case c == ';':
			flush()
			i++
		default:
			cur.WriteByte(c)
			i++
		}
	}
	flush()
	return stmts
}

// skipQuoted 跳过从 start 起的引号字符串（处理 ” 转义），返回闭引号后的下标。
func skipQuoted(s string, start int) int {
	q := s[start]
	i := start + 1
	for i < len(s) {
		if s[i] == q {
			if i+1 < len(s) && s[i+1] == q { // '' 转义（标准 SQL / PostgreSQL）
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return len(s)
}

// startsDollarQuote 判断位置是否以 $$ 或 $tag$ 开头（PostgreSQL dollar-quote）。
func startsDollarQuote(s string, i int) bool {
	if s[i] != '$' || i+1 >= len(s) {
		return false
	}
	if s[i+1] == '$' {
		return true
	}
	j := i + 1
	for j < len(s) && (isAlnum(s[j]) || s[j] == '_') {
		j++
	}
	return j < len(s) && s[j] == '$' && j > i+1
}

// skipDollarQuote 跳过从 start 起的 dollar-quote（含匹配闭合 tag），返回其后的下标。
func skipDollarQuote(s string, start int) int {
	// 提取开 tag（$$ 或 $tag$）
	j := start + 1
	for j < len(s) && s[j] != '$' {
		j++
	}
	if j >= len(s) {
		return len(s)
	}
	tag := s[start : j+1]
	// 在 tag 之后查找闭 tag
	idx := strings.Index(s[j+1:], tag)
	if idx < 0 {
		return len(s)
	}
	return j + 1 + idx + len(tag)
}

// isAlnum 判断字母或数字。
func isAlnum(c byte) bool {
	return unicode.IsLetter(rune(c)) || unicode.IsDigit(rune(c))
}
