#!/usr/bin/env bash
# 外部模块 smoke：证明 loom-sdk 真的能被"不在本仓库、也没有 go.work"的项目依赖（ADR-056）。
#
# 为什么需要它：sdk 是独立 module 这件事，在仓库内靠 go.work + replace 是**看不出问题**的——
# 一旦 sdk 悄悄 import 了 internal/，或者 go.mod 里混进 replace，本仓全绿而外部直接编不过。
# 这个脚本把"外部作者"的视角固化成一条 CI 门禁。
#
# 用法：
#   bash scripts/check-sdk-external.sh local    # 用本仓 sdk 目录（离线可跑，CI 默认）
#   bash scripts/check-sdk-external.sh remote   # 走模块 tag sdk/vX.Y.Z（需要 tag 已推送）
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT=$(pwd)
MODE=${1:-local}
SDK_VERSION=$(sed -n 's/^.*SDKVersion = "\(.*\)".*/\1/p' sdk/types/protocol.go | head -1)
if [ -z "$SDK_VERSION" ]; then
  echo "无法从 sdk/types/protocol.go 读出 SDKVersion" >&2
  exit 1
fi

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/probe"
case "$MODE" in
  remote)
    TAG="sdk/v${SDK_VERSION}"
    if ! git rev-parse -q --verify "refs/tags/${TAG}" >/dev/null; then
      echo "跳过 remote 模式：本地没有 tag ${TAG}（先 git tag ${TAG} 并推送）" >&2
      exit 0
    fi
    ;;
  local) ;;
  *) echo "未知模式：$MODE（local|remote）" >&2; exit 2 ;;
esac

cat > "$TMP/probe/main.go" <<'GO'
// 外部作者视角的最小探针：只依赖公开的 sdk 包，不碰 internal。
package main

import (
	"fmt"
	"os"

	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
)

func main() {
	fmt.Fprintf(os.Stderr, "handshake=%s sdk=%s proto=%d\n",
		plugin.Handshake.MagicCookieKey, types.SDKVersion, types.ProtocolVersion)
}
GO

cd "$TMP/probe"
go mod init example.com/sdk-probe >/dev/null 2>&1
if [ "$MODE" = "local" ]; then
  go mod edit -require="github.com/waylondev/loom/sdk@v${SDK_VERSION}"
  go mod edit -replace="github.com/waylondev/loom/sdk=${ROOT}/sdk"
else
  # 先确认模块代理真的认识 sdk/vX.Y.Z 这个子模块 tag。
  # 本地有 tag 但没推送时，go get 会退化成"在主模块目录里找 sdk 包"，报误导性的
  # "does not contain package .../sdk"——所以这里显式判一次，未发布就跳过。
  if ! GOWORK=off go list -m "github.com/waylondev/loom/sdk@v${SDK_VERSION}" >/dev/null 2>&1; then
    echo "跳过 remote 模式：模块代理上还没有 github.com/waylondev/loom/sdk@v${SDK_VERSION}（tag ${TAG} 尚未推送）" >&2
    exit 0
  fi
  go get "github.com/waylondev/loom/sdk@v${SDK_VERSION}" >/dev/null
fi
GOWORK=off go mod tidy >/dev/null 2>&1 || GOWORK=off go mod tidy
GOWORK=off CGO_ENABLED=0 go build -o probe ./... 

# 判据一：外部模块能编译（上面 build 成功即通过）。
# 判据二：依赖闭包里不得出现内部包——sdk 一旦 import internal，外部就永远编不过。
if GOWORK=off go list -deps ./... | grep -q 'waylondev/loom/internal/'; then
  echo "FAIL: 外部模块的依赖闭包里出现了 loom/internal/*（sdk 必须只依赖 sdk 自己）" >&2
  GOWORK=off go list -deps ./... | grep 'waylondev/loom/internal/' >&2
  exit 1
fi

# 判据三：SDK 模块自身不得把 internal 当依赖（同一件事的另一侧）。
if (cd "$ROOT/sdk" && GOWORK=off go list -deps ./... | grep -q 'waylondev/loom/internal/'); then
  echo "FAIL: sdk 模块 import 了 internal/*" >&2
  exit 1
fi

./probe >/dev/null 2>&1
echo "OK: sdk 外部依赖 smoke 通过（mode=$MODE, sdk=v${SDK_VERSION}）"
