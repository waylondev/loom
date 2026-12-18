// server 是 testserver 的独立进程形态，给端到端验收脚本用（不依赖 Go 测试框架）。
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/waylondev/loom/plugins/grpc/testserver"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:0", "监听地址")
	flag.Parse()

	srv, err := testserver.StartOn(*addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "server: "+err.Error())
		os.Exit(1)
	}
	fmt.Println(srv.Addr) // 第一行给脚本抓端口
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	srv.Close()
}
