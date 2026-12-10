package types

// CountStatements 数 SQL 里的语句条数。
//
// 用途：信封一次只承载有限几个结果集，驱动能给出几组因驱动而异——
// 当插件无法把"后续结果集"交给 Agent 时，必须如实说出"还有几条你没看到"
// （ADR-095）。这里只做"跳过注释与字符串、数顶层分号"，不做 SQL 语法分析，
// 因此不改变任何执行语义。
func CountStatements(sqlText string) int {
	n := 1
	pending := false // 刚遇到分号，等待"后续还有实义内容"来确认是一条新语句
	markContent := func() {
		if pending {
			n++
			pending = false
		}
	}
	for i := 0; i < len(sqlText); i++ {
		c := sqlText[i]
		switch {
		case c == '-' && i+1 < len(sqlText) && sqlText[i+1] == '-':
			for i < len(sqlText) && sqlText[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(sqlText) && sqlText[i+1] == '*':
			i += 2
			for i+1 < len(sqlText) && !(sqlText[i] == '*' && sqlText[i+1] == '/') {
				i++
			}
			i++
		case c == '\'':
			markContent()
			i++
			for i < len(sqlText) {
				if sqlText[i] == '\'' {
					if i+1 < len(sqlText) && sqlText[i+1] == '\'' {
						i += 2
						continue
					}
					break
				}
				i++
			}
		case c == '"':
			markContent()
			i++
			for i < len(sqlText) && sqlText[i] != '"' {
				i++
			}
		case c == ';':
			pending = true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
		default:
			markContent()
		}
	}
	return n
}
