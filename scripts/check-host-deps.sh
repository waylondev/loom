#!/usr/bin/env bash
# 宿主"薄"的唯一门禁：依赖方向（ADR-085）。
#
# 判据不是字节数，而是**宿主直接依赖里有没有业务驱动**：
#"薄宿主"的实质是"能力全部长在插件里"，不是"二进制小"。
#
# 白名单只放四类东西：
#   - CLI：spf13/cobra
#   - 配置：gopkg.in/yaml.v3
#   - 凭据：zalando/go-keyring
#   - 插件传输：hashicorp/go-plugin（ADR-085；只开 netrpc）
# 外加宿主自身模块与 SDK。
# 任何数据库 / 缓存 / 消息 / 文件传输驱动出现在宿主 go.mod → 失败。
set -euo pipefail
cd "$(dirname "$0")/.."

ALLOW=(
  "github.com/waylondev/loom"
  "github.com/waylondev/loom/sdk"
  "github.com/spf13/cobra"
  "github.com/spf13/pflag"      # cobra 的 flag 解析底层，internal/cli/root.go 直接用它（非业务驱动）
  "gopkg.in/yaml.v3"
  "github.com/zalando/go-keyring"
  "github.com/hashicorp/go-plugin"
  "github.com/hashicorp/go-hclog" # go-plugin 的日志接口（同一传输层，随库一并引入）
  "golang.org/x/sys"             # audit 的跨平台文件锁（unix/windows），非业务驱动
)

# GOWORK=off：只在宿主模块范围内看直接依赖，不把插件 module 的依赖算进来。
deps=$(GOWORK=off go list -m -f '{{if not .Indirect}}{{.Path}}{{end}}' all)

bad=0
for d in $deps; do
  allowed=0
  for a in "${ALLOW[@]}"; do
    if [ "$d" = "$a" ]; then allowed=1; break; fi
  done
  if [ "$allowed" = "0" ]; then
    echo "宿主 go.mod 出现白名单外的直接依赖：$d" >&2
    echo "能力必须长在插件里（AGENTS.md §3/§7 依赖审查）。若确需新增，先写 ADR 说明理由。" >&2
    bad=1
  fi
done

if [ "$bad" = "1" ]; then
  exit 1
fi

echo "宿主直接依赖（薄宿主判据）："
for d in $deps; do echo "  - $d"; done
