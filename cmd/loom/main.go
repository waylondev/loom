// Command loom 是宿主 CLI 入口（00 愿景 / 02 架构权威）。
// 每命令在 stdout 发一封 JSON 信封；人类可读输出走 stderr。
package main

import (
	"os"

	"github.com/waylondev/loom/internal/cli"
	"github.com/waylondev/loom/internal/runtime"
)

func main() {
	// 第一行装宿主 stderr 噪音过滤（ADR-127）：必须在任何并发起来之前替换 os.Stderr。
	runtime.InstallHostStderrFilter()
	code := cli.Run(os.Args[1:])
	// 退出前把管道里剩下的字节送完——人类摘要最后一行不能因为 os.Exit 而丢。
	runtime.FlushHostStderr()
	os.Exit(code)
}
