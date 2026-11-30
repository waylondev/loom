// Command loom 是宿主 CLI 入口（00 愿景 / 02 架构权威）。
// 每命令在 stdout 发一封 JSON 信封；人类可读输出走 stderr。
package main

import (
	"os"

	"github.com/waylondev/loom/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:]))
}
