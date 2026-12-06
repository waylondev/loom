// mongofail 用服务端 failpoint 造"可控地慢"，只服务验收脚本的超时那一格（09 §8.56）。
//
// 为什么不塞进插件能力：failpoint 是**管理命令**（`configureFailPoint`，要 cluster 权限），
// 不是这个插件对外承诺的 db.* 能力；把它做成能力等于把"测试后门"写进产品面。
// 也不在脚本里手搓 wire 协议（AGENTS §4 Library-First）——用官方驱动跑一条 adminCommand。
//
// 放在插件 module 里（而不是独立 module）：驱动依赖已经在 `plugins/db-mongo/go.mod` 里，
// 这里再开一个 module 只会让同一份依赖出现两次。
//
// 用法：
//
//	mongofail -uri <admin dsn> -command find -block-ms 8000 -times 1   # 开
//	mongofail -uri <admin dsn> -off                                   # 关
//
// 服务端必须带 `--setParameter enableTestCommands=1`，否则 configureFailPoint 会被拒
// （这就是脚本里"开不起来就 SKIP 并写原因"的来源，不冒充 PASS）。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func main() {
	uri := flag.String("uri", "", "管理账号的 DSN（需要 cluster 权限）")
	cmd := flag.String("command", "find", "要拖慢的命令名")
	blockMS := flag.Int64("block-ms", 8000, "阻塞毫秒数")
	times := flag.Int64("times", 1, "生效次数（1 = 命中一次后自动关掉）")
	off := flag.Bool("off", false, "关闭 failpoint")
	flag.Parse()

	if *uri == "" {
		fmt.Fprintln(os.Stderr, "需要 -uri")
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client, err := mongo.Connect(options.Client().ApplyURI(*uri))
	if err != nil {
		fmt.Fprintf(os.Stderr, "connect: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = client.Disconnect(ctx) }()

	var spec bson.D
	if *off {
		spec = bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}
	} else {
		spec = bson.D{
			{Key: "configureFailPoint", Value: "failCommand"},
			{Key: "mode", Value: bson.D{{Key: "times", Value: *times}}},
			{Key: "data", Value: bson.D{
				{Key: "failCommands", Value: bson.A{*cmd}},
				{Key: "blockConnection", Value: true},
				{Key: "blockTimeMS", Value: *blockMS},
			}},
		}
	}

	var reply bson.M
	if err := client.Database("admin").RunCommand(ctx, spec).Decode(&reply); err != nil {
		// 原文交给调用方（脚本据此判 SKIP 还是 FAIL），不在这里加工
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	fmt.Fprintln(os.Stderr, "failpoint ok")
}
