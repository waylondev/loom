package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// shellVarBeforeMultibyte 找 `$VAR` / `$VAR[...]` 之后紧跟非 ASCII 字节的位置。
//
// 为什么值得一条测试：mawk/bash 的变量名在部分平台（macOS 自带 bash 3.2、C locale）
// 会把字节 >= 0x80 当作变量名的一部分，于是 `echo "（$VERSION）"` 报
// `VERSION?: unbound variable`——在 Linux 上永远跑不出来，只在发布矩阵的 darwin 档炸。
// 修法只有一个：紧邻中文/全角字符时一律写 `${VAR}`。09 §8.23 是这次真实发作记录。
var shellVarBeforeMultibyte = regexp.MustCompile("\\$([A-Za-z_][A-Za-z0-9_]*)[\\x80-\\xff]")

func TestShellScriptsBraceVarsBeforeMultibyte(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "scripts", "*.sh"))
	if err != nil {
		t.Fatalf("扫描 scripts/*.sh 失败: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("没有找到 scripts/*.sh（路径约定变了？）")
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("读 %s: %v", f, err)
		}
		lines := strings.Split(string(b), "\n")
		for i, line := range lines {
			for _, m := range shellVarBeforeMultibyte.FindAllStringSubmatch(line, -1) {
				t.Errorf("%s:%d: $%s 紧跟非 ASCII 字符，必须写成 ${%s}（macOS bash 会把后面的字节当成变量名）\n\t%s",
					filepath.Base(f), i+1, m[1], m[1], strings.TrimSpace(line))
			}
		}
	}
}
