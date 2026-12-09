# loom 插件开发指南（第三方插件作者）

> 目标读者：给 loom 写一个新目标系统插件的人。从 `init` 到 `schema` 可见，一条命令链走完。
> 权威规范在 [04-plugin-sdk.md](04-plugin-sdk.md)；本文件是**动手向**的浓缩版，冲突时以 04 为准。

---

## 1. 五分钟跑通（Hello, Plugin）

```bash
# 1. 生成骨架（db 类，driver 名 mydb）
loom plugin init --kind db --driver mydb --dir ./mydb

# 2. 依赖：骨架里已经是真实模块版本（require .../sdk v0.3.0，即代理上可解析的 sdk/v0.3.0），
#    走你自己的 GOPROXY 直接 tidy 即可，无需 clone loom。
cd mydb
go mod tidy
#    只有两种情况才动它：
#    a) 要改 SDK 本体 / 完全离线 → 取消注释 replace 指到 /path/to/loom/sdk；
#    b) SDK 发布了新模块版本 → 只改 require 的版本号；manifest 的 sdk_version 是
#       **握手号**（types.SDKVersion=0.2.0），不随模块版本走——改它会让已装插件
#       全部 SDK_VERSION_MISMATCH(4)。

# 3. 构建（CGO_ENABLED=0，-ldflags "-s -w"）
cd ..
loom plugin build --dir ./mydb

# 4. 安装（校验 manifest → 复制二进制 → 登记 SHA-256 到 index.json）
loom plugin install --dir ./mydb

# 5. 立即可见
loom schema plugin db:mydb   # 能力与入参 schema 已经能被 agent 自省
```

四步之后，新插件的 `capabilities` 就出现在 `loom schema` 里，宿主**零改动**识别。

## 2. 骨架里有什么

`init` 生成 5 个文件：

| 文件 | 作用 | 你要改吗 |
|---|---|---|
| `plugin.yaml` | 作者侧工程文件（kind/driver/version/capabilities） | 改 capabilities/description |
| `go.mod` | module + require loom-sdk（模块版本 v0.3.0） | 加驱动依赖；只在离线/改 SDK 时动 replace |
| `main.go` | `validate` 子命令 + go-plugin `Serve` + **mock 实现** | **必改**：替换 mock 为真实驱动 |
| `main_test.go` | 用 `sdk/testing` 的 mock host 跑单测 | 补你的用例 |
| `plugin.example.yaml` | capabilities 的 config_schemas 完整写法参考 | 参考后删 |

骨架默认是 **mock 后端**（内存），只为打通链路。真正的工作是把 `impl` 里的 mock
逻辑换成官方/事实标准客户端（04 §10），并在 `Connect` 里用 `cfg.DSN` / `cfg.Params` 建连。

## 3. 实现接口（唯一的 `Handler`）

骨架里的 `impl` 已经实现了 `types.Handler` 接口。你只需要：

1. **替换 mock 连接**：`Connect` 里用 `cfg.DSN`（连接串）与 `cfg.Params`（开放键值表：
   `brokers`/`host`/`port`/`user`/`sslmode`… 全部来自 instance config 的平面化）建真实连接；
2. **替换 mock 方法体**：在 `Invoke` 的 `switch capability` 里把每个能力分派到真实驱动调用；
3. **声明能力**：在 `plugin.yaml`（及 `main.go` 的 manifest）里声明 `capabilities` +
   `config_schemas`（入参）+ `output_schemas`（出参）——能力签名完全自述，宿主据此生成命令树与 schema。

接口签名见 [04-plugin-sdk.md §4](04-plugin-sdk.md)；权威类型在 `sdk/types`。

写不出来的时候先看 `examples/sdk-plugin/`：那是一个**独立 module**（不在本仓库 module 里），只 require `loom-sdk v0.3.1`，118 行就新增了一个 kind `sys:env`，宿主 0 改动。它同时被 CI 单独编译，所以文档里的用法不会随代码漂移。

**三条必须守住的规矩**（违反会静默出错或破坏契约）：

- **错误文本原样**：`error.message` 用驱动的原始报错，不加前缀、不"友好化"（04 §9/§10）。
  类别用 `types.E(code, msg)` 表达（连接失败 `CONNECT_FAILED`，语句失败 `GENERIC`）。
- **`db.write` 的 `sql` 入参整串一次下发**：不切分、不改写、不自行包事务（04 §10）。
  `affected` 取真实变更行数（多语句为各句之和，不是最后一条）。
- **禁止写 stdout**：日志走 SDK logger（自动前缀到 stderr）；stdout 只能是被 SDK 保护的那一行握手（04 §5/§9）。

## 4. 测试：无 loom 跑单测

`main_test.go` 用 `github.com/waylondev/loom/sdk/testing` 的 **mock host**，
在**不启动真实 loom 宿主**的情况下，以宿主视角调用你的实现：

```go
import (
    loomtest "github.com/waylondev/loom/sdk/testing"
    "github.com/waylondev/loom/sdk/types"
)

func TestQuery(t *testing.T) {
    h := loomtest.New(map[string]any{"*": newImpl()})   // "*"=通配实例（ADR-012）
    ctx := context.Background()
    if err := h.Connect(ctx, "demo", types.ConnConfig{DSN: "test://local"}); err != nil {
        t.Fatal(err)
    }
    res, err := h.Invoke(ctx, "demo", "db.query", map[string]any{"sql": "SELECT 1"})
    // ... 断言 res（map[string]any）/ err
}
```

mock host 的分派与真实宿主一致：未实现的能力由插件自身的 `Invoke` default 分支返回
`SERVICE_NOT_AVAILABLE`——你可以在测试里断言自己的能力分派边界。

## 5. 发布与完整性

- `loom plugin install` 会校验运行期 manifest（`sdkVersion` 匹配、`capabilities` 合法），
  复制二进制到 `~/.loom/plugins/`，并把二进制的 **SHA-256** 登记到 `~/.loom/index.json`。
- 宿主每次 spawn 前校验：磁盘二进制与 index 里的 SHA-256 不符 → **拒绝拉起**
  （`PLUGIN_UNAVAILABLE`）。改二进制后要重新 `install`。
- 卸载：`loom plugin uninstall db:mydb`（移除二进制 + index 登记）。

## 6. 常见坑

- **go.sum 缺条目 / 模块拉不下来**：先在能联外网的环境 `go mod tidy`；完全离线时取消注释 replace 指向本机 `loom/sdk`（版本号保留即可）。CI 里有 `scripts/check-sdk-external.sh` 盯着这条路径，sdk 一旦 import `internal/` 外部就编不过。
- **capabilities 声明了但没实现**：SDK 不会拦（声明≠实现），但宿主调用未实现能力会得
  `SERVICE_NOT_AVAILABLE`。声明要如实。
- **manifest 的 capabilities 前缀**：必须是 `<kind>.<name>` 且前缀 = 你的 kind（`db` 插件只能声明 `db.*`），
  否则 `validate` 被宿主拒（04 §3.6）。
- **不要读 `~/.loom/` 配置**：插件拿不到也不该拿；一切参数走 `ConnConfig`（04 §9）。
