package cli

import (
	"context"
	"time"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/config"
	"github.com/waylondev/loom/sdk/types"
)

// 本文件是命令面的**协议级辅助函数**（不绑定任何具体能力）。
//
// ADR-041（元驱动）：能力命令（loom db query 等）已由 dynamic.go 从 manifest
// 动态生成，本文件不再硬编码 newDBCmd/runDBQuery 等。这里只保留被 session、
// dynamic、echo 等共用的「协议级」小工具：实例查找、超时解析、能力名成员判断、
// 实例路由键构造。

// findInstance 按 ID 查找实例。
func findInstance(cfg *config.File, id string) *config.Instance {
	for i := range cfg.Instances {
		if cfg.Instances[i].ID == id {
			return &cfg.Instances[i]
		}
	}
	return nil
}

// mustTimeout 解析 --timeout（缺省 30s）。
//
// 不做错误兜底（ADR-074）：非法值/越界值必须回到调用方，由 session 以
// BAD_ARGUMENT 报出。此前的 `err != nil → 30s` 与 `>300s → 300s` 都是
// 静默改写调用方输入，agent 无从得知自己的 timeout 没生效。
func mustTimeout(cmd *cobra.Command) (time.Duration, error) {
	v, _ := cmd.Flags().GetString("timeout")
	return parseTimeout(v)
}

// hasCap 判断能力名是否在插件声明列表里（线性扫描，能力数少）。
func hasCap(caps []string, capability string) bool {
	for _, c := range caps {
		if c == capability {
			return true
		}
	}
	return false
}

// instReq 构造公共请求头（instance 路由键 + 宿主 deadline）。
func (s *session) instReq(ctx context.Context) types.InstanceRequest {
	return types.InstanceRequest{
		InstanceID:       s.instance,
		DeadlineUnixNano: deadline(ctx),
	}
}
