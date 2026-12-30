# loom 总体架构（含 ADR 决策记录）

- 状态：正式（Ratified）。架构决策以本文件 ADR 为权威；实现细节以 [08-implementation.md](08-implementation.md) 为准。
- 覆盖需求：N2、N3、N5、N6、N7、N8、N13；F4、F5、F9。

---

## 1. 架构图

```
┌────────────────────────────────────────────────────────────────────┐
│  loom (host binary · 6.0MB · 纯 Go · CGO_ENABLED=0)                │
│                                                                    │
│  ┌────────────┐ ┌─────────────────┐ ┌───────────────────────────┐  │
│  │ CLI Router │ │ Envelope Writer │ │ Boundary (声明式，非规则引擎) │  │
│  │ (Cobra)    │ │ (stdout 唯一)    │ │ pathroot · 凭据可见性       │  │
│  └────────────┘ └─────────────────┘ └───────────────────────────┘  │
│  ┌──────────────────────────────────────────────────────────────┐ │
│  │ Config (instances·plugins·credentials)                        │ │
│  └──────────────────────────────────────────────────────────────┘ │
│  ┌──────────────────────────────────────────────────────────────┐ │
│  │ Plugin Registry (discovery·manifest 校验·版本协商)             │ │
│  └──────────────────────────────────────────────────────────────┘ │
│  ┌──────────────────────────────────────────────────────────────┐ │
│  │ go-plugin Client (net/rpc 子进程管理·崩溃退避·优雅关闭)         │ │
│  └──────────────────────────────────────────────────────────────┘ │
└───────┬───────────────────────────────────────────┬───────────────┘
        │ net/rpc (localhost)                       │ net/rpc
   ┌────▼────────┐   ┌─────────────┐          ┌─────▼──────┐
   │ db-postgres │   │ mq-kafka    │   ...    │ file-sftp  │  子进程插件
   │ (pgx 纯 Go) │   │ kafka-go    │          │ pkg/sftp   │  (协议库唯一归宿)
   └─────────────┘   └─────────────┘          └────────────┘
```

## 2. 职责边界（不可越界）

### 2.1 四层，每层只拥有一类知识

| 层 | 唯一职责 | 明确禁止 |
|---|---|---|
| **宿主 loom** | agent 契约（信封 / 退出码 / schema）、参数与路径形状、凭据引用解析、插件生命周期 | 任何**目标系统知识**（SQL 方言、协议帧、SASL 机制、驱动 API）；任何授权判定 |
| **插件** | 目标系统语义 → loom 能力语义的**翻译**（建连、原样下发、结果映射） | 接触信封 / 退出码；复刻驱动已有的协议实现；二次授权 |
| **三方库** | 协议实现、方言、连接池、重试、TLS/SASL 机制 | —（宿主与插件都不得复刻其职责，Library-First） |
| **目标系统** | 授权、事务语义、真实计数、并发控制 | —（loom 不实现、不模拟、不预判） |

### 2.2 关注点归属裁决

| 关注点 | 归谁 | 当前落点 |
|---|---|---|
| SQL / 命令文本的解析、切分、改写 | **目标系统**（宿主禁解析，插件禁切分） | 请求只有 `sql` 入参；`db query/write` 原样下发 |
| 多语句 `affected` 的真实值 | **目标系统**定语义 → **三方库**暴露 API → **插件**取数 | `total_changes()` 差值 / `CommandTag` 累加 |
| 谁能读写、能跑哪些语句 | **目标系统**（DB 账号 / Redis ACL / Kafka ACL / SFTP jail） | 宿主与插件零判定（ADR-027） |
| 连接建立、TLS、SASL 机制 | **三方库**提供 → **插件**按 config 构造 | `kafka.Dialer{SASLMechanism, TLS}` 等 |
| 凭据原文 | **宿主**解析 `@name` 引用 → 放入本次 `ConnConfig` | 插件只见本次报文，绝不进 env（T9） |
| 单次响应体积上限 | **宿主**（agent 契约：一个信封能装多大）→ **插件**执行截断 | `--max-bytes`；插件 `LimitReader` + `trunc` |
| 分块续读的 offset 语义 | **宿主**定义 flag 与语义 → **插件**调库 `Seek` | `--offset` → `sftp.File.Seek` |
| instance root 内的路径判定 | **宿主**声明式判定 → **插件**二次 `rel` 校验 | `internal/pathroot` + 插件 `rel()` |
| 信封字段、`exit_code`、数组归一 | **宿主**唯一写出点 | `internal/envelope.Write()` |
| 出参 schema | **插件**自述（manifest `output_schemas`，ADR-041） | `internal/cli/schema.go` 直接取插件自述 |
| 重试 / 重连 / 池化 | **三方库**（驱动自带） | loom 只管命令级 deadline |
| 超时与取消 | **宿主**（ctx + `Plugin.Cancel` 软取消）→ **插件**重建 ctx | `DeadlineUnixNano` |

### 2.3 判据（新关注点归谁，三问）

1. **这个知识是否只对某一类目标系统成立？**（方言、SASL、协议帧、驱动 API）→ 是 = 插件或三方库，**绝不是宿主**。
2. **三方库是否已经提供这项能力？** → 是 = 直接调用，宿主与插件都不复刻。
3. **这个约束来自「agent 一次能拿到多少」还是「目标系统允许什么」？** → 前者属**宿主**（agent 契约层），后者属**目标系统**。

任一为否，才考虑自研。**在宿主里出现 `if driver == X` 或任何具体驱动名，即为越界。**

## 3. 数据流（一次调用）

```
Agent ── loom db write --instance prod-pg --sql "INSERT ..."
  1. CLI 解析 → 定位 instance（config.yaml）与能力名（db.write）
  2. 参数形状校验（空 SQL → BAD_ARGUMENT；文件类先做 pathroot 归一化 → PATH_VIOLATION）
  3. Registry 定位插件 + manifest 校验 + 能力声明二分（未声明 → SERVICE_NOT_AVAILABLE）
  4. Runtime spawn 插件进程（最小环境 + cookie）→ Connect(ConnConfig) → RPC 调用
       · ConnConfig 只含连接事实（DSN/Params/Timeout），**不含任何权限结论**
  5. 插件把 SQL 原样交给官方驱动执行（不切分、不改写、不包事务）
       · 驱动报错 → error.code 分类 + 原始文本透传（ADR-028）
  6. Envelope 封装（metrics、数组归一、exit_code 恒等）→ stdout 单行 JSON
```

## 4. 关键概念：instance（实例）

命令以 **instance** 为单位寻址，而非裸插件名：

```yaml
# ~/.loom/config.yaml
plugins:
  - db-postgres
  - mq-kafka
  - file-sftp
instances:
  prod-pg:
    plugin: db:postgres                  # kind:driver（或裸写 db-postgres）
    config:
      dsn: "env:PROD_PG_DSN"             # 凭据引用（见 05 §3）
      sslmode: "verify-full"
  events-test:
    plugin: mq:kafka
    config:
      brokers: ["env:KAFKA_BROKERS"]
  uploads:
    plugin: file:sftp
    config:
      host: "env:SFTP_HOST"
      root: "/srv/uploads"               # 文件 root（instance config 字段，04 §4.3）
```

- 命令：`loom <kind> <capability> --instance <name> [flags]`（如 `loom db query --instance prod-pg --sql "..."`）。
- `loom schema` 列出全部可用 services × instances；`loom schema db.query` 输出该 service 的 JSON Schema。
- 理由：凭据与连接参数天然绑定实例；审计按实例归属（ADR-008）。

## 5. ADR 决策记录

> ADR 是本文档的规范性部分。任何架构级变更或新增非纯 Go 依赖必须先写 ADR（N7、N12）。
>
> **编号是稳定标识，不重排**：编号被代码注释与文档广泛引用，重排会让引用失效。编号空缺表示
> 该决策不属当前架构。

### ADR-001 插件基座与传输模式：hashicorp/go-plugin + net/rpc

- **决策**：插件基座用 hashicorp/go-plugin；传输层用其**默认 net/rpc 模式**（非 gRPC）。
- **理由**：net/rpc 模式不引入 `google.golang.org/grpc` + protobuf 依赖树——该依赖树会把空载二进制推到 12–16MB，破坏 N3。go-plugin 子进程 RPC 在 Linux/macOS/Windows 行为一致，但**传输不同**：Windows 为 localhost TCP，Linux/macOS 为 unix socket（宿主按握手 network 段建连，两种都支持）。
- **前提**：插件语言锁定 Go（ADR-038）。gob 序列化因此不是「跨语言受限」而是**特性**——它让请求/响应类型由编译器保证、参数形状不会在运行时漂（ADR-031 的类型安全根基）。跨语言互操作不是目标，不存在「非 Go 插件」这条演进线。

### ADR-003 凭据引用：env / file / keyring，fail-closed

- **决策**：凭据引用语法三种——`env:<VAR>`、`file:<path>`（非 Windows 要求 0600）、`keyring:<name>`（`zalando/go-keyring`，走 Windows Credential Manager / macOS Keychain / Secret Service）。取不到即 `CREDENTIAL_NOT_FOUND`，**绝不自动降级**为尝试同名 env/file。
- **理由**：三种来源覆盖容器（env）、CI（file）、桌面（keyring）。用成熟库而非自研密钥链访问（ADR-024）；`zalando/go-keyring` 纯 Go，不破 CGO=0。
- **代价**：keyring 在无 Secret Service 的 Linux 容器内不可用——配置了 `keyring:` 就必须可用，否则报错（fail-closed 是特性不是缺陷）。
- **凭据记录带版本号**：迁移失败时保持旧格式可读 + 明确错误码，不静默失败（05 §3）。

### ADR-004 扩展模型：进程插件

- **决策**：插件一律是独立二进制 + manifest（`loom-plugin-<kind>-<driver>[.exe]`），放在插件目录被自动发现（F4/F5）。不实现 `.so` 动态加载（E3）。
- **借鉴 usql**：以 drivers 子目录 + 空导入注册 + 生成清单的做法，落到 manifest + registry 索引，而非改写宿主代码。
- **未来**：`embedded` 插件（编译期把多个插件打进宿主）用于离线分发，不阻塞当前里程碑。

### ADR-006 日志：标准库 log/slog，stdout 只归信封

- **决策**：宿主与插件日志统一走 stderr；宿主用 `log/slog`，前缀 `[host]`；插件 SDK 自动加 `[plugin:<kind>-<driver>]` 前缀。stdout 仅信封（N1）。
- **stdout 保护**：SDK 在 `Serve` 内**先捕获真实 fd1** 交给 go-plugin 的握手输出（net/rpc 握手必须写真实 stdout），**之后**才允许把包级 `os.Stdout` 重定向到 stderr；顺序颠倒会掐断握手。
- **信封唯一性兜底**：宿主把插件 stdout 接独立管道，校验"恰一行 JSON 报文"；非信封即判 `PLUGIN_CRASHED`（05 §4）。
- **理由**：slog 是标准库，结构化键值可直接脚本过滤，无需引入第三方日志库。

### ADR-007 多模块仓库：go.work 组织

- **决策**：host（`./`）、sdk（`./sdk`，module `github.com/waylondev/loom/sdk`）、各插件（`./plugins/*` 独立 module）用 `go.work` 串联。宿主模块 require loom-sdk——`sdk/types` 是**唯一共享类型源**（gob 线上类型），禁止复制类型定义。插件只 require SDK + 协议驱动，不依赖宿主内部包。
- **理由**：宿主内部包可自由重构；SDK 契约稳定；插件独立发布（SemVer 解耦）；gob 靠字段名匹配，复制类型必然漂移。
- **依赖方向**：`host → sdk ← plugins`；`plugins → (sdk, 协议驱动)`；`plugins ⇏ host`。

### ADR-008 命令模型：instance 寻址

- **决策**：见 §4。服务调用必须显式 `--instance`；未指定或不存在 ⇒ `BAD_ARGUMENT` / `UNKNOWN_INSTANCE`（exit 2）。
- **理由**：连接与凭据的归属单元统一为 instance；避免"裸插件 + 裸 DSN"的模糊面；审计可按 instance 追溯。

### ADR-009 一次性调用语义（consume 有界）

- **决策**：所有服务（含 `mq.consume`）均为**一次性有界调用**：`consume --max-messages N --wait 10s` 返回一个信封内的批量结果；不提供长驻流式通道。`--wait` 是**能力语义时限**（单次调用内等待/累积消息的窗口），宿主 `--timeout` 是硬性命令超时（03 §6）。两者分离：`--wait` 若 ≥ 宿主超时则被钳位为宿主超时 - 1s。
- **保留 flag**：`--instance`/`--timeout`/`--wait`/`--output`/`--help`/`-h` 为宿主保留 flag，插件 `config_schemas` **不得声明同名属性**；冲突即拒绝加载（04 §3.6）。
- **理由**：信封模型（N1）与命令超时（N10）要求每次进程调用可终结。

### ADR-010 进程/instance 路由与超时取消粒度

- **问题**：一个插件进程可服务多个 instance（04 §1），但 net/rpc 传输无 context；stdlib `rpc.Client.Call` 无 ctx 参数，连接无法跨界携带 Go context。
- **决策**：
  1. **每 instance 一个独立 Handler 实现**：SDK 的 `Serve(meta, impls map[string]types.Handler)` 按 instance 名挂载各自 `types.Handler` 实现，通用 `Invoke` 请求携带 instance 路由键（请求结构含 `InstanceID`）。每一 instance 持有独立连接与独立 `ConnConfig`。
  2. **请求内携带宿主 deadline**：报文含 `DeadlineUnixNano int64`；SDK 服务端用 `context.WithDeadline` 重建 ctx 传入插件方法——取消是**软取消**（SDK 端 ctx 取消，宿主不杀进程）。
  3. **宿主侧强取消 = 进程粒度**：命令超时后宿主先发 `Cancel{InstanceID}`，若插件未在宽限期（默认 2s）内返回则关闭该插件进程连接——同进程其他 instance 的在途调用会一并中断（影响面有界于该进程；插件可自行决定每 instance 独立进程）。
- **理由**：stdlib net/rpc 无 ctx 透传，"请求带 deadline + 进程粒度强杀"是物理可行路径；每 instance 独立服务对象使连接归属明确。
- **代价**：进程内多 instance 共享进程生命周期；强杀粒度粗。

### ADR-011 宿主自研 go-plugin 兼容客户端（零协议库）——**已被 ADR-085 取代**

> **本节是历史记录**：下面的决策已被 ADR-085 推翻（体积门禁撤销，宿主改用官方客户端）。保留原文是为了让"为什么曾经这么做"可查。

- **问题**：N3 要求空载宿主 <10MB；而直接 import go-plugin 客户端库的空程序实测 **10.66MB**——单这一条依赖就撞破门禁。
- **决策**：**宿主（cmd/loom + internal/ + sdk/client + sdk/types）禁止 import go-plugin / gRPC / protobuf**；在 `internal/runtime` + `sdk/client` 实现极简 net/rpc 客户端，wire 协议与 go-plugin v1.7.0 服务端**完全兼容**（插件侧零改动）：
  - 握手：magic-cookie env → 协议行 `core|api|tcp|addr|netrpc|`（第 3 段是**服务端监听的 network**：Windows 为 `tcp`，Linux/macOS 为 `unix`；无 TLS 时第 6 段空）→ 按该段建连（`net.DialTCP` + KeepAlive / `net.Dial("unix")`）→ yamux 会话；
  - 流序：依次 Open control / stdout / stderr；`Control.Ping` → `Dispenser.Dispense("loom")` 取 broker id → broker 新流写 id(LE32) 读 ack(==id)；
  - 业务 RPC 服务名 `"Plugin"`（`Plugin.Query` 等，不是 `loom.*`）；首个业务 RPC 为 `SdkVersion` 握手（0.x 全等）；
  - stdout 双信道监视（yamux 流 0 + fd1 管道尾部）→ 单 JSON 信封校验（ADR-006）。
- **实测**：`CGO_ENABLED=0 go build -ldflags="-s -w"` → **6,279,168 B ≈ 6.0 MB**（本 ADR 落地时）；**当前实测见 [09 §1](09-acceptance.md)**（6.90 MiB，含 `plugin init` 引入标准库 `go/format` 定形生成代码后的增量）。
- **退出条件**：上游出现不依赖 gRPC 的轻量客户端时，整个 `internal/runtime` 客户端删除，改用上游。
- **代价**：wire 协议升级需 SDK 侧跟进；自研面仅握手与传输，不含 TLS（不注入 `PLUGIN_CLIENT_CERT`，回环传输：tcp 或 unix socket）。

### ADR-012 文件型 SQL 插件：plugins/db-file

- **决策**：用 `modernc.org/sqlite`（**纯 Go、CGO_ENABLED=0**）实现文件型 SQL 插件，单文件持久化、嵌入式、进程内。能力声明 `db.query` / `db.write` / `db.schema`；提供 `initdb` 子命令建库。
- **引擎是插件内部细节**：SQLite 是纯 Go 生态最成熟的嵌入式单文件 SQL 引擎；宿主对它零感知——任意 db 驱动（PG / MySQL / Oracle / OceanBase…）按同一 manifest 流程扩展，宿主零改动。这是"一切皆插件、宿主零驱动"的实证，也让全链路可在**无外部服务**的机器上验证。
- **通配实例注册**（ADR-010 细化）：`Serve(meta, impls map[string]types.Handler)` 支持注册键 `"*"`——查表先精确匹配，未命中回退通配；插件内部按 `instanceID` 自管连接表。echo 等固定实例插件不受影响。
- **代价**：SQLite 方言与 PG/MySQL 有差异，测试用例避免方言专属语法。

### ADR-013 能力名机制化校验（而非枚举白名单）

- **决策**：`registry.Validate` 对 `capabilities` 不按"已知能力名枚举"拒绝新能力——每条能力名必须满足**格式 + 归属**：形如 `<kind>.<name>`（两个非空段、仅 `[a-z0-9._-]`、`.` 恰一个），且**前缀等于 manifest 声明的 `kind`**（`db` 插件不得声明 `mq.consume`，防跨 kind 伪装）。
- **理由**：新 kind / 新能力（`nosql.query`、`cache.get`…）只要格式合法且前缀正确即可加载，宿主不需要为每个新能力改校验代码——"扩展只改插件"在能力声明面成立。枚举白名单会让每次扩展都要动宿主。
- **代价**：格式合法但宿主尚无处理链路的能力名会被接受（调用时报 `SERVICE_NOT_AVAILABLE`）；这是刻意的——拒绝加载会让插件无法渐进演进。

### ADR-016 能力入参自述：manifest config_schemas（draft-07）

- **问题**：`loom schema <service>` 要求输出 draft-07 入参契约，但宿主无从得知每个能力接受哪些参数；若宿主硬编码参数名（如 `sql`），则接入新驱动又要加一行枚举，破坏 ADR-012 的"宿主零驱动"。
- **决策**：
  1. **manifest 新增 `config_schemas`**：`capability → draft-07 JSON Schema`，声明该能力的**入参**契约（`properties`/`required`/`additionalProperties`）。插件是入参的权威声明者，宿主不猜。
  2. **宿主只合成、不校验**：`loom schema <service>` 合成输出 `$schema`、`title`、`properties`/`required`（透传）、`output`（按 SDK 返回类型推导）、`instances`。不输出任何授权字段——能否写由目标系统决定（ADR-027）。
  3. **防幽灵 schema**：`config_schemas` 声明的能力名必须同时出现在 `capabilities` 里；值必须是合法 JSON 对象。不声明则省略 `properties`，其余字段照常输出。
  4. **保留 flag 不冲突**：`--instance`/`--timeout` 等宿主 flag 不在 `config_schemas` 内声明（04 §3.6）。
- **理由**：与 ADR-013 对称——**入参契约由插件自述**，宿主只合成透传。schema 是 agent 消费的第一入口，必须能自我描述。
- **代价**：manifest 体积略增；`output` 仍是宿主按已知能力合成的（未知能力省略），完整自述需 SDK 类型反射。

### ADR-017 插件错误码的线协议编码

- **问题**：`sdk/plugin` 返回 `*types.PluginError{Code, Message}`，但 net/rpc 走 gob，`error` 接口只传 `Error()` 的**字符串**；客户端拿到 `errors.New(text)`，类型已蒸发。结果：`CONNECT_FAILED` / `PATH_VIOLATION` / `SERVICE_NOT_AVAILABLE` 等结论跨进程后一律退化为 `GENERIC`，03 §3 的 code→exit 映射整体失效。
- **决策**：
  1. **错误文本即编码**：`PluginError.Error()` 固定为 `<CODE>: <message>`（`": "` 分隔），提升为协议约定。
  2. **宿主侧还原**：`types.DecodeWireError(err)` 在 `sdk/client` 每次调用上执行——前缀命中 `IsKnownCode` 白名单则还原为 `*PluginError`，否则降级 `GENERIC`（不把任意文本误判成码）。
  3. **gob 消息体不变**：不新增 RPC 方法、不改请求/响应结构，第三方插件照旧 `return types.E(code, msg)` 即自动获得保真。
- **理由**：错误码是 agent 分支决策的唯一依据，必须跨进程保真；用既有文本形态承载编码，改动面最小且不违反宿主零协议库。
- **代价**：`message` 天然含有形如 `XXX: ` 的前缀且 XXX 恰是已知码时会被误识别——靠白名单收敛；`<CODE>: ` 只存在于线协议，**不进入信封 message**（ADR-028）。

### ADR-018 `ConnConfig.Params`：instance.config 平面化进连接描述符

- **问题**：`ConnConfig` 若只有 `DSN`，真实驱动需要多参数（Kafka `brokers`、SFTP `host`/`port`/`user`/`root`、PG `sslmode`）。插件要么读不到配置，要么各自发明"从 env 读"的旁路——后者违反插件环境最小化。
- **决策**：
  1. **宿主平面化**：把 `instance.config` 全部键转成字符串写进 `ConnConfig.Params`——标量原样、`[]any`/`[]string` 以 `,` 连接、其余结构 `json.Marshal`。
  2. **凭据同层**：解析后的凭据按同名键并入 `Params`（`dsn` 优先取凭据解析值）。凭据**值**只出现在这次 RPC 报文里，绝不进插件 `cmd.Env`。
  3. **file 类补 `root`**：`root` 与 `dsn` 一样作为文件类连接的默认寻址（04 §4.3）。
  4. **插件只读不猜**：插件从 `Params` 取自己需要的键，缺键即 `CONNECT_FAILED`；宿主对键名零语义（不认识 `brokers` 也不认识 `sslmode`）。
- **理由**：连接描述符是宿主→插件的**唯一**配置通道；做成开放键值集合，宿主才能保持零驱动感知而插件仍收到完整配置。
- **代价**：`Params` 是弱类型字符串表（数值/布尔由插件解析）；嵌套结构退化为 JSON 字符串。

### ADR-020 校验分层与错误优先级单调

- **决策**：流程分四层，**顺序即错误优先级**（08 §2.1）：
  - **L1 `newSession`**：`--instance` → `config.Load` → `findInstance` → `parseRef` → 超时 ctx（只依赖 config）
  - **L2 输入校验**：参数形状与限额、`pathroot.Within`（file root 边界）、SQL/topic 非空——**只依赖 config，不依赖插件是否安装**
  - **L3 `bind`**：`registry.Find` → `ReadManifest` → 能力声明二分
  - **L4 `run`**：Spawn →（连接型能力）Connect → 能力 RPC → stdout 纯净校验 → 信封
- **优先级单调**：`BAD_ARGUMENT` / `PATH_VIOLATION` / `UNKNOWN_INSTANCE` 恒先于 `PLUGIN_UNAVAILABLE` / `SERVICE_NOT_AVAILABLE`。**输入结论不得被环境状态掩盖**——`--path ../../etc/passwd` 在插件未安装时必须报路径越界，而不是"插件不可用"。
- **echo 走同一路径**：`echo` 使用 `session`，唯一差异是 `needConnect=false`（echo 无连接语义，Connect 属能力族前置而非协议固定步骤）。echo 是插件作者的样板，不能有旁路——否则"四类能力共用唯一执行路径"在文档上勾选、在代码上为假。
- **理由**：错误码是 agent 的决策输入，"谁的错"必须稳定可判；插件安装状态属于环境噪声。
- **代价**：`echo` 需先配置实例（ADR-008）；命令面必须显式调用 `bind()`（漏调即无 manifest，由回归测试兜住）。

### ADR-021 配置面形态：映射 / 数组 / 裸驱动名 / 内联凭据引用

- **决策**：`config.yaml` 接受以下写法，解析后归一为同一 `[]Instance`：
  1. `instances` **映射形态**（`instances: { id: {...} }`）与数组形态（`- id:`）等价；
  2. `plugin` 可**裸写驱动名**（`plugin: db-postgres`），kind 由驱动推断并与命令所属 kind 比对；也接受 `kind:driver`；
  3. instance `config` 内的值可**内联凭据引用**（`dsn: "env:PROD_PG_DSN"`、`brokers: ["env:KAFKA_BROKERS"]`），由宿主组装 `ConnConfig` 时解析；明文只进 RPC 报文，不进插件 `cmd.Env`。
- **理由**：配置是用户手写的第一入口，形态宽容度直接影响上手成本；内联引用让"凭据写在配置里"和"凭据写进钥匙串"共用一套语法。
- **代价**：`ParsePluginRef` 需从驱动名推断 kind（推断失败 → `SERVICE_NOT_AVAILABLE`）；凭据声明位置有两处（instance 级 `credentials:` 与内联），语义为并集。

### ADR-024 依赖选型：Library-First（非必要不自研）

- **决策**：**能用成熟库解决的一律用成熟库**；自研仅当"无库"或"库违反硬约束（CGO=0 / 依赖方向）"，且必须在 ADR 登记被否决的候选与理由。完整条款见 **AGENTS.md §4**（协作契约层）。
- **已采用的客户端库**：PostgreSQL `pgx/v5`；Redis `redis/go-redis/v9`；Kafka `segmentio/kafka-go`；SFTP `pkg/sftp` + `x/crypto/ssh`；SQLite `modernc.org/sqlite`；keyring `zalando/go-keyring`。
- **禁止**：手写 RESP / MySQL·PG 握手 / SQL 解析器 / YAML 解析器 / HTTP 客户端 / 重试池。
- **唯一自研例外**：宿主 go-plugin wire 兼容层（ADR-011）——go-plugin 客户端库单独依赖已 10.66MB，越过 N3 门禁，属数学上必需而非偏好。
- **理由**：自研协议实现把维护责任和协议风险留在自己手里，且极易在"能跑通"的表象下缺失真实能力。
- **代价**：依赖树随驱动增多而增长，CI 需持续断言体积与依赖方向。

### ADR-027 授权归目标系统：loom 不做授权判定

- **决策**：**loom 不实现任何授权层**。宿主与插件都不判断"这条语句/命令是否允许执行"，也不维护 SQL 动词白名单、对象白名单、危险子句清单、写策略文件。授权完全由目标系统承担（数据库账号权限、GRANT/RLS、Redis ACL、Kafka ACL、SFTP chroot），这是唯一权威的授权点。
  - `db query` / `db write` 是**结果形态选择器**：前者返回 `columns + rows`，后者返回 `affected`。二者**不表示权限**，读通道可以执行写语句，写通道可以执行查询。
  - 边界只保留**声明式**部分：`pathroot` 判定路径是否在 instance 声明的 `root` 内（`PATH_VIOLATION`），以及 manifest 能力声明二分（未声明 → `SERVICE_NOT_AVAILABLE`）。这些是"可达范围"而非"权限判定"。
- **理由**：
  1. **词法判定不可靠**：分类器判不出 `SELECT my_writing_func()`、动态 SQL、`COPY`、存储过程体的写语义。它只拦守规矩的用户，绕过者直连即可——安全收益接近零。
  2. **必然伤可用性**：分类器必须跟每种方言演进，误判直接砍能力。典型：`CREATE TRIGGER … BEGIN …; … END` 会在块体内分号处被截断，后半段被判为非法。
  3. **违反 DRY**：目标系统已有完备且强制的授权。同一事实两处表达，更弱的那处会持续制造 bug。
  4. **违背产品定位**：loom 是**完整客户端**，不是安全沙箱。驱动支持什么，loom 就支持什么。
- **替代方案（否决）**：① 保留"只读默认 + DDL 白名单"——仍在维护分类器，问题 1、2 不变；② 改成命令级开关——无法表达"哪个表能写"，且用户仍需逐实例配置，不如直接把账号配成只读；③ 用词法库替代自研分类器——只解决问题 2 不解决问题 1，且主流解析器需 CGO。
- **代价与缓解**：失去"事故护栏"——若把 writer 账号交给 agent 且提示词出错，数据可能被改。缓解写进**文档与运维约定**而非代码：按用途分配专用账号（只读角色 / ACL / 只读副本），这是 psql / mysql / redis-cli 的既有立场。驱动权限错误以 `GENERIC` + 原始 message 返回，agent 读原文即可决策。

### ADR-028 错误消息原样保真（禁止包装）

- **决策**：`error.message` **恒为目标系统/驱动/协议的原始报错文本**——不截断、不改写、不加插件名前缀、不做"友好化"。

  | 字段 | 职责 |
  |---|---|
  | `error.code` | 类别（连接失败/参数错误/路径越界/服务不可用/超时…），agent 据此分支 |
  | `error.message` | 目标系统原文（可自带结构化信息：SQLSTATE、约束名、列名、行号、Kafka 错误码） |
  | `instance` / `plugin` / `command` | 定位，已在信封中，**不重复进 message** |

  唯一例外：DSN 中的口令替换为 `***`（凭据脱敏，逐字保留其余部分）。

  **宿主自身产生的错误同样不包装**：`message` 只承载错误本身，**不得**加 `load config failed: ` / `read manifest failed: ` / `read audit failed: ` 这类只表达"失败了"、不携带定位信息的动宾前缀——`command`/`instance`/`plugin`/`error.code` 已说明是谁、哪一步、哪一类。判定规则：

  | 形态 | 判定 |
  |---|---|
  | `load config failed: open cfg.yaml: The system cannot find the path specified.` | ❌ 无信息量包装，删前缀 |
  | `open cfg.yaml: The system cannot find the path specified.` | ✅ 原文即可读 |
  | `instance "app": missing dsn`、`parse config cfg.yaml: yaml: line 3: …`、`--timeout invalid: time: invalid duration "x"` | ✅ 保留——前缀指明**哪个 instance / 哪个文件 / 哪个 flag**，是定位信息 |
  | `warnings[]` 内的 `plugin dir create failed: …` | ✅ 保留——warnings 无 code 字段，前缀是唯一定位来源 |
- **实现**：`PluginError.Error()` 仍是线协议编码 `<CODE>: <message>`（ADR-017）；宿主用 `typesMsg()` 取 `PluginError.Message` 填入信封，**不把 `<CODE>: ` 写进 message**。
- **理由**：agent 需要可执行信息（哪个约束、哪一列、什么状态码）。"操作失败，请稍后重试"这类加工抹掉全部可决策信息，且让排障必须回头读源码。
- **否决**：把驱动错误映射成我方错误码枚举——枚举必然不完备，每次映射都是一次信息丢失。

### ADR-029 规格驱动（Spec-Driven）与借鉴成熟客户端

- **决策**：
  1. 每个对外可见行为（命令、字段、错误码、边界）必须先出现在 `docs/`，再写契约测试，最后写实现；三者缺一即视为未完成。
  2. 设计选择先对照成熟客户端已有的裁决（psql / sqlite3 / redis-cli / kubectl / gh / docker / go-plugin / MCP），说明"为什么那里不够用"，而不是"我们觉得更好"。
- **落地**：
  - **SQL 语义**：学 psql / sqlite3——原样下发、不切分、不包事务，多语句与复合语句交服务端解释。
  - **PG 连接**：用 **simple protocol**（`pgx.QueryExecModeSimpleProtocol`），因为 extended protocol 无法承载多语句；这也是 psql 的做法，且每请求一个新进程使 prepared statement 缓存无收益。
  - **Redis**：命令按行下发（redis-cli 批模式），协议实现用官方 go-redis。
  - **错误**：原文透传（ADR-028），与 Unix CLI"stderr 给人看、退出码给机器看"的惯例一致。
- **多语句的 `affected`**：不切分**不等于**拿不到总量——数据库自己就有计数（SQLite `total_changes()`、PG 逐语句的 `CommandComplete`），
  插件取真实值即可。"只返回最后一条语句的计数"是**取错值**的实现缺陷（`database/sql` 的 `RowsAffected()` 与 pgx 的 `conn.Exec` tag
  都只保留最后一条），不是"不切分"的必然代价。契约要求 `affected` 为该次调用的真实变更行数。

### ADR-030 数组恒为 `[]`（信封写出点归一化）

- **问题**：gob 把零长切片编码成"长度 0"，解码端拿到 `nil`；Go 里未初始化的 slice 字段同样是 `nil`——两者到 agent 眼里都是 JSON `null`，迫使 agent 写 `if rows == nil` 分支，违反"字段集恒定、不做防御性解析"。
- **决策**：在**信封写出点**（`envelope.normalize`）调用 `types.NormalizeJSON(result)`，反射递归把 nil 切片置为空切片，覆盖 struct 字段、切片元素、map value（深度上限 12 防自引用）。`warnings` 同样恒为数组。
- **为什么挂在信封而不是解码点**：信封是**所有**结果的唯一汇聚点——插件返回的结果与宿主本地构造的结果（`config show` / `status` / `schema` / `audit list`）都经 `envelope.Write`。挂在解码点只覆盖前者。
- **result 构造纪律**：`result` 用 `map[string]any`、切片或**指针**，不用 struct 值——struct 值装进 `any` 后不可寻址，nil 切片补不成 `[]`。
- **否决**：① 让插件返回非空占位——污染数据；② 每个 client 方法各写一遍——十余处重复；③ 每个结果类型单独处理——新增类型必漏。
- **代价**：每个信封多一次反射遍历（纳秒量级）；`nil` 与 `[]` 的语义差别（"没有" vs "空"）在协议层被放弃——字段集恒定优先。

### ADR-031 出参 schema 由 SDK 结果类型反射推导（一份事实）

> ⚠️ **出参推导部分已被 ADR-041 取代**。本 ADR 的「能力 → 结果类型反射推导出参 schema」（`internal/cli/outschema.go`）在元驱动改造中被删除——出参现在由插件 manifest `output_schemas` 自述，与入参 `config_schemas` 成对。保留本 ADR 记录的是「契约三合一、类型是唯一事实源」的历史动机，以及 base64 二进制编码这一**仍然成立**的结论（ADR-041 下二进制字段仍按 base64 编码，见 04 §4.2）。

- **问题**：`result` 的形状曾经有**三份**事实来源——SDK 结果类型、命令面手写 `map[string]any`、`loom schema` 手写 `outputSchema` switch。三份已经漂了：schema 对 agent 声明 `file.write → {ok:boolean}`、`file.delete → {ok:boolean}`，实际返回 `{affected}` / `{deleted}`；`file.open` 把 `[]byte` 转成 `string`，二进制文件被静默替换为 U+FFFD。手写映射同时还在**丢字段**（`db.schema` 丢 `schema`/`kind`/`extra`，`file.list` 丢 `mod_time`）。
- **决策**：
  1. 能力 → 结果类型的映射**只留一张表**（`internal/cli/outschema.go` 的 `capabilityResultType`）；
  2. `output` 由该类型**反射推导**：json tag 为属性名，无 `omitempty` 的进 `required`，`[]byte` → `string` + `contentEncoding:base64`，`time.Time` → `string`/`date-time`，`any` → `{}`；
  3. 命令面**直接返回 SDK 结果类型**（指针），不再拼 map。
- **理由**：契约（schema）、实现（命令面）、类型（SDK）物理上共用一份定义，不一致在结构上无法产生；同时删掉每个能力一段手写 map，代码更少。
- **行为变更（记录在案）**：`file.open.data`、`mq.consume.messages[].key|value` 由"按 UTF-8 文本直出"改为 **base64**。这是修正而非退化——把任意字节当文本转出去会静默损坏数据，违反"不静默降级"（AGENTS §2.1）。
- **否决**：① 只修那三处手写 map——下一个能力照样漂；② 让插件自述出参 schema——与 ADR-016「入参自述、出参由 SDK 类型推导」重复，且无法强制校验；③ 在宿主截断/裁剪结果去迁就 schema——那是替用户改数据。
- **守护**：`TestSchemaDeclaredResultMatchesEnvelope`（真实 sqlite 跑 `db.*`，比对信封 `result` 的实际键集与 `loom schema` 声明的 `properties`/`required`）+ `TestOutputSchemaContract`（字段集与二进制编码的契约断言）。

### ADR-032 删除 `db.query` 的 `limit` 入参：上限属于语句，不属于宿主

- **问题**：SDK 曾有 `QueryRequest.Limit`，但既没有 CLI flag，也没有任何插件读取——是纯预留字段。
- **决策**：删除该字段。要限制行数，在 SQL 里写 `LIMIT`。
- **理由**：留着它等于留了一个**陷阱**——将来要实现只能选两条路：宿主截断结果（违反「不静默截断」，且让"这个结果集完不完整"变成宿主说了算），或改写用户 SQL 加 `LIMIT`（违反「原样下发」，判定集再次与执行集分离）。AGENTS §6.2 的 YAGNI 条款在这里同时是架构约束。

### ADR-033 `file.open` 支持 offset 续读：单块上限 ≠ 能力天花板

- **问题**：`file.open` 只有 `path`/`max_bytes`，没有 `offset`；返回值的 `offset` 字段存在但恒为 `0`（死字段）；`--max-bytes` 上界 16 MiB 且超限直接 `BAD_ARGUMENT`。三者叠加的后果是**大于 16 MiB 的文件永远读不完**——`sftp get` 能拿任意大小文件，loom 拿不了。这是能力天花板，不是参数收紧。
- **决策**：`file.open` 增 `offset` 入参；返回值的 `offset` 定为**本次读取的起始偏移**（回显，供调用方对账）；CLI 增 `--offset`。插件用三方库的 `Seek` 定位后按 `max_bytes` 读一块。单块上限保留（16 MiB）。
- **理由**：按 §2.2，`offset` 语义属宿主（agent 契约：一次信封装多少），`Seek` 属插件（语义翻译），`sftp.File.Seek` 属三方库。有了续读，单块上限就降级为**吞吐参数**而非能力上界——判断标准是「任意大小的文件能否被读完」，答案变为能。返回值的 `offset` 也从死字段变为真实契约。
- **代价**：调用方需自行为大文件循环翻页（`trunc:true` 时以 `offset + len(data)` 续读）。这比"一次返回整个文件"更贴合 agent 场景：base64 让体积膨胀 33%，单信封塞大文件对模型上下文没有意义。

### ADR-034 Kafka SASL/TLS 由插件构造：宿主不感知安全层

- **问题**：`mq-kafka` 只建 `kafka.Dialer{Timeout}`（PLAINTEXT），manifest 无 SASL/TLS 配置键。公网托管 Kafka（Aiven / Confluent / Redpanda / IBM）**一律要求 SASL_SSL**，故 loom 实际连不上任何托管 Kafka。
- **决策**：插件新增四个 config 键——`sasl_mechanism`（`plain` / `scram-sha-256` / `scram-sha-512`）、`sasl_user`、`sasl_password`（支持 `@credName` 引用）、`tls`（`true` / `skip-verify`，可选 `tls_ca` 指定 CA 文件）。机制构造全部在插件内，`kafka.Dialer` / `ReaderConfig.Dialer` / `DialLeader` 共用同一个 dialer。
- **理由**：按 §2.3 第 1 问，「SASL 是属于哪一家的知识」——它只对 Kafka 成立，因此是**插件**知识，宿主不感知（宿主源码里不出现 `sasl`/`tls` 字样）。机制实现由三方库提供（`kafka-go/sasl/plain`、`/scram`），插件不复刻。`sasl_password` 的 `@name` 引用仍由**宿主**解析（凭据是横切关注点，ADR-003/T9），插件收到的只是本次 `ConnConfig.Params` 明文。
- **代价**：插件多一层 config 校验（机制名非法 → `BAD_ARGUMENT`，缺密码 → `CREDENTIAL_NOT_FOUND`）。

### ADR-035 消费位置由入参决定：宿主透传，不选 offset/group 路线

- **问题**：`mq.consume` 只有 `group`（消费组），没有显式起点；`mq-kafka` 每次以 `StartOffset: kafka.FirstOffset` 起步。结果 `max_messages`（≤1000）成了能力上界——超过 1000 条的流永远取不完（重复读同一批）。
- **决策**：位置**完全由入参决定**，宿主只透传、不替调用方选路线：`group` 走 broker 组位置（消费后 `CommitMessages`，at-least-once），`offset` 走显式绝对起点（per-partition），两者都未给则 `kafka.FirstOffset`。返回值的 `next_offset` 回传**不透明游标**（本批末条 +1 / 空批回显起点 / 未指定 -1），调用方把它作为下一次 `offset` 即可翻页取完长流。
- **理由**：按 §2.2，位置语义（offset 存哪、commit 时机、rebalance、at-least-once）是 Kafka 独有的知识 → 归**插件/三方库**（`kafka-go` 的 `Seek`/`ReadOffset`/`CommitMessages` + broker coordinator），宿主不解释 offset 含义；而「一次信封装多少、结果里能不能拿到『读到哪』」是 **agent 契约** → 归宿主（`offset` flag 与 `next_offset` 字段的形状）。这与 ADR-033 的 `file.open --offset` 完全同构：值对宿主无意义，宿主只保证能原样回传。
- **代价**：`offset` 用「存在性」而非零值判断是否指定（`0` 是合法 offset，不能用零值当「未指定」）；`next_offset` 在多分区组消费时仅供观测（位置由 broker 保管）。

### ADR-036 db.schema 返回列定义：自省信息量对齐成熟客户端

- **问题**：`db.schema` 只返回表名/视图名清单（`sqlite_master` / `information_schema.tables`），没有列定义。agent 拿 `db.schema` 只知道「有哪些表」，却不知道「每张表有哪些列、各是什么类型」——信息量远少于 `sqlite3` 的 `.schema` / `psql` 的 `\d`。后果是 agent 要么猜列名，要么再发一次 `SELECT * LIMIT 0` 探测，而后者对无行表、视图、有副作用列都不可靠。
- **决策**：`db.schema` 返回的每张表增 `columns` 数组（`{name, type}`）。`db-file` 用 `PRAGMA table_info` 逐表取列（视图同样返回列清单），`db-postgres` 用 `information_schema.columns` JOIN；`db-redis` 无列概念，`columns` 留空。字段可省略，故 `db.schema` 的顶层 result 键仍恒为 `tables`（契约不变）。
- **理由**：按 §2.2 三问——「列名与类型是哪一家的知识」只对目标系统成立 → 归**插件**（它知道该查什么系统表）；「result 里能不能稳定拿到列定义」是 **agent 契约** → 归宿主（`columns` 数组的形状）。类型**不做跨引擎归一化**（SQLite `TEXT` 与 PG `character varying` 各是各的），语义归驱动，宿主只搬运字符串——归一化会制造一个需要跨引擎维护的类型字典，是宿主越界。
- **代价**：`db.schema` 从 O(1) 查询变为 O(表数) 查询（每表一次 `PRAGMA table_info`）；大库可能变慢，但自省是低频操作，且换取的是 agent 无需二次探测的确定性。`columns` 为空对 agent 是「该后端无列」而非「出错」。

### ADR-037 新 kind 接入的真实成本：命令面静态、能力校验机制化（实测）

> ⚠️ **已被 ADR-041 取代**。本 ADR 实测「接入新 kind 需改宿主/SDK 共 7 处」并据此结论「维持命令面静态」。ADR-041 推翻该结论，改为元驱动能力模型（通用 `Invoke` + 动态命令树 + 出参 schema 插件自述），新 kind/能力接入降为**零宿主改动**。保留本 ADR 作为历史实测记录（7 处清单是元驱动改造前的真实成本基线）。

- **问题**：ADR-013 声称「扩展只改插件」——新 kind（`nosql.query`、`cache.get`…）格式合法即通过 manifest 校验。但这是否意味着「接入一个全新 kind 零宿主改动」？此前无人实证。为回答这个问题，本次**真实做了一个 `cache` kind 插件**（`plugins/cache-memory`，进程内 KV），记录接入一个非 db/mq/file 生态 kind 需要动的全部宿主/SDK 代码。
- **实测结论**：**「扩展只改插件」在能力校验面成立，在命令路由面不成立**。接入新 kind 需动**宿主 + SDK 共 7 处**，散布在六个横切面：

  | # | 位置 | 文件 | 改动 |
  |---|---|---|---|
  | 1 | 能力接口 + 类型 | `sdk/types/interfaces.go` + `types.go` | 加 `Cache` 接口 + `CacheGetRequest/Result` 等 |
  | 2 | SDK 服务端注册 | `sdk/plugin/serve.go` | `register` 类型断言加 `case Cache` |
  | 3 | SDK 服务端 RPC | `sdk/plugin/serve.go` | 加 `CacheGet/CacheSet/CacheDelete` RPC 方法 |
  | 4 | RPC 客户端方法 | `sdk/client/client.go` | 加 `Get/Set/Del` 方法（RPC 名 `CacheGet/...`） |
  | 5 | CLI 命令树 | `internal/cli/root.go` + 新 `cache.go` | 加 `newCacheCmd()` + 三个命令处理器 |
  | 6 | 出参 schema 映射 | `internal/cli/outschema.go` | 加 3 行 `cache.*` → 结果类型 |
  | 7 | kind 白名单 | `internal/config/config.go` | `isKnownKind` 加 `cache` |

- **端到端验证通过**：`loom cache set/get/del` 走通完整链路（CLI → session → registry → spawn → SDK register → RPC → 插件实现 → 信封），`schema cache.get/set` 的入参 schema 插件自述、出参 schema 由 SDK 类型反射推导（ADR-016/031 在新 kind 上自动生效），空 key → `BAD_ARGUMENT`、缺失键 → `found:false` 均正确。
- **决策：维持命令面静态，不机制化**。理由（权衡）：
  1. **编译期类型安全 > 运行时动态**。7 处改动里，第 1/3/4/6 处正是「强类型 RPC 方法 + gob 编解码 + 出参反射」的价值所在——`Client.Get(types.CacheGetRequest)` 的请求/响应类型由编译器保证，参数形状不会在运行时漂。把 RPC 改成动态 `Invoke(kind, capability, map[string]any)` 会把这层安全交给运行时，与 ADR-031「契约三合一、类型是唯一事实源」哲学冲突。
  2. **方法名冲突是真实边界**。`*Client` 承载 db/mq/file/cache/echo 五类能力的 RPC 方法，`Delete`（file）与 cache 的删除语义撞名，需用 `Del` 区分——这暴露了「一个 Client 承载所有能力」的张力。若机制化，这类冲突会从编译期暴露退化为运行时字符串拼错。
  3. **成熟客户端的普遍做法**：psql/mysql 客户端接入新协议也要改客户端代码，协议层的「可插拔」不等于「客户端零改动」。
  4. **成本可接受**：7 处改动全部是「加一行/加一个 case/加一个方法」的机械接线，无逻辑判断，且第 1/3/4/6 处本质是「为每个新能力写一次强类型契约」——这正是 DRY 想要的「一份事实源」而非「零代码」。
  - **否决的替代**：把命令树从 manifest 动态生成 + RPC 改动态 map——放弃编译期安全换「零改动」，收益（少写 7 处机械接线）远小于代价（失去类型安全 + 运行时错误面扩大 + 与 ADR-031 冲突）。
- **代价与约定**：新 kind 接入需照此 7 处清单逐项接线，缺一处即编译失败或 `SERVICE_NOT_AVAILABLE`。本 ADR 即为清单——后续接入新 kind（nosql / vector / graph…）以此为准，无需再逐个探索。

### ADR-038 协议可扩展的精确边界：业务协议可插拔，IPC 协议固化（语言锁定 Go）

- **问题**：「协议可扩展」是一个容易被误读的目标。若把它理解为「换掉插件通信协议（IPC）或支持跨语言插件」，就会引出 gRPC 通道、protobuf、动态 RPC 等一系列不必要的演进；若理解为「新增目标系统协议」，则当前架构早已达成。为收口这个模糊面，本 ADR 显性钉死「协议可扩展」的精确含义。
- **决策**：把「协议」拆成两条正交的线，各自定死：
  1. **业务协议（目标系统协议）——可插拔，已达成**。SQL 方言、RESP、Kafka 协议帧、SFTP、MQTT 等全部锁在插件内，宿主零协议依赖（ADR-024 强制断言）。新增一个业务协议 = 新增一个插件，宿主/SDK 零改动（ADR-012）。这是「协议可扩展」的真正含义，且已兑现。
  2. **IPC 协议（插件通信协议）——固化，是终态不是短板**。net/rpc + gob + yamux（ADR-001 选型 + ADR-011 自研兼容客户端）是**稳定终态**，不提供「换 IPC 协议」或「跨语言插件」的演进线。理由：插件语言锁定 Go（见下），gob 的强类型序列化正是 ADR-031「编译期类型安全」的根基；换 gRPC/protobuf 会把 12–16MB 依赖树拉回宿主，破坏 N3，且解决的是「非 Go 插件」这个**不存在**的需求。
- **插件语言锁定 Go**：这是本 ADR 的核心收敛。此前 ADR-001 曾留「非 Go 插件 → feature-flag gRPC」未来线，本 ADR **彻底删除**该线（同步修改 ADR-001 与 §7.3）。理由：
  1. 项目定位是「纯 Go、单二进制、CGO=0、宿主无业务驱动」的 CLI，插件语言锁定 Go 与宿主技术栈同源，无跨语言动机。
  2. 「非 Go 插件」的价值主张（复用其他语言生态、降低接入门槛）对 loom 的目标用户（Go 生态内做 Agent-First CLI）不成立——协议驱动本身已经用成熟 Go 库覆盖了 DB/MQ/File 三大类。
  3. 若未来真出现「必须用非 Go 实现某协议驱动」的场景，正确路径是**把它做成独立子进程服务 + 一个薄的 Go 适配插件**（适配插件照旧走 net/rpc），而不是给 loom 引入第二套 IPC——这保持「插件是 Go、IPC 固化」的不变量不被打破。
- **「驱动可扩展」与「协议可扩展」的关系**：两者不是一回事，但共享同一机制。驱动可扩展（新 db/mq/file 驱动）是协议可扩展（新业务协议）的一个子集——前者是「同 kind 内换驱动」，后者是「换协议」；共同落点是 ADR-012「宿主零驱动」+ ADR-013「能力名校验机制化」。二者当前均已达成，无待补缺口。
- **结论**：在「纯 Go + 只做 CLI + 协议/驱动可扩展」的定位下，架构目标**已全部满足**。本 ADR 不做任何实现变更，只做两件收敛：① 删除「非 Go 插件」这条过时未来线；② 显性划清「业务协议可插拔 / IPC 固化」的边界，防止将来误读「协议可扩展」为「要求换 IPC」。
- **否决**：① 为「未来可能的跨语言」预埋 gRPC feature-flag——YAGNI，且与语言锁定 Go 冲突；② 把 IPC 抽象成「可插拔传输层接口」——宿主多一层抽象，换来一个永不被调用的替换点，违反 ADR-032 的 YAGNI 精神。

### ADR-039 `db.query` 结果值归一化：JSON 原生形状 + 二进制 base64

- **问题**：`rows.Values()` 返回的是 pgx 的解码值（`[16]byte`、`pgtype.Interval`、`map[string]any`、`[]any`、`[]byte`），而 `norm()` 此前只特判了 `nil / []byte / time.Time / 标量 / pgtype.Numeric`，其余一律 `fmt.Sprint`。实测（`scripts/acceptance-pg.ps1`，真实 Neon PG 17.12）后果是：

  | 类型 | 实际输出 | 后果 |
  |---|---|---|
  | `jsonb` | `"map[b:中文 k:1]"` | 不可解析 |
  | `uuid` | `"[17 17 17 17 34 34 51 51 68 68 85 85 85 85 85 85]"` | 不可用 |
  | `interval` | `"{10800000000 2 0 true}"` | 内部结构泄漏 |
  | `int[]` / `text[]` | `"[1 2 3]"` | 字符串，不可遍历 |
  | `bytea` | `"\u0000\ufffd\u0010"` | 0xFF 被静默换成 U+FFFD，**数据损坏** |

- **决策**：能无损还原的就还原成 JSON 原生形状（对象 → `map[string]any`、数组 → `[]any`、标量 → 原样），与 `03 §2` 的「数组恒为数组」一致；二进制一律 base64，与 `file.open.data` / `mq.consume.messages[].value` 同口径——把任意字节当文本直出必然损坏，这是唯一不损坏的选择。`uuid` 用 16 字节还原成标准文本，`interval` 走 `pgtype.Interval.Value()` 的文本编码，**都不在插件里复刻字体格式**。容器型值的兜底用 `reflect` 递归，后续出现的切片/映射类型不必再改 `norm`。
- **连带收口（gob 注册）**：`result` 经 net/rpc + gob 跨进程传输，`interface{}` 里出现复合类型必须显式注册，否则报 `type not registered for interface: []interface {}`。在 `sdk/types` 的 `init()` 里注册 `map[string]any{}` 与 `[]any{}` 各一次——宿主与插件都 import 该包，两端类型名必然一致，避免两处重复注册（DRY）。
- **代价**：`interval` 的文本来自 pgtype 自身的编码，与 psql 的复数形式差一处（`2 day 03:00:00` vs `2 days 03:00:00`），语义无损；`bytea` 从「看起来像文本」变成 base64，agent 必须自行解码——这是显式代价换无损，写在 `03` 契约里。
- **否决**：① 让调用方在 SQL 里写 `::text` —— 把类型正确性推给用户，等于不提供该类型；② 在插件里手写 uuid/interval 格式化——复刻库已实现的能力（§4.1）。
- **退出条件**：pgx 提供统一的 JSON 归一化 API 时删除 `norm`，本 ADR 随之作废。

### ADR-040 `COPY` 的流式结果不属于 `db.query` 的信封契约

- **问题**：`COPY (SELECT 1) TO STDOUT` 在 simple protocol 下由 pgx 把 CopyData 读空，结果表现为 `columns:[] rows:[] row_count:0` + `exit 0`——**静默降级**（`03 §2.1` 明确禁止：不静默截断、不静默降级）。调用方会以为"导出了 0 行"。
- **决策**：`Query` 读完结果后，若 `RowCount==0 && len(Columns)==0` 且 `rows.CommandTag()` 前缀为 `COPY`，返回 `SERVICE_NOT_AVAILABLE`，消息指明改用 `SELECT`。判定只依赖驱动给出的 `CommandTag`，**不做 SQL 文本启发式**（按 §1.1，不按语句类型判断用户能不能做，只如实表达"这个结果形态不在信封里"）。
- **边界**：`COPY … FROM STDIN` 需要持续输入流，当前表现为挂起直到 `--timeout` 软取消；同样不属于单次信封契约。
- **否决**：把 CopyData 切行塞进 `rows` —— 无列名的字节流伪装成结果集，既破坏 `columns/rows` 语义，也让 agent 误判为普通查询。
- **代价**：psql 的 `\copy` 能力在 loom 没有等价物；需要导出时，调用方得走 `SELECT` 自行落地，或等待独立的 file 能力组合。

### ADR-041 元驱动能力模型：能力自述 + 通用 Invoke + 动态命令树（取代 ADR-037）

- **问题**：ADR-037 实测「接入新 kind 需改宿主/SDK 共 7 处」，并据此结论「维持命令面静态」。但这是**能力架构设计问题，不是发生频率问题**——「加能力频率低所以现状够用」的结论错了。真正的问题是：强类型能力模型（每能力一个 `Request/Result` struct + 每能力一个 RPC 方法 + 每能力一个客户端方法 + 出参 schema 由宿主从 SDK 类型反射推导）把「能力」当成**编译期代码**而非**自述数据**，导致每加一个能力都必须改宿主/SDK。这与 §2.2 的归属裁决相悖——能力签名（入参/出参）本是**插件**的知识，却被宿主用类型硬编码持有。
- **决策**：改为**元驱动能力模型**。能力从「编译期代码」变成「manifest 自述数据」：
  1. **通用 `Invoke` 信封**：`InvokeRequest{InstanceRequest, Capability, Params map[string]any}` / `InvokeResult{Result any}`。宿主不再为每个能力写强类型 RPC 方法，而是把「能力名 + 参数」装进同一个信封，插件侧按 `capability` 分派。入参/出参运行时以 `map[string]any` 承载。
  2. **插件唯一接口 `types.Handler`**：`Connect` / `Invoke(ctx, instanceID, capability, params)` / `Close`。取代旧的 `DBQuery/DBWrite/MQConsume/…/Cache` 一族接口（`sdk/types/interfaces.go` 全部删除）。能力从「编译期方法」变为「运行期字符串分派」——新增能力只需插件在 manifest 声明 + 在 `Invoke` 里加一个 case。
  3. **能力签名完全自述**：manifest 新增 `output_schemas`（能力 → draft-07 出参 schema），与既有 `config_schemas`（入参）成对。出参不再由宿主从 SDK 类型反射推导（旧 `outschema.go` 删除），`loom schema` 的 `output` 直接取插件自述。
  4. **动态命令树**：`loom <kind> <capability>` 命令从 config 实例 + 插件 manifest 动态生成（`internal/cli/dynamic.go`），flag 从入参 schema 的 properties 推导。新增 kind/能力零宿主改动。
  5. **SDK 版本跃迁**：`SDKVersion` 从 `0.1.0` bump 到 `0.2.0`。旧强类型插件未迁移会在握手时报 `SDK_VERSION_MISMATCH`——**不保留迁移兼容代码**（协议跃迁，非渐变）。
- **协议边界兜底（ADR-020 的 L2 先于 L3 延续）**：`file` 是唯一由宿主拥有协议级安全边界的 kind（pathroot 越界，宿主持有 `config.root`）。因此即便 file 插件未安装，宿主也生成 `file list/open/write/delete` 命令，使 L2 越界校验（`PATH_VIOLATION`）先于 L3 插件定位（`PLUGIN_UNAVAILABLE`）产生。其余 kind（db/mq/cache…）无宿主边界，插件未安装则命令不进树，由 `session.bind` 给出 `PLUGIN_UNAVAILABLE`。
- **理由**：
  1. **能力签名归插件，不归宿主**。§2.2 的归属裁决——「某能力的入参/出参是哪一家的知识」只对插件成立（它知道驱动要什么、返回什么）。强类型模型把这层知识用宿主类型硬编码，是宿主越界。元驱动把能力签名放进 manifest，宿主只搬运。
  2. **扩展成本从 O(7 处接线) 降为 O(0 宿主改动)**。新 kind/能力 = 新插件 + manifest 声明，宿主/SDK 零改动。
  3. **审计写分类用启发式而非枚举**：`isWriteCapability` 按能力名后缀（`.write/.delete/.set/.publish/.put/.del/.remove`）判定写路径——这是审计可观测性分类，不是授权层。
- **代价**：
  1. 失去编译期类型安全（ADR-037 曾视此为否决元驱动的理由）——入参/出参形状由 manifest schema 自述 + 运行时 `map[string]any` 承载，拼错键名是运行期错误而非编译期。这是「自述数据」换「零宿主改动」的显式取舍。
  2. 插件需在 `Invoke` 里自校验入参（required/范围/语义），宿主不代劳（宿主不解释业务语义）——校验职责从宿主下放到插件。
- **否决**：① 保留旧强类型迁移兼容代码——用户明确要求「不用保留迁移代码」，协议跃迁一次到位；② 为「能力签名」引入编译期代码生成——把自述数据又拽回代码，违背元驱动初衷。
- **迁移面**：SDK（types/plugin/client/testing）+ 宿主（session/dynamic/schema/registry）+ 全部 10 个插件 module（db-file/db-postgres/db-mysql/db-oracle/db-redis/file-sftp/mq-kafka/mq-mqtt/echo/cache-memory）。插件迁移 = `sdkVersion 0.2.0` + 实现 `Handler` + 私有能力函数返回 `map[string]any` + manifest 加 `output_schemas` + 本地替换已删除的 `types.Table/Column/Entry/Msg` 等能力级类型。

### ADR-042 元驱动迁移后的四处契约缺口：命令树由 instance 驱动带来的盲区

- **背景**：ADR-041 落地后按 AGENTS §7 全量验收（12 个 module 的 vet+test 全绿、宿主 6.13MiB、SQLite 端到端、PG 48 PASS/0 FAIL），发现四处**迁移期遗留**缺陷。它们都不是实现 bug，而是「能力/命令从编译期常量改为运行期数据」后，原先靠硬编码兜住的东西没人兜了。
- **缺口与决策**：
  1. **`echo` 插件挂载键写成 `"main"`** → 任何 instance 名 ≠ `main` 的调用都返回 `UNKNOWN_INSTANCE: no impl for instance <x>`，`loom echo` 在主配置下完全不可用。**决策**：改为 SDK 通配键 `"*"`，与其他 8 个插件一致。理由：echo 是无状态能力，没有"每 instance 一个连接"的语义，固定键纯属迁移时漏改。
  2. **`limit` 死参数**：db-file / db-postgres / db-redis 的 manifest `config_schemas` 仍声明 `limit`（ADR-032 早已删除该字段）。元驱动把 schema 当权威，于是动态命令树如实生成 `--limit`、`loom schema` 如实承诺——但三个插件的 `Invoke` 从不读它，`--limit 2` 仍返回 3 行。**决策**：三处声明全部删除。理由：§6.1.1 第三问——"一次能拿多少"虽属宿主契约，但**截断已返回的结果集**是"静默改变结果"，且让 `row_count` 与真实不符；要限制请写 `LIMIT` 由数据库解释。ADR-032 的结论仍然成立，只是声明没跟着删。
  3. **`loom file` 命令在无 file 实例时不生成**：`buildCatalog` 以 config 里的 instance 为驱动，配置没有 file 实例时循环体根本不触及 kind=file，`mergeFallbackSpecs` 永不执行 → `loom file write --path ../..` 退化为 `unknown command "file"`。这直接违背 ADR-041 明写的承诺："即便 file 插件未安装，宿主也生成 file 命令，使 L2 越界校验先于 L3 插件定位"。**决策**：遍历结束后**无条件**补齐 file 兜底。理由：承诺的成立条件与"有没有 file 实例"无关——边界是声明式的，命令的存在性不该依赖配置里恰好有人用了它。实测：临时配置只有 `db:file` 实例时，`loom file write --instance ft --path ../../etc/passwd` 现在返回 `PATH_VIOLATION`(3)，且发生在插件定位之前。
  4. **`root` 归属与代码不一致**：02 §4 样例、04 §4.3「instance config 字段」、05 §1.7 三处都说 `root` 写在 `instance.config` 下，而 `config.Instance.Root` 只认 instance 顶层 `root:`。照文档写配置的 file 实例必然 `BAD_ARGUMENT: instance 未配置 root`，等于把文档里的正确写法判成错误。**决策**：以文档为准，`Validate` 时把 `config.root` 归一化提升到 `Root`；顶层写法作为历史形态保留兼容，空白串一律视为未配置（继续 fail-closed）。
- **否决**：① 改文档去迁就代码（让 `root` 变成顶层字段）——文档三处一致且是声明式边界的一部分，改代码成本远低于让所有存量配置与 agent 认知一起漂移；② 让 `limit` 在插件里做客户端截断——既违反「不静默改变结果」，又让 `row_count` 失去意义；③ 把 file 兜底做成"配置里没有 file 实例就报错提示"——那还是让命令存在性依赖配置，agent 的自省面仍然缺一块。
- **代价**：① 删 `limit` 属对外可见的契约收缩（虽然它从未生效），依赖 `--limit` 的脚本会从"静默忽略"变成 `unknown flag`（exit 2）——这正是期望的：宁可报错，不要假装生效；② `root` 双写法增加一处归一逻辑，但只有一个来源（`Validate`），不构成第二处真相。
- **未被本 ADR 处理的观察项**（记录在案，未修）：
  - ~~`db.query` 多语句的结果集选择依驱动而定~~ → **已由 ADR-095 处理**：MySQL 返回全部结果集（`result_set_count` + `result_sets`），PG 返回首个并告警，SQLite 返回末个并告警；单语句信封形状不变。
  - `cache-memory` 插件的 `set` 与 `get` 不跨调用——loom 每请求独立进程（ADR-010），进程内 map 无法跨进程存活，`get` 恒 `found:false`。它是 ADR-013「扩展只改插件」的实证件，不是可用的缓存客户端；若作为能力对外暴露，必须标注 demo 属性，否则撞上 §4.4「不得用本地替代后端冒充真实客户端」。


### ADR-043 「一切皆插件」：写路径与边界由插件声明，kind 不再是宿主知识

- **背景**：ADR-041 把「能力」变成 manifest 自述的数据后，宿主仍残留五处**按 kind 写死**的知识，它们构成第二批天花板——每加一种协议都要回来改宿主，与「新增插件即新增能力」相矛盾：
  1. `internal/cli/dynamic.go` 的 `addFlag` 只映射 string/integer/number/boolean，`array`/`object` 被降级成字符串。DB/Redis 靠「一句命令文本」绕过了它，但第一个结构化协议（S3 Metadata/Tags、Mongo filter、Kafka headers、批量 paths）就会撞上：agent 只能自己拼 JSON 字符串，schema 自省随之失效。
  2. `if spec.kind == "file"` 才做 pathroot 校验——路径边界被写成「file 的特权」，而不是「任何声明了路径参数的插件的机制」。
  3. `session.connConfig` 里 `if s.kind == "file"` 才注入 `params["root"]`/默认 dsn。
  4. 写审计分类靠 `isWriteCapability` 的**能力名后缀启发式**（`.write`/`.set`/`.publish`…）——命名是插件的自由，`mq.send` 这类命名会漏记审计。
  5. `plugin init` / `plugin build` / 二进制名解析三处各自维护 `case "echo","db","mq","file"` 白名单；`cache-memory`（kind=cache）能跑通纯属另一条路径放了水，新 kind 的插件会被判非法。
- **决策**（五条，全部把「知识」从宿主搬到 manifest 或唯一化）：
  1. **`array`/`object` 升为一等入参**：`addFlag` 映射 `array → StringSlice`（`--k a --k b` 或 `--k a,b`）、`object → String`（JSON 文本）；`run` 里按 schema 的 `items.type` 用 `arrayValues` 还原元素（integer/number/boolean/string），`object` 由 `json.Unmarshal` 还原。**类型不符报 `BAD_ARGUMENT`，不静默降级**（§2.1）。
  2. **`write_capabilities` 声明**：manifest 显式列出走写路径的能力；宿主据此记 `write_invoke`/`write_result`。未声明的旧插件才回退后缀启发式（兼容期）。这是**审计可观测性分类**，不是授权层（§1.1）。
  3. **`boundaries` 声明**：每条 `{capability?, param, source}`，`capability` 留空表示该 kind 全部能力；`source` 目前只支持 `root`（取 instance 的 root）。宿主只实现**机制**（`pathroot.Within` 归一化 + 越界 `PATH_VIOLATION` + `boundary_deny` 审计），参数名与范围归插件。`Validate` 对三组条件 fail-closed：`write_capabilities ⊆ capabilities`、`boundaries.param` 非空且 `capability ⊆ capabilities`、`source ∈ {root}`（其他值报 `not implemented`，新增 source 必须先写 ADR）。
  4. **kind 段名规则唯一化**：`config.ValidKind`（首字符小写字母，其余 `[a-z0-9_-]`，不含 `.`）成为全仓唯一一份规则，命令面引用解析、二进制名解析（`parseBinaryName`）、`plugin init`/`plugin build` 校验全部调它，三处白名单删除。`file` 兜底改为 `builtinFallbacks` **数据表**（`kind → capabilitySpec`），`buildCatalog` 末尾按表补齐；`session` 的 root 注入改判 `inst.Root != ""`（声明式事实，与 kind 无关）。
  5. **`plugin init` 对任意 kind 生成可直接 build+test 的骨架**：未知 kind 也生成通用 `Invoke` 骨架（能力名 `<kind>.<kind>`、开放入参 schema、通用 `Invoke` 测试）；同时修掉三处**存量模板缺陷**——`go.mod` 写成 `require … 0.2.0`（Go 版本必须 `vX.Y.Z`，生成即非法）、`main_test.go` 断言引用早已随 ADR-041 删除的 `HasDBQuery`/`HasMQConsume`/`HasFileRead`、db/mq/file 三种实现只写了语义方法却**没实现 SDK 唯一要求的 `Invoke`**（生成即编译失败）。
- **否决**：① 在宿主保留「file 特判 + 其他 kind 逐个加分支」——那正是要消灭的模式；② 用 `kind` 反推边界（`if kind=="file"` → path）——边界是插件的语义，宿主反推等于替插件做判断（§6.1.1）；③ 让 `array` 元素一律按 string 透传——违反「不静默降级」，且让 `items.type` 成为装饰；④ 保留三处 kind 白名单「兼容期」——白名单本身就是天花板，`cache` 已被放水说明它不可维护。
- **代价**：① `Validate` 新增两组声明校验，旧 manifest 若声明了不属于 capabilities 的写能力会被拒——本仓 10 个插件均已同步声明，无存量破坏；② `boundaries` 只支持 `root`，新增边界来源要写 ADR（刻意收紧，避免声明语义无边界扩张）；③ `plugin init` 模板重写后，旧生成项目与新模板不同构（模板非契约，不影响已安装插件）。
- **迁移面**：9 个能力插件（db-file/db-postgres/db-mysql/db-oracle/db-redis → `db.write`；mq-kafka/mq-mqtt → `mq.publish`；file-sftp → `file.write,file.delete` + `boundaries{path,root}`；cache-memory → `cache.set,cache.del`；echo 两者皆无）已全部声明；部署后 `plugin show` 可如实读出。
- **实测（真机）**：
  - `loom plugin init --kind {db,mq,file,demo,vector}` 五个骨架全部 `go test ./...` ok、`go build` exit 0（含两个全新 kind）。
  - 自定义 `demo:mem` 插件（kind 全新）：`loom demo transform --tags alpha --tags beta --meta '{"k":1,"n":[2,3]}' --path ok.txt` 返回 `{"tags":["alpha","beta"],"meta":{"k":1,"n":[2,3]},"path":"<root>/ok.txt"}`——array 还原成数组、object 还原成对象、path 被归一化进 root。
  - 同一能力 `--path ../../etc/passwd` → `PATH_VIOLATION`(exit 3)，判定来自 manifest 的 `boundaries` 声明，宿主代码里没有 `kind == "file"`。


### ADR-044 出参对账：声明与实现的漂移在运行期自己暴露（进 `warnings`，不改 exit code）

- **背景**（docs/10 §3.3）：ADR-041 删掉 `outschema.go` 后，出参契约完全由 manifest 的 `output_schemas` 声明，而真实返回由插件实现决定。声明与实现是**两份事实**，且没有校验——`limit` 死参数就是靠人工比对才发现的。离线也没法为每个驱动造真实后端，所以「每插件 golden 测试」这条路对 7 个需要外部服务的插件不成立。
- **决策**：新增 `internal/schemacheck`，宿主在**每次成功 `Invoke` 之后**把真实 `result` 与 `output_schemas` 对账，差异追加进信封的 `warnings`：
  1. schema 声明 `type:object` 而 result 不是对象 → 报；
  2. `required` 键在 result 里缺失 → 报；
  3. result 出现 `properties` 未声明的键 → 报（`additionalProperties:true` 除外）；
  4. 共有键的顶层类型不符 → 报；
  5. `properties` 为空视为「未声明形状」，跳过 3、4（不虚构约束）。
  **只进 `warnings`，不改 `exit_code`、不拦截结果**：真实结果才是权威，声明错了要修声明。这是诊断信号，不是门禁。
- **类型判断用反射**：插件返回值经 gob 解码可能是 `[]string`、`map[string]string` 等 Go 原生类型，类型断言 `.([]any)` 会误报（首版即被真实 `db.query` 的 `columns:[]string` 打出来，已留 `TestCheckGoNativeTypes` 回归）。
- **否决**：① 对账不一致就失败——把「声明写错」升级成「业务失败」，违反「不替 agent 决策」；② 引入完整 draft-07 校验库——体积与依赖方向都不划算，且它同样要处理 Go 原生类型宽化，属于小缺口而非整套能力；③ 只在 `--debug` 开关下对账——「自动」必须默认生效，开销是 O(键数) 的 map 遍历。
- **代价**：每次成功调用多解析一次 output schema（微秒级）；`warnings` 可能变长；schema 本身非法时也会报一条诊断（不 panic）。
- **实测**：`db.query`/`db.schema`（SQLite）→ `warnings:[]`；故意从 `demo` 插件声明里删掉 `tags` 而实现仍返回 → `warnings:["result 出现未声明键 \"tags\""]`，`exit_code` 仍为 0；恢复声明后回到 `[]`。
- **与 3.3 的关系**：这解决了「漂移会被看见」，但**不替代**插件侧 golden 测试（前者是运行期观察，后者是提交前门禁）。对需要外部服务的插件，运行期对账是目前唯一可用的覆盖。

### ADR-045 声明变厚：`enum`/`default` 入参元数据 + 多边界参数 + 数组边界

- **背景**：ADR-043 把写路径、边界、kind 全部退化为声明后，`config_schemas` 仍只能表达"类型 + required"。三处表达不了：
  1. **取值集合**——`db.query` 的输出格式、MQ 的确认模式、S3 的 ACL，驱动本身只接受有限几值，声明里写不出来，agent 只能靠试错；
  2. **一条能力只有一条边界参数**——批量能力（`file.copy` 的 source+target、S3 的 src/dst bucket path）需要两条；
  3. **边界参数只能是标量**——批量路径（多 key 批量删除/上传）无法逐元素判定。
- **决策**：
  1. `config_schemas[k]` 支持 `enum`（非空字符串数组）与 `default`（标量）。`enum` 由宿主在 `run` 里做**成员判断**，违规 → `BAD_ARGUMENT`，message 带上声明的集合本身；`default` **只写进 help，不注入参数**——`default` 是文档，不是行为，宿主不替调用方补值（§2.1）。
  2. `registry.Boundary` 从单条变列表：`capabilitySpec.boundaries`，宿主逐条 `enforceBoundary`。同一 `(capability, param)` 重复、或"全 kind + 具体能力同参数"→ manifest 校验失败（生效顺序不得由声明顺序决定）。
  3. 边界参数可以是数组：`[]string`/`[]any` 逐元素 `pathroot.Within`，**任一越界即整批拒绝**（边界语义是"整批都在 root 内"，不做部分放行）；非字符串元素 → `BAD_ARGUMENT`。
  4. manifest 自洽校验（`registry.Validate`）：`enum` 非空、元素为字符串、只挂 `type:string` 或 `array<string>`；`default` 必须是标量，且声明 enum 时必须是字符串（会参与集合校验）。
- **为什么 enum 不算"替用户把关"（§1.1）**：集合是**插件自述的目标系统约束**，不是宿主发明的白名单。宿主只做成员比较，与"驱动支持什么就支持什么"同一条逻辑——声明里没写 enum 的能力，宿主一个判断都不加。
- **否决**：
  - ① 完整 draft-07 校验器——体积与依赖方向不划算，且对 `enum` 之外的约束（`pattern`/`minLength`）目前没有真实驱动在要求；
  - ② `default` 自动注入——等于宿主替调用方决定参数，与"不静默补值"冲突，而且会让"传没传"变得不可观测；
  - ③ 边界数组"部分放行"（合法元素照做、越界元素跳过）——那会把声明式边界变成过滤器，越界不再是错误。
- **顺带修的真实噪音**（ADR-044 的补充规则）：ADR-044 对账把 `null` 当类型不符，导致每个未提供的可选参数在每次调用里都产生一条 warning。现改为：`null` 视为「未提供」（schema 显式 `type:null` 时除外），`required` 键给 `null` 仍算存在。
- **代价**：`enum` 校验多一次 map 遍历（微秒级）；边界由 1 条变 n 条，审计 `boundary_deny` 事件可能多条（每条都是真实拒绝理由）；`null` 放宽意味着"插件真的返回 null 冒充 array"不会被抓到——这属于插件语义错误，归插件测试，不归对账。
- **实测**（`demo:mem` 插件，自定义 kind）：
  - `--help` → `--mode string  写入模式 (可选: fast|safe) (default: safe)`
  - `--mode turbo` → `{"ok":false,"error":{"code":"BAD_ARGUMENT","message":"--mode 取值 \"turbo\" 不在声明的 enum 集合 [fast safe]"},"exit_code":2}`
  - `--paths a.txt --paths sub/b.txt --path ok.txt` → `paths` 两项都归一化为 root 内绝对路径，`warnings:[]`
  - `--paths ../../etc/passwd` → `PATH_VIOLATION`，整批拒绝，`exit_code:3`

### ADR-046 自省与命令树同源：`loom schema` 承载完整声明面

- **背景**：`loom schema` 与动态命令树各自扫了一遍 config + manifest（`serviceCatalog` 一份、`buildCatalog` 一份）。ADR-043/045 让声明面变厚之后立刻出现三处漂移：
  1. `plugin show` 回读 `write_capabilities`/`boundaries`/`output_schemas`，`schema plugin <ref>` 没有——同一个 manifest 两种视图；
  2. 内建兜底能力（`file.open/write/delete`）在命令树里存在，`loom schema file.open` 却报 `unknown capability`；
  3. `schema` 里看不出某能力是不是写路径、有没有边界参数——agent 只能靠猜。
- **决策**：
  1. `serviceCatalog` **直接复用 `buildCatalog`**：命令树与自省是同一份目录的两种投影，不是两个扫描器。
  2. `capabilitySpec` 记录来源插件 `plugin`，`catalog` 记录 `capInstances`（能力 → 可用实例），自省视图因此不再二次扫描。
  3. `serviceSchema` 增三个字段：`audit_class`（`read`/`write`）、`boundaries`（`[{param,source}]`）、`plugin`（能力来源 `kind:driver`）。`schema plugin` 补齐 `output_schemas`/`write_capabilities`/`boundaries`，与 `plugin show` 字段集对齐。
- **为什么叫 `audit_class` 而不是 `write`**：ADR-027 禁止在自省里出现授权字段，`write` 会被 agent 读成"我有权写"；`audit_class` 只回答"这次调用会不会进 write 审计"，那是宿主**确定知道**的事实。
- **否决**：① 给 schema 加 `writable`/`readonly`——把审计分类伪装成权限，ADR-027 已下线；② 保留两份扫描、仅逐字段同步——同步靠人记，必然再次漂移（这次就是）；③ 让 `schema` 启动插件取真实能力——20s+ 且声明面本来就在 manifest 里。
- **代价**：`schema` 现在会列出"插件未安装的兜底能力"（`instances: []`）。这比以前报 `unknown capability` 更准确：命令确实存在，缺失的只是插件/实例，调用会得到 `PLUGIN_UNAVAILABLE`。
- **实测**：`loom schema file.write` → `audit_class:"write"`、`boundaries:[{"param":"path","source":"root"}]`、`instances:[]`；`loom schema db.query` → `audit_class:"read"`、`plugin:"db:file"`、`instances` 含 `local` 与 `neon`；`loom schema plugin file:sftp` 返回 `write_capabilities:["file.write","file.delete"]` + `boundaries:[{param:"path",source:"root"}]`。

### ADR-047 `plugin init` 骨架本身是契约：新插件从第一行起就是正确形状

- **背景**：ADR-041/043/044/045/046 把声明面做厚之后，"新增一个驱动零宿主改动"成立的前提变成：作者必须在 manifest 里写对 `config_schemas` / `output_schemas` / `write_capabilities` / `boundaries`，否则宿主不会报错（声明缺失 = 该能力没有声明面），但 agent 会拿到一个"能跑却不可自省、不可对账"的插件。靠文档约定"你要写这些字段"是纪律，不是机制；而 `plugin init` 生成的骨架此前恰好把这几处留空（`output_schemas` 从未赋值、`write_capabilities`/`boundaries` 缺失、入参只示范了 `string`），即**脚手架在示范错误形状**。
- **决策**：
  1. **骨架生成即合规**：`.go` 文件写出前统一过 `go/format.Source`，`go.mod` 的 `go` 指令取宿主自身版本（`runtime.Version()` 去 `go` 前缀）。"生成的东西 gofmt 干净、能在作者这台机器上直接 `go test`"是机制不是纪律；写死版本号在工具链升级后会变成过期声明，高于本机时还会触发 `GOTOOLCHAIN` 下载（离线环境直接失败）。
  2. **`buildManifest()` 是脚手架的唯一事实源**：`plugin validate` 打印的 manifest、`main_test.go` 的对账基准，都读同一个函数返回值；manifest struct 注释写明"这些字段是机制不是文档：写了才生效"。
  3. **骨架按 kind 示范完整入参类型面**：`array<string>`（db.query 的 `args`、file 的批量 path）、`object`（mq.publish 的 `headers`、自定义 kind 的 `meta`）、`enum`（`format`/`if_exists`/`ack_mode`）、`default`（`offset`/`max_bytes`/`max_messages`）。作者照抄骨架即得到 ADR-045 的全部表达力。
  4. **骨架自带插件侧 golden 对账**：`main_test.go` 的 `TestOutputSchemasMatchInvoke` 遍历每个能力 Invoke，断言 `output_schemas` 的 `required` 键齐全、无未声明键；`TestHostInvoke` 覆盖全部能力可调用。这就是 ADR-044 的插件侧门禁，从骨架第一天生效，而不是等宿主运行期在 `warnings` 里发现漂移。
  5. **`write_capabilities` / `boundaries` 按 kind 预置**：db=`db.write`、mq=`mq.publish`、file=`file.write`/`file.delete` 各带 `path`/`root` 边界；自定义 kind 留空（边界取决于该 kind 的路径语义，作者必须自己想清楚，脚手架不替他猜）。
  6. **`Connect` 判据放宽为"连接所需至少给了一样"**：`dsn` 或 `params` 非空即可。原骨架要求 `dsn` 必填，对 file/对象存储类 kind 是错误示范；且 instance 的 `root` 是**宿主的声明式边界**（进 `params`，pathroot 判定在宿主），插件既看不到也不需要它。
  7. `plugin.example.yaml` 重写为完整声明面示例（`sdkVersion` 用常量、`write_capabilities`/`boundaries`/`enum`/`default` 带注释）。
- **否决**：① 继续用 `fmt.Sprintf` 拼模板——生成的 Go 代码本身含 `%v`/`%q`，要一路 `%%` 转义，可读性和正确性双输，改用占位符替换（`phKind`/`phDriver`/… 常量）；② 让 `plugin init` 跑一遍 `go vet` 再交付——脚手架只需保证"格式合规 + 声明面完整"，编译验证属于作者的第一步 `go test`，宿主不该在 init 里调外部工具链；③ 用 `output_schemas` 只填占位 `{type:object}`——空壳声明会让对账形同虚设，宁可让骨架示范真实字段。
- **实测**（`loom.exe plugin init --kind <k> --driver sk`，五种 kind 各在干净目录生成后 `go mod edit -replace` + `go mod tidy`）：
  - `db / mq / file / demo / vector`：`gofmt -l .` 全部为空、`go vet ./...` 退出码 0、`go test ./...` 全部 `ok`；
  - 漂移验证：把 file 骨架 `file.open` 返回的 `"trunc": false` 改成 `"truncated"` → `go test` 报 `file.open: result 缺少 required 键 "trunc"` 与 `出现未声明键 "truncated"`，FAIL；复原后 ok；
  - 端到端（`file:sk` 骨架 build + install，instance `fsk` 仅配 `root`、无 `dsn`）：`file open --help` 显示 `--max-bytes (default: 1048576)`、`--offset (default: 0)`（`scalarText` 修掉了 `1.048576e+06` 的科学计数法）；`file open --instance fsk --path ok.txt` → `ok:true`（不再因 `dsn` 缺失/被当凭据引用报 `CREDENTIAL_NOT_FOUND`）；`--path ../../etc/passwd` → `PATH_VIOLATION` exit 3；`loom schema file.write` → `audit_class:"write"` + `boundaries:[{"param":"path","source":"root"}]` + `plugin:"file:sk"`、`instances:[]`。
- **代价**：宿主引入 `go/format`，体积 6.21 MiB → 6.85 MiB（当时在 10MB 门禁内；该门禁已由 ADR-085 撤销）。这是"生成即合规"换来的唯一确定成本；若将来体积吃紧，替代方案是模板手写缩进并保持与 gofmt 一致（需一条 golden 测试盯住），而不是把格式化留给作者。
- **边界**：骨架只示范**形状**，不示范业务语义。`impl.Invoke` 各分支返回 mock 空值——作者必须自己替换；`output_schemas` 与 mock 返回值的一致性由骨架自带测试保证，一旦作者改实现而忘改声明，插件自己的 `go test` 就会红。

### ADR-048 安装期的两份声明对账：`plugin.yaml` ↔ 二进制 manifest

- **背景**：一个插件有**两份**描述自己的声明面，且两份都有不可替代的存在理由：
  - `plugin.yaml`（作者手写）：`plugin build` 据 `kind`/`driver` 决定二进制文件名，`plugin install` 据此定位产物；
  - 二进制内 manifest（`buildManifest()` 返回值，ADR-041）：`index.json`、动态命令树、`loom schema`、出参对账全部只读它。

  问题是 ADR-047 把 manifest 做厚之后，作者可以只改一处：改了 `main.go` 的 `Capabilities` 忘了 `plugin.yaml`（或反过来），`plugin install` 仍然成功——于是 `index.json` 说一套、命令树说另一套、作者手里的 yaml 说第三套，**没有任何一处会报错**。更危险的是 `Kind`/`Driver`：登记进 index 的值取自 manifest，而二进制文件名取自 yaml，两者不一致时能把两个不同插件登记成同一个名字。
- **决策**：在**安装**这一步对账（两份声明必须一致、二进制已存在、且错的代价在这一刻被永久化的唯一时刻）。比较项固定为四项身份事实 + 能力集合：
  1. `kind` + `driver`（二进制命名与路由键）；
  2. `version`（要登记进 `index.json` 的值）；
  3. `sdkVersion`（握手；宿主兼容性检查之外再加一条 yaml↔manifest 一致）；
  4. `capabilities` **集合**（顺序无关；差异以"仅在 plugin.yaml X / 仅在 manifest Y"报告，而不是笼统"不匹配"）。

  `description` / `binary` / `apiVersion` 是构建期元数据，manifest 里没有对应字段，不参与对账。不一致 → `MANIFEST_MISMATCH`（exit 4），**不复制二进制、不写 `index.json`**（fail-closed，与 I8 同型处置）。
- **为什么不在 `plugin build` 里查**：build 时二进制还不存在——它正是 build 的产物，没有可对账的第二方。install 是第一个"两份声明同时可见"的时刻。
- **为什么不是删掉一份**：删 yaml → 构建前无法定位产物名与版本；删 manifest → 运行期就没有自述声明面（ADR-041 的前提）。两者职责不同（构建期命名 vs 运行期自述），所以 DRY 的正确处置是**在汇合点对账**，而不是合并成一个。
- **否决**：① 让 `loom schema` / 命令树在运行期发现不一致——那时 index 已被污染，agent 拿到的是"能跑但两套说法"的插件；② 只比对 `capabilities`——最危险的是 `kind`/`driver` 错配；③ 让宿主反过来读 yaml 当运行期事实源——破坏 I10（manifest 自述）与插件可独立分发的前提。
- **实测**（`file:sk` 骨架，二进制 manifest：`0.1.0`，能力 `file.list,file.open,file.write,file.delete`）：
  - yaml 改 `version: 0.2.0` → `{"code":"MANIFEST_MISMATCH","message":"version: plugin.yaml=\"0.2.0\" manifest=\"0.1.0\""}` exit 4（已装二进制未被覆盖）；
  - yaml 追加 `- file.stat` → `{"code":"MANIFEST_MISMATCH","message":"capabilities: 仅在 plugin.yaml file.stat"}` exit 4；
  - 复原 yaml → `install` 回到 `ok:true`、`plugin:"file:sk"`、`version:"0.1.0"`。
- **单测**：`internal/cli/plugintool_test.go::TestReconcileManifest`——一致（含顺序不同）、kind/driver、version、sdkVersion、两侧单向多余能力共 6 组，断言差异串含具体字段名。

### ADR-049 `status` 对账 index.json ↔ 插件目录：登记事实与物理事实的偏差必须可见

- **背景**：插件"存在"有两处登记事实——`index.json`（`kind/driver/version/sha256`，宿主登记）与插件目录里的实际文件（物理事实）。两者都有不可替代的理由：index 提供脱敏元数据与 spawn 前完整性校验（06 §3），目录提供执行体、且用户手拷/手删都极自然。但 `status` 此前**只**沿 config 的 instance 扫二进制，从不读 index——于是三种偏差完全不可见：
  1. **missing**：index 登记了，文件被删（`plugin install` 后手动清理、或从别机同步 index）；
  2. **orphan**：文件在目录、index 无登记（手工拷入）→ 该插件**永远不会经过 spawn 前哈希校验**，06 §3 对它形同虚设；
  3. **sha256_mismatch**：文件被重编译覆盖却没走 `plugin install` → 登记哈希与磁盘不符，完整性校验本该拒绝拉起。
  本机实测就撞上了第 2 种：`plugins/` 里 12 个 exe，`index.json` 只登记 2 个（`demo:mem`、`file:sk`），其余 10 个是历史手工部署——**这个事实在此之前没有任何命令能看见**。
- **决策**：`status` 增加 `registry` 段与对账告警，只读不改：
  ```json
  "registry": {"registered":2,"on_disk":12,"consistent":false,
               "missing":[],"orphan":["loom-plugin-echo-echo.exe", ...],"sha256_mismatch":[]}
  ```
  偏差同时进 `warnings`（一句一条，带修复动作提示：`plugin install` 重登记 / `plugin uninstall` 清登记），**不改 `exit_code`**（与 ADR-044 同型：自省命令如实报告，判定交 agent）。
- **为什么是 status 不是 doctor**：`doctor` 回答"环境能不能用"（config 可读、目录存在、实例的二进制可发现），是**前置条件**检查；本条问的是"登记与实际是否一致"，是**状态**。混进 doctor 会让"环境坏了"与"历史遗留不干净"两种语义互相污染。
- **为什么宿主不自动修复**：删孤儿文件、补登哈希都是**有副作用的写**，且"这个 exe 是谁、能不能删"宿主不知道（AGENTS §1.1：不替用户决策，做不到就报错）。`Reconcile` 是纯读函数，修复动作由人/agent 显式发起。
- **诚实的边界（明确不做）**：
  - **不认 `PATH` 里的插件**：`registry.Find` 会 PATH 兜底，但 index 登记的是 `Binary` 文件名，跨目录比对没有意义；因此 `on_disk` 只统计插件目录。
  - **不校验未登记哈希的条目**：旧条目 `sha256: ""` 跳过（向后兼容），不把"没登记"伪造成"不符"。
  - **不解析二进制 manifest**：`status` 已对 config 里的实例做 `ReadManifest`（需要 spawn），但目录里未被任何实例引用的孤儿只按**文件名**识别，不为它拉起进程——一次 12 个进程的 status 不可接受。
- **文件名识别规则比 `plugin.yaml` 的 driver 规则更窄**：kind/driver 段**不允许 `.`**。`loom-plugin-x-y.exe.bak`、`loom-plugin-x-y.old` 这类副本在用户目录里几乎必然出现，把噪声算进 orphan 会训练人忽略告警——那比不告警更糟。
- **实测**（本机，真实 `~/.loom`，全部扰动事后复原）：
  - 基线：`{"registered":2,"on_disk":12,"consistent":false,"orphan":[10 项]}`（真实遗留）；
  - 拷入 `loom-plugin-zz-orphan.exe` → orphan 增 1，warnings 报"11 个插件二进制未登记"；
  - 移走 `loom-plugin-file-sk.exe` → `missing:["file:sk loom-plugin-file-sk.exe"]`，warnings 报"index 登记了 1 个插件但磁盘上没有文件"；
  - 用另一插件覆盖 `file-sk.exe` → `sha256_mismatch:["loom-plugin-file-sk.exe index=d1713602a513 disk=a3a782531ddf"]`；
  - 复原后 `missing=0`、`sha256_mismatch=0`（orphan 仍 10，是真实状态不是扰动）。

### ADR-050 信封自带 `envelope_version`：契约演进可被 Agent 判别

- **背景**：信封是 agent 唯一解析的契约（03 §2），但此前没有任何"这份信封属于第几代 schema"的标记。后果是：将来任何形状变化（哪怕只是把 `metrics.duration_ms` 拆成三段）在 agent 侧都只能表现为"字段不见了"，与插件崩溃、宿主 bug、被代理改包无法区分——agent 只能防御性解析，或者干脆不解析。
- **决策**：信封顶层增加常量字段 `envelope_version`（int，本版本恒为 `1`，位于 `ok` 之前）。
  - 语义：**信封形状代号**，不是宿主版本，也不是能力版本；
  - 递增条件只有一个：**破坏性形状变更**（§6.2：删字段/改名/改类型/改语义）。新增字段、新增 error.code、新增能力**不递增**（§6.1 兼容新增）；
  - 实现单点：`envelope.normalize()` 统一置值（所有构造器与降级路径因此都被覆盖），`Write` 的 marshal-失败兜底字符串同样携带该键。
- **为什么不是别的东西**：
  - 用宿主 `version`（SemVer）代替 → 发布节奏与契约节奏不同步，agent 还得实现范围比较；
  - 单独一行 header → 破坏"stdout 只有一行信封"（I1/N1）；
  - 每个能力各自版本 → 能力签名已由 manifest 的 `capabilities`/`config_schemas`/`output_schemas` 自述（ADR-041），再来一层是第二份真相。
- **代价**：一个顶层 int 键（恒定出现，不占可变长度）；golden 快照需同步；agent 若忽略该键，行为与今日完全一致（纯向后兼容新增）。
- **实测**：`loom version` / `loom schema db.query` / echo 信封首行均为 `{"envelope_version":1, ...}`；`go test ./internal/cli -run 'TestEnvelopeVersion|TestGoldenFiles'` 覆盖恒在且为 1。
- **否决**：让 agent 通过"字段是否存在"猜测代数——那正是本次要消除的隐性契约；只在文档里写版本号而不在信封里带——agent 读不到就等于没有。


### ADR-051 `plugin adopt`：从物理事实反补登记事实（哈希基线可修复）

- **背景**：ADR-049 让 `status` 能看见 `orphan`（文件在目录、`index.json` 无登记），但**看见**不等于**可修**。本机实测的 10 个孤儿插件就是活例：它们是历史手工部署的，既没有源码目录（`plugin install --dir` 用不了，那条路径要求 `plugin.yaml`），也没有哈希登记——于是 06 §3 的"spawn 前校验二进制"对它们**从未生效**，被替换只有靠人肉比对才发现。缺的是一条"从已部署产物回到登记表"的路径。
- **决策**：新增 `loom plugin adopt [<kind:driver>|--all] [--dir <plugin-dir>]`，为已部署但未登记的二进制建立哈希基线。
  - **唯一能对账的身份事实是"文件名 ↔ manifest 自述"**：adopt 没有 `plugin.yaml`（那属于 install 的输入），所以它把 `BinaryName(m.Kind, m.Driver)` 与磁盘文件名相比。不做这一步，一个改名过的二进制就能把 index 里的 `kind:driver` 键顶掉。
  - **三条裁决**（`adoptSkip`，纯函数，可单测）：身份不符 → 拒；`sdk_version` 与宿主不符 → 拒（不登记跑不起来的插件）；已登记 → 哈希一致算"无事可做"、哈希不同**拒绝**（那属于"该重装"，install 会重新对账 yaml ↔ manifest，信息量更大），`sha256:""` 的旧条目**允许补基线**（那正是它最没保护的场景）。
  - **幂等**：重复跑 `adopt --all` 全部落 `skipped`，不产生新写入。
- **adopt 登记的是什么**：登记**当下这个文件的内容哈希**。它不证明来源可信（06 §3 已明说哈希不是签名，恶意插件与宿主同权限时仍可改 index 与二进制）——它只建立一个"此后不许悄悄变"的基线。因此 adopt 的价值是可测量的：**它让原本完全不受校验的那批插件进入校验范围**（实测篡改 `db:file` 的 exe 后，`db query` 立刻被拒：`PLUGIN_UNAVAILABLE ... sha256 mismatch (index=…, disk=…)`，而 adopt 之前同一篡改不会被发现）。
- **为什么不做成 `install --force`**：`install` 的语义是"从源码安装并**校验**产物"，它的输入是 `plugin.yaml`；把"无 yaml 的补登记"塞进去会让一条命令有两种前提（有/无 yaml）和两套校验强度，agent 无法从命令名预判。职责分开：install = 源码 → 部署（强校验），adopt = 部署 → 登记（弱校验但幂等）。
- **为什么不做成"自动修复"**：`status` 发现 orphan 就自动 adopt 看似省事，但那等于宿主**替用户承认**一个来路不明的二进制为"正式安装"。是否接纳一个文件，是人的决定（与 AGENTS §1.1 不替用户决策同源）。
- **实测**（本机真实 `~/.loom/plugins`，12 个 exe / 2 个登记）：
  ```json
  {"ok":true,"command":"plugin.adopt","result":{"dir":"C:\\Users\\Administrator\\.loom\\plugins",
   "adopted":[{"plugin":"cache:memory","version":"0.1.0","sha256":"29e10a323ebd…"}, …共 10 项],
   "skipped":[{"plugin":"demo:mem","reason":"已登记且哈希一致"},
              {"plugin":"file:sk","reason":"已登记且哈希一致"}]},"exit_code":0}
  ```
  采纳后 `loom status` → `consistent=true, registered=12, on_disk=12, warnings=[]`；再跑一次 `adopt --all` → `adopted=0, skipped=12`（幂等）。
- **反面验证**：把 `loom-plugin-echo-echo.exe` 拷成 `loom-plugin-foo-bar.exe`，`adopt --all` → `skipped: "文件名与 manifest 不符：应为 loom-plugin-echo-echo.exe（manifest 自述 echo:echo）"`，`adopted=0`；该文件随后仍被 `status` 报为 orphan（拒绝不等于删除，宿主不擅自清理）。

### ADR-052 插件声明体检：`loom plugin check` 只读报告，宿主仍然只做闸门

- **背景**：ADR-047 让 `plugin init` 生成的骨架本身成为契约，ADR-048 让安装期对账 `plugin.yaml` ↔ 二进制 manifest。缺的是**装之前**那一步：作者想知道"我的声明是否互相兑现"，现在只能真的装一次、再从 `status` / `loom schema` 的异常里倒推。更麻烦的是**静默失效**——例如 `boundaries` 声明了 `param: path`，但该能力的 `config_schemas.properties` 里根本没有 `path`：插件能装、能调，边界声明却永远不会被触发，声明与效果脱节且没有任何一方报错。
- **决策**：新增只读子命令 `loom plugin check [--dir ./mydb] [--strict]`（04 §7）。
  - 检查项固定八类：`manifest-validate`（`validate` 可读且 `Validate` 通过）、`sdk-version`（与宿主 `types.SDKVersion` 相等）、`yaml-manifest`（复用 ADR-048 的同一条对账规则）、`capabilities`（汇总 `<kind>.<name>`）、`input-schema` / `output-schema`（覆盖缺口只 **warn**，因为 03 §4.2 明确允许省略）、`boundary-param`（边界参数必须在**适用能力**的 `properties` 中声明，否则 **fail**：声明存在但永不生效）、`write-audit`（汇总写能力审计分类）。
  - 规则唯一住处是 `internal/registry` 的 `Manifest.Audit() []Issue`：manifest 语义只有 registry 一个来源；`internal/cli` 只做聚合与信封，不新增判断。
  - **默认只报告**：`ok=true`、exit 0，`result.checks` 逐项给 `pass|warn|fail`——与零号原则一致，判断权留给作者；`--strict` 才在 `failed>0` 时以 `MANIFEST_MISMATCH`(4) 失败退出，供 CI 当闸门。
  - 运行期行为**零变化**：宿主加载 manifest 仍只跑 `Validate`，Audit 不参与任何拦截。
- **为什么不是别的**：
  - 把 `boundary-param` 并入 `Validate` → 会让既有插件在宿主升级后突然装不进去（行为破坏），而这条规则只说明"声明有没有效"，不该升格为安装闸门；
  - 让 check 顺便真调一遍能力 → 会执行 `DROP`/写文件等真实副作用，与"只读"冲突，也把体检变成一次未声明的写操作；
  - 宿主在运行期替作者判断"这条声明可疑" → 第二真相 + 越界（§1.1：宿主不判断该不该做）。
- **代价**：一个只读命令 + 若干诊断文本；不新增任何契约字段（信封形状不变）。作者忽略它，行为与今日完全一致。
- **实测**（本机，2026-11-30，`dist\consistency\loom.exe`，临时目录内放 file-sftp 已构建二进制 + `plugin.yaml`）：
  - 一致时：`failed=0 warned=0`，8 项全 `pass`，`duration_ms≈2916`（首次含 spawn），exit 0；
  - `plugin.yaml` 多写一个 `file.stat`：`yaml-manifest fail: capabilities: 仅在 plugin.yaml file.stat`，仍 `ok=true` exit 0（报告模式）；
  - 同一目录加 `--strict`：`ok=false`、`error.code=MANIFEST_MISMATCH`、exit 4，message 为 `1 项检查未通过: yaml-manifest: …`；
  - 单测覆盖边界失效两种形态：声明了能力但入参里没这个 param、能力压根没有入参 schema（`go test ./internal/registry -run TestAudit`）。
- **否决**：把体检塞进 `status`（status 是**运行时**视图，装之前没有 index 项可查）；让 check 顺手修复目录（修复是 `install` / `adopt`（ADR-051）的职责，check 一旦写盘就不再可安全重复执行）。

### ADR-053 登记元数据 ↔ manifest 自述：第三处漂移，顺手比掉

- **背景**：`index.json` 里的 `version` / `sdk_version` 是 `install`/`adopt` 那一刻从 manifest **抄下来的快照**，而插件真正的版本只有 spawn 时读 manifest 才知道。于是存在第三种漂移（前两种是 ADR-048 的 yaml↔manifest、ADR-049 的 index↔磁盘）：
  - `install` 之后二进制被别的版本替换、哈希又恰好重登（或旧条目 `sha256:""` 不校验）→ index 说 `0.1.0`，二进制是 `0.2.0`；
  - 手工改 index 排障后忘了改回。
  这类漂移不会让任何调用失败，只会让 `status`/`plugin show` 的版本信息永久失真——而 agent 正是靠它判断"我面对的是哪个插件"。
- **决策**：`status` 在**已经为实例 spawn 过**的那批插件上顺手比对 `version`/`sdk_version`，差异进 `registry.manifest_drift` 与 `warnings`（不改 exit code）。格式两侧都给，因为"登记表说 A、二进制说 B"两句话同等重要：
  ```
  "manifest_drift": ["db:file index=0.9.9/0.2.0 manifest=0.1.0/0.2.0"]
  ```
- **覆盖率的诚实边界**：只比 `probes` 里有的 ref，即**被实例引用过的插件**。不为对账额外启动进程——ADR-049 已明确拒绝"为 12 个孤儿各起一次 validate"的开销；没有实例引用的插件，其真实版本无从轻量获得，报告里也不假装覆盖。这一点写进函数的文档注释，而不是留给读者猜。
- **顺带的性能修正**：`probes` 同时是 manifest 缓存，多个实例引用同一插件时只 spawn 一次（原实现每个实例都 `ReadManifest`，本机 12 实例 ≈ 12 次进程启动）。
- **修复动作**：`adopt` 的裁决随之放宽一条——**哈希一致但 `version`/`sdk_version` 不同**时允许采纳（只刷新登记元数据，不动二进制）。这正是本 ADR 该被修的形态：文件没换过，登记表是旧快照。哈希不同仍拒绝（那属于"该重装"，install 的信息量更大）。
- **实测**（本机 `db:file` 二进制 0.1.0 / sdk 0.2.0）：
  - 把 index 里 `db:file.version` 改成 `0.9.9` → `manifest_drift: ["db:file index=0.9.9/0.2.0 manifest=0.1.0/0.2.0"]`，`warnings` 一条"1 个已引用插件的登记版本与 manifest 自述不符…（用 plugin install/adopt 重登）"；
  - `loom plugin adopt db:file` → `adopted=1`（`version=0.1.0`），随后 `status` 回到 `manifest_drift=0, consistent=true`；
  - 复原 index 后同样为 0——即"发现 → 修复 → 复验"三段都成立。
- **否决**：① 让 `status` 为全部已登记插件 spawn 取版本——12 个进程、秒级开销，且与"自省要便宜"冲突；② 把 index 的版本字段删掉、运行期一律以 manifest 为准——`install` 与 `adopt` 需要在不 spawn 的前提下登记（`index.json` 是静态可读的），删了它就没有"无需启动进程即可知道版本"的能力；③ 漂移直接报错（exit 非 0）——版本失真不影响任何调用，封杀它只会让 `status` 在历史遗留不干净时不可用。

### ADR-054 审计补齐读调用，结果事件带 `duration_ms` / `exit_code`

- **背景**：05 §4 只定义了三类触发点——凭据装载、**写**调用、边界拒绝。后果有二：
  - **读调用不可见**：`db.query` 是最常被调用的能力，却一条审计都不留。"谁在什么时候读了哪张表"无法回答；出数据泄露事故时，审计只能证明"没发生过写"，不能回答"发生过什么读"。
  - **结果事件没有可对账的指标**：`write_result` 的 detail 只有 `ok` / `failed: …`，没有耗时也没有退出码，无法证明"这次调用真的执行了 N 毫秒"，也无法与信封 `metrics.duration_ms` / `exit_code` 交叉验证——审计与信封各说各话。
- **决策**：
  1. **新增触发点④**：非写能力调用记 `invoke`（入口，detail 为能力与入参摘要）+ `invoke_result`（结果）。与写路径的 `write_invoke` / `write_result` 是同一对形状、各用一套事件名（写/非写不混用，读事件量不会污染写事件查询）。
  2. **结果事件新增两个结构化字段**：`duration_ms`（只算 `InvokeOn` 本身，不含拉起进程与建连——`invoke` 事件在时间轴上游，二者相减即可分出"插件慢"还是"进程/连接慢"）、`exit_code`（与信封同源，取 `envelope.ExitForError` 的映射）。
  3. **字段是 `*int` + `omitempty`**：缺失 ≠ 0。历史审计文件没有这两个字段，升级后 `loom audit verify` 必须原样通过——否则一次升级会让全部历史记录"集体变成被篡改"。
- **顺带修复的既有缺陷**：`tailHash` 只在"文件内部有 `\n`"时才解析最后一行，**只有一条记录的文件**（第一次运行只写了一行）取不到链尾 → 第二个进程追加的首条记录 `prev_hash` 为空，链被切断。修复后单条记录文件也能续链；`TestLegacyRecordStaysVerifiable` 用一条旧格式记录同时覆盖"兼容"与"续链"两件事。
- **为什么不是别的**：
  - 把耗时塞进 `detail` 字符串 → 不可机读，且 `detail` 的语义是"消息摘要"，塞进指标后两种事实互相挤压；
  - 给读另发明 `read_begin/read_end` 词表 → 与 `write_*` 重复，agent 要记两套；
  - 只在信封里给 `metrics`、审计不给 → 信封是"这次调用的答复"，审计是"事后追责的账本"，后者不能依赖前者存在（信封可能被丢弃、被改写）。
- **代价**：审计体积翻倍（每次能力调用 2 条）。**未解决**：轮转/上限仍未实现，长跑高频读会让 `audit.jsonl` 无界增长——轮转牵涉"删哪一段"的保留策略，需另写 ADR，已记入 09 §7。
- **实测**（本机，2026-11-30，`db:file`，`SELECT 1` 与不存在的表）：
  ```json
  {"event":"invoke","instance":"demo","plugin":"db-file","command":"db.query","detail":"db.query sql=SELECT 1 AS one",…}
  {"event":"invoke_result","…","detail":"ok","duration_ms":57,"exit_code":0,…}
  {"event":"invoke_result","…","detail":"failed: SQL logic error: no such table: nope (1)","duration_ms":2,"exit_code":1,…}
  ```
  `loom audit verify` 继续通过；同一次成功请求的信封 `metrics.duration_ms` 为 1555，与审计 57 的差额来自拉起进程与建连——这正好是"两个字段各测一段"的用途。

### ADR-055 出参在 wire 前统一规整（`types.Canonical`），gob 注册表不再是插件作者的记忆负担

- **背景**：出参的契约是"任意 JSON 值"（04 §4.2），但 `InvokeResult.Result any` 走 net/rpc/gob，而 gob 对 **interface 里的具体类型**要求显式注册（`sdk/types` 只注册了 `map[string]any` / `[]any`）。"合法 JSON"与"能上 wire"因此出现裂缝：`db.query` 的 `rows` 天然是 `[][]any`（`KEYS` / `LRANGE` 还是二维以上），`columns` 是 `[]string`，编码端直接拒绝——
  ```
  rpc: gob error encoding body: gob: type not registered for interface: [][]interface {}
  ```
  宿主只看到 `reading body unexpected EOF`，再被判成 `GENERIC`——**能力结果与错误原文一起丢失，且错误文本与真实原因毫无关系**（N16 的隐形失效）。09 §8.19 是首次真实发作，处置是"让 redis 插件自己把形状摊平成 `[]any`"。那是把 SDK 的实现限制转嫁给了插件作者：每写一个新插件、每多一个嵌套切片形状，都得靠人记住注册表——正是 §1.1 要消灭的天花板。
- **决策**：SDK 在**写进 wire 之前**统一规整，契约回到"任意 JSON 值"：
  1. `types.Canonical(v any) any` 递归重建容器——对象 → `map[string]any`、切片/数组 → `[]any`；`nil` 保持 `nil`（JSON `null` 语义不变）；`[]byte` 补注册并原样保留（信封侧再 base64）。
  2. 挂点在**发送侧**（编码前）：插件 `serve.Invoke` 写 `out.Result` 前调用一次。宿主→插件方向的 `params` 不规整——宿主 CLI 只产出 `[]any`/标量，目前没有缺口；真出现再按同一机制补（YAGNI）。
  3. 边界：标量数值类型原样透传（`int` 不会变 `int64`），结构体不规整（出参契约里没有 struct，遇到就让 gob 如实报错，SDK 不替插件"翻译"成 map 去掩盖类型错误）。
- **为什么不是别的**：
  - 继续"插件只写 `[]any`"（09 §8.19 的处置）→ 已经试过一次：规则只能靠文档和记性，第一次真连真实后端就崩，且第三方插件的新形状永远覆盖不到。
  - 把 `[][]any`、`[]string`、`[]map[string]any`…逐个 `gob.Register` → 打地鼠：第三个形状就要再注册一次，注册点随插件数量增长，等于把"传输层的通用性"退化成枚举表。
  - 让结果先过一遍 JSON（`Marshal`/`Unmarshal`）再上 wire → 多一次序列化，还顺手改掉数值类型与二进制字段语义（base64 字符串会被再当字符串处理一遍）。
- **代价**：每次调用多一次反射遍历（结果通常几十 KB，微秒级）；容器被重建一次（插件此后修改原 map 不再影响已返回结果——本来也要进编码拷贝，无实际语义差）。插件侧继续按 `[]any` 直出（`db-redis` 就是这么写的）属于"形状映射"，与本 ADR 的 wire 兜底是**分层**而非重复（AGENTS §6.1.1）。
- **实测**（本机，2026-11-30，miniredis 作 RESP 服务端；CI 用真实 `redis:7`）：修复前 `db query --sql "GET lo:ci"` → `GENERIC` + `reading body unexpected EOF`，插件 stderr 为 `gob: type not registered for interface: [][]interface {}`；加 `Canonical` 后 `"rows":[["hello"]]`、`KEYS lo:*` 四行、写通道 `affected` 1/2 均不变。`sdk/types` 的 `TestCanonicalMakesAnyJSONValueWireSafe` 先断言"未规整的 `[][]any` 必然编码失败"（防止有人把 `Canonical` 当冗余删掉），再断言规整后可 round-trip。

### ADR-056 module 身份对齐实际托管地址：SDK 变成真的可 `go get`（`github.com/waylondev/loom/sdk`）

- **背景**：三个 module 的 `module` 声明都写的是 `github.com/loom-cli/...`，而代码实际托管在 `github.com/waylondev/loom`。Go 的 module 解析要求 **import path 前缀 == 仓库地址**（或由 vanity import 提供 `go-import` 元数据），于是：
  ```
  go: github.com/loom-cli/loom-sdk@v0.2.0: invalid version: git ls-remote -q origin ... exit status 128
  ```
  实测 `git ls-remote https://github.com/loom-cli/loom-sdk` 匿名返回 404（该仓库不存在）。后果不是"文档没写清"，而是**第三方作者的第一个动作（`go get` SDK）直接失败**，只能靠 `replace` 指向别人本机的目录（09 §7 #10）。首发时把 `sdk/v0.2.0` 打成 tag 也没解决问题——tag 指向的 go.mod 里 module 声明仍是那条不存在的路径。
- **决策**：module 身份**一律改成真实地址**，不再维护一个实际上不存在的组织名：
  | module | 旧 | 新 |
  |---|---|---|
  | 宿主 | `github.com/loom-cli/loom` | `github.com/waylondev/loom` |
  | SDK | `github.com/loom-cli/loom-sdk` | `github.com/waylondev/loom/sdk` |
  | 第一方插件 | `github.com/loom-cli/loom-plugin-<kind>-<driver>` | `github.com/waylondev/loom/plugins/<dir>` |
  - SDK 随仓库打 `sdk/vX.Y.Z` tag（本次 `sdk/v0.3.0`，上一枚 `sdk/v0.2.0` 作废，因为它的 module 声明是旧路径），外部作者可以 `require github.com/waylondev/loom/sdk v0.3.0`，无需 replace。
  - 仓库内（宿主、12 个插件、`plugin init` 骨架）继续用 `require v0.0.0` + `replace => ./sdk` / `../../sdk`：**单一事实源留在工作树里**，本地与 CI 都不依赖"是否已经有个可用的 tag"，也让 monorepo 内的改动不需要先发版才能被自己引用。
  - 插件仍以**二进制**分发（`loom-plugin-<kind>-<driver>`），module 路径只是构建期身份，不承诺 `go get`；宿主同理（用户拿归档，不 `go install`）。
  - 契约面零变化：信封字段、退出码、能力名、错误码、manifest `sdk_version`（协议版本仍是 `0.2.0`）**都不动**。协议版本 ≠ module 版本。
- **为什么不是别的**：
  - **vanity import**（自建域名 + `go-import` meta）：要域名、HTTPS 托管、长期运维，收益只是"保住一个从没人用过的旧名字"；而旧名字的失效本身就是问题的一部分。
  - **另建 `loom-cli/loom-sdk` 镜像仓库**：两份 SDK 源码就是第二真相（AGENTS §1 DRY），还要额外的账号与同步流程；同步一停，外部作者拿到的就是旧代码。
  - **维持现状 + 写清楚的 replace 说明**：已在 09 §7 #10 里试过一轮——那不是可用分发，是"让每个新作者先做一次手工手术"。
- **代价**：一次全量 import 路径改名（74 个文件：11 个 `go.mod`、宿主与插件源码 import、`-X` 注入符号、CI 与发布脚本、docs）；`sdk/v0.2.0` 作废，需要重新打 `sdk/v0.3.0`；已经 clone 过的第三方仓库要改一行 import 前缀。对外可见行为无变化。
- **实测**：改名后宿主 `go build` / `go vet` / `go test ./...` 全绿，10 个插件 module 与 SDK 各自 `go test` 全绿；`sdk/v0.3.0` tag 上 `go get github.com/waylondev/loom/sdk@v0.3.0` 经 `goproxy.cn` 成功解析，外部最小 module 能编译并调用 `types.Canonical`（09 §8.25）。

### ADR-057 两条版本轴分离：module 版本管分发，协议版本管契约

- **背景**：ADR-056 之后 SDK 有了两个都叫"版本"的东西，而它们从来不是同一个事实：

  | 轴 | 载体 | 谁读它 | 现状 |
  |---|---|---|---|
  | **module 版本** | `go.mod` 的 `module` + tag `sdk/vX.Y.Z` | `go get` / `go mod tidy` / 代理 | `sdk/v0.3.0` |
  | **协议版本** | `types.SDKVersion` → 握手 `SdkVersion` RPC + manifest `sdk_version` | 宿主与插件在**连上时**比对 | `0.2.0` |

  宿主侧判定是**精确相等**（`plugintool_adopt.go`：`m.SDKVersion != types.SDKVersion` → 拒绝，`SDK_VERSION_MISMATCH`），不做区间兼容。一个按 v0.3.0 module 编译的插件，manifest 里写的仍是 `0.2.0` —— 这正是 `plugin init` 骨架注释里那句话的由来。不写清楚，接下来必然有人问"SDK 到底是 0.2.0 还是 0.3.0"，或者按直觉把两者绑在一起，于是改一句注释也要连带给宿主和 10 个插件发一次版。
- **决策**：两条轴**独立演进**，各自只有一个含义。

  | | module 版本（`sdk/vX.Y.Z`） | 协议版本（`types.SDKVersion`） |
  |---|---|---|
  | 何时 +1 | SDK 源码**任何**变化（含注释、内部 helper、文档修正），因为它只在分发层面标识"你拿到的是哪份代码" | 仅当**跨进程可见面**变化：信封字段集、能力名、错误码集合、`sdk/types` 中跨 wire 的类型或 `Canonical` 语义、握手字段 |
  | 谁需要跟进 | 没人。仓库内仍 `require v0.0.0` + `replace`（ADR-056），外部作者按需升级 | 宿主 + **全部 12 个插件**一起发版，`plugin adopt/check` 会拒绝不匹配者 |
  | 变更门槛 | 与普通代码提交相同 | 必须先有 ADR（AGENTS §8"改不变量/对外行为"），且**批量攒着一次改** |
  | 现状 | `sdk/v0.3.0` | `0.2.0`（ADR-056 明确"契约面零变化"，故改名不发协议版本） |

  - 推论一：**协议版本升级是昂贵动作**。既然只做精确匹配、不做跨版本迁移，一次协议 bump 等于"生态里所有插件都得重建重发"。所以不能在顺手改接口时 bump，要攒成一个有 ADR 的批次。
  - 推论二：**module 版本升级是廉价动作**。它不改变任何人已编译插件的可用性，只是让 `go get` 能取到新代码。
  - 推论三：manifest 的 `sdk_version` 永远填 `types.SDKVersion`（由 `plugin.go` 从常量生成，手写会漂移），**不得**填 module 版本。
- **为什么不是别的**：
  - **让协议版本 = module 版本**：一句注释修正就逼宿主 + 10 插件同时发版，等于把最贵的动作绑在最便宜的变更上；而且"协议没变却宣告变了"会训练使用者忽略 `SDK_VERSION_MISMATCH`。
  - **给协议版本加 SemVer 兼容区间**（宿主接受 `0.2.x`）：要维护一张兼容矩阵并逐一测跨版本组合，收益是"少发几次版"，代价是一条没人真跑过的判定路径——与 AGENTS §1.1"重复且更弱的安全控制 = 负资产"同型。
  - **干脆去掉协议版本，只用 module 版本比对**：那就退回到"按编译期依赖判兼容"，而真正决定能不能互通的是 wire 形状；用旧 SDK 编的插件会被判为"新"，用新 SDK 编的老代码会被判为"旧"。
- **代价**：文档里必须**同时**出现两个数字并说清各自指什么（README 安装段、04 §8、plugin-guide §1 已按此改）；`plugin init` 骨架的 go.mod 仍是 `v0.0.0` 占位（那是仓库内的接法，不是"SDK 真实版本"）。
- **实测**：`sdk/v0.3.0` 可被外部 module `go get`，产物 `types.SDKVersion` 仍为 `0.2.0`，两端 `sdk_version` 精确相等 → `plugin check --strict` 通过（09 §8.25、§8.27）。

### ADR-058 审计留存：loom 只保证"完整导出 + 链尾可校验"，删除与轮转归外部

- **背景**：`audit.jsonl` 是**只追加**的哈希链（05 §4.2），因此它会随调用量线性增长且永不释放。Agent 场景比人用场景更急迫：同样的宿主机上一天可能就是十万级记录，"日志占满磁盘"不是理论问题。同时 `docs/05 §4.3` 一直写着"轮转未实现"，边界模糊——到底是**缺口**还是**设计选择**，没人说得清。
- **决策**：把审计文件的**生命周期**和**权限归属**分开：

  | 谁负责 | 负责什么 | 不负责什么 |
  |---|---|---|
  | loom | 追加正确的记录；提供 `audit verify`（整链校验）与 `audit export`（**逐字节副本** + 副本自证：`records` / `bytes` / `sha256` / `first_hash` / `last_hash` / `chain_valid`） | 不裁剪、不过滤、不重排、不重签、**不删除任何记录** |
  | 外部工具（运维侧） | 归档、压缩、轮转、按时间/体积删段、送 OTel/日志系统 | 不重写文件内容（重写即断链，`verify` 会指出断在第几行） |

  三条推论：
  1. **导出必须逐字节**。时间窗过滤看似"更方便"，但它会让副本的 `prev_hash` 断在窗口边界，副本从此无法用 `loom audit verify` 自证——把"留存证据"降级成"一堆看起来像审计的 JSON 行"。过滤属于外部工具的事（`jq` 一行就能做，且不破坏原件）。
  2. **自证随副本一起走**。副本 `0600`、临时文件 + `rename` 落盘（不留半截文件），并且信封里带 `sha256` 与链尾 hash，外部留存侧无需回头找原机就能核对"这份副本是不是完整、有没有被后补过"。
  3. **导出目标不得是审计文件本身**（`USAGE` 退出码），因为 `rename` 会替换原件——这条不是防御性洁癖，是"同一个命令能把自己的证据销毁"必须堵死的那一类。
- **为什么不是别的**：
  - **内置"保留 N 天 / 滚动 N MB"**：需要一张策略表、一个轮转器、一个"删到哪一行才不断链"的判定（删段必然断链，于是还要发明"段锚点/重新签名"协议）。这四件东西全部由**外部工具已经做得更好**（logrotate/Vector/Filebeat），而 loom 长出来的是一层重复且更弱的实现——与 AGENTS §1.1 同型。
  - **loom 自己往 OTel 推送**：把宿主变成网络客户端，引入 exporter 配置、重试、背压、凭据；且违背"Agent 消费单一信封"的形态。OTel 旁路的正确接法是**外部读导出副本**，不是宿主直连 collector。
  - **干脆不导出，让用户自己 `copy`**：那就是把"完整副本 + 链可校验 + 权限 0600 + 原子落盘"这四件事重新交给每个使用者各写一遍。
- **代价**：宿主机上的磁盘管理成为**使用者责任**（文档必须显式写这一句，避免"用着用着盘满"被当成 bug）；`audit export` 是全量拷贝，超大文件时耗时随体积线性增长（10 万记录 ≈ 数十 MB，可接受；再大就该由外部轮转先切段）。
- **实测**：`TestAuditExportByteIdentical`（副本逐字节相等、副本可在原路径之外 `verify`、POSIX 下 0600）、`TestAuditExportMissingSource`（空链导出 0 记录 0 字节）、`TestAuditExportRejectsSelf`（导出到自身 → 非 0 且原件完好）、`TestAuditExportRequiresOut`（缺 `--out` → `USAGE`）；见 09 §8.34。

### ADR-059 HTTP/REST 是协议族，不是产品接入：先落传输，spec 留给数据

- **背景**：loom 已有 `db` / `mq` / `file` / `cache` 四个协议族，唯独缺 **HTTP/REST**——而企业里绝大多数可接入对象（Confluence / Jira / Jenkins / Nexus…）都只是"HTTP + JSON + 一套认证"。把它们做成 `jira` / `confluence` 这样的 kind 会把 kind 的语义从**协议族**（有限、可枚举）漂成**产品目录**（无限），并把厂商 API 的版本节奏搬进 loom 的发布节奏（`dynamic.go` 的 kind 聚合、能力名 `<kind>.<name>` 前缀、manifest 每二进制一份，都会让"一个产品一个 kind"变成"一个产品一个二进制 + 一条发布线"）。
  同时，原型讨论里曾把 `openapi` 当成 driver，这是错的：spec 是**能力声明的来源**，与传输正交。绑在一起会让"没有 spec 的 API"变成二等公民，也会把 `kin-openapi` 的依赖（`openapi3` 34 个包、`openapi3filter` 26 个）塞进每一个发布二进制。
- **决策**：先落**传输**，产品差异留给数据与配置。
  1. **新增 kind `http`，driver `raw`，两个能力**：`http.get`（audit_class=read）/ `http.send`（任意方法，audit_class=write）。不做一个 `http.request`：`write_capabilities` 是**静态声明**，一个能力同时承载 GET 与 POST 就无法诚实分类——拆开是把方法语义放回声明面，而不是让宿主 `if method == "POST"`。
  2. **传输用标准库 `net/http`**（Library-First：标准库就是事实标准；不引第三方 HTTP 客户端，更不自研）。`CheckRedirect` 返回 `ErrUseLastResponse`（不跟随 3xx）、无 cookie jar、不重试。
  3. **认证按五个正交维度拆解**：材料（credentials 里的 token/username/password/私钥）、派生（base64/HMAC/JWT…）、位置（Authorization / 自定义头 / query / body）、前置往返（OAuth2 交换 / CSRF crumb / cookie 会话）、失败语义。v1 实现 `none|basic|bearer|header|query` 五种位置×派生组合，前置只做 `jenkins-crumb`。**signer 只认协议名，不认产品名**；凭据解析仍归宿主（`env:`/`file:`/`keyring:`，session.connConfig），插件只决定"往哪放、怎么派生"。
  4. **出参统一一层 7 键**：`status` / `headers` / `body` / `encoding` / `size` / `truncated` / `request`。`status` 是**数据不是错误**——3xx/4xx/5xx 照实返回、`ok:true`，由 agent 决定下一步（Nexus 那类"用 404 遮掩未授权"的系统，宿主没有能力判定它意味着什么，§1.1）。`body` 是**原文透传**：JSON / XML / HTML / 二进制一个不改，agent 要结构化就自己解析一次；非 UTF-8 走 `encoding=base64`，不猜、不丢字节。**不再有 `json` 键**——见 ADR-088。
  5. **边界是声明式的**：`base_url` 是可达范围，`path` 只能拼在它后面（含 scheme → `BAD_ARGUMENT`）；认证头覆盖 agent 传入的同名头；`result.request.url` 与所有错误文本都过脱敏（凭据→`***`，I4 的唯一例外）。
  6. **OpenAPI 不进运行期**，只作为作者侧 codegen 的输入（`plugin spec` 生成 capabilities / `config_schemas` / `output_schemas` / 一张紧凑 ops 表，`go:embed` 进二进制，运行期只读数据不解析 spec）。本期**不实现**；触发条件：出现"需要每个 operation 一个命令"的真实需求。
  7. **不抽 `plugins/kit/httpc`**：抽象只服务一个调用点时不抽（AGENTS §6.2）。提取条件写死——出现**第二个**需要同一套 transport（连接参数、认证、脱敏、有界 body）的插件时，抽成 `plugins/kit/httpc` 并另补一条 ADR。
- **为什么不是别的**：
  - **把 `openapi` 当 driver、运行期读 spec**：`manifest` 由 `validate` **无参数、最小环境**产出（`registry.ReadManifest`），磁盘缓存按"二进制路径 + size + mtime"失效——运行期 spec 改了而二进制没变，命令树会**静默过期**，且没有任何一处会报错。
  - **单一 `http.request`**：写审计分类失真（要么全记写、要么漏记写）。
  - **4xx/5xx 转 error**：等于替 agent 判断"这个状态码意味着什么"，而 401/403/404 在不同系统里语义不同（Nexus 常见用 404 遮掩未授权）；信封会丢掉 status/body/Location 这些 agent 真正需要的证据。
  - **自动重试 / 跟随重定向**：与 ADR-009（一次有界调用）、ADR-010（每请求独立进程）冲突；跳不跳、重不重由 agent 决定。**连接复用是例外且不是例外**：keep-alive 只发生在同一 instance 进程内部（`http.Client` 复用同一条连接），不构成跨调用的**语义**状态——截断后仍要把 body 读干净（见下"实现细化"）才复用得上。
  - **域名或方法白名单**：§1.1 零号原则——授权在目标系统，不在 loom；方法名只做 HTTP token 格式校验（防 CRLF 注入，那是运输安全不是能力边界）。
  - **OAuth2 refresh token**：轮换需要**跨调用状态**，与"每请求一个进程、无隐藏状态"直接冲突。v1 只支持 `client_credentials`（无状态交换）与长期 PAT / service account；真要做 refresh 必须另写 ADR，承认落盘 cache + 文件锁 + 写入审计。
  - **Range 续读**：服务端是否支持 `Range` 不可判定，伪 `offset` 比"不支持"更危险；v1 用 `max_bytes` + `truncated` 显式标记，读不下就是读不下。
- **代价与明确的边界**：无 spec 时 agent 必须自己知道 API 形状（与 `db.query` 整串透传 SQL 同一哲学）；单次信封上限 `max_bytes`（默认 1MiB），大文件/二进制体下载明确不做；3xx 不跟随，agent 要自己再发一次；插件二进制 13.7MB（go-plugin SDK 占大头，与本 ADR 无关）。
- **实测**（本机 2026-12-04，`dist\loom.exe` + 隔离 home，本地 `127.0.0.1:18080`）：
  - `plugin install --dir plugins/http` → `sdk_version:"0.2.0"`、sha256 登记；`plugin check --strict` → 8 项全 `pass`（`failed=0 warned=0`）。
  - `http get --path /auth`（`credentials: {token: env:LOOM_E2E_TOKEN}`）→ 服务端收到 `Authorization: Bearer tok-abc-123`。
  - `--query '{"a":"1","b":["2","3"]}'` → `a=1&b=2&b=3`（数组是一等入参）。
  - `http send --method POST --body '{"a":1}'` → `Content-Type: application/json`、method=POST。
  - `/missing` → `{"ok":true,...,"status":404,"exit_code":0}`（4xx 是数据）。
  - `--path https://evil.example/x` → `BAD_ARGUMENT` exit 2，**未发出请求**。
  - `loom schema http.get` → `audit_class:"read"`、`plugin:"http:raw"`；`http.send` → `"write"`；`http get --help` 的 flag 全部来自 `config_schemas`（`--max-bytes (default: 1048576)`）。
  - 凭据缺失（环境变量未设）→ `CREDENTIAL_NOT_FOUND` exit 4（I8 fail-closed）。
  - 单测（`plugins/http`，`go vet` + `gofmt` 干净）：出参 `required`/未声明键对账、五种认证、4xx 是数据、不跟随 302、截断显式、query 数组展开、path 逃逸、方法 CRLF 注入、Jenkins crumb 前置、脱敏、未实现能力 → `SERVICE_NOT_AVAILABLE`。

#### 实现细化：连接与资源边界

上述决策之外，落地时补了五条"不做就会长期疼"的边界，均由单测钉住：

| 细化 | 为什么 | 证据 |
|---|---|---|
| 截断后**有界排污**（drain ≤256 KiB）再 `Close` | body 没读干净，Transport 只能丢弃连接；每次截断都重新握手（TLS 下最贵） | 服务端 `ConnState` 计数：3 次 `max_bytes=100` 截断只开 **1** 条连接 |
| `MaxResponseHeaderBytes = 256 KiB` | body 有界而头无界，等于给对端留了一条撑爆信封的路 | `TestInsecureKeepsTLSBaseline` 同时断言该上限 |
| `insecure` 只关证书校验，**保留 TLS 基线**（MinVersion 1.2） | "自签实例可用"不该顺带把 TLS 1.0 放进来 | 同上，断言 `MinVersion >= TLS1.2` |
| crumb 缓存加锁，**并发只取一次** | RPC 可并发：两个写请求同时首取会重复打 `crumbIssuer`，且对缓存字段构成数据竞争 | 8 并发写 → `crumbIssuer` 命中 **1** 次、8/8 带 crumb |
| body 归属由**能力**决定：`http.get` 拒绝 body（`BAD_ARGUMENT`），`http.send` 照发 | 按方法名静默丢弃 body 是最坏选择——agent 会以为发出去了 | `TestGetRejectsBodyButSendCarriesIt` |

> `insts` 与 crumb 是本插件仅有的两处共享可变状态；本机无 cgo 工具链（`-race` 跑不了），故 CI 对 `plugins/http` 单独跑 `go test -race`。

#### 公网实测（2026-12-04，`dist/loom.exe` + 已安装插件，真实 TLS）

对公共 API 打 20 个用例，20/20 通过（httpbingo / api.github.com / jsonplaceholder）：

| 覆盖面 | 用例与断言 |
|---|---|
| 正常读 + JSON | `/get?a=1&b=2&b=3`（数组展开）、GitHub `/repos/golang/go`（6,116 B 全量解析）、`/todos/1` |
| 状态码是数据 | `/status/404`、GitHub 404（`json.message="Not Found"`）、错误密码 basic → **401 且 `ok:true`** |
| 不跟随重定向 | `/redirect/1` → `302` + `headers.location=/get` |
| 认证三位置 | basic 正确→200 / 错误→401、bearer→`/bearer` 回显、query→`args.api_key` 落位且 `request.url` 脱敏为 `***` |
| 压缩与截断 | `/gzip`（Go 自动解压）、`/stream-bytes/4096` + `max_bytes=100` → `truncated:true size:100` |
| 写路径 | POST（JSON 体 + 自定义头回显）、PATCH（表单体需显式 `--content-type`，否则服务端按 JSON 解析→400）、DELETE、HEAD（`size:0`）、`/posts`→201 |
| 失败分类 | 不可解析域名→`CONNECT_FAILED` exit 5、`/delay/3` + `--timeout 1s`→`TIMEOUT` exit 6 |

> 唯一"非预期"结果是 PATCH 表单体：默认 `Content-Type: application/json`（有 body 无声明时的约定）导致服务端按 JSON 解析而 400。这不是 bug，而是默认值的代价——显式 `--content-type` 即 200，已在能力描述里写明。

#### 传输与信任差异：私有 CA、mTLS、代理（企业网三件套）

认证"怎么把凭据送到"之外，企业里真正卡住接入的还有**信任**与**出站路径**。三者都是 instance config 的声明，插件里没有任何产品名：

| 声明 | 语义 | 证据（本机 CLI 实测，自签 TLS 夹具） |
|---|---|---|
| `ca_file` | 私有 CA：PEM 追加进系统池（取不到系统池就退化为只信这张 PEM） | 未声明 → `CONNECT_FAILED`「x509: certificate signed by unknown authority」；声明 → 200 |
| `client_cert` + `client_key` | mTLS：必须成对，缺一 → `BAD_ARGUMENT`（配置错不是网络错） | 服务端 `RequireAnyClientCert`：带证 200（服务端看到 `peerCert=loom-http-e2e`）、不带 → `CONNECT_FAILED`「remote error: tls: certificate required」 |
| `proxy` | 三态：未声明=沿用环境；`none/off/direct`=直连（无视环境）；URL=固定代理 | env 指向死代理 → `proxyconnect tcp: dial tcp 127.0.0.1:1`（证明 env 真进了插件）；同一 env 下 `proxy: none` 照样打通 GitHub → 200 |
| 宿主配合 | `runtime.MinimalEnv` 白名单纳入 `HTTP(S)_PROXY` / `NO_PROXY`（大小写各一） | `TestMinimalEnvKeepsProxyVars`：代理变量继承、`PROD_TOKEN` 仍不透传 |

> 加代理变量进白名单是**改宿主**、改的是 T9 的边界表述：T9 禁的是**凭据类**变量（`LOOM_*`、`env:VAR` 的 VAR 名、证书变量），代理地址不是凭据。不加这一条，插件进程看不到企业代理，"未声明 proxy = 沿用环境"就是一句空话，表现为"所有请求超时"。

#### 明确不做（以及重新评估的触发条件）

| 方向 | 不做的理由 | 替代 | 触发 |
|---|---|---|---|
| NTLM / Negotiate（IIS 集成认证） | 需引第三方库（`go-ntlmssp`），且本机无法搭建可自动化验证的服务端——"没有测试盯住的功能"在 AGENTS §7 下等于没完成 | 服务账号 basic、或前置反代把 NTLM 留在代理层 | 出现真实的 IIS/Nexus 集成认证实例，且能提供测试环境 |
| Digest | Go 无内置实现，理由同上 | 同上 | 同上 |
| OAuth2 refresh | 与"每请求独立进程、无隐藏状态"冲突（见上） | 长期 PAT / service account；短时 token 用 `bearer` 每次现取 | 需要落盘 cache + 文件锁 + 写入审计时另写 ADR |
| cookie 会话登录 | 有状态 + 表单登录，本质是"自研登录客户端"，违反 Library-First | PAT / basic / mTLS 覆盖同类需求 | 目标系统只提供表单登录且无 API token |

#### instance 级默认头与查询参数（"写进配置却不生效"是最坏的静默）

`config.headers` / `config.query` 在 Connect 期解成实例默认值，**逐请求声明覆盖之**（同名键请求优先；认证参数最后覆盖）。

- 为什么需要：GitHub 要 `Accept: application/vnd.github+json` + `X-GitHub-Api-Version`，内网网关常要 `X-*`；这类"整站一致"的头让 agent 每次手抄既啰嗦又容易漏。
- 为什么必须报错而不是忽略：实测中发现——把 `headers` 写进 instance config 后请求里**根本没有**该头（`/headers` 回显里找不到 `X-Inst`）。这种静默比"不支持"更有害，调用方会以为声明过了。现在：坏 JSON → 连接期 `BAD_ARGUMENT`，合法声明 → 一定生效。
- 证据：实例配 `X-Inst: "1"` + `Accept` → `/headers` 回显 `X-Inst=1`、`Accept=application/vnd.github+json`；`--headers '{"X-Inst":"2"}'` → 回显 `2`（请求覆盖默认）；`format` 默认值与请求覆盖同理。

### ADR-060 同能力多插件：命令面并集，校验按实例，自省给逐插件变体

- **背景**：ADR-041 定的规则是「能力签名由插件自述」，但**命令名是 kind 级唯一键**（`loom mq publish` 只有一条）。当两个驱动声明同名能力而声明不同时，宿主原先的实现是「首个声明者胜出」：catalog 里 `specs[kind][capName]` 只留一份，flag、`boundaries`、`required`、`output` 全部来自**配置书写顺序里第一个出现的插件**。三个后果都不是理论问题：
  1. **假 warnings**（实测）：`mq:publish` 的出参 `required`，mq-kafka 是 `[partition, offset]`、mq-mqtt 是 `[partition, offset, retain]`；config 里 mqtt 排在 kafka 前面时，catalog 取 mqtt 的 schema 去对 Kafka 的真实结果 —— 一次**完全正确**的发布（`partition/offset` 齐全）被记成 `result 缺少 required 键 "retain"`。声明与实现对账（ADR-044）本是为了暴露漂移，此时却在**制造**噪声。
  2. **能力天花板**：`--retain` 是 mqtt 独有的入参。若 config 顺序把 kafka 排在前面，mqtt 的 `--retain` 直接**从 CLI 消失**——一个真实能力的入参因为另一个插件的书写位置而不可达（§1.1）。
  3. **不确定的自省**：`loom schema mq.publish` 的 `plugin` 字段随 config 顺序变化，违反 03 §5.2「宿主自合成的结构必须稳定」。
  这不是"两个插件写得不一样"的问题——**它们本来就可以不一样**（Kafka 没有 retained 概念），宿主不该把差异压成一份。
- **决策**（三件事，互相独立但同源）：
  1. **命令面 flag = 各插件声明的并集**：同能力下所有插件 `config_schemas` 的 properties 合并（只补缺不覆盖），保证任一插件的入参都能出现在 CLI，且不随 config 顺序漂移。
  2. **运行期校验按实例所属插件**：`capabilitySpec.siblings`（`kind:driver` → 该插件自己的 spec）记录逐插件声明；边界校验、`enum` 校验、出参对账、写审计分类**全部用 `forInstance(s.inst.Plugin)` 的结果**。兄弟插件独有的参数若被**显式**给出 → `BAD_ARGUMENT`（`--retain 未由插件 mq-kafka 声明`）：用户表达了意图，宿主不能静默丢掉；未显式给出 → 不下发（不往目标系统塞无意义键）。
  3. **自省给全**：`loom schema <capability>` 顶层字段描述**确定性 primary**（`kind:driver` 字典序最小，与书写顺序无关），并在 `plugins` 数组里给出**逐插件精确声明**（`plugin`/`audit_class`/`properties`/`required`/`output`/`boundaries`）。单插件时行为与输出形状完全不变（不产生 `plugins` 键）。
- **为什么不是别的**：
  - **保持「首个声明者胜出」**：三条后果都在上面，且都是"健康调用被误报"或"真实能力不可达"，属于 §1.1 明令禁止的天花板。
  - **把告警改成静默**（对账时忽略多余 required）：等于让 ADR-044 失去意义——真漂移也就一起被吞了。
  - **给每个驱动一个 kind**（`kafkamq` / `mqttmq`）：ADR-037/041 已否，kind 是协议族不是产品目录。
  - **合并成"最严"schema（required 取并集）**：会让 Kafka 永远缺 mqtt 的键，把假告警变成永久 fail。
- **代价与边界**：CLI flag 集会比单个插件宽（help 里可能出现该实例不接受的参数），代价是**显式使用时报错**而不是静默忽略；自省信封在能力被多插件声明时多一个 `plugins` 数组（向后兼容新增，03 §6.2）。**不**实现"按 `--instance` 返回实例专属 schema"：agent 先看 `plugins` 选实例即可，另开一个 `schema <cap> --instance` 的分支只会让自省有两个真相。
- **实测**（本机 2026-12-04，Kafka 4.4 KRaft `127.0.0.1:59092` + mqtt 实例同 home）：
  - 修复前：`mq publish --instance kafka` → `ok:true` 但 `warnings:["result 缺少 required 键 \"retain\""]`；修复后同一调用 `warnings:[]`。
  - `--retain` 打到 kafka → `BAD_ARGUMENT` exit 2「未由插件 mq-kafka 声明」；打到 mqtt → `ok:true retain:true`（能力未因 kafka 的存在而消失）。
  - `schema mq.publish` → `plugin:"mq:kafka"`、`plugins` 两项且各自 properties 正确（kafka 无 `retain`、mqtt 有 `retain`），顺序按引用字典序。
  - 单测三条（`internal/cli/capability_variants_test.go`）：并集与 primary 确定性（正/逆序书写都得到 `mq:kafka`）、`forInstance` 取本插件出参（kafka 的 `required` 不含 `retain`）、自省变体互不污染。

### ADR-061 db.query 的显式结果集上限（`max_rows` / `truncated`）

- **背景**：能力面里其余"可能很大"的出参都有显式上限——`file.open` 的 `max_bytes`、`http` 的 `max_bytes`、`mq.consume` 的 `max_messages`——唯独 `db.query` 没有：一次 `SELECT * FROM 亿级表` 就在宿主进程里堆出全部行。这是它作为"可脚本化客户端"最后一个硬缺口，也和同族能力不对称。
- **决策**：`db.query` 增可选入参 `max_rows`（0/缺省 = 不限）。语义是**读满即停**：循环里已取到第 N+1 行才判定 `truncated=true`，然后停止追加；出参恒定带 `truncated`（`false`/`true`）。SQL 仍**原样下发**，不拼 `LIMIT`。
- **为什么不是别的**：
  - **静默截断**（读满就丢剩下）：违反 §2.1「不静默截断」，agent 无法区分"结果就这么多"与"被砍了"。
  - **改写 SQL 加 `LIMIT`**：破坏 psql 语义（客户端不改写用户语句），且对 DML/CTE/方言差异不可控；`LIMIT` 还会改变服务端的执行计划与语义（如 `SELECT ... FOR UPDATE`）。
  - **默认给上限**：替 agent 做决定。默认必须是"要多少给多少"，上限只在被显式要求时生效。
- **代价与边界**：仍需把最多 `max_rows` 行驻留内存；`truncated` 只回答"还有"，翻页由 agent 用自己的 `ORDER BY ... OFFSET` 或游标 SQL 完成——宿主不记忆任何分页状态（ADR-013 每请求独立）。
- **实测**（本机 2026-12-04，sqlite / PostgreSQL 17.2 `55432` / MySQL 8.0.28 `53306`，表内 5 行）：
  - `--max-rows 2` → `row_count:2`、`rows:[[1],[2]]`、`truncated:true`；不带该参数 → `row_count:5`、`truncated:false`。三个驱动结果一致。
  - `loom db query --help` 出现 `--max-rows`（flag 来自 manifest，未在宿主硬编码）。
  - 单测：`plugins/db-file` 的 `TestQueryMaxRows`（限 2 → true / 不限 → false）。
- **顺带修掉测试基建的容量假设**：信封变大后，`internal/cli` 的 `TestSchemaEmptyInstance` 在本机**永久阻塞**（等 600s 超时）。根因不在产品代码：`runCLI` 先 `Run` 再 `ReadFrom`，而 Windows 管道容量实测约 4KB，4.1KB 的信封写满缓冲区后写端阻塞、读端还没开始读——**测试自身死锁**。改为 Run 期间并发读。这也解释了一个更危险的事实：Linux 管道 64KB，CI 一直绿，本机才暴露；"信封多大都行"从来不是测试基建的约定，只是碰巧没越线。
- **未实测**：`db:oracle` 同一实现与同一 schema，但无可用真实后端（见 09 §未实测能力），仅单测覆盖声明形状。
  （**后续状态**：本条只描述 ADR-061 当时的**本机**实测范围。`db:oracle` 此后已进 CI 容器实测——
  见 09「未实测能力清单」与 `e2e-oracle`。`max_rows` 的断言缺口也在 v0.4.8 补齐：当初只有
  `db-file` 的单测，pg/mysql/oracle 三个驱动上一条断言都没有；现在 `acceptance-db.sh sqlite`
  与 `acceptance-backend.sh` 四个驱动各有 `--max-rows` 的 `truncated` 断言（09 §v0.4.8）。）

### ADR-062 db:redis 连接面补齐 TLS 参数与 Cluster（`tls` / `tls_ca` / `cluster`）

- **背景**：`db:redis` 此前只能靠 `rediss://` 表达 TLS，根证书链固定取系统信任库——企业自建 CA / 自签证书联调时必须先把 CA 灌进操作系统信任库；同时只构造 `redis.Options`（单机），`redis.NewClusterClient` 从未接线，多分片集群完全不可达。这两条是"能力天花板"，不是安全策略问题。
- **决策**：
  1. 新增连接参数 `tls`（`true` / `false` / `skip-verify`，与 `mq:kafka` **同名同义**）与 `tls_ca`（PEM 文件路径，装入 `x509.CertPool` 作 `RootCAs`）。参数从 `ConnConfig.Params` 读取，**宿主零改动**（ADR-018 的开放参数表就是对的地方）。
  2. 新增 `cluster`（布尔）。为真时用 `redis.NewClusterClient`（`redis.ClusterOptions` 复用同一份 Username/Password/TLSConfig），地址表来自 DSN 的多地址形态 `rediss://u:p@h1:6379,h2:6379/0`。
  3. 多地址 DSN 由 `splitAddrs` **只做字符串切分**，凭证/库号仍交给官方 `redis.ParseURL`（单地址归一后再解析）——协议解析仍然只有官方库一处。
  4. `cluster=true` 但地址不足两个 → `BAD_ARGUMENT`；裸 `host:port,host:port`（无 URL 形态）也报错，不猜、不退化。
- **为什么不是别的**：
  - **新开 `db:redis-cluster` 驱动**：同一份命令面、同一份 ACL/TLS 语义，只差构造哪类客户端——拆成两个驱动等于把同一事实写两遍（违反 DRY），且实例配置要在两个驱动间二选一。
  - **自研槽位路由 / 手写 MOVED 重定向**：`go-redis` 的 ClusterClient 已经实现槽映射、重定向、拓扑刷新，自研即违反 §4 Library-First。
  - **默认 cluster 自动探测**：会让"配错了却看起来能用"成为常态；显式开关 fail-closed 更符合 §2.1「不替 agent 决策」。
  - **`tls` 默认 true**：明文内网 Redis 是主流，默认开 TLS 会让既有配置全断。默认由 DSN scheme 决定（`rediss://` 即 TLS），参数只做显式覆盖。
- **代价与边界**：Cluster 只支持逻辑库 0（Redis Cluster 无 `SELECT`）；`tls_ca` 是文件路径，凭据引用（`env:`/`file:`）由宿主在 `Params` 里已解析，插件只读路径。
- **集群下的 `db.scan`（同轮修掉的静默缺陷）**：`go-redis` 的 `ClusterClient` **没有**集群级 SCAN——`Cmdable.Scan` 会落到某个随机节点，实测只返回 3/6 个键，且 `done:true`，是典型的"静默少给结果"。库不提供该能力，故按 §4.2 用库的拓扑 API（`ForEachMaster`）逐分片扫描：
  - 入参 `node`（分片序号）+ 分片内原始 `cursor`，出参恒定回报 `node`/`nodes`；分片按地址排序，跨调用顺序稳定（`ForEachMaster` 的 map 序遍历会漏分片）。
  - `done` 只在**最后一个分片**的 cursor 归零时为真，避免"第一个分片扫完就宣布结束"。
  - 单机实例 `node` 恒 0、传非 0 → `BAD_ARGUMENT`（不静默忽略）。
- **归属**（§6.1.1 三问）：TLS 机制与集群路由属三方库；参数映射与错误码属**插件**；`Params` 的装载与凭据解析属宿主——宿主源码不出现 `tls`/`cluster` 字样。
- **实测**：见 `docs/09-acceptance.md`「Redis 集群与自定义 CA 真实验证」。

### ADR-063 mq:kafka 补齐消费组可观测（`mq.groups`）与分区条数语义修正

- **背景**：`mq.consume` 早就支持消费组（`ReaderConfig.GroupID` + 读后 `CommitMessages`，at-least-once），但**组内状态在 loom 侧完全不可见**——运维/agent 无法回答三个最基本的问题：组是否活着（状态、成员数）、分区分给了谁（成员分配）、还差多少（lag）。同时真机实测暴露出 `mq.offsets` 的 `available` 多算一条（见下），是**静默错数**。
- **决策 1（新增能力）**：加 `mq.groups`，只读、`audit_class: read`，两种用法收敛成**同一份出参**（I1 字段集恒定）：不给 `group` → 填 `groups`（组名/协议类型/协调者）；给了 `group` → 填 `state`/`members`（成员 id、client_id、client_host、逐 topic 分区分配）/`offsets`/`total_lag`，`groups` 为空。
- **决策 2（lag 的算法与诚实边界）**：`lag = last − committed`，`last` 由 `Conn.ReadLastOffset()` 现取（不缓存、不推算）。`committed = -1`（从未提交）时 `lag` 为 **null**：此时组会按 `auto.offset.reset` 从最早或最晚开始，报 0 或报全额都是假数。`lag < 0`（保留策略把位点挤到末位置之后）归 0。
- **决策 3（出参确定性）**：`OffsetFetch` 返回 `map[string][]Partition`，Go 遍历序随机 → 行必须 `sort.SliceStable` 按 `topic` + `partition` 排序后再出，否则同一状态两次调用顺序不同（03 §顺序与确定性）。
- **修掉的静默缺陷（`available` 多 1）**：`ReadFirstOffset`/`ReadLastOffset` 取的是 log start / log **end** offset，end 是"下一次写入位置（不含）"。原实现按 `last-first+1` 算条数，真实 broker 上 5 条消息报 6、空分区（0/0）报 1。改为 `last-first`，`last<=first` 为 0。**单测同步改成真值**（原用例把 `{0,0}→1` 写成了"恰好一条"，等于用错误期望锁死了错误实现）。
- **为什么不是别的**：
  - **自研组查询协议**：`kafka.Client.ListGroups/DescribeGroups/OffsetFetch` 已提供，自研即违反 §4。
  - **复用 `Reader` 猜测 lag**：Reader 只给单消费者视角，给不出"全组分配 + 全分区位点"，而且会真的加入组、触发 rebalance（读操作不该改变被观察对象）。
  - **把 `groups` 与 `detail` 拆成两个能力**：同一份数据两种投影，拆开等于把"组清单"和"组详情"两份 schema 各写一遍。
- **归属**（§6.1.1）：组协议语义（ListGroups/DescribeGroups/OffsetFetch/LogOffsets）属 kafka-go；参数映射、出参映射、排序、lag 计算属插件；宿主零改动。
- **代价与边界**：
  1. `offsets` 的行集**以 topic 的真实分区为准**（ADR-070 修正）：从未提交的分区照样出行、`committed:-1` / `lag:null`；`total_lag` 只累加**已知**的 lag，不是"全部消息量"。
  2. `mq.groups` 走 `kafka.Client`，安全层由 `Transport{Dial: dialer.DialFunc, TLS, SASL}` 复用与 `Reader/Writer` **同一份** TLS/SASL 事实（不是另配一套）。
  3. **组消费有启动延迟**：broker 的 `group.initial.rebalance.delay.ms`（默认 3000ms）决定新组首次分配的等待，实测首次读到消息在 ~4s；`--wait` 小于该窗口会出现"有消息但这次没读到"。这是 broker 语义，loom 不改写、不隐藏。
- **实测**：见 `docs/09-acceptance.md`「Kafka 消费组与 broker 级 ACL 真实验证」。

### ADR-064 授权失败（ACL）暂不新增专用错误码（记录在案的已知缺口）

- **背景**：Kafka 开 `StandardAuthorizer` 后实测：写无权限 topic → `CONNECT_FAILED`（`[29] Topic Authorization Failed`）、读无权限组 → `GENERIC`（`[30] Group Authorization Failed`）。**同一类失败因路径不同给出不同 code**，agent 无法只凭 code 分支（I3）。
- **决策（本轮）**：**不加** `AUTHORIZATION_FAILED`。理由：这不是 Kafka 一家的问题——Redis `NOPERM`、PG/MySQL 权限拒绝同样落在 `GENERIC`/`CONNECT_FAILED` 上；只给 Kafka 加一个码，等于把"授权类别"这份事实在四种驱动间写成四份不同形状，比现在更差。
- **正确做法（下一阶段，需单独 ADR）**：在 `sdk/types` 定义一次 `AUTHORIZATION_FAILED`，由各插件在自己的错误映射里把目标系统的授权类错误（Kafka `*_AUTHORIZATION_FAILED`、Redis `NOPERM`、PG `42501`、MySQL `1142/1044`）映到它，退出码与错误码表同步进 03。届时是一次**跨 kind 的契约变更**，须连测试与文档一起落地。
- **已知缺口（明确记录，不隐藏）**：在补齐之前，调用方判定授权失败只能读 `error.message` 里的目标系统原文（原文保真，I4 保证可判）。

### ADR-065 http:raw 补 OAuth2 client_credentials（令牌派生 + 进程内缓存 + 401 有界重取）

- **背景**：ADR-059 把 HTTP 认证拆成"材料/派生/位置/前置/失败语义"五维，落地了静态材料那几维（basic / bearer / header / query / Jenkins crumb）。**派生类**一直缺：Confluence / Jira Cloud / 各类 SaaS 的服务账号走的是 `client_credentials`——客户端没有长期令牌，只有一对 client 凭据，access_token 要现换、会过期、会被吊销。没有这一维，"接入标准系统"在认证上就是断的。
- **决策 1（能力边界）**：只做 `client_credentials`（`auth: oauth2`）。授权码/设备码/PKCE 都需要交互式浏览器，与"零交互、一次调用一个进程"（03 §2.1）冲突，不在本能力内。
- **决策 2（参数面）**：`token_url`、`client_id`、`client_secret`、`scope`、`audience`、`client_auth`（`body`=client_secret_post / `basic`=client_secret_basic）、`token_params`（任意附加表单字段，Auth0 的 `audience`、SAP 的 `resource` 都能表达）。必填缺失 / `token_url` 非绝对 URL / 同时声明 `token`·`username`·`password` → **连接期 `BAD_ARGUMENT`**（fail-closed，I8）。
- **决策 3（缓存与不落盘）**：令牌按 instance 缓存在**进程内**，`expires_in` 减 30s 余量；响应没给 `expires_in` 时按 300s。**不落盘、不共享**：loom 一次调用一个进程，进程即缓存域，"无隐藏状态"与凭据不进磁盘这两条优先级更高。代价必须说清：**跨 CLI 调用不复用令牌**，每次调用各取一次。**也不打算通过常驻会话/守护进程去摊薄**——CLI 就是一次命令，会话化会把生命周期管理、并发、清理一起拉进薄宿主，属越界；需要长期凭据时调用方自己持令牌走 `auth: bearer`。
- **决策 4（401 只重取一次）**：响应 401 且 `auth=oauth2` 时，作废本次所用令牌 → 重取 → **重发一次**。只重试一次是因为另一头也要守住：对端恒 401 时，循环重试就是自己打自己（ADR-009 的一次性语义）。重发后仍是 401 → 作为 `status:401` 的**数据**返回，`ok:true`。
- **为什么不是别的**：
  - **用 `golang.org/x/oauth2`**：它的 `clientcredentials` 只解决"取令牌"，401 重取、secret 脱敏、与现有 `http.Client`（不跟重定向、有界头、proxy/TLS 复用一份 Transport）的整合仍要自己写；而取令牌本身是"一个 form POST + 读 JSON"，属 §6.1.1 的"协议机械动作"级别。**若日后出现 refresh_token / PKCE 需求，再引库**（退出条件已写明）。
  - **把令牌放进 `Authorization` 之外的位置**（query / 自定义头）：OAuth2 的 Bearer 语义就是该头；允许偏移只会造出"配了却不生效"的形态。
  - **落盘做跨调用缓存**：等于让 loom 成为一个持有活凭据的代理，且要处理并发、过期、清理——与"薄宿主 + 无隐藏状态"直接冲突。
- **归属**（§6.1.1）：令牌派生与 401 语义属**插件**（目标系统语义）；`http.Client`/TLS/proxy 仍是标准库；宿主零改动（参数走 `ConnConfig.Params`）。
- **实测**：`docs/09-acceptance.md`「HTTP OAuth2 真实验证」。

### ADR-066 跨 kind 落地 `AUTHORIZATION_FAILED`（退出码 7）——补掉 ADR-064 的缺口

- **背景**：ADR-064 记录了缺口——"连接正常、认证成功，但目标系统不许这个身份做这件事"这类失败散落在 `CONNECT_FAILED`(5) 与 `GENERIC`(1) 上，且**同一类失败在不同驱动、甚至同一驱动的读写两条路径上给出不同 code**（Kafka 写无权限 → 5、读无权限组 → 1）。agent 只能读 message 分支，违反 I3。
- **决策 1（词汇一次定义）**：`sdk/types` 加 `ErrAuthorizationFailed = "AUTHORIZATION_FAILED"`，并纳入 `IsKnownCode`；**不在各插件里各造一个名字**（DRY：这份事实只出现一次）。
- **决策 2（退出码单独一个）**：`internal/envelope` 加 `ExitAuthorizationDenied = 7`。理由是可判定的、不是偏好：这是唯一一类**重试永远不会好、换身份就会好**的失败。让它落进 1/5，agent 的"换身份/降操作/请人授权"分支就永远触发不了。
- **决策 3（分类在插件，用库的判据，不做字符串匹配）**：
  - Kafka：kafka-go 的 `kafka.Error` 哨兵（`Topic/Group/Cluster/TransactionalID/Broker/DelegationToken AuthorizationFailed`），`errors.Is` 精确命中——**不用 `strings.Contains("Authorization")`**。
  - Redis：`NOPERM` 前缀（Redis 在 `AUTH` 成功后才给 `NOPERM`；`NOAUTH`/`WRONGPASS` 是认证失败，仍归 5）。
  - PostgreSQL：`pgconn.PgError.Code == "42501"`（`insufficient_privilege`）；`28xxx` 是认证失败，仍归 5。
  - MySQL：错误号 `1044/1142/1143/1227`；`1045` 是认证失败，仍归 5。
  - Oracle：`ORA-01031`；`ORA-01017`/`ORA-28000`（凭据错/账号锁）归 5。
  - SFTP：`errors.Is(err, os.ErrPermission)` **以及** `*sftp.StatusError` 的 `SSH_FX_PERMISSION_DENIED`。前者是主路径——`pkg/sftp` 的 `normaliseError` 会把该状态码**转换成** `os.ErrPermission`，只认 `StatusError` 会在真机上完全漏判（已由真实服务器证实）。
- **决策 4（message 不动）**：仍然原样透传目标系统文本（I4）。分类只改 `code`，不改措辞。
- **顺便修掉的两个真问题**（都是真机暴露的，不是重构）：
  1. **`mq groups` 未找协调者**：kafka-go 的 `Client.DescribeGroups`/`OffsetFetch` 只把请求发到调用方给的地址（`roundTrip` 不做协调者发现）。单节点侥幸能过，**多 broker 必然 `NOT_COORDINATOR(16)`**。改为先 `FindCoordinator`（broker 自己的答案），再带着协调者地址请求。
     另有一个时序面：组**从未提交过**时 broker 还没为它加载协调者，第一轮 DescribeGroups 会回 16、下一轮就正常。`describeGroups` 因此最多重试 3 轮（300ms，重试前重新 FindCoordinator）；仍失败就把最后一轮的原始错误交出去——**有界重试，不无限、不吞错**。
  2. **`mq groups` 的响应级错误直接写 `GENERIC`**：`ListGroups/DescribeGroups/OffsetFetch` 的 `resp.Error`、`g.Error`、`p.Error` 绕过 `fail()`，导致 `[30] Group Authorization Failed` 仍报 1。统一走 `fail()`。
  3. **`db-redis` 的 `db.query` 绕过 `classify()`**：`engine.do()` 自带一段 `net.Error`→5/其余→`GENERIC` 的分支，于是 `NOPERM` 在 `db.query` 上是 1，在 `db.pipeline`/`db.scan` 上是 7——同一个插件的三条命令给两种答案。已统一。
  > 三条同一个病根：**映射函数写了，但某条路径绕过了它**。这也是为什么"只写单测断言映射函数"不够——必须用真实拒绝把每条路径都走一遍。
- **为什么不是别的**：
  - **并进 `CONNECT_FAILED`**：把"凭据错"和"权限不够"混为一谈，agent 会去重连或换密码，而真正要做的是换身份。
  - **并进 `GENERIC`**：等于承认这类失败不可判（ADR-064 的现状）。
  - **每个插件自定义字符串码**（`KAFKA_AUTHZ_FAILED`…）：把同一份词汇分散到 N 个驱动，agent 要认 N 个名字，违反 I3 的"code 表达类别"。
  - **宿主再做一次授权判定**：零号原则 §1.1 明确禁止——授权在目标系统。
- **归属**（§6.1.1）：词汇在 `sdk/types`（唯一共享类型面）；映射在各插件（目标系统语义）；退出码映射在宿主 `internal/envelope`（agent 契约）。
- **实测**：见 `docs/09-acceptance.md`「授权失败（AUTHORIZATION_FAILED）真实验证」——PG/MySQL/Kafka/SFTP 均为真实服务，含"允许"与"拒绝"两侧对照。

### ADR-067 `http:raw` 的前置往返必须与它的会话同行（Jenkins crumb 的真实语义）

- **背景**：ADR-059 把「前置往返」抽象成 `preflight: jenkins-crumb`：先 GET `/crumbIssuer/api/json` 取令牌，再带着它发真正的请求。当时的实现刻意**没有 cookie jar**（ADR-009/010：一次调用一次请求）。真机（Jenkins LTS + 默认 `DefaultCrumbIssuer`）一跑就暴露：`POST /createItem` 稳定 `403 No valid crumb was included in the request`。
- **根因**：`DefaultCrumbIssuer` 的令牌**绑定 HTTP 会话**（`JSESSIONID`）。取令牌时服务端下发 `Set-Cookie`，我们把它丢了；下一次请求就成了「令牌看着对、会话不是那个会话」。单测里的假服务器只比对头里的字符串，于是这个缺陷在**所有**测试里都是绿的——测的是自己想象的行为，不是协议行为。
- **决策**：为 preflight 单独启用一个**纯内存** `cookiejar`，只在该 instance 需要前置往返时挂上；生命周期 = 插件进程，不落盘、不跨调用、不共享给别的 instance。默认面（无 preflight）仍然无 jar。
- **为什么不是别的**：
  - **关掉目标系统的 CSRF**：为了迁就客户端去削弱目标系统的安全机制，正是 §1.1 第 2 条禁止的「重复且更弱的安全控制」的反向版本。
  - **把 jar 变成全局/持久**：那就成了 loom 持有会话状态，与「CLI 一次命令、无隐藏状态」冲突（用户明确否决过常驻会话）。
  - **让 agent 自己传 Cookie 头**：等于把协议细节外包给调用方，且令牌与会话仍可能错配。
- **归属**（§6.1.1）：会话是目标系统语义 → 插件；`net/http/cookiejar` 是标准库；宿主零改动。
- **代价**：一个真机缺陷变成了两条回归测试（`TestJenkinsCrumbSessionBound` 建模「会话绑定」，`TestNoJarWithoutPreflight` 守住默认面不被污染）。

### ADR-068 `path` 里的查询串按 curl 语义解析，冲突与 fragment 显式报错

- **背景**：`http.get/send` 的 `path` 是相对 `base_url` 的路径，查询参数走 `--query`。真机上按 curl 习惯写 `--path "/createItem?name=loom-probe"` 时，`?` 被当成路径字符编码成 `%3F`，请求打到了 `/createItem%3Fname=...` 上——真实 Jenkins 回 404，而信封里 `ok:true`、`status:404`，看起来像「服务端就是这么答的」。
- **为什么必须修**：这不是「用户写错了」，而是**客户端静默改写了请求**。它违反了「不替 agent 决策、不静默降级」：agent 看到 404 会去怀疑资源不存在，而真正被改的是 URL。`?` 在 URL 里是分隔符，把它编码进路径没有任何一方期待。
- **决策**：在 `buildRequest` 里于第一个 `?` 处切开——前半段是路径，后半段用 `net/url` 解析进 query；`#` 之后是 fragment，**显式拒绝**（它永远不会发给服务端，留着只会让「我明明写了」变成空话）。
- **冲突处理**：同一个键同时出现在 `path` 与 `--query` 里 → `BAD_ARGUMENT` 点名该键。不静默择一：谁优先都是我们替 agent 做的决定，而 agent 无从得知。
- **归属**（§6.1.1）：URL 语法属 `net/url`（三方库），切分点属插件（`http` 的入参语义），宿主零改动。
- **回归**：`TestPathQueryIsParsedNotEncoded`（真发一次，断言服务端看到的 `Path` 与 `RawQuery`）、`TestPathQueryConflictRejected`、`TestPathFragmentRejected`。

### ADR-069 `mq:publish` 的分区选择交给库的分区器；无组消费不再静默只读一个分区

- **背景**：真机（Kafka 4.4.0 KRaft + `StandardAuthorizer`，topic 3 分区）上连发 8 条**带不同 key** 的消息，`partition` 全是 `0`。查代码：`publish` 直接 `DialLeader(..., c.partition)`，而 `partition` 是 **instance 配置**、零值 `0`——于是「没配分区」被当成了「钉死 0 号分区」，`--key` 只写进消息头、从不参与分区选择。同一个零值在同一份代码里还决定了 `consume` 的读法：`ReaderConfig.Partition` 的零值也是 `0`，kafka-go 的**非组 Reader 只能读一个分区**，所以 `mq consume --topic <3 分区>` 会安静地只读 0 号分区，另两个分区一字节都读不到。
- **为什么必须修**：这是两处**静默错误**。① 分区选择失效：所有消息挤一个分区（热分区）、`key` 的「同 key 有序」不再由分区器保证，吞吐与语义双输，而信封里 `ok:true` 看不出任何异常。② 无组消费只读一个分区：agent 拿到的是「这个 topic 只有这些消息」，而不是「你只读了一个分区」——按 §1.1 与 I5 的口径，这属于「把取不到包装成就是这样」。
- **决策 1（publish）**：分区由**库的分区器**选（`kafka.Murmur2Balancer` = Java 客户端默认分区器，与 librdkafka `murmur2` 兼容），分区集合取 topic 的**真实分区清单**（`ReadPartitions`）。**不在插件里自研哈希**（§4）。显式配置了 `partition` 时仍是定点写——那是「我就要写这个分区」的明确指令，不是默认值。
- **决策 2（空 key）**：没给 `key` 时 `msg.Key` 必须是 `nil`，不能是空切片。分区器把 `nil` 当「无 key」（随机/粘性），把空切片当「有 key 且为空」（固定哈希到同一分区）——后者会让所有无 key 消息又挤回一个分区。真机验证：8 条无 key 消息落在 0/1/2 三个分区上。
- **决策 3（consume）**：无组且未显式配置 `partition` 时，先读 topic 的真实分区数——**单分区**直接读（无歧义，`loom mq consume --topic t` 的常见用法不变）；**多分区**返回 `BAD_ARGUMENT`，并点名两条出路（给 `--group` 走组位置覆盖全部分区，或在 instance 配置 `partition`）。理由：kafka-go 的非组 Reader 没有「读全部分区」这一档（其文档把 `Partition` 与 `GroupID` 视为互斥），自研多分区 Reader 属 §4 禁止的复刻，而**静默读一个分区**是最差的第三种选择。
- **为什么不是别的**：
  - **在插件里实现 murmur2**：库已提供且与 Java 兼容，自研即违反 §4，且哈希一旦与官方不一致，跨客户端的分区归属就永久漂移。
  - **无组时自起一个临时消费组去读全部分区**：那会真的在 broker 上创建组、提交位点，把一次「读一下」变成「改变了集群状态」——读操作不该有副作用（同 ADR-063 对 `mq.groups` 的取舍）。
  - **保持只读 0 号分区、只加一条 warning**：warning 不会阻止 agent 把结果当成全集，等于把静默错误降级成「提示过的静默错误」。
- **归属**（§6.1.1）：分区器与 Reader 语义属 kafka-go；「哪个入参决定哪条路线」「多种可能时该报错还是该猜」属插件；宿主零改动。
- **代价与边界**：`publish` 多一次 Metadata 往返（真机 +30~120ms）；多分区 topic 上「无组快速读一眼」不再可用，必须给组或分区——这是**用一次显式报错换掉一次静默漏读**。
- **回归**：`TestPickPartitionStable`（同 key 不漂移）、`TestPickPartitionSpread`（keyed 消息真的分散）、`TestPickPartitionInRange`（分区必来自给定集合）、`TestReaderConfigPosition` 增补「未配置 partition 不得被当成显式 0」。真机记录见 `docs/09-acceptance.md`「Kafka 分区语义与消费组可观测（v0.2.8）」。

### ADR-070 组授权拒绝不许伪装成空批；`mq.groups` 的行集以真实分区为准

- **背景**：真机上对一个**没有 group READ 权限**的组发起 `mq consume --group g`，结果是 `ok:true` + `count:0`——看起来「这个组没积压」。实际是 kafka-go 的组 Reader 把 `JoinGroup` 的 `GROUP_AUTHORIZATION_FAILED` 吞在后台重试里，直到 `--wait` 窗口结束，对外只剩「没有消息」。同一时刻 `mq groups --group g` 对同一个组能正确报 `AUTHORIZATION_FAILED`（exit 7）。顺带暴露第二处：`mq groups --group` 的 `offsets` 行集来自 `OffsetFetch` 的返回，而 `OffsetFetch` **不返回从未提交过的分区**，于是「该分区没提交」被表示成「没有这一行」——`lag:null` 这一分支在真机上根本构造不出来，`total_lag` 也被读成「这个组没积压」。
- **决策 1（组消费前置一次组状态）**：`consume` 在 `group != ""` 时先向**组协调者**要一次 `DescribeGroups`，把授权/不存在这类错误在**建立 Reader 之前**变成信封错误（`fail()` 的授权映射照旧 → `AUTHORIZATION_FAILED`，exit 7）。这一步不做任何判定，只把 broker 的答案搬上来；组不存在（`Dead`）不报错，因为「第一次读一个新组」是正常路径。
- **决策 2（行集以真实分区为准）**：`mq groups --group` 先取 `OffsetFetch` 的已提交位点（作查找表），再对每个 topic 取 `ReadPartitions` 的**完整分区清单**出行：未提交的分区 `committed:-1`、`lag:null`；`total_lag` 只累加**已知**的 lag。给了 `--topic` 而该组在该 topic 上一个分区都没提交过时，也如实出行（全 `null`），而不是给一个空数组。
- **为什么不是别的**：
  - **在 Reader 上挂 ErrorLogger 把后台错误转成信封**：kafka-go 的 logger 只写日志，救不了「信封已经 ok」。前置一次组状态是用库的公开 API 把事实问出来，不是拦截后台日志。
  - **保留「只出有提交的行」**：那是把 `lag:null` 声明成永不可达的死分支，同时让 agent 把「不知道」读成「没问题」——与 ADR-063 决策 2 的初衷（报假数不如报 null）自相矛盾。
  - **组消费前不做探针**：那就得接受「授权失败 == 空批」，直接违反 I3（错误可判）。
- **归属**：`DescribeGroups`/`OffsetFetch`/`ReadPartitions` 属 kafka-go；何时探针、行集取谁的并集、null 怎么表达属插件；宿主零改动。
- **代价**：组消费每次多一次往返（真机 ~30–80ms）；`mq groups --group --topic` 多一次 Metadata。授权被拒时立刻返回 7，比原先「等满窗口再返回空」快得多。
- **回归**：`mq consume --group <无权限组>` → exit 7 + broker 原文；`mq groups --group` 在「部分提交 / 全未提交 / 单分区」三种情形下都出满行，`lag` 分别为 `数 / null / null`。真机记录见 `docs/09-acceptance.md`「Kafka 分区语义与消费组可观测（v0.2.8）」。

### ADR-071 `Kill()` 先排空 stdout 到 EOF，再关 mux（污染判定不许被时序掩盖）

- **背景**：`TestEchoChaos` 依赖插件往 stdout 写一行非 JSON（`LOOM_ECHO_CHAOS=1`），宿主用 `pluginStdout` 校验器判「污染」。调用顺序是 `Invoke` 成功 → `cl.Kill()` → `cl.StdoutOK()`。而 `Kill()` 里发完 `Control.Quit` 就立刻 `mux.Close()`：**流上还有没被 `io.Copy` 读走的字节时直接把流关掉，那些字节就丢了**。插件已经退出、这行污染还在管道里，于是 `StdoutOK` 看到「干净」——macOS runner 上偶发通过，Linux/Windows 上稳定失败，同一条断言两种结论。
- **决策**：`Control.Quit` 之后、`mux.Close()` 之前，先等 `c.stdoutDone`（`io.Copy` 结束）关闭，2s 兜底上限。EOF 随插件退出到来，所以等待有界；`StdoutOK` 里原有的等待保留（幂等），让「先 Kill 再判」这类老调用点也不受顺序影响。
- **为什么不是别的**：
  - **改测试顺序（先 `StdoutOK` 再 `Kill`）**：只是让这个用例不敏感，真实缺陷是「关流会吃掉 in-flight 字节」，任何依赖 `Kill` 后判定的地方都会中招，靠调用方自觉等于把不变量变成约定。
  - **加 sleep**：时序竞态用睡眠盖，既不确定又拖慢每次调用。
- **归属**：流序与生命周期属宿主（§3/I1）；插件零改动，`LOOM_ECHO_CHAOS` 只是测试钩子。
- **代价**：`Kill()` 多一次有界等待（正常路径是微秒级，插件退出即 EOF）；2s 上限只在插件卡死时生效，那时本来就要走超时路径。
- **回归**：`go test ./internal/cli -run TestEchoChaos -count=15` 15/15 通过（55s）；macOS runner 由 CI 复跑确认。

### ADR-072 集群主节点枚举必须加锁；`db.schema` 在集群上逐分片取键

- **背景**：真集群（Redis 7.2.5，3 主 0 从，7000/7001/7002）上 `db.scan` 间歇回报 `nodes:2`。三次分片里少一个，等于**少扫一个分片的键**，而且末片还可能提前 `done:true`——agent 会把它当成「扫完了」。根因不在 go-redis，也不在集群：`ClusterClient.ForEachMaster` 给**每个主节点起一个 goroutine** 调回调，`clusterMasters` 在回调里做无锁 `append`，并发 append 丢元素。`go test -race` 直接抓到 DATA RACE，`masters=2` 与 `for=3` 同时出现；修前 60 次扫描中 4 次只拿到 2 个分片（约 7%）。
- **决策 1**：`clusterMasters` 只做「转发」，收集逻辑抽到 `collectMasters(forEach)`，append 加 `sync.Mutex`，排序在收集完成后做。`-race` 从「报 DATA RACE」变成干净。
- **背景 2**：同一次实测发现 `db.schema` 在集群上只回 **1 个键**（全库 7 个）。`db.schema` 走 `KEYS *`，而 `KEYS` 是单键命令，`ClusterClient` 只把它发到一个分片——和 `db.scan` 注释里早已写明的「集群没有集群级操作」是同一个坑，只是 `schema` 没照那条边界处理。
- **决策 2**：`db.schema` 在集群上逐主节点取 `KEYS *` 再并集、按名字排序；单机路径不变（仍是那一个节点的 `KEYS *`）。口径统一为「全库键名」，与 `db.scan` 的「全分片」对齐。
- **为什么不是别的**：
  - **`db.schema` 只回分片、文档写清**：那正是 I3/ADR-063 一路在禁的「静默少给」；而 `db.scan` 已经按分片拆了游标，`schema` 却给半份，同一个插件两种口径。
  - **给 `schema` 也加 `node` 参数让调用方自己拼**：`db.schema` 的契约是「这个实例里有什么」，把拼装责任推给 agent，等于让每个 agent 各自实现一遍集群遍历。
  - **用 `SCAN` 代替 `KEYS`**：`db.schema` 在任何后端都是「列全集」，单机上的既有语义就是 `KEYS *`；这里只把范围从「一个分片」补成「全部分片」，不顺手改分页语义（`db.scan` 才是分页原语）。
- **归属**：`ForEachMaster`/`Keys` 属 go-redis；加锁、并集、排序属插件；宿主零改动。
- **代价**：集群 `db.schema` 多 N-1 次往返（N=分片数），仍是每分片一条 `KEYS`；`KEYS` 本身在大库上的开销与单机一致，没有新增。
- **回归**：`plugins/db-redis/cluster_test.go` 的 `TestCollectMastersConcurrent`（8 并发 × 200 轮，锁缺失时几乎必然丢元素）与 `TestCollectMastersPropagatesError`；真集群上 60/60 次扫描 `nodes:3`、`db.schema` 稳定 7 键且有序。真机记录见 `docs/09-acceptance.md`「Redis Cluster（v0.2.9）」。

### ADR-073 Redis 客户端证书（mTLS）作为参数暴露，成对出现

- **背景**：Redis 侧 TLS 与 ACL 已在真集群上验证（09「F. 传输加密与账号授权」），但当时实验室是 `tls-auth-clients no`——服务端不要求客户端证书。要支持 `tls-auth-clients yes` 的双向认证，连接侧必须能提供客户端证书与私钥；而插件此前只映射 `tls` / `tls_ca`，**没有客户端证书这条路径**。这是能力缺口，不是"没测"。
- **决策**：新增两个连接参数 `tls_cert`（PEM 证书路径）与 `tls_key`（PEM 私钥路径），在 `tlsFromParams` 里用标准库 `crypto/tls` 的 `LoadX509KeyPair` 装载到 `tls.Config.Certificates`。两者**必须成对**：只给一半 → `BAD_ARGUMENT`，错误里带上实际收到的两个值。
- **为什么不是别的**：
  - **一个参数 `tls_client_pem` 装「证书+私钥」两段 PEM**：非标准形态，用户手上的证书/私钥几乎总是两个文件，逼人先拼一次；而且 `LoadX509KeyPair` 就该吃两个 path。
  - **只给一半时静默降级为「不认证」**：那样连不上时用户看到的是服务端握手失败，而不是"你少配了 key"，把配置错误伪装成网络问题（I3/I4 都不允许）。
  - **顺手加 `tls_insecure` / 最小版本开关**：YAGNI。`tls: skip-verify` 已经覆盖联调；TLS 版本与套件交给 Go 的默认策略，不自造旋钮。
- **归属**：参数映射与 PEM 装载属插件（TLS 机制属 `crypto/tls`）；宿主零改动，不透传、不认识 `tls_cert`。
- **代价**：两个新增可选参数；不配时行为与 0.4.2 完全一致（`mode == ""` 且无 cert 时返回 nil 配置，走 DSN 语义）。
- **回归**：`plugins/db-redis/main_test.go` 的 `TestBuildClientMTLS`（自签 ECDSA 对：成对→装配成功、只给 cert→`BAD_ARGUMENT`、文件不存在→`BAD_ARGUMENT`）；真机在 `tls-auth-clients yes` 的 TLS 集群上验证，记录见 `docs/09-acceptance.md`「F」的 mTLS 小节。

### ADR-074 误用即报错：宿主不静默修正调用方输入

- **背景**：v0.3.0 之前，宿主对调用方输入的**错误形态**做了三种"善意的修正"，实测每一条都能让 agent 在"成功"里拿到不是自己要的东西：

  | 误用 | 修复前实测 | 后果 |
  |---|---|---|
  | `loom db frobnicate` | `exit 0`，stdout **0 字节**，用法写 stderr | 拼错能力名被当成成功；agent 拿不到信封，无从判断 |
  | `loom db query -i x --sql "select 1" "select 2"` | `exit 0`，多余位置参数**被丢弃** | agent 把语句写在位置参数上时，只看到上一次的 `--sql` 生效 |
  | `--output yaml` | `exit 0`，返回 json | 要求 yaml 拿到 json，表面成功、语义错位 |
  | `--timeout abc` / `--timeout 999s` | `exit 0`，**静默回落 30s / 静默截断 300s** | agent 以为拿到了 999s 窗口，实际 300s |
  | `--max-messages 5000`（声明 `[1,1000]`） | `exit 0`，插件**静默换成 10 条** | 以为读了一大批，实际 10 条，且 `ok:true` |

  前三条属宿主契约面（AGENTS §6.1.1「宿主拥有 agent 契约」），后两条属"声明即承诺"被插件单方面打折。
- **决策**：
  1. 群组命令（`loom <kind>`）可运行：**无子命令** → 用法（stderr、exit 0，与 `loom` 一致）；**有子命令但不认识** → `BAD_ARGUMENT` 信封 + exit 2，message 里带 `unknown command "x" for "loom <kind>"（可用: …）`。
  2. 能力命令 `Args: cobra.NoArgs`：位置参数一律 `BAD_ARGUMENT`。
  3. `--output` 只接受 `json`；其它值在 `PersistentPreRunE` 里统一拒绝（元命令与能力命令一条规则）。
  4. `--timeout` 非法/非正/超 300s 一律 `BAD_ARGUMENT`，**不回落、不截断**。
  5. 入参 `config_schemas` 里声明的整数 `minimum`/`maximum` 由宿主在调用前校验（与 ADR-045 的 `enum` 同一处、同一类结论），越界 → `BAD_ARGUMENT` 并点明声明区间。
- **为什么不是别的**：
  - **保留 clamp、只加 `warnings`**：警告不改变"拿到的东西不是要的东西"。`ok:true` + `warnings` 的信封仍会被"只看 `ok`/`exit_code`"的 agent 忽略，等于把静默从 `warnings` 里重演一遍。
  - **把区间校验交给各插件自己报错**：那是 11 份重复的边界判断，且新插件漏写就退回静默（DRY）。`minimum`/`maximum` 已经是插件自述的**数据**，宿主只做判断——与 `enum` 的分工完全一致（ADR-045）。
  - **对未知子命令仍走 cobra 的 `ErrHelp`**：`ErrHelp` 语义是"请人看用法"，它必然 exit 0、必然不发信封。对 agent 面（N1：stdout 恰好一个信封），这条路径不存在。
  - **顺带把 `--timeout` 上限抬到 600s**：没有证据表明 300s 不够用；抬上限是另一个决策，不在"修正误用"里夹带。
- **归属**：全部在宿主（`internal/cli`：`dynamic.go` 的命令树与入参契约校验、`root.go` 的 flag 校验与归因、`session.go` 的装配顺序）。插件零改动——插件仍然是自己语义的权威，宿主只拒绝**声明已写明的违约**。
- **代价**：`--timeout 999s`、`--output yaml` 这类以前"能跑"的调用开始返回 exit 2。这是有意的破坏性变更（03 §6 第 3 条），已在 CHANGELOG 标注。
- **回归**：`internal/cli/misuse_test.go`（未知子命令 / 裸群组 / 位置参数 / `--output` / `--timeout` 四值 / `parseTimeout` 边界 / `rangeViolation` 表驱动 / enum 优先）；真机记录见 `docs/09-acceptance.md`「H. 误用即报错」。

### ADR-075 Kafka「broker 暂时没就绪」归 `CONNECT_FAILED`，语义错仍如实 `GENERIC`

- **背景**：新建 KRaft broker 的首次组消费，真机返回 `[15] Group Coordinator Not Available`（`__consumer_offsets` 还没建好）。修复前信封是 `code=GENERIC` / exit 1：message 是原文没错，但**类别**是错的——agent 看不出"等几秒重试就会好"，只能把一次正常自愈当成故障上报。同一窗口还实测到 `[16] Not Coordinator For Group`。
- **决策**：
  1. `mq-kafka` 新增 `retriableErr`，只收**拓扑与协调器未就绪**这一窄集合：15 / 16 / 14 / 5 / 6 / 80 / 41 / 19 / 20。命中 → `CONNECT_FAILED`（exit 5，03 §3.1 里 exit 5 的语义正是"重试有意义"）。
  2. `fail` 顺序固定为 授权(7) → 可重试(5) → 调用点默认码，且**已分类的 `PluginError` 原样上行**（错误只处理一次）。
  3. 语义错**不进**这个集合：`UnknownTopicOrPartition`(3)、`InvalidMessage`(1) 等仍按默认码走 `GENERIC`，message 原文不动。
- **为什么不用 `kafka.Error.Temporary()`**：kafka-go 把协议的 retriable 集合整体实现进了 `Temporary()`，其中包含 3、1 这类"你要的东西不存在 / 请求语义不对"的码。直接用它 = 把"参数写错"报成"服务抖动" exit 5，agent 会无脑重试一个永远好不了的调用。这也违反本项目的口径：目标系统的语法/语义错如实透出，不替它包装。
- **为什么不开新错误码**（如 `RETRY_LATER`）：错误码是共享类型面（SDK）的词汇，为一类 Kafka 瞬时状况新增词汇，会让所有驱动都多一个"我永不产生"的枚举值；而 exit 5 的既有语义已经精确覆盖"重试有意义"。
- **顺带修掉的真机缺陷**：`probeGroupAccess` 首版把 `describeGroups` 已分类的错误又套了一层 `fail`，实测把 15 从 5 降回 1，且 message 被加上 `CONNECT_FAILED: ` 前缀（违反 I4）。现由 `fail` 的透传守卫与回归用例钉住。
- **归属**：插件（`plugins/mq-kafka`：`retriableErr` / `fail`）。宿主零改动——它只读 `error.code`。
- **回归**：`plugins/mq-kafka/retriable_test.go`（九个可重试码 + 包装形态 / 四个语义码保持 GENERIC / 授权优先 / 二次包装守卫）；真机复现见 `docs/09-acceptance.md`「Kafka 错误类别：15/16 → exit 5」。

### ADR-076 错误分类只用驱动类型判定，不做文本启发式；message 一律透传

- **背景**：把 11 个插件逐个过了一遍 `types.E(...)` 与分类函数，发现三种"自造"：
  1. **按错误文本猜类别**：`strings.Contains(lower, "connection")` / `"dial tcp"` / `"refused"` / `"no listener"` / `"tns:"`（PG、MySQL、Oracle 各一份）。这类判定会把 `syntax error at or near "connection"` 判成连接失败，也会在驱动换一次措辞后整体失效。
  2. **对任意 error 做前缀匹配**：Redis 的 `strings.HasPrefix(err.Error(), "NOPERM")`——连"本地解析失败、文本里恰好有 NOPERM"的错误都能被判成授权拒绝。
  3. **重复包装**：v0.4.1 前 Kafka 把已分类的 `PluginError` 又包一层（ADR-075 已修）。
- **决策**：
  1. **能拿到类型就用类型**：`*pgconn.PgError`（42501 / 28xxx）、`*mysql.MySQLError`（错误号）、`net.Error`、`driver.ErrBadConn`、`*sftp.StatusError` / `os.ErrPermission`、`kafka.Error` 哨兵、`pgconn.SafeToRetry`、`redis.HasErrorPrefix`（库自带，只认服务端错误类型 + 前缀）。
  2. **拿不到类型就 `GENERIC`**：不猜、不映射。Oracle 只给文本，因此按 `ORA-\d{5}` 的**错误号**判定（12154/12541… 一类网络码、01031 权限码），而不是猜整句话。
  3. **message 永远透传**：分类只决定 `error.code`；文本不截断、不改写、不加 `CODE: ` 前缀（I4）。唯一例外仍是凭据密文 → `***`。
  4. **分类只做一次**：已分类的 `PluginError` 原样上行，任何"再包一层"都算缺陷。
- **为什么不是"更聪明的分类器"**：错误类别只服务于 agent 的**分支动作**（重试 / 换凭据 / 换身份 / 改调用）。判不出来的情况本来就该落到 `GENERIC` 让 agent 读原文；猜错的代价是 agent 按错的动作行事，比不分类更糟。这也是 §1.1 零号原则在错误面的同一句话：**不制造能力天花板，也不替目标系统编造语义。**
- **实测（本轮）**：Redis 7.2.5（VM，ACL 用户 `loomro` 只有 `+get`）执行 `SET` → `NOPERM User loomro has no permissions to run the 'set' command`，`errors.As(redis.Error)`=true、`HasErrorPrefix("NOPERM")`=true；错误口令 → `WRONGPASS invalid username-password pair or user is disabled.` 同样命中。即新判定在真实服务端错误上成立，旧文本启发式可以删掉。
- **代价**：MySQL/PG/Oracle 的"长得像连接错误但其实是语义错"的调用，从 `CONNECT_FAILED` 变回 `GENERIC`（这是修正，不是退化）；本机当时无 PG/MySQL 实例，二者的真机回归留待下一次有实例时补，单测已覆盖类型判定的正反例。
- **归属**：插件（各自 `queryErr` / `classify` / `fail`）。宿主零改动——它只读 `error.code` 与 `exit_code`。

### ADR-077 我方 deadline 到了 → `TIMEOUT`(6)，不是 `CONNECT_FAILED`(5)

- **背景**：CI 首次把"慢语句 + `--timeout 1s`"变成断言后，MySQL 分支红了：
  `SELECT SLEEP(5)` 在 1s 处返回 `exit 5 CONNECT_FAILED`，message `context deadline exceeded`。
  原因是 `context.DeadlineExceeded` **实现了 `net.Error`**（`Timeout() == true`），
  而 `queryErr` 里"`net.Error` → 连接失败"这条分支在类型断言上先命中了。
  PG 分支当时没暴露，只是因为宿主先做了软取消（`rpc call Invoke cancelled`）没走到驱动错误。
- **决策**：凡是"我方时钟到了"，一律 `TIMEOUT`(6)，并**先于** `net.Error` 判定：
  `errors.Is(err, context.DeadlineExceeded)`。理由与 ADR-076 同源——分类只表达**谁的问题**：
  - 目标系统说"你连不上" → `CONNECT_FAILED`；
  - 我们自己等不及了 → `TIMEOUT`。
  把后者说成前者，会让 agent 以为"换地址/换凭据可能有用"，而实际该做的是**给更多时间或换策略**。
- **落点**：`db-mysql` / `db-postgres` / `db-oracle` / `db-redis` 的分类函数各加一条前置判定
  （`db-redis` 的 pipeline 分支同样处理）。`mq-kafka` 与 `http` 早已按此实现（`DeadlineExceeded`/`Canceled` → 6），本轮只是把四处遗漏补齐。`mq-mqtt` / `file-sftp` 不走 ctx deadline（paho / pkg-sftp 无 ctx 语义），不加。
- **实测**：MySQL 8.0.28 + `--timeout 1s` 后由 `5 CONNECT_FAILED` 变为应当的 `6 TIMEOUT`（CI `e2e-backends` 断言）；PG 17.2 本机 `pg_sleep(8) --timeout 2s` → 2.2s 返回 `6`。
- **代价**：无行为退化——真正的连接失败仍是 `net.Error` 且不含 deadline，仍归 5。

### ADR-078 「没跑完」不许报成功：`--wait` 与 `--timeout` 是两件事

- **背景**：`mq consume` 有两个时限来源——**能力语义**的 `--wait`（在窗口内最多收 N 条，窗口到点返回已取到的批次，空批是**事实**），与**宿主契约**的 `--timeout`（这次调用必须在这个时刻前给出结论）。二者的错误表现都是 `ctx` 到期，而两个插件都写成"到期就 break，把已取到的（可能是 0 条）当结果返回"：
  - `mq-kafka`：`readCtx` 上 `errors.Is(DeadlineExceeded|Canceled)` → `break`；
  - `mq-mqtt`：`select` 里 `case <-ctx.Done(): break loop`。
  结果是插件对外声称"窗口里没有更多消息"，而它连窗口都没走完——**这是一条假事实**，比报错更糟：agent 会据此认为已消费干净。
- **决策**：到点后看**父 ctx**（`ctx.Err()`），不看派生的 `readCtx`：
  - 父 ctx 仍活着 → `--wait` 用完 → 空批是事实，正常收尾；
  - 父 ctx 已到期/取消 → 返回 `TIMEOUT`(6) / `CANCELLED`(1)，message 明说"批次不完整"。
  一句话：**分类之外还有一层诚实——"我方时钟到了"不仅不能报成 5/1，也不能报成 OK。**
- **与 ADR-077 的关系**：同一条原则的两种形态。077 是 DP/DB 侧"该归 6 的被归了 5"；078 是 MQ 侧"该报错的被报成了成功"。判定都是 `parent ctx`，落点都在插件（宿主零改动）。
- **实测与验证状态（如实分开写）**：
  - 插件层：`TestParentCtxErrIsNotEmptyBatch`（两个插件各一份）断言"父 ctx 活着 → nil / deadline → 6 / cancel → 1"。这条**在修复前必红**（旧代码根本没有这个分支）。
  - CLI 层：`mq consume --wait 5s --timeout 1s` 在 `e2e-mq` 断言 `exit 6 TIMEOUT`。**注意**：CLI 层的 6 在修复前也成立——`sdk/client` 的软取消路径（`client.go:63-73`）在 `ctx.Done()` 后无论如何都会返回 `TIMEOUT`，插件的返回值被丢弃。所以这条断言钉的是"用户看到 6"，不是"插件说了真话"；插件那半由单测盯住。两者都要有，缺一条就会出现"测试绿但插件在撒谎"。
- **代价**：MQ 消费在超时/中断时不再返回部分批次（`messages` 字段消失，变成错误信封）。这是有意的：部分批次的语义是"窗口内只收到这些"，而"没跑完就退出"时这个说法不成立。组消费在错误路径上**不提交**位点，重试会重读，语义仍是 at-least-once。

### ADR-079 ctx 的三种结局只有一个判定：`types.CtxCode` / `types.CtxCodeOf`

- **背景**：ADR-077 把"我方 deadline → 6"补进了四个 db 驱动，ADR-078 把"没跑完不许报成功"补进了两个 MQ 插件。审完剩下的 `ctx.Done()` 落点，发现三件事：
  1. `mq-kafka` 的 `describeGroups` 重试等待里 `case <-ctx.Done(): return ErrTimeout` —— Ctrl-C 打断 `mq groups` 会被**谎报成超时**（该是 1）；
  2. 同一函数的 `coordAddr` / `DescribeGroups` 网络错误一律 `fail(ErrConnectFailed, err)` —— ctx 到期时驱动返回 `context.DeadlineExceeded`，又变成 **5**（ADR-077 的又一个现场，只是不在 db 插件里）；
  3. 四个 db 驱动只判 `DeadlineExceeded`，`context.Canceled` 会一路落到 `net.Error` 或 `GENERIC`。GENERIC 同为 1、看不出差别，但**"被人打断"与"出错"在信封里是同一句话**，agent 无法区分。
  更根本的是：这条判定（活着 / 到期 / 取消）已经在两个 MQ 插件里各写一份 `parentCtxErr`，再补两处就是第三、第四份。
- **决策**：把判定提到共享类型面，只暴露**判定**、不暴露**文案**：
  - `types.CtxCode(ctx) ErrorCode`：活着 → `""`，到期 → `TIMEOUT`，取消 → `CANCELLED`；
  - `types.CtxCodeOf(err) ErrorCode`：按错误链问同一件事，供"手里的错误可能来自 ctx"的分类入口使用。
  插件侧固定写法：`if code := types.CtxCodeOf(err); code != "" { return types.E(code, msg) }`，**再**走驱动类型 / `net.Error` 那套；message 由现场给（哪个操作没跑完只有调用方说得清，I4 不许写"failed to"式空话）。
- **为什么放 `sdk/types` 而不是各插件或宿主**：它是纯函数，只依赖 `context` 标准库，不碰 I/O——不违反 §3 对 `types` 的约束；放插件里必然六份漂移，放宿主则插件用不上（依赖方向只有 宿主→SDK、插件→SDK）。**宿主侧另有一份 `cancelCode`（`sdk/client`）不是重复**：那是"软取消宽限期结束后给 agent 的结论"，用的是宿主自己的时钟，与插件观察到的 ctx 是两件事（ADR-078 已写明 CLI 层 6 与插件层判定各管一段）。
- **落点**：`mq-kafka`（`parentCtxErr`、`describeGroups` 等待与两条网络错误）、`mq-mqtt`（`parentCtxErr`）、`db-mysql` / `db-postgres` / `db-oracle` / `db-redis`（含 pipeline 分支）——把各自的 `errors.Is(err, context.DeadlineExceeded)` 换成 `CtxCodeOf`。这是**归并**而不是新增一层：判定变少了一处，同时把"取消 → 1"补齐。
- **验证**：`sdk/types` 的 `TestCtxCode` / `TestCtxCodeOf` 钉判定本身（含"DeadlineExceeded 不得判成 CONNECT_FAILED"这条 ADR-077 回归点）；插件侧原有表驱动（deadline → 6）继续跑，各加一行 canceled → 1；`mq-kafka` 新增 `TestCtxCutShort` 盯 `describeGroups` 的等待分支（修复前必红）。
- **代价**：`sdk` 导出面 +2 个函数（契约变更，03 与 docs/02 同步登记）。`db` 侧的取消从 `GENERIC(1)` 变成 `CANCELLED(1)`——退出码不变，只让信封说清是谁打断的。

### ADR-080（记录性）`rowsToResult` 在四个 db 驱动里各有一份 —— 这是架构允许的重复，不是待办

- **现象**：`db-file` / `db-postgres` / `db-mysql` / `db-oracle` 各有一个把 `*sql.Rows` 转成
  `{columns, rows, row_count, truncated}` 的同名函数，实现几乎逐字相同（差异只有 `db-file` 的
  `modernc.org/sqlite` 返回类型与 `affected` 取法）。
- **为什么不归并**：AGENTS.md §3 的不变量是**插件之间互不依赖**、`sdk/types` 只放纯类型与判定。
  把 `rowsToResult` 提到 `sdk` 会做两件这个项目不做的事：① 让 SDK 依赖 `database/sql`（它现在不依赖任何
  标准库之外的 I/O 类型，是"零依赖类型面"的一部分）；② 让宿主与 SDK 拥有"某一类插件的实现细节"。
  第三个重复点出现时的规则是"归并到共享面"，但共享面的边界由依赖方向决定，而不是由重复次数决定——
  这里能选的位置只有 SDK，而 SDK 不是它该去的地方。
- **代价与兜底**：四份实现可能各自漂移。兜底不是"靠人记得"，而是**行为断言**：
  `acceptance-db.sh`（sqlite）与 `acceptance-backend.sh`（pg/mysql/oracle）对同一组
  `--max-rows` / `truncated` / 多语句 `affected` 给出同形状断言（v0.4.8 补齐），
  `TestQueryMaxRows`（db-file）钉住离线可跑的那份。漂移会先让断言红，而不是等 agent 解析失败。
- **何时重审**：第五个 db 驱动出现，或 SDK 决定引入 `database/sql`（例如提供"连接池"级能力）时。
  两者都会改变上面的判断。

### ADR-081 `db:mongo` 的读写出参是 `documents` / `affected`，不是 `columns+rows`；能力名是语义位，查询语言归驱动

- **背景**：给 `db` kind 加第五个驱动 MongoDB（`plugins/db-mongo`，`go.mongodb.org/mongo-driver/v2`）。
  Mongo 没有 SQL：`db.query` 的入参不可能是 `--sql`，结果也不可能天然对齐 `columns+rows`
  （文档是嵌套结构，`_id` 是 ObjectID，字段类型可以是 BSON 特有的 Int64/Decimal128/Binary/DateTime）。
  两条路摆在面前：
  1. 硬套 SQL 形状：把 filter 序列化成"伪 SQL"、把文档拍平成列——**那是撒谎**：驱动根本没有这条查询语言，
     agent 学到的"loom db query 支持 mongo 方言 SQL"是假的；
  2. 让同能力在不同驱动上给出不同入参/出参——那命令面就失去唯一性。
- **决策**：分三层切开，各归各家：
  - **能力名是语义位**（`db.query` = "读一批记录"、`db.write` = "写并回报变更数"），跨驱动稳定；
  - **入参/出参形状由插件在 manifest 自述**（ADR-041），所以 `db:mongo` 的 `db.query` 是
    `collection + filter/projection/sort/max_rows` → `{documents, document_count, truncated}`，
    `db:redis` 的 `db.scan` 是 `pattern + cursor + count` → `{cursor, keys, count, done}`。
    宿主只知道"能力名 + schema"，不解释任何一个键的语义；
  - **查询语言属于驱动**：Mongo 的"原样下发"能力是 `db.aggregate`——`pipeline` 逐段交给服务端，
    插件不解释阶段名、不改写、不预判（I5）。SQL 驱动的"原样下发"是 `--sql`，两者是**同一件事的
    两种方言表达**，不是两个不同的能力。
- **`affected` 取哪个计数**：`insert` = `len(InsertedIDs)`；`update` = `MatchedCount`；`delete` = `DeletedCount`。
  `update` 不用 `ModifiedCount`：它与 SQL 的 `RowsAffected`（"命中的行数"）同义，`ModifiedCount`
  是"值真的变了"的数，"写回同样的值"时两者不同。让 `affected` 有两种含义，等于让 agent 无法对账。
  `ModifiedCount` 想暴露时另开字段，不挤占 `affected`。
- **无条件写**：`update` / `delete` 的 `filter` 必填。缺参数被拒不是策略（§1.1 管的是"该不该做"），
  而是"没有匹配条件的写"这个请求本身不完整——要动整个集合就显式写 `{}`，让意图留在参数里。
  真正的授权边界仍在 Mongo 的 role（`read` / `readWrite` / 自定义）上，插件不做二次授权。
- **`db.schema`**：文档库没有列，结构自述是**集合 + 索引**（`{collections:[{name, indexes:[{name, keys, unique}]}]}`），
  集合名排序（信封要可对账，驱动的返回顺序不是契约）。
- **类型保真**：入参走 `bson.UnmarshalExtJSON`（`json.Marshal` → ExtJSON），不用 `map[string]any` 直转——
  后者只能拿到 `float64`，会把每个整数静默存成 double；出参 `norm()` 把 ObjectID → hex、
  Decimal128 → 字符串、Binary → base64（不猜文本编码，同 ADR-037）、DateTime → RFC3339Nano。
  DSN 里的库名（`mongodb://host/db`）就是默认库，`instance.config.database` 显式给出时优先。
- **错误分类**（ADR-076 的同一套）：只按驱动类型/错误号 —— `HasErrorCode(13)` → 7、
  `HasErrorCode(18)` → 5、`net.Error` → 5、建连阶段默认 5、其余 1；URI 形状错由
  `connstring.ParseAndValidate` 在 `Connect` 之前拦成 2；message 一律驱动原文（口令脱敏）。
- **代价**：`db` kind 的能力面在"形状"上不再统一（SQL 驱动给 `columns+rows`，文档驱动给 `documents`）。
  这是**声明化的必然结果**，而不是缺陷：agent 本来就要按 `loom schema <cap>` 的结果解析，
  而 schema 由插件自述；真正被保证不变的是信封外形、`exit_code` 语义与错误码集合。

### ADR-082 `db.query` / `db.write` 增加 `params`（JSON 数组文本）——绑定由 SQL 驱动完成，插件只做类型还原

- **背景**：四个 SQL 驱动一直把 `--sql` 原样交给 `QueryContext/ExecContext`，但**从不传 args**。
  `database/sql` 的绑定能力（`?` / `$1` / `:1`）在 loom 里因此没有任何入口：agent 想传一个值，
  只能把它拼进 SQL 文本。而值一旦含引号、换行、反斜杠，拼出来的语句就不再是它想要的语句
  （轻则语法错，重则注入）——这属于 F7「驱动支持的一切语法通过」缺的那一半：语法过了，参数没过。
- **决策**：
  1. `db.query` / `db.write` 增加入参 `params`：**JSON 数组文本**（`--params '[1,"a",null]'`），
     顺序即占位符出现顺序；省略、空串、`[]` 都等于"不绑定"。
  2. **为什么是 JSON 文本而不是重复 flag 或结构化数组**：宿主的 `array` 入参按 `items.type`
     逐元素还原，只能单类型——绑定需要**混合类型**，且 `65` 不能变成 `"65"`（类型一变，PG 那边
     就是 `text` 与 `integer` 的比较错）。JSON 文本让类型由值自己说，也与 `db:mongo` 的
     `filter/projection/sort` 承载 ExtJSON 是同一条先例。数值用 `json.Number` 区分整数/浮点，
     整数走 `int64`、其余走 `float64`（默认解码把一切压成 `float64`，19 位整数直接丢精度）。
  3. **只绑标量**（string/number/boolean/null）。嵌套数组/对象一律 `BAD_ARGUMENT` 并给出做法
     （自己序列化成字符串，让 SQL 侧转换）：各驱动对 array/jsonb 字面量的绑定语义并不一致，
     插件替它猜就是撒谎。
  4. **占位符语法不翻译**：`$1`（PG）、`?`（MySQL/SQLite）、`:1`（Oracle）原样交给驱动，
     与"SQL 原样下发"同一条原则（§2.4 借驱动的语义）。
  5. **参数个数不做预检**：个数与占位符不符由驱动/服务端原文报出（I4 零加工）。
     预检需要解析方言，做一半的预检只会误伤合法语句。
  6. 解析只有一份：`sdk/types.BindArgs`（与 ADR-079 的 `CtxCode` 同理——同一事实一处表达，
     四处各写必漂移；纯函数、只依赖标准库，不违反 §3 对 `types` 的约束）。
  7. **Redis / Mongo 不声明 `params`**：它们的"参数"是命令串与 ExtJSON 过滤文档，没有可绑定的
     位置位。显式传 `--params` 给这两类实例会被宿主 fail-closed 拒掉（兄弟插件未声明，§2.1）。
- **代价（协议本身的边界，不是实现偷懒）**：
  - **PG**：绑定只能走 extended 协议，而 extended 协议**只装一条语句**；多语句是 simple 协议的
    专属能力（ADR-029 的 affected 累加就靠它）。两者在协议层互斥，插件不替调用方取舍：
    带 `params` 时走 extended，真把多语句塞进去由服务端原文报
    （`cannot insert multiple commands into a prepared statement`）。
  - **MySQL**：无参数时优先走 `driver.Execer` 的 Raw 通道（拿 `AllRowsAffected()` 的多语句总和），
    带 `params` 时**必须跳过**该通道——它只收语句串，走了等于把参数静默丢掉（§2.1）。
    于是带参数的写按单条语句的 `RowsAffected` 报 `affected`；单条语句下两种口径完全一致。
  - **Oracle / SQLite**：`database/sql` 原生支持，无额外取舍。
- **验证**：`sdk/types` 的 `TestBindArgs` 钉住类型化、大整数精度、嵌套与尾部多余内容拒收；
  本机 `db-file`（sqlite）真跑 8 项（四类标量、含引号与换行的值逐字往返、占位符数不符时
  `missing argument with index 2` 原文 + exit 1、嵌套/坏 JSON → `BAD_ARGUMENT(2)`、无 params
  的老用法不变、`9223372036854775807` 精确）；pg/mysql/oracle 的绑定用例进各自的 CI 验收。

### ADR-083 `db.query` 出参增加 `column_types` —— 类型名由驱动说，插件只搬运

- **背景**：`rows` 里的值在插件层就被 `norm()` 归一化成 JSON 可表达的形状
  （`timestamp/timestamptz → RFC3339 字符串`、JSONB → 字符串、`BLOB/bytea` → 字符串，
  未归一化的类型一律不加前缀）。对 agent 而言，`"2026-12-07T00:00:00Z"` 与
  `"2026-12-07T00:00:00Z"` 这种普通文本**在结果里长得一模一样**：它可以照常展示，
  但无法据此决定"这列该按时间排序、该当 JSON 解析、还是该 base64 还原"。
  `columns` 只给名字，`row_count`/`truncated` 是量，类型信息在整个出参里没有任何位置——
  这是 F7（驱动支持的能力通过）在**出参**侧的缺口，与 ADR-082 在入参侧的缺口对称。
- **决策**：
  1. `db.query` 出参增加 `column_types`：**与 `columns` 同序、等长的字符串数组**，
     内容是驱动自述的类型名（SQLite `INTEGER/TEXT`、PG `int4/text/jsonb/timestamptz`、
     MySQL `INT/VARCHAR`、Oracle `NUMBER/VARCHAR2`）。它描述的是 `rows` 里**同一列**的值。
  2. **类型名原样取驱动给的名字，不做统一映射**：把 `int4`/`INT`/`NUMBER` 归一成 `integer`，
     就是把"数据库说它是什么"改写成"我们以为它是哪一类"——同一事实两处表达（§1 DRY），
     且必然在某个方言上错（`NUMBER(10,2)` 与 `INT4` 不是一回事）。取值口径随方言，这正是
     它的价值：agent 面向的是**目标系统**的类型系统，不是 loom 造的第四套。
  3. **取不到就给空串，不猜、不省略**：`column_types` 恒为数组，长度恒等于 `columns`
     （未声明类型/驱动未回时对应位置是 `""`）。agent 不需要 defensive parsing（I1）。
  4. 各驱动按自己的 API 取：`database/sql` 的 `Rows.ColumnTypes()` + `DatabaseTypeName()`
     （db-file / db-mysql / db-oracle）；PG 用服务端 `RowDescription` 的 OID 经
     `pgx.Conn.TypeMap().TypeForOID()` 反查类型名（pgx 原生 `pgx.Rows` 没有 `ColumnTypes`）。
  5. 与 ADR-080 一致：**四份实现各自拥有、不共享**——类型名怎么取是本驱动/本库的知识
     （`DatabaseTypeName` vs OID 反查 vs 未来驱动的新 API），抽到 SDK 只会让共享面长出方言分支。
  6. manifest 的 `db.query` 出参声明加 `column_types: {type: array, items: string}`；
     `db.schema` 的声明（ADR/`7da58ec`）描述"表有什么列、什么类型"，`column_types` 描述
     "这次结果里这几个值原本是什么类型"，两者不重复：前者是 DDL 元数据，后者是本次结果集。
- **代价**：
  - 出参多一个键（信封 `result` 内的可选字段），所有 agent 侧读取方需要知道它存在——
    这正是 `loom schema` 存在的理由，声明与真实 `result` 由 `schemacheck` 逐键对账。
  - 类型名是方言原文，agent 若想跨方言分支，需自己维护映射（那是它的事，不是 loom 替它决定）。
  - PG 的 OID 反查依赖连接上的 TypeMap；自定义/未注册 OID 会得到 `""`（fail-open 到"没说"，
    不阻断结果返回——结果本身是有效的，只是类型未知）。
- **验证**：本机 `acceptance-db.sh sqlite` 新增 `C8`（`column_types` 非空）、`C8b`（sqlite 逐字
  `["INTEGER","TEXT"]`，证明同序且是驱动原文）、`C8c`（叠加后 `row_count` 不变，证明没动结果集）；
  四个插件 module `go test ./...` 全绿；pg/mysql/oracle 的具体类型名在 `acceptance-backend.sh`
  的真实后端步骤上核对。

### ADR-084 二进制值出成 `{"$b64":"..."}`，与入参同构 —— JSON 装不下任意字节

- **背景（真机取证，不是推测）**：`db-file` 上
  `SELECT x'00FF80FE'` 出来是 `"\u0000\ufffd\ufffd\ufffd"`。四个字节里有一个 NUL 和三个
  非法 UTF-8 字节；旧的 `norm` 把 `[]byte` 直接 `string()` 交给 JSON 编码器，编码器按规范
  把非法字节替换成 U+FFFD —— **数据在"读"这一步就被改坏，且不可逆**（原始字节再也拿不回来）。
  这是 I4 之外的另一条保真线：不只是错误文本，**值本身**也不能被改写。
- **决策**：
  1. **二进制值出成 `{"$b64":"AP+A/g=="}`**（`sdk/types.BinaryValue`），非二进制值保持原样
     （文本仍是文本，数字仍是数字）。
  2. **值自己带标签，而不是靠 `column_types` 约定**：最初的版本是"裸 base64 字符串 +
     column_types 说明这列是 BLOB"，被真机打回——表达式列（`SELECT x'00FF80FE'`、MySQL 的
     `UNHEX(...)`）驱动不给类型名，agent 拿到裸 base64 与普通文本无法区分；而裸字符串还要求
     agent 记住约定才敢解码。对象形态让"这是字节"成为**值自身可判定的形状**，且与入参
     `{"$b64":...}` 完全同构：读出的字节可以原样写回去（`TestBinaryValueRoundTrip`）。
  3. **判据仍是驱动自述的列类型**，不是值的 Go 类型：go-sql-driver 对**文本列也返回 `[]byte`**，
     按 `[]byte` 判定会把整张表的文本都编码掉。类型名集合（`BLOB`/`TINYBLOB`/`MEDIUMBLOB`/
     `LONGBLOB`/`BYTEA`/`BINARY`/`VARBINARY`/`RAW`/`LONG RAW`/`IMAGE`/`BYTES`）收在
     `sdk/types.IsBinaryColumnType`，**整名比对**（大写、去空白、去 `(n)` 参数），不做子串
     匹配——子串匹配会让 `BLOBX` 之类的名字误命中。
  4. **类型名缺失时的唯一推断**：`IsBinaryValue` 在"类型名为空**且**字节不是合法 UTF-8"时也按
     字节出。这不是猜类型，而是确认一个事实——JSON 字符串装不下这些字节，`string()` 交给编码器
     必然变 U+FFFD（不可逆）。合法 UTF-8 的 `[]byte` 仍按文本出；驱动明说是文本（如 `TEXT`）时
     尊重声明，不因字节恰好脏就改形态。
  5. **不收"底层是二进制但有自己文本表达"的类型**（`GEOMETRY`、`JSONB`）：它们的文本表达由
     数据库定义，插件替它 base64 反而丢信息。
  6. **判定与编码只此一份**：`sdk/types` 的 `IsBinaryColumnType` / `IsBinaryValue` /
     `EncodeBytes` / `BinaryValue` / `DecodeBinaryValue` / `ColumnTypeName`。这不是方言知识
     （谁叫 BLOB 谁叫 bytea 由驱动说），而是**"字节怎么进 JSON"这条协议**——与 ADR-082 的
     `BindArgs` 同类。四驱动各写一张表必然漂移。
  7. **pg 的类型判定走同一条口径**：`pgx` 对文本列返回 `string`、对 `bytea` 返回 `[]byte`，
     其 `norm` 的 `[]byte` 分支直接出 `BinaryValue`（不需要再查列名）。
  8. **入参对称：`params` 里的 `{"$b64":"AP+A/g=="}` 绑定成 `[]byte`**（`sdk/types.BindArgs`）。
     用**显式键名**而不是"裸字符串自动当 base64"或"任意对象"：前者与普通字符串不可区分，
     后者等于给文档字面量开了口子（ADR-082 拒绝的正是"替驱动猜数组/文档语义"）。键集合必须
     恰好是 `{"$b64": string}`，多一个键、值不是字符串、base64 非法一律 `BAD_ARGUMENT` 并说明口径。
- **代价**：
  - 二进制列的体积膨胀 4/3；该列的值不再是标量（agent 要看形状而不是只看类型）。
  - 旧行为（`file.open`/`mq.consume` 的裸 base64）与 db 的形态不一致：那两处是"整个响应体就是
     一个字节流"，没有别的东西需要区分，故保持裸 base64（ADR-037 不变）。
- **验证**：`sdk/types` 的 `TestIsBinaryColumnType`（正反例 12/10）、`TestIsBinaryValue`、
  `TestEncodeBytes`、`TestBinaryValueRoundTrip`、`TestColumnTypeName`、`TestBindArgsBinary`；
  `db-file` 的 `TestQueryBinaryColumnBase64` 断言"BLOB 列 → `{"$b64":...}` 且解出原字节 /
  同表 TEXT 列仍是原文 / `column_types == [BLOB TEXT]`"；真机 `acceptance-db.sh sqlite` 新增
  `C9`/`C9b`/`C9c`/`C9d`（读，含无类型名的表达式列）与 `G9`/`G9b`/`G9c`/`G9d`（写，含
  "字节无损往返"与两种拒收），**54 PASS / 0 FAIL**；pg/mysql/oracle 的 `7.8` 用各自造字节的
  表达式（`'\x00ff80fe'::bytea` / `UNHEX` / `HEXTORAW`）在真实后端核对。

### ADR-085 撤销宿主体积门禁，改用官方 go-plugin 客户端（推翻 ADR-011）

- **问题**：ADR-011 为守住「空载宿主 < 10MB」而自研 go-plugin wire 客户端。这条门禁把 §4 Library-First 逼出了反向结果：**为了一个体积数字，宿主复刻了别人的协议**。而 §4 的第一句是"与外部系统对话的代码，一律用官方或事实标准库，零例外"——原则是原则，体积是自己定的度量；让度量赢，等于把原则写成了例外。
- **决策**：
  1. **删除 N3 的体积门禁**：`空载 < 10MB` 不再是不变量（I9 只保留进程模型）、不再是 CI 门禁、不再是发布断言、不再进验收脚本。
  2. **宿主直接 `import github.com/hashicorp/go-plugin`**（`AllowedProtocols` 只开 `netrpc`）；`internal/runtime` 里自研的握手行解析、流序、broker 交换整层删除。
  3. **"薄宿主"改由依赖方向守**：宿主 `go.mod` 的**直接**依赖只能是 CLI / 配置 / 凭据 / 插件传输 / 自身 SDK（`scripts/check-host-deps.sh` 断言）；出现任何 DB / 缓存 / 消息 / 文件传输驱动即失败——"能力全部长在插件里"才是薄的实质。
- **保留的宿主语义（不是协议实现）**：环境白名单（I7，靠 `SkipHostEnv=true` + 白名单 env）、插件 stdout 纪律（ADR-006，靠 `SyncStdout` 校验器）、SDK 版本握手（04 §3.3）。三者都发生在库的**回调**上，不需要碰 wire。
- **理由**：① §4 是上位原则；② 自研 wire 是持续跟随上游的维护债（协议一改，宿主跟改，只能靠互通测试兜底）；③ 体积从来不是产品目标，它只是"别把驱动链进宿主"的代理指标，而这件事已经被依赖审查直接度量了。
- **代价（如实记录）**：宿主二进制从 7.2 MB（windows/amd64，ADR-011 时期）涨到 **15,245,474 B ≈ 14.54 MiB**（linux/amd64，2026-12-08 实测，`CGO_ENABLED=0 -s -w`）；`go.mod` 连带 `grpc` / `protobuf` / `genproto`（全为 indirect，宿主只走 netrpc 路径，不触发 gRPC 代码）。插件二进制不受影响。
- **不做**：不为"好看"裁剪 go-plugin 的依赖树；不把自研客户端留成可切换后端（§6 禁止无删除计划的双路径）。
- **后续（2026-12-08，同一次 CI 修复）**：go-plugin v1.7.0 默认带的 `google.golang.org/grpc@v1.61.0` 与 `golang.org/x/net@v0.38.0` 上有 **6 个可达漏洞**（GO-2026-6348 / 6061 / 6617 / 6612 / 6611 / 6603，`govulncheck` 在 CI `lint` 里报红）。已升到 `grpc v1.83.1` + `x/net v0.60.0`（连带 `x/sys v0.48.0`、`x/text v0.42.0`、`genproto`、`protobuf v1.36.11`，全部仍是 indirect），宿主代码零改动，`govulncheck ./...` 归零。这条同时说明：门禁该盯的是"依赖是否可被公开漏洞打穿"，不是"二进制多大"。
- **验证**：`go test ./internal/runtime ./internal/cli -run 'Echo|Chaos|Hardening'`（含 stdout 混沌）；`bash scripts/acceptance-db.sh sqlite`（`0.1` 由体积断言改为依赖方向断言）；`bash scripts/check-host-deps.sh`。

### ADR-086 路径边界改用标准库 `os.Root`，删除自研解析链（替代 ADR-027 的真实层实现）

- **问题**：`internal/pathroot` 的"真实层"复核是自研的——先 `EvalSymlinks(整个目标)`，失败再退化成"逐段找最近已存在的祖先"再 `EvalSymlinks`，然后拿 root 的真实路径与目标的真实路径做前缀比对。这条链已经真实漏判过一次（§7 #18：写新文件时 `EvalSymlinks` 必然失败 → 复核被跳过 → `link/new.txt` 越界放行），且为了兜住 Windows 8.3 短名 / macOS `/var`→`/private/var` / 乱码文件名，还得把两边都换成"真实形态"再比，维护面越来越大。§4 Library-First 的判据不是"有没有现成库"，而是"这段逻辑是不是在替别人实现解析规则"——路径解析正是。
- **决策**：真实层整段交给标准库 **`os.Root`**（Go 1.24 起的 chroot 式根句柄，与 runc / containerd / pathrs 同语义）：`os.OpenRoot(root)` + `rt.Lstat(rel)`。解析规则、符号链接跟随、越界拒绝、大小写与写法归一化全部来自库，宿主不再自己实现。
- **判定映射**（`verifyLocal`）：`nil` → 在 root 内；`fs.ErrNotExist` → 在 root 内（写新文件的常态，库已逐段解析完毕）；`fs.ErrPermission` → 不属本函数职责（交给目标系统）；其余（含库的 `path escapes from parent` 逃逸哨兵、符号链接环、非法名字）→ **PATH_VIOLATION**，即不确定时拒绝（fail-closed）。
- **行为变化（故意收紧，如实记录）**：
  1. **root 内的绝对符号链接改为拒绝**（`abs-in -> /…/sub` 即便指向 root 内部也判越界）。理由是 `os.Root` 的立场：绝对路径表达的是宿主机命名空间，不是 root 内的位置。旧实现能把它解析回 root 内放行——代价是那条自研链。测试 `TestAbsoluteSymlinkRejected` 固化了这条规则。
  2. **`Within` 返回归一化后的逻辑路径，不再回写解析后的真实路径**。调用方（插件 / 远端服务端）在目标系统上自行解析；宿主不再"替目标系统算一遍路径"，这正是 §2.3 边界。
  3. Windows 8.3 短名、大小写不敏感、`/var` 软链的误报**自然消失**（由 OS 判定），不再需要"两边换真实形态再比"的补丁。
- **同时修掉的真缺陷**：`hasPrefixPath` 原实现无条件 `strings.ToLower` 两侧，在 POSIX / SFTP 上把边界放宽一格（root=`/srv/a` 放行 `/srv/A/x`，而后者是另一个目录）。改为**只有 Windows 折叠大小写**，POSIX 逐字节比较（`TestCaseSensitivePrefix` + `pathroot_windows_test.go`）。
- **被否决的候选库（§4.2 第 4 条要求登记）**：
  - `github.com/cyphar/filepath-securejoin`（v0.7.0）：实测 `SecureJoin(root,"link-abs/new.txt")` 对外部绝对软链**静默夹成** `root/<绝对路径各段>`，不报错；内部路径未越界的软链也被夹成无意义路径。夹而不报会把 `PATH_VIOLATION` 退化成"路径不存在"，且无法返回真实路径。
  - `os.Root` 的替代用法（只查不解析）：已采用，见上。
  - `gofrs/flock`（`internal/audit` 的锁）：按 path 加锁，而我们锁的是已打开的 `*os.File` 描述符，语义不同，不换。
- **代价**：root 内绝对软链的用户需要改成相对软链（失败信息是 `PATH_VIOLATION`，可定位）。代码量：`pathroot.go` 减少一条解析链（`resolveExisting` 及双形态比对全部删除）。
- **验证**：`go test ./internal/pathroot -v`（Linux 10 项 + Fuzz 1 项，Windows 追加 `TestCaseInsensitivePrefix` 共 11 项，全 PASS；含 `TestSymlinkEscape` / `TestSymlinkParentEscapeNewFile` / `TestAbsoluteSymlinkRejected` / `TestRootSymlinkAccepted`）；`GOWORK=off go test ./...` 宿主全部 9 包全绿；`bash scripts/acceptance-db.sh sqlite` 53 PASS（ADR-084 定稿并入后为 54，见 09 §8.62）。

### ADR-087 缺省行数上限与插件 stderr 噪音过滤（Agent 友好度的两处硬修）

背景是同一件事：**agent 会把"输出"当成事实依据**——stderr 非空当故障、结果给多少当全部。两处都会造成误判，且都不属于性能问题，所以单独成 ADR，不做静默兼容。

- **决策一：`db.query` 类能力在缺省参数下按 `defaultMaxRows=1000` 返回**（`db-file` / `db-mysql` / `db-postgres` / `db-oracle` / `db-mongo` 同步），`result` 增 `row_limit` 回显生效上限，`truncated` 语义不变（"还有没返回的行"）。显式 `max_rows=0` 仍表示不限。
  - **为什么不放在宿主**：宿主对结果零解释（ADR-013/027/031、02 §7.4），把默认上限写进宿主就等于让宿主理解结果规模。放在插件里，能力自述（`schema` 的 `default: 1000`）与运行期行为同源。
  - **为什么不是"不改"**：十万行 JSON 进上下文是实打实的预算事故，而"照你说的全给"和"悄悄截断"都不是诚实答案；给默认上限 + `truncated` + `row_limit` 才既诚实又可恢复。
- **决策二：go-plugin 的 RPC 关闭噪音在**插件进程内**丢弃（`sdk/plugin`），宿主侧再兜一层（`internal/runtime.PluginStderr`）**。
  - 根因：`plugin/rpc_server.go` 用**标准库 `log.Printf`** 写 `plugin: plugin server: accept unix /tmp/plugin…: use of closed network connection`，**不经过** `ServeConfig.Logger`（hclog），因此 `hclog.NewNullLogger()` 关不掉；Linux 上 50–64% 的成功调用都带着这一行。
  - 双层理由：SDK 过滤覆盖新插件（在产生地丢，最省事）；宿主过滤覆盖工作目录里的**老插件二进制**（用户不会为了这个噪音重装插件）。
  - 只丢 `plugin:` 前缀的生命周期噪音；插件作者自己的日志原样透传。`LOOM_PLUGIN_DEBUG=1` 关闭过滤（调试用，不影响信封）。
  - **不做的事**：不把 stderr 改成"结构化日志流"，也不给 `warnings` 加"噪音计数"——信封承载可观测信息，stderr 只该留给真异常。
- **验证**：`go test ./internal/runtime ./sdk/plugin`（新增 `TestNoiseWriterHostBackstop` / `TestNoiseFilterDropsGoPluginLifecycle`）；`plugins/db-file` 新增"缺省上限"用例（1200 行 → `row_count=1000`、`truncated=true`、`row_limit=1000`；`max_rows=0` → 1200 行、`truncated=false`）；Windows 真机 200 次连续成功调用 stderr 字节数为 0。

### ADR-088 `http.*` 出参去掉 `json` 副本：body 只透传一次

- **背景**：`http.get` / `http.send` 原本出参 8 键，除 `body` 外还把 body 解析后再序列化成 `json` 一起给。真实测量（Apache Jenkins `/api/json`，body 14,594 B）：信封 31,731 B，其中 `body` 14,594 B、`json` 14,550 B——**同一份数据发了两遍，占 46%**。
- **决策**：删除 `json` 键。`body` 是唯一真相，插件不解析、不重排、不提供"结构化副本"；要结构化，agent 自己解析 body 一次（它本来就是 JSON 文本，不需要谁替它转）。
- **为什么不是"保留但可选"**：① JSON 响应本来就只有一份，转出来的副本没有新增信息；② 重排会改字节——`1.0` 变 `1`、超 `int64` 走 `float64` 掉精度、重复 key 被合并成最后一个，agent 拿到的是"看起来一样、其实不是原文"的第二手数据，违反透传原则；③ 开关会让每个调用点都要决策，而正确选择只有一个。
- **代价**：老调用方若读 `result.json` 会拿到 nil。这是有意的破坏性变更：宁可让它立刻报错，也不继续喂它一份被改写过的数据。`body` 逐字节等于服务端响应（`size` 亦为原文长度），可自行 `json.Unmarshal`。
- **不做的事**：不按 content-type 做分支（XML / HTML / 文本 / 二进制一律同样处理）；不加 `--with-json`（要结构化不是插件的事）。
- **验证**：`plugins/http` 新增 `TestBodyIsTransparentNoJSONCopy`（断言：结果无 `json` 键、body 与原文逐字节一致（含空格/字段顺序/`1.0`/19 位整数）、`size` 等于原文字节数）；真机复测 Jenkins 大响应 31,731 B → 17,181 B。

### ADR-089 插件缺件不许伪装成"命令不存在"：`PLUGIN_UNAVAILABLE` 的建树期归因
- **背景（实测发现，不是设想）**：命令树由 config 实例 + 插件 manifest 生成（ADR-041）。驱动插件没装时该 kind 的节点根本不存在，cobra 只能报 `unknown command "http"`，宿主归成 `BAD_ARGUMENT`(2)。真机三种破坏方式（插件目录整删、只删 `loom-plugin-http-raw.exe`、把 exe 换成非插件二进制）**一律**报 `unknown command "http" for "loom"`；其中握手失败那条要 **20.8 s** 才报出来。agent 收到 `unknown command` 会去改调用名，而正确动作是装/修插件——这与 ADR-074/09 §7 #13 为 `CONFIG_INVALID` 修的是同一个错：**把环境缺件说成调用方手误**。
- **决策**：在`execFailure` 的未知命令路径上做二次归因。条件同时成立才归因：① 顶层名字等于 config 里某实例声明的 `kind`；② 该 kind 下**所有**实例的 driver 都不可用（`registry.Find` 找不到二进制，或找到但 `ReadManifestCached` 失败）。满足则报 `PLUGIN_UNAVAILABLE`、`exit 4`，`hint` 给修复动作（`loom plugin install` / `loom doctor`），`expected` 给 `{kind, drivers, instances, plugin_dir, builtin_drivers, driver_states}`（`driver_states` 区分 `missing` / `manifest_unreadable`，`drivers` 只放稳定引用）。
- **为什么不是"插件缺也生成命令节点"**：没有 manifest 就不知道能力名与入参，只能造一个"任何子命令都报错"的空壳节点，反而把 `BAD_ARGUMENT`（能力名拼错）这条正常路径吞掉。归因放在"命令树缺节点"的结果上，比伪造节点更诚实，也不引入第二份事实。
- **重叠保护**：`applyArgHint` 的通用"子命令不存在"提示在 `error.hint` 已存在时不再覆盖，避免根因被降级成手误提示。
- **顺带修的自省不一致**：`loom schema` 里宿主兜底的 `file.*`（插件未装，ADR-020 L2）原先没有 `plugin` 字段，8/18 条缺，agent 会读成"这能力不需要插件"。现在恒给 `<kind>:builtin` + `builtin: true`。
- **验证**：`internal/cli/plugin_missing_test.go` 三个用例（缺插件→`PLUGIN_UNAVAILABLE`+hint+expected 且 stderr 0 B；真拼错→仍 `BAD_ARGUMENT`；schema 每个能力都有 `plugin`，兜底项 `builtin=true`）。真机 19 项宿主矩阵复测见 ADR 落地后报告。
- **未做**：截断（`truncated=true` 无 `warnings`、`bytes_total`）属 `http` 插件的出参契约，按"插件是外围"的优先级排后（已由 ADR-090 解决）。

### ADR-090 信封不做 HTML 转义 + 插件告警上抬 + 截断自述（HTTP 实测三处）
- **背景（公网真机，12/15 → 修后 15/15）**：拿 `http` 插件跑 15 个真实公网场景，三处只有"看信封的人"才会疼的问题：
  1. 世界银行 300 国 XML（body 138,058 B、5,668 个 `<`），信封 **202,808 B = body 的 146.9%**，其中约 28 KB 是 `encoding/json` 默认把 `< > &` 写成 `\u003c \u003e \u0026`；
  2. PyPI `orjson`（4.5 MB）默认 `--max-bytes 1 MiB` 截断：`truncated=true`、`size=1048576`，**`warnings=[]`、`exit 0`**，body 正切在 `"sha256":"589e…` 中间——真机 R4 里 loom 因此给出 `wheel=None`（三臂唯一错答案）；
  3. 两条 `Set-Cookie` 在 `headers` 里被合并成 `"a=1, b=2"`：`Expires=Wed, 21 Oct …` 自带逗号，合并后不可逆，"登录 → 带 cookie 再调"的 agent 直接漏 cookie。
- **决策 1（宿主）**：信封序列化改 `json.Encoder` + `SetEscapeHTML(false)`。转义只防"把 JSON 塞进 HTML `<script>`"，本契约的 stdout 永远是给程序读的单行 JSON，没有这个用途；解码结果完全不变（`TestBodyNotHTMLEscaped` 断言 stdout 无 `\u003c`、body 解码后逐字节等于原文）。
- **决策 2（宿主）**：`result.warnings`（字符串数组）由宿主提升到信封 `warnings` 并从 `result` 摘除。此前信封 `warnings` 只有宿主能写（出参对账），插件想说"结果是残卷"只能塞进 `result`——而 `result` 是业务数据，agent 没有理由去翻；不摘除还会被 schemacheck 判成"未声明键"，每次截断多一条噪音。形状不对（非字符串数组）原样保留，不猜。
- **决策 3（插件 `http` 0.3.1）**：截断自述——`bytes_total`（正文总字节，`-1` = chunked 对端不给长度）恒出现；`truncated=true` 时 `result.warnings` 写明"共 N 字节，只返回前 M 字节（--max-bytes=M），0 表示不截断"。`max_bytes=0` 语义从"参数错误"改为**不截断**（agent 下载资产/校验 sha256 必须有这条路）；`set_cookie` 给原值数组（`headers` 里仍按 RFC 7230 逗号合并，但 Set-Cookie 例外，见决策 3 背景）。
- **代价**：`result` 多两个键（向后兼容新增）；`max_bytes=0` 从报错变成合法（旧调用方若故意靠它报错，行为变了，但没人会这么用）。
- **验证**：插件 `TestMaxBytesZeroMeansUnlimited` / `TestTruncationSelfReports` / `TestTruncationWithoutContentLength` / `TestSetCookieNotMerged`；宿主 `TestBodyNotHTMLEscaped` / `TestLiftResultWarnings*`；真机 15 项 HTTP 矩阵复跑（见报告）。
- **不做**：不跟随重定向（3xx 是数据，agent 自己决定）；不因 `Accept-Encoding: gzip` 自行解压（当前不发该头，body 就是线上一份，透传原则优先；ADR-099 起由 `Transport.DisableCompression=true` 真正落实，此前 Go 传输层默认会偷偷协商 gzip 并解压）；不把 headers 改成多值映射（只有 Set-Cookie 需要，单开一个字段更省字节）。

### ADR-101 错误也走类型化通道：JSON 线编码 + 结构体编码前判死

**背景**：ADR-100 把"结构体不能上 wire"从约定升为强制，但错误这一半仍是文本契约：
net/rpc 只传 `error.Error()`，SDK 约定 `<CODE>: <message>`，宿主再切分还原成 code。
两个真实缺陷：

1. **message 自带冒号**。目标系统的报错几乎都带 `host:port`（`dial tcp 127.0.0.1:3310: connect:
   refused`）。切到第一个 `: ` 得到 `dial tcp 127.0.0.1`，不是已知 code → 静默退化成 `GENERIC`，
   退出码从 5 变 1。agent 拿到的是"通用失败"，丢掉"连接没建立"这个可行动信息。
2. **装不下任何细节**。code 与 message 是唯一两个"字段"，想补字段名、原始错误、重试建议
   就只能拼进 message，于是 message 更不可解析。

**决定**（不新增 RPC、不改 gob 消息体）：

- **错误文本 = 单行 JSON**（`PluginError{code,message}`），由 `types.Wire` 在 SDK 侧编码、
  `types.DecodeWireError` 在宿主侧解码。JSON 自带边界，message 里有什么都不影响解析。
- **旧前缀形态保留为回落**：手装的 0.2.x 旧包报错仍然可读（不改变判定口径）。
- **目标系统自己返回的 JSON 报错不被吃掉**：解码时若无 `code` 字段，按原文塞进 `GENERIC.message`。
- **`PluginError.Error()` 不变**（仍是 `CODE: msg`），因为日志与信封 message 要给人读；
  编码只发生在跨进程那一刻。
- **协议号 bump 到 0.3.0**：旧宿主会把 JSON 当 message 吞掉、code 退化成 GENERIC，
  这属于不可忽略的行为差异。bump 后"装了旧包"在 `install` 与运行期握手处以
  `SDK_VERSION_MISMATCH` 明确报出，不会静默降级。协议号（`types.SDKVersion`）与
  module tag（`sdk/vX.Y.Z`）仍是两套编号（ADR-057）。

### ADR-100 wire 只接受已注册类型：未登记的结构体在编码前判死（不支持非 Go 插件）

**背景**：验收期连续两次同源事故——db-redis 出 `[][]any`（09 §8.19）、Kafka 的 `message.Time`
与 mqtt 结构体（09 §8.29）——现象都是宿主侧 `reading body unexpected EOF`，能力结果与错误原文
一起丢。根因统一：`types.Canonical` 的 `default: return v.Interface()` 把未注册类型**原样放上 wire**，
gob 在编码端才失败；而两次都被当成"某个插件的出参没摊平"逐个打补丁，没上升为约束。
再往下一层：载体类型只能由两侧共同注册，而"两侧"在实践中就是共享的 `sdk/types`——
插件自造类型（如私有 `type orderedDoc bson.D`）必然炸 `type not registered`，这与"插件完全独立"矛盾。

**决定**：

- **接口边界只接受两类值**：① `map[string]any` / `[]any` / 标量 / `[]byte`；② 由 `sdk/types`
  定义并 `RegisterWireStruct` 登记过的载体（当前仅 `OrderedObject`，为保字段顺序）。
- **`Canonical` 改严格**：签名变 `(any, error)`，遇到未登记结构体返回带路径与类型名的错误，
  SDK 在写 wire 前返回 `GENERIC`——agent 看到的是"哪个字段是什么类型、该怎么改"，而不是 EOF。
- **支持范围就是 Go 插件**：go-plugin + 一次性 `Invoke` + gob 保持不变。不引入 gRPC 第二后端、
  不做多语言扩展——那会把"两端注册"的简单约束换成需要长期维护的跨语言契约，与"薄宿主、少自研"冲突。
- **版本两处同改由脚本守**：`scripts/check-plugin-versions.sh` 对账 `plugin.yaml` 与代码常量，
  进 CI。不做代码生成——版本号不该有第二套机器可写的真相源。

**后果**：新增能力不需要任何额外注册（只要出参是 JSON 原生值）；写错类型错得早、错得具体；
插件作者少一条只在真连真跑时才炸的隐性规则。

### ADR-099 二进制口径统一：不猜、带标签、可往返（并纠一处"实现与自述不符"）

**背景**：审计全部插件后确认三处偏离"原样透传"，都是 loom 自己加的：

1. `db:mysql` 在用户 DSN 没写 `multiStatements` 时**静默追加** `multiStatements=true`。
   这不只是"帮个忙"：驱动默认禁多语句是注入防护的默认值，插件替用户把它拆了，
   而且信封里一个字都不说——agent 完全不知道自己的连接串被改过。
2. `db:mongo` 把 `bson.Binary` 出成**裸 base64 串**，而 `db:postgres`/`db:mysql`/`db:file`/`db:oracle`
   一律出 `{"$b64":"..."}`（`types.BinaryValue`）。同一份字节，五家两种写法：agent 看 mongo 的
   `"AAECAw=="` 无法判断是文本还是字节，看 pg 的 `$b64` 一眼就知道。这是转写造成的信息丢失。
3. `http` 的 ADR 写着"不因 `Accept-Encoding: gzip` 自行解压（当前不发该头）"，**实际没做到**：
   Go 传输层默认会偷偷加 `Accept-Encoding: gzip` 并自动解压，然后把 `Content-Encoding` 从
   响应头里抹掉。agent 看到的字节与请求头都对不上"服务端到底返回了什么"，且自述是假的。

**决定**（三条都不新增语义，只把已发生的行为说清楚或改回原样）：

- **DSN 原样交给驱动**：删掉 `normalizeDSN`，`sql.Open` 收 `cfg.DSN` 原文。没开
  `multiStatements` 就是驱动语义（多语句失败、错误原文如实返回）；`db.query`/`db.write` 的 `sql`
  描述里写明"多条语句需 DSN 显式 `multiStatements=true`，否则按驱动语义失败"，让 agent 能自己修。
- **二进制一律 `{"$b64":"..."}`**：`db:mongo` 的 `bson.Binary` 与 `bson.Raw` 兜底改走
  `types.BinaryValue`，与其余四家同形。列值混在一行里，必须有类型标签才可逆。
- **`Transport.DisableCompression = true`**：与 curl 默认一致，不自动协商 gzip；
  要压缩由调用方在 `headers` 里显式传 `Accept-Encoding`，此时响应体按字节原样进出，
  压缩流不是合法 UTF-8 → 走 `encoding=base64`，`content-encoding` 头原样保留。

**口径（两类载荷，各自有判据）**：
- **列值/字段值里的字节**（db 五家）：`{"$b64":"..."}`。判据是驱动自述的列类型（ADR-083/084），不是 Go 类型。
- **整份就是字节的载荷**（`http.body`、`file.open.data`、`mq.consume` 的每条 `value`）：
  字符串 + `encoding` 字段自述（`utf8`/`base64`）。`file.open` 与 `mq.consume` 恒为 `base64`
  （无类型信息就不猜，只自述）。**写侧不另设参数**：`file.write` / `mq.publish` 只收 UTF-8 原文，
  不做任何转码——加了 `encoding` 入参就是替调用方改语义，agent 自己解码再传原文即可。
- **字段顺序不重排**：BSON 文档有序，落成 Go map 再进 JSON 会被 `encoding/json` 按键名排序。
  信封侧用 `types.OrderedObject`（两端共享的 wire 类型，`MarshalJSON` 按原序输出），
  `db:mongo` 的结果按库里顺序原样给出——顺序也是数据。

**不做**：不按命令语义给 Redis 回复重排形状、不建 mime 猜测、不发明"自动跟随重定向"、
不在 mongo 里替用户补 `filter={}`、不给 MQ 消息自动判文本/二进制（无类型信息就只能一律 base64 并自述）。

### ADR-098 审计只记"意图"，不记"载荷值"

**背景**：`loom db query --params '["S3cr3t-T0ken-abc123"]'` 之后，`audit.jsonl` 的 `detail` 是
`db.query params=["S3cr3t-T0ken-abc123"] sql=…`——原值落盘。已有脱敏只能认**形态**
（`sk-*`、`password=`、`Bearer`、JWT），任意形态的 token/口令一律漏过去。

**这不是"外部系统的问题"**：写进审计文件的是 loom 自己，而审计文件会被收集、备份、上传。

**决定**：在 `capabilityDetail`（拼 detail 的地方）把"值是数据而不是意图"的入参脱成
`<payload N bytes>`：`params`、`documents`、`update`、`value`、`content`。清单刻意很小、只增不改语义。

**为什么不继续加正则**：形态规则是"猜它长得像密钥"，永远追不上；按**键名**判断是结构事实，
不看内容、不猜、也不需要 agent 遵守约定。代价是这些入参的事后取证只剩长度——
但 `sql`/`command`/`key`/`path` 这些意图字段照常记录，足以回答"谁在什么时候对什么做了什么"。
不新增配置项、不新增开关：默认即安全，不允许"为了取证把明文打开"。

### ADR-097 db 族的字节上限：行数上限挡不住"一行很大"

**背景**：`db.query` 只有 `--max-rows`（默认 1000），因为"多少行"是 agent 最容易爆上下文的原因。
但实测发现另一个维度的失控：PG 返回一个 500 KB 的单格（`repeat('x',500000)`），信封 500,279 B、
`truncated:false`、`warnings:[]`；两列就 1,000,296 B。`SELECT *` 撞上 JSONB/大文本/blob 列时，
行数上限等于没有上限——而 `http`/`file` 早就有 `--max-bytes`，db 族是能力面不齐。

**决定**：db 族的 query（以及 mongo 的 query/aggregate）增加 `--max-bytes`，语义与 http/file 一致：
`0`（默认）= 不限，>0 = 按**行/文档累计**的字节预算。超预算即停，并且必须自己说出来：
`truncated=true` + `warnings` 一条（写明上限、实际保留行数、约多少字节、下一步怎么办）。

**边界（为什么不做一个"全局输出预算"）**：
- 宿主不该知道 `rows` / `documents` 是什么——那是插件语义。把截断放在宿主，就等于让宿主猜载荷结构，
  "薄包装"立刻变成"厚中间件"。
- 所以预算放进各驱动，共用一份 SDK 原语（`sdk/types.BudgetRows` / `RowBytes`），
  六个调用点合起来只多一行判断；不新建任何"统一输出层"。
- 单行本身超预算时返回 0 行而不是硬塞——**不能为了"至少给一行"而越界**，那还是静默撒谎。

**代价**：信封里不再有 `max_bytes` 字段（未在 result schema 声明的键会被宿主判为越界，反而制造噪音）；
上限值只出现在 `warnings` 文本里。`row_limit` 仍然是行数这一维的机器可读字段。

### ADR-103 MQTT 的 TLS 证书材料：不提供 skip-verify，给了却没用上必须报错

**背景**：12 个插件里，kafka 有 SASL/SCRAM + mTLS、http 有客户端证书、sftp 有密码/私钥，
只有 `mq:mqtt` 是"用户名密码 + paho 默认 TLS"——`opts := mqtt.NewClientOptions().AddBroker(c.broker)`
之后什么都没配。后果很具体：内网 broker 是自签证书时，`ssl://` 连不上，
报 `x509: certificate signed by unknown authority`；要双向 TLS 的 broker（8883 + 强制客户端证书）
根本没有路可走。这不是"少个便利开关"，是一整块能力面缺失。

**决定**（MQTT 0.2.6，三个实例配置项，不是能力入参）：

- `tls_ca`：用该 CA 校验服务端；不给则只认系统信任库。
- `tls_cert` + `tls_key`：客户端证书（双向 TLS），必须成对。
- 三者都缺省时**保持 paho 原行为**，一字不改。
- 显式给了材料时，`tls.MinVersion = TLS1.2`，`ServerName` 取自 broker URL 主机名
  （必须显式设置：`SetTLSConfig` 会覆盖 paho `ParseURL` 填好的 `ServerName`，漏了就是握手期
  `either ServerName or InsecureSkipVerify must be specified`）。

**边界（fail-closed 的三条）**：
1. **不给 skip-verify**。跳过校验 = 把加密降级成"看起来加密"，与 ADR-027/028 的口径冲突；
   自签 broker 请给 `tls_ca`。
2. **明文 broker + 证书材料 → `BAD_ARGUMENT`(2)**。paho 对 `tcp://` 不会用 TLSConfig，
   放着不管就是"配置被静默丢掉"，那是最坏的一种"以为加密了"。
3. **只给一半 / 文件读不到 / 不是 PEM → `BAD_ARGUMENT`(2)，且在连 broker 之前判死**
   （契约问题不该等一次网络往返才暴露）。

**代价**：`ConnConfig.Params` 多三个可选键（实例配置面，schema 不涉及、能力入参零变化）；
paho 仍在 v1.5（MQTT5 属性缺口不变）。

**验证**（自建 mochi-mqtt v2.7.9 夹具，明文 `:18830` + 双向 TLS `:18883`，openssl 自签 CA）：
- 正向：`tls_ca` + `tls_cert` + `tls_key` → `mq.publish` ok、`mq.consume` 收到
  `qos:1 / retain:true / value:"hello-tls"`（base64）。
- 缺 CA：`CONNECT_FAILED`(5) `x509: certificate signed by unknown authority`。
- 缺客户端证书（服务端 `RequireAndVerifyClientCert`）：`CONNECT_FAILED`(5) `tls: certificate required`。
- 只给 `tls_cert`：`BAD_ARGUMENT`(2)「必须成对」。
- `tcp://` 给了 `tls_ca`：`BAD_ARGUMENT`(2)「要求加密 scheme」。
- 明文实例回归：`mq.publish` 仍 ok，行为与改前一致。

**不做**：不引入 `tls_insecure`；不支持 MQTT5 属性（换库属扩依赖）；不在宿主做任何 TLS 判断——
证书材料是插件的事，宿主连 `Params` 的键名都不解释（ADR-018）。

### ADR-102 `db.schema` 信封上限：schema 也要自己说"只给了多少张表"

**背景**：ADR-087/097 给 `db.query` 上了行数与字节双上限，`db.schema` 却一直是"全库全表全列"，
入参声明是 `properties: {}` + `additionalProperties: false`——**没有任何收窄的余地，也没有任何上限**。
企业库几百张表 × 几十列时，这个信封本身就是上下文炸弹：本机实测 PG 251 张表（每表 101 列），
`db.schema` 信封 **1,101,913 B**，agent 一次全吃下去，后面真正要用的查询结果就没有位置了。

**外部对账（不是拍脑袋）**：主流 MCP 数据库服务的经验值同向——pgEdge 的 `get_schema_info`
按 schema 过滤能省 90%、精确到一张表省 95%，超过 10 张表就自动转摘要模式；
DBHub 把"工具定义本身占多少上下文"当成一等设计目标（2 个工具 1.4k tokens）。
差别在于：它们是"减少暴露"，本项目的原则是"**不隐瞒，只如实标注**"。

**决定**：五个 db 驱动（mysql/postgres/oracle/file/redis）的 `db.schema` 输出 `tables` 数组
按 JSON 字节累计不超过 **1 MiB**，超限即**按整表**从头保留、其余省略，并同时给出：
`truncated: true`（恒定字段，未截断时为 `false`）+ `warnings` 一条
（写明上限、保留数与总数、下一步：用 `db.query` 查 `information_schema` / `user_tab_columns` /
`sqlite_master` / `db.scan` 精确取单表结构）。

**边界**：
- **预算在插件侧，不进宿主**。宿主不知道 `tables` 是什么——与 ADR-097 拒绝"全局输出预算"同一条理由。
- **按表裁、不按列裁**。半张表（缺列）会直接误导建语句，比"少几张表"更坏。
- **第一张表无论多大都保留**。这与 `db.query`"单行超预算返回 0 行"刻意不同：schema 里一张表
  就是一条可执行的查询线索，给 0 张等于什么都没说。
- **不自动降级成"摘要模式"**（只给表名不给列）。那是语义改写；本项目只做"少给 + 说清"，
  不给 agent 一个它没要过的形状。
- **不加 `tables`/`schema` 过滤入参**（B 方案）。它省得更多，但要改五个驱动的契约与查询语句；
  等真实大库反馈证明需要时再单独立 ADR。

**代价**：`db.schema` 出参多一个恒定键 `truncated`（向后兼容新增）；数组口径是 1 MiB，
信封总字节会略高（固定字段开销约 5%），`warnings` 里写明是"tables 数组"的预算；
五个插件各 +1 patch（mysql 0.1.8 / postgres 0.1.7 / oracle 0.1.6 / file 0.1.3 / redis 0.6.3）。

**验证**：
- 单测：`TestTrimTablesCap`（4 张 ≈256 KiB 表只留 3 张、未超限不标、空 schema 不崩）、
  `TestSchemaDeclaresTruncated`（出参必须声明 `truncated` 且列入 `required`）。
- 真机（云端 PG 16.4，临时建 250 张 × 101 列表）：`db.schema` → `tables 134 张`、
  `truncated: true`、信封 `warnings` 命中"仅返回 134/251 张表"；删掉造数后同一实例
  回到 1 张表、`truncated: false`；`lite` / `rds` / `my` 三个正常实例 `truncated: false`；
  `db.query` 信封无回归（`truncated:false`、`row_limit:1000` 原样）。

**不做**：不改写 / 注入 `LIMIT`（SQL 原样交驱动，ADR-099）；不动 `envelope_version`（新增可选键属兼容演进）。

### ADR-096 命名建议只走结构规则，不维护别名表（"极简薄包装"的边界）
- **背景**：agent 最容易踩的不是语义错，而是"同义词幻觉"——它按常识写 `loom db exec`、`loom http request --method GET`，而命令树是能力名（`db.write` / `http.get`）。用别名表兜（`exec→write`、`request→get`）能提高一次成功率，但代价是宿主里多一份需要长期维护的映射，且新增能力时永远可能漏一条——这与"宿主是薄包装、命令树由能力声明生成"的既有前提冲突。
- **决策 1（宿主 0.5.3）**：`unknown command` / "不是本 kind 下的能力"只给两条**纯结构**建议——① 编辑距离最近（`qery` → `query`，`--max_rows` → `--max-rows`）；② 唯一前缀（`q` → `query`，多候选时不猜）。两者都不中时回落为 `expected.commands` 全清单。
- **决策 2**：**不建别名/同义词表**。`db exec`、`http request` 只会拿到清单，不会被猜成某个具体命令；把它们写进文档的"命令 = 能力名"对照，而不是写进代码。
- **决策 3（一并对齐的两处）**：`echo` 的"缺少 message"补 `hint`（此前是全项目唯一一条"缺必填参数却不给修正位"的错误）；`http` 0.3.2 在 `bytes_total=-1`（对端 chunked 未给长度）时自己写一条 `warnings`——`size` 与 `bytes_total` 并列时最容易被读成"总长度 0"。
- **代价**：`db exec` 这类直觉写法仍要一轮试错；宿主多了 ~20 行（`uniquePrefix`），无表、无状态。
- **验证**：`TestUnknownCommandSuggestsNearest` / `TestUnknownCommandUniquePrefix`（`internal/cli`），真机 `loom db q` → `query`、`loom db qery` → `query`、`loom db x` → 全清单；`acceptance-http.sh` 14 PASS 复跑无回归。

### ADR-095 `db.query` 多语句：能给的给全、给不了的必须自己说（对齐 psql/mysql/sqlite3 CLI）

- **背景（agent 照信封行动会走错的第三种形态：假成功）**：`db query --sql "UPDATE …; SELECT count(*) …"` 是做"改完顺手校验"的常规动作。原来三个 SQL 驱动各走各的：MySQL 返回**首个**结果集且 `ok:true`、`warnings:[]`——校验查询的结果根本没进信封，agent 会把"没返回"读成"没有变化"；PG 同样只给首个；SQLite 给**末个**。三条路径都没有一句话说明"你只看到了其中一组"。ADR-042 已把这条记为观察项（"信封一次只承载一个结果集，需要确定结果请分次调用"），但它只是"不许静默截断"的推论，不是 agent 能执行的指令。
- **先对齐真实 CLI 的行为（本机实测）**：`psql -c "select 1 as a; select 2 as b"` 两组都打印；`sqlite3` 只给一条并直接报 `You can only execute one statement at a time`（Python 驱动同样）；`mysql` CLI 交互模式逐组打印。用同一个 `go-sql-driver` 直连调 `NextResultSet()` 得到 `total result sets: 3`——**MySQL 的后续结果集一直就在驱动里，是插件没读**。pgx v5.7.6 全树无 `NextResultSet`（`grep` 确认），simple protocol 下拿不到后续组；`modernc.org/sqlite` 不实现 `driver.RowsNextResultSet`，`database/sql` 恒返回 false。
- **决策 1（信封形状，向后兼容）**：单语句的信封**一字不改**。多语句时首组仍占顶层 `columns/rows/row_count/truncated/row_limit`；**只有当驱动真的给出后续组时**才追加 `result_set_count`（总数）与 `result_sets`（第 2..n 组，同形状）。`result_sets` 只装顶层没展示的组——把首组也塞进数组会让同一个 map 自引用，序列化出来是一串 `null` 的递归壳（本 ADR 的第一版就踩了这个，真机一眼看出 `result_sets[0].result_sets[0]`）。
- **决策 2（能力边界必须自述）**：驱动给不了的，用 `warnings` 说清"共几条、给了哪一条、下一步怎么做"：PG → "语句共 N 条，本次只返回第 1 个结果集（PostgreSQL 驱动只暴露首个结果集）；要拿到后续结果，请把它们拆成独立调用"；SQLite → "…只返回最后 1 个结果集（SQLite 驱动语义：前面语句的结果集由驱动丢弃）；要逐个取结果请拆成独立调用"。判断"是不是多语句"用 `types.CountStatements`（SDK 新增，只做"跳过注释/字符串、数顶层分号"，不做 SQL 语法分析，不改执行语义），单测 11 例含 `'a;b'`、`''` 转义、`-- #`/`/* */` 注释、`;;;` 连写。
- **决策 3（不为了对称而牺牲类型）**：PG 没有走 `PgConn().Exec(...).ReadAll()` 去把后续组捞出来。那条路能拿到全部 `pgconn.Result`，但值是服务端文本（`"1"` 而非 `1`、timestamp 变原文），会让同一列在不同路径下 JSON 类型不同——那是比"少一组"更坏的不可预期。所以 PG 维持 pgx 路径 + 告警，把边界交给驱动并说清。
- **代价**：多语句时的信封多出两个键（只在多语句出现，单语句消费方无感）；PG/SQLite 多语句多一条 `warnings`（有脚本断言 `warnings==[]` 的需放宽）；`db-mysql`/`db-file`/`db-postgres` 各 +0.1.5，SDK 新增一个导出函数（不涉及线协议）。
- **验证**：真机三后端——MySQL `select 1;select 2;select 3` → `result_set_count:3` + 两组后续且值类型为数字；PG 两条 → 首个 + 告警；SQLite 两条 → 末个 + 告警；单语句三后端形状与改前逐字一致（`warnings:[]`、无 `result_set_count`）；`select 'a;b'` 不误报多语句。单测：`sdk/types` 计数 11 例、三插件 `go test` 全绿。
- **不做**：不改 `envelope_version`（新增可选键属兼容演进）；不把 SQLite/PG 的后续组用"二次执行 SQL"补齐（副作用不可控，与 ADR-091 决策 2 同一理由）；不统一三个驱动的取组语义（那是驱动事实，插件只负责如实转述）。

### ADR-091 非 http 插件复测四处：缺驱动不再说"补 --instance"、旁路事实必须自述（db/cache/echo/file）

- **背景（真机 21 项矩阵，修前 17/21）**：把 `db:file` / `cache:memory` / `echo` / `sys:env` / `file:builtin` 用与 http 同一套标准过一遍，四处问题是"agent 照信封行动会走错":
  1. `file.*` 8 个能力的命令面来自内置兜底声明（ADR-020 L2），插件没装、也没有实例时只报 `--instance 必须指定`——agent 会一直补 `--instance`，而正确动作是"装 file 插件 + 声明实例"，这条路径永远补不出来；
  2. `db.query` 被 `max_rows`（含缺省 1000）截断时 `truncated=true` 但 `warnings=[]`，信封没有任何一句"你拿到的是残卷"——与 ADR-090 给 http 定的标准不一致；
  3. `cache.set` 返回 `ok:true`，而 `cache:memory` 是**进程内 map**（每次调用一个插件进程），下一次 `get` 必然 miss——插件自述里写了"不跨调用"，但信封里没有，agent 会当真缓存用；
  4. `echo.echo` 的入参在 schema 里叫 `message`，CLI 却只收位置参数：agent 照 schema 拼 `--message` 得到 `unknown flag`，且 `expected.flags` 里只有通用 flag，**据此永远拼不出正确调用**。
- **决策 1（宿主）**：`--instance` 缺失时把根因分开。配置里该 kind 有实例 → `BAD_ARGUMENT`(2) + `expected.instances`（拼错名字一眼可改）；该 kind 一个实例都没有且命令面只来自 `builtinFallbacks` → `PLUGIN_UNAVAILABLE`(4)，message 说"没有可用驱动：命令面来自内置兜底声明（插件未安装）"，hint 给"装插件 + 声明 `plugin: <kind>:<driver>`"，`expected` 给 `{kind, instances: [], builtin_drivers, fix}`。实现 `session.missingInstance` + `instancesOfKind`（按 `config.ParsePluginRef` 归 kind），只在"缺 instance"这一条路径上多读一次 config；配置本身不可读时不冒充参数错误（留给 `CONFIG_INVALID`）。
- **决策 2（插件 `db-file`）**：截断自述。`rowsToResult` 在 `truncated=true` 时写 `result.warnings`（"只返回前 N 行（max_rows=N），还有后续行未返回；调大 --max-rows 可提高上限，--max-rows 0 表示不限"），由 ADR-090 的 `liftResultWarnings` 提升到信封并摘除。**不补 COUNT**：对任意 SQL 再执行一次，代价与副作用都不可控，诚实说"不知道还有多少"比猜一个总数好。
- **决策 3（插件 `cache-memory` 0.1.1）**：旁路事实必须自述。`cache.set` 的 `result.warnings` 写明"后端是进程内 map，值只活在本次调用，下一次 loom 调用读不到；要真正跨调用缓存请换外部后端驱动"。**不改成落盘快照**：该插件的定位是 ADR-013「扩展只改插件」的实证件，把它做成半吊子持久缓存会让"memory"这个 driver 名与行为脱节；诚实自述 + 指向 Redis 驱动才是 agent 能照做的动作。
- **决策 4（宿主）**：`echo` 静态命令补 `--message`，与位置参数 `<message>` 二选一（给两个 → `BAD_ARGUMENT`；一个不给 → `BAD_ARGUMENT` 且 message 直接写两种写法）。这样 schema 里的 `message` 既是位置参数也是 flag，agent 按 schema 办事不再撞 `unknown flag`。
- **代价**：`file.*` 在缺件环境下的错误码从 2 变 4（更准确，但依赖 `exit_code==2` 判"参数错"的脚本要改）；`db.query` 截断时信封多一条 warnings；`echo` 从 `ExactArgs(1)` 放宽为 `MaximumNArgs(1)`。
- **验证**：`internal/cli/missing_instance_test.go`（兜底缺件 → 4 + hint + expected；有实例漏 `--instance` → 2 + `expected.instances=[fs1]`）；插件侧真机 21 项矩阵 21/21（db 8 项 / cache 3 / echo 1 / sys 2 / file 3 / 跨 kind 4），并复跑宿主 19/19、HTTP 15/15 + 8/8 无回归。
- **不做**：不把 `cache:memory` 做成持久化（见决策 3）；不给 `db.query` 加总行数（见决策 2）；不统一 `file.rename` 的 `--from/--to` 与其它能力的 `--path`（参数名由插件 schema 自述，`expected.flags` 已能自纠）。

### ADR-094 云主机起 Kafka 3.7 KRaft：发给新 topic 的首条消息必然失败、错误分类链被自己的包装截断

- **背景**：接着 ADR-093，把 Kafka 3.7.0（KRaft 单节点，`process.roles=broker,controller`、`num.partitions=2`）就地起在 127.0.0.1:9092/9093——同样没有 docker、没有 root。12 项矩阵（`probe_kafka.py`）修后 12/12。矩阵覆盖 publish/consume 往返、通配不了的多分区语义、offsets 水位、组状态、带 key、16 KB 载荷、三类误用、死 broker。
- **发现 1（`mq-kafka` 0.4.4，是真缺陷）**：**往一个还不存在的 topic 发第一条消息必然失败**（`GENERIC`(1) `[3] Unknown Topic Or Partition`），第二条就成功。根因：`publish` 在 `DialLeader` 之前先 `readPartitions` 选分区，把"读不到元数据"直接当错误返回——而 Kafka 客户端的正常行为是"先发一条，由 broker 按 `auto.create.topics.enable` 建 topic"。实测 broker（Kafka 3.7 默认 `auto.create.topics.enable=true`）在处理 metadata 请求时就会把 topic 建出来：一次失败的 publish 之后 `partitions` 立刻能看到 2 个分区。修：新增 `readPartitionsRaw`（错误保持原始 `kafka.Error`），publish 在 `UnknownTopicOrPartition` 上短窗重读 3 次（间隔 150 ms），之后仍失败才报错；不做"回退到 0 号分区硬发"的猜测——那会在 broker 关闭自动创建时把错误吞成一次假成功。实测：首条 publish 254–310 ms 成功（含一次 150 ms 重读），`offset=0`。
- **发现 2（同一次修复里的通用坑）**：`readPartitions` 把驱动错误包成 `*types.PluginError`，而 `PluginError` **没有实现 `Unwrap`**，因此调用方写的 `errors.Is(err, kafka.UnknownTopicOrPartition)` 永远为假——"分类"这层包装一旦挡住原始错误，上层就没有办法再按具体码做决定。修法不是给 `PluginError` 加 `Unwrap`（那会把内部驱动细节泄进线协议的错误链，且跨进程本来只剩文本），而是在需要区分具体码的地方**留一条不经包装的读取路径**（`readPartitionsRaw`）。这条要记住：**"先分类再返回"的函数，无法被上层二次分类**。
- **发现 3（`mq-kafka` 0.4.4）**：`mq.partitions` 对不存在的 topic 只回 `[3] Unknown Topic Or Partition: the request is for a topic or partition that does not exist on this broker`——Kafka 术语，agent 分不清"topic 还没建（可继续 publish 建出来）"和"broker 坏了"。修：3 号码换成人话 `topic 不存在（broker 上还没有这个 topic）: <topic>`，其余错误仍走 `fail()` 的分类（`CONNECT_FAILED` / `GENERIC`）。原码仍是 `GENERIC`(1)：查询一个不存在的 topic 确实没有结果，不该假装成功。
- **实测确认的行为**：publish 回真实 `partition`/`offset` 且第二次起 offset 递增；consume 组路径跨分区取回同一 topic 的消息，载荷 base64 解码后逐字节相等（中文/emoji/换行）；空窗给 `messages=[]` + exit 0；`partitions` 两分区带 leader/replicas；`offsets` 按分区给 first/last/available；`groups` 给组状态与已提交 offset；带 key 的消息按 Murmur2 定点（同 key 落同一分区）；16 KB 载荷整份往返；缺 `--value` 与非法 `--wait` 都是 `BAD_ARGUMENT`(2)；死 broker `CONNECT_FAILED`(5) 带系统原文。
- **两处判红是探针自己的错，不是代码缺陷（写在这里提醒"验收脚本也要对账"）**：① 矩阵拿 `messages[0].value` 直接和明文比，而 consume 的 `value` 是 base64（schema 已声明）——判据要先解码；② 16 KB 用例和前面的小消息共用同一 topic，组消费按最早 offset 先给出那条 23 字节的消息，"拿到的是哪条"变成碰运气——大载荷改用独立 topic。修完 12/12；这两条说明**矩阵红了先分清是产品还是判据**。
- **留证未修**：`mq.consume` 出参 `value` 恒为 base64，而 `mq.publish` 入参是明文——不对称让 agent 每读一次消息都要自己解码（二进制安全是对的，但"UTF-8 可读内容"这条常路没有直给）；broker 关闭 `auto.create.topics.enable` 时首条仍会失败（此时失败是对的行为，未额外提示"该开关被关了"）；Kafka 的 SASL/TLS 没有真机覆盖。

### ADR-093 云主机就地起四个真后端：db.query 空 filter 直接报错、死端口被报成 TIMEOUT、redis 无行数上限

- **背景（没有 docker 也没有 root，也要真跑）**：云主机是 Ubuntu 22.04、uid 1234、3 GB/2 核，没有 docker/podman。四个后端全部就地起在 127.0.0.1 的非常用端口：Redis 7.2.5（仓库现有的源码构建）、MongoDB 7.0.14（官方 tar）、MySQL 8.0.40（官方 minimal tar，缺的 `libaio.so.1` 用 `dpkg-deb -x` 解到本地前缀 + `LD_LIBRARY_PATH`）、PostgreSQL 16.4（源码 `./configure --without-readline --without-zlib` 编译，`initdb` + `pg_ctl`）。共 36 项矩阵（`probe_linux.py`），修后 36/36。
- **发现 1（`db-mongo` 0.1.2）**：`db.query` 不带 `--filter` 直接失败。mongo-driver v2 的 `Find(ctx, nil)` 返回 `document is nil`，插件原样透传成 `GENERIC`(1)；而"列出整个集合"恰好是最常见的第一次调用，agent 拿到的是一句驱动内部术语。修：缺省 filter 归一成 `bson.D{}`。同时把 `drain` 早就在返回的 `row_limit` 补进出参 schema——此前每次 query 都带一条 `result 出现未声明键 "row_limit"` 的告警，把真正的告警淹掉。
- **发现 2（`db-mongo` 0.1.2）**：连不上的 mongo 报 `TIMEOUT`(6)。实测死端口 10.1 s 后返回 TIMEOUT，而同一句话里已经写着 `connect: connection refused`。原因：插件把自己的拓扑选择窗口（`min(--timeout, 10s)`）做进了 Ping 的 ctx，到点时 `classify` 先命中 `CtxCodeOf` → TIMEOUT，而宿主 ctx 其实还没到死线。修：新增 `connectErrWithCtx`——宿主 ctx 已结束就归还宿主的码（CANCELLED / TIMEOUT），宿主未到死线就认定是"这个连接窗口内连不上"→ `CONNECT_FAILED`（5）。类别由原因定（ADR-076/079 的同一原则），单测覆盖三种输入。
- **发现 3（`db-redis` 0.6.0，破坏性）**：`db.query` 没有行数上限。`LRANGE` / `SMEMBERS` / `KEYS` 的返回长度由数据决定，1001 个元素的 list 一次全进信封，出参还没有 `row_limit`/`truncated` 自述——与 SQL/mongo 驱动的"默认 1000 + 如实标注"完全两套。修：同口径，默认 1000 行、`--max-rows 0` 显式不限、出参补 `row_limit`/`truncated`。因为默认返回行数变少，按破坏性计，0.5.3 → 0.6.0。
- **实测确认**：PG/MySQL 的中文、emoji、换行逐字节往返，`column_types` 精确（`int4/text`、`INT/VARCHAR`），`--max-rows 1` → `row_limit=1`+`truncated=true`，服务端错误原文透传（`SQLSTATE 42P01` / `Error 1146`），死端口 0.1 s `CONNECT_FAILED`，缺 `--sql` → `BAD_ARGUMENT`；mongo 的 filter/projection、`$group` 管道、update 命中数、无 filter 的 update 被拒、非法 JSON filter 被拒；redis 的多命令按行执行、多元素命令一行一元素、`HGETALL` 一行一个对象、`SCAN` 游标走到 0、pipeline 三条回执、不存在的 key 给 `null`、`WRONGTYPE` 原文。
- **留证未修**：redis 的 list 类命令给"一行一元素"、hash 类给"一行一个对象"，两种形状靠命令区分，schema 里没有一句话说清（agent 只能靠试）。
- **Oracle 仍无法本机真跑**：无 root、无 docker、无免注册公开实例，继续由 CI 的容器举证。
### ADR-092 用公网免费端点真跑 mq/file 驱动：file.open 截断不自述、键名三套写法（实测 18 项）

- **背景（无需 Docker 的真实后端）**：本机没有 docker/podman，`db-mongo/mysql/oracle/postgres/redis`、`mq-kafka` 都没有免费公开且免注册的实例可连（公开 Redis/Mongo 端口早已关闭，Atlas/Neon 要账号）。但两类端点是真的公开、免注册、可直接连：**MQTT** `broker.hivemq.com:1883`（实测可 publish/consume/通配/retained），**SFTP** `test.rebex.net:22`（demo/password，只读 `/pub/example`，16 个真实文件 + 真实 mtime）。拿这两个驱动各跑 7 / 10 项，18/18 通过（修后）。
- **发现 1（插件 `file-sftp` 0.3.0）**：`file.open` 截断不自述，且键名与其余能力不一致。`--max-bytes 100` 读 379 字节的 readme：`trunc=true`、`warnings=[]`、`exit 0`——和 ADR-090 给 http 修掉的那个坑一模一样（agent 会把前 100 字节当成整份文件）；键名还是 `trunc`，而 http/db 用 `truncated`，三套写法让"按 schema 泛化处理"的 agent 每换一个 kind 就要改一次。修：`trunc` → `truncated`（破坏性，版本 0.3.0），新增 `bytes_total`（与本次 Open 同会话 `Stat` 得到，-1 = 未知），截断时写 `result.warnings`（"本次只返回 offset=0 起的 100 字节，文件共 379 字节；提高 --max-bytes 或按 offset=100 翻页"）。
- **发现 2（插件 `mq-mqtt`）**：`mq.publish` 的 `partition`/`offset` 恒 0，但 schema 里没有一句说明——MP 契约里 offset 是"不透明游标"，agent 会误当可续订起点。修：schema 描述改成"恒 0：MQTT 无分区/游标语义，不可当作续订起点"（只改声明，不改行为；`next_offset` 早前已自述"本批条数"）。
- **实测确认的行为**（都是"值不值得信"的关键点）：retained 消息跨进程送达且载荷 base64 解码后逐字节相等（中文/emoji/换行）；`+` 通配能收子主题；空窗给 `messages=[]` + exit 0（不是报错）；连不上 127.0.0.1:1 → `CONNECT_FAILED`(5) 且带系统原文；SFTP 只读账户写 → `AUTHORIZATION_FAILED`(7)；`../etc/passwd` → `PATH_VIOLATION`(3)；不存在 → `GENERIC`(1) + 服务端原文；80,000 字节 PNG 默认上限内整份还原（magic 正确）。
- **没解决/留证**：
  - `test.mosquitto.org:1883` 能建 TCP 但 MQTT 握手直接 EOF；`:8883` TLS 报 `x509: certificate signed by unknown authority`。插件没有 `ca_file` 参数，系统根证不覆盖它的链 → **TLS broker 目前只能连信任根齐全的**，私有 CA 场景没有逃生口。
  - 载荷只能走 argv：Windows 命令行上限约 32 KB，`mq.publish --value` / `http.send --body` 都没有 `*_file` 入口，**大消息/大请求体在当前命令面上传不进去**（实测 256 KB 直接 `WinError 206`）。
  - 单次调用连接开销：公网 broker 一次 publish ≈ 1.5–2 s，consume `--wait 1s` 实测 3.0 s（连接 ≈ 2 s + 窗口 1 s）——per-call 进程模型的固定成本，不追性能，但 agent 排多步时要知道。



## 6. 架构对需求的覆盖自查

| 需求 | 落点 |
|---|---|
| N1 信封 | 单行 JSON + 字段集恒定；数组恒为 `[]`（ADR-030） |
| N2 纯净 CLI | 单二进制；无服务/UI/Web；go-plugin 仅 localhost 回环 |
| N3 默认极简 | ADR-085（撤销体积门禁）；依赖方向门禁 `scripts/check-host-deps.sh`（07 §4） |
| N4 授权归目标系统 | 不给 loom 造 ACL/白名单：授权在 DB 账号/ACL/chroot；loom 只做声明式边界与传输（05 §0，ADR-027） |
| N5 宿主与插件都不做授权判定 | 没有 `policy` / `readonly` / `writable` 字段，也不按语句类型预判：宿主只透传、插件只转发（ADR-013、ADR-027；03 §4.2、05 §0） |
| N6 故障隔离 | go-plugin 子进程；崩溃退避（04 §6） |
| N7 跨平台 | 06 平台矩阵；CGO=0 由 ADR-003/ADR-024 的库选型保证 |
| N8 DRY | ADR-007；宿主依赖方向断言：宿主 go.mod 里没有业务驱动（`scripts/check-host-deps.sh`） |
| N9 凭据安全 | `internal/credentials`（`env:` / `file:` / `keyring:`，未启用 keyring 构建即明确报错，ADR-003）；信封/日志/审计脱敏（03 §2.4）；配置文件 0600（05 §3） |
| N10 超时与控制 | 宿主侧 `--timeout`（默认 30s，可 per-command 覆盖）+ RPC 内携带 deadline；超时归 `TIMEOUT`(6) 且归属 host（ADR-010、ADR-077、ADR-078；权威定义 04 §6.4） |
| N11 现代性（工程基线） | 07 全篇：`CGO_ENABLED=0` 三平台构建、`go vet` / 单测（ubuntu 加 `-race`）、fuzz 冒烟、`govulncheck`、发布 smoke（07 §4） |
| N12 文档即契约 | 漂移由单测钉住，而不是靠自觉：`TestDocsConsistentWithTree` / `TestDocsBackendStatus` / `TestCapabilityCoverage` / `TestErrorCodeMatrix` / `TestWorkflowJobWiring`（07 §4） |
| N13 能力声明二分 | ADR-013 + manifest 能力声明 + 宿主按声明装配（04 §4）；已声明即进入执行 |
| N14 优雅退出与信号 | 命令执行中被信号打断 → `CANCELLED` 信封、退出码恒等；SIGTERM 停插件子进程、不留孤儿（03 §3.1 的 N14 中断语义表、ADR-010 的进程模型） |
| N15 审计日志 | `internal/audit`：`audit.jsonl` 0600 + prev_hash 链 + 拒绝符号链接目标 + `loom audit verify`；审计是观测不是闸门（ADR-054 / ADR-058，05 §4.2） |
| N16 错误原样保真 | ADR-028：`code` 表类别、`message` 原文透传 |
| N17 Library-First | ADR-024 + ADR-085（唯一自研例外已撤销：宿主直接用官方 go-plugin 客户端） |

## 7. 协议可扩展方向盘点（架构优势的显性表达）

> 本节的判断标准：**「扩展让宿主/SDK 改动多少」**。改动越少、越集中在插件侧，架构优势越强。

### 7.1 已兑现的扩展优势（零宿主改动）

这些方向**只需新增插件、宿主与 SDK 零改动**——是 ADR-012「宿主零驱动」的直接体现：

| 方向 | 依据 | 改动面 |
|---|---|---|
| 新增 db 驱动（sqlite/pg/mysql/oracle 之外，如 OceanBase/TiDB/ClickHouse） | `kind:driver` 能力名机制化校验，宿主不枚举驱动 | 仅新插件 |
| **`db:mongo`（文档库，非 SQL）** | ADR-081：能力名是语义位（`db.query` = 读一批记录），入参/出参形状由插件自述（`documents` 取代 `columns+rows`），查询语言归驱动（`db.aggregate` 原样下发 pipeline） | 仅新插件；宿主与 SDK 零改动（`addFlag` 的 `object`/`array` 入参早就是一等公民） |
| 新增 mq 驱动（kafka/mqtt 之外，如 RabbitMQ/Redis Stream） | `mq.consume/publish` 契约已定，offset 是不透明游标（ADR-035） | 仅新插件 |
| 新增 file 驱动（sftp 之外，如 S3/GCS/本地） | `file.list/open/write/delete` 契约完整，root 边界宿主声明式判定 | 仅新插件 |
| **db:redis 的第二个 kind** | 同一份 db-redis 实现，`kind` 字段换 `cache` 即可挂成 `cache:redis`（能力名前缀校验不拦） | 仅新插件 |
| **http 协议族（`http:raw`）** | ADR-059：传输用标准库、认证按五维拆解、`status` 是数据；ADR-125：OpenAPI/Swagger **在插件运行期**读成能力声明（`spec` 子命令 → instance 的 `capabilities`），宿主仍只认"能力名 + 声明" | 仅新插件 + 一行配置（`capabilities_file`） |

### 7.2 新增 kind/能力：零宿主改动（ADR-041 元驱动）

**新增一个全新 kind**（`nosql` / `vector` / `graph` …）或**给已有 kind 加一个新能力**，现在只需**新增插件 + manifest 声明**，宿主与 SDK 零改动。这是 ADR-041 元驱动模型对 ADR-037「7 处接线」的取代：能力从「编译期代码」变成「manifest 自述数据」，命令树动态生成、入参/出参 schema 插件自述、通用 `Invoke` 分派。ADR-043 之后连**路径边界**与**写审计分类**也成为声明（`boundaries` / `write_capabilities`），`file` 不再是宿主的特例；`array`/`object` 入参同样是一等公民，结构化协议无需宿主改造。

### 7.3 已标注的未来扩展（需写 ADR，未实现）

| 方向 | 依据 | 改动面 |
|---|---|---|
| embedded 插件（离线分发） | ADR-004「未来：embedded 插件用于离线分发」 | 编译期打包，不阻塞主线 |
| gRPC 能力派生（`grpc:generic`） | ADR-125 的判据：有外部契约文档（`.proto` / server reflection）就能派生能力面，声明形状与 HTTP 完全一致 | 新插件 + 一个 proto 读取器；宿主与 SDK 零改动 |

### 7.4 明确不做（会破坏优势，越界）

- ❌ 宿主加「能力名枚举」「SQL 动词白名单」「结果截断/裁剪」——违反 ADR-013/027/031，把宿主拽回「每次扩展都要改」。
- ❌ `ConnConfig` 加类型化字段（如 `Brokers []string`）——ADR-018 已定 `Params` 是开放弱类型表，宿主对键名零语义，这是优势不是缺陷。

### ADR-104 把已经承诺的事情兑现：自省延迟、doctor 射程、cache 不谎报（未发布，2026-12-12）

**背景**：连续多轮真实使用（agent 视角，十几次调用）后，三处"不是能力缺失、是承诺没兑现"的问题被点名，
它们合起来的效果比单个缺陷更贵——**第一次被返回值和盘托出的假象骗到之后，agent 会对每一次返回值做二次校验**，
而这恰好是这个工具要替 agent 消灭的东西。

1. `loom plugin list` 实测 2.6–4.0s（11 个插件）：它逐个 `registry.ReadManifest`，每次真起一个插件进程做
   `validate` 握手。**磁盘缓存（`registry.ReadManifestCached`）早就存在，只是这条命令没走它。**
   这是唯一一个会让 agent 直接放弃的硬门槛：连"我有什么"都要等 3 秒。
2. `loom doctor` 的 `instance:<id>` 检查只验证"二进制存在 + 可执行"，却与"能连上"共用一个看起来全绿的字段。
   PG 没启动、broker 在 `192.0.2.99` 上，doctor 照样绿——绿得没错，**但它没说自己绿的是哪件事**。
3. `cache.set` 回 `ok:true`，下一次 `get` 必然 `found:false`。ADR-091 决策 3 选择了"警告自述"而不是"落盘"，
   理由是 driver 名 `memory` 与持久化行为脱节；但 `ok:true` 本身就是那句谎，警告只是附在谎言后面的注脚。

**决定**（三件，都不涉及协议与分层）：

- **D1（宿主，`internal/cli/plugin.go` + `internal/registry/manifest_cache.go` + `internal/cli/dynamic.go`）**：
  `plugin list` / `plugin show` 改走 `registry.ReadManifestCached`，并对目录中的插件**并行握手**（上限 8，`manifestWorkers`）。
  改完实测才发现还有第二层：**缓存键用的是路径原文**，`buildCatalog` 经 `registry.Find` 得到 `…\plugins\x.exe`，
  `plugin list` 自己拼 `pluginDir + "/" + name` 得到 `…\plugins/x.exe`——Windows 上同一个文件、两个字符串，
  于是缓存永不命中，每条命令的命令树构建仍要付 11 次 `validate`。因此在 `ReadManifestCached` 入口把路径归一化
  （`filepath.Abs` + `filepath.Clean`）：缓存身份与调用点的字符串写法解耦；`buildCatalog` 的 manifest 读取也改为
  并行（上限同上），聚合保持串行（`specs`/`capInstances` 是共享 map，顺序决定命令树输出顺序）。
  语义不变：缓存 key 仍是归一化 `路径 + size + mtime`，二进制一变即失效；SHA-256 校验照旧独立执行。
- **D2（宿主，`internal/cli/status.go`）**：doctor 把射程说全。检查名从 `instance:<id>` 改为
  `instance_binary:<id>`，加 `verifies:"binary_present_and_executable"`，成功时 detail 明写
  `connectivity NOT verified`；信封 result 增 `scope:"host-only"`。**不新增"真连"**——那需要在每个驱动上
  开一条 ping 能力，属能力面扩张，留待单独 ADR；这里的取舍是"先把话说准，再谈做不做"。
- **D3（插件，`cache-memory` 0.1.2）**：`cache.set` / `cache.del` 一律 `SERVICE_NOT_AVAILABLE`（exit 4），
  并在 message 里写明原因（一次调用一个插件进程）。`write_capabilities` 随之删除——声明了却永远不写，
  等于在审计面上留一个假分类。`cache.get` 保持 `found:false`：那是"这里什么都没有"的事实，不是"存过又丢了"。
  **修订 ADR-091 决策 3**：自述不够，一个"成功"的返回值必须真的成功。

**被否决的方案**：

- 只加 `--no-cache` / `--fast` 开关：把默认行为留成 3 秒，等于让 agent 先踩坑再学开关名。
- 给 doctor 加 `--connect` 并用各驱动现有能力探测：`db.query 'select 1'` 在 Oracle 上要 `FROM dual`，
  `db.schema` 会拉整库元数据，`file.list` 需要 root——**没有一个"安全且通用"的探针**，
  属于"为一次自检扩张能力面"，与本项目的零号原则相冲突。
- 把 `cache:memory` 改名为 `cache:file` 并落盘：能让 set/get 真跑通，但 driver 名、插件目录、12 份文档、
  README/index 的插件表全要跟着改，收益（一个示例插件的可用性）与改动面不成比例；诚实地说"不支持"
  与 `memory` 这个名字一致，成本是两行代码。

**后果**：`plugin list` 冷启动从"11 次握手相加"变成"一次最慢握手"（本机实测 3.4s → 冷缓存 1.76s、热缓存命令体 0–4ms）；
缓存命中后是纯文件读，**不再启动任何插件进程**（20ms 轮询采样为 0 个）。要说明的是热路径剩下的 256ms 墙钟
主要不是 loom 的工作，而是 Windows 启动一个 15MB 进程的地板——同机 `loom version` 为 171–224ms，故"<100ms"这个数字
在本机不可能靠命令体优化达到，能做到的是"命令体 ≤5ms、且不因插件数量增长"。
`doctor` 的 `ok:true` 从此只表示"宿主环境没毛病"，不再被误读成"实例可用"。
`cache.set` 失去"假成功"，agent 可以放心地把它当作"这个后端不支持跨调用缓存"的确定结论。

**不做**：不给 `plugin list` 加并发上限参数（8 是经验值，非旋钮）；不把 doctor 拆成两个命令；
不为了让 `cache` 用起来好看而引入进程池（ADR-010 的"每请求独立进程"不动）。

### ADR-105 复测剩余的四处"不诚实"：默认不造库、失败要说改了几条、命令面跟着已装插件走、引号不许吞字符（0.5.5，2026-12-12）

**背景**：一份第三方复测报告（被测 0.4.2，38 能力 / 29 次实际调用）逐条复验后，九条已在 ADR-088/098/104 兑现，
四条在当前版本（0.5.4）仍可复现。它们的共同点不是"能力不够"，而是**返回的信封没有把实际发生的事说完**——
一次 `ok:true` 背后是"什么都还没做"，一次 `ok:false` 背后是"其实已经写进去一行"，一次 `unknown command`
背后是"这个插件你装了，只是没配实例"。ADR-104 的口径在这里继续执行：**能自述的必须自述，做不到的必须报错。**

**决定**（四处，均不新增协议、不新增 kind、不改分层）：

- **D1 `${VAR}` 未定义即 fail-closed（宿主，`internal/config/config.go`）**：
  此前 `dsn: "${LOOM_PROBE_DSN}"` 在变量未定义时被当字面量交给 `db:file`，SQLite 就会在当前工作目录
  **造出一个名为 `${LOOM_PROBE_DSN}` 的 0 字节库**，`SELECT 1` 返回 `ok:true`——一次"探活成功"实际是"我按你给的字符串
  新建了一个库"。现在 `Validate()` 对 `config`（递归 map/slice）、`credentials`、`root` 展开 `${NAME}`：
  未定义 / 未闭合 / 空名 → 返回错误并**点名变量**，经 `config.Load` 变成 `CONFIG_INVALID`(2)。
  只认 `${NAME}`：`$1`、`$$`（PG dollar-quoting）、裸 `$`（Redis `$` 前缀）不展开，也不做 `${NAME:-默认值}` 这类 shell 语法——
  配置是数据不是脚本，缺值就该报错而不是替用户挑一个值。
- **D2 失败信封带"失败前已发生的事实"（`sdk/types` + 宿主 + `db:file` / `db:postgres`）**：
  多语句写在中途撞约束时回 `ok:false` / `GENERIC` / exit 1，但第一条已经落库；agent 若按 `ok:false` 重放，
  就会重复写入。修法是**读数就报读数**，但绝不替用户包事务（AGENTS §2.4）：`error` 对象新增
  `partial`（`{"applied":n,"unit":"rows|statements","rolled_back":false}`），只在"确实已经产生副作用"时出现。
  取数方式：`db:file` 在同一 `*sql.Conn` 上用 SQLite `total_changes()` 前后差值（数据库自己的计数，不是推断）；
  `db:postgres` 用失败前已收到的 `CommandComplete` 条数与行数。**取不到就不填**：mysql / oracle 驱动拿不到
  已应用条数，宁可不报也不造数（按"取不到 ≠ 就是 0"记缺口）。
  顺带修掉一个只有跨进程才暴露的 bug：`DecodeWireError` 原先用 `&PluginError{Code, Message}` 重建对象，
  会把 `partial` 丢掉（信封里恒为 `null`），改为返回解码得到的原对象。
- **D3 命令面按已安装插件补齐（宿主，`internal/cli/dynamic.go`）**：
  `buildCatalog` 只遍历 config 里的实例，于是"插件装了、但没为它声明实例"的能力在命令树上不存在，
  而 `loom schema` 又看得到它——调用退化成 `BAD_ARGUMENT: unknown command "cache"`，看起来像宿主不认识这个 kind。
  现在扫插件目录里每个可解析的 `loom-plugin-<kind>-<driver>`，走 `ReadManifestCached`（命中即零进程）把能力挂进 `specs`；
  `capInstances` **仍只记配置实例**（"哪些实例能用"是自省视图的语义，不能凭空长出来）。
  执行时由 `session.bind` 给出 `UNKNOWN_INSTANCE`(2)：命令存在、话说得准。
- **D4 Redis 引号不许吞字符（`db:redis` 0.6.4）**：`SET k "{"uid":1}"` 会被分词器在第一个闭合引号处切断，
  静默写成 `{uid:1}`（少了引号，值变了而信封 `ok:true`）。现在闭合引号后紧跟非空白字符即报错，
  并提示两条合法写法（整体单引号包裹 / 内部 `\"` 转义）。**不改写用户输入**：能读就读，读不懂就报错。

**被否决的方案**：

- 给 `${VAR}` 做默认值语法（`${VAR:-x}`）：配置是数据不是模板引擎，缺值应当报错；多一种语法就多一处"同一事实两种表达"。
- 默认给写调用包事务（报告建议的修法）：直接违反 AGENTS §2.4"不替用户切分、不替用户包事务"，
  也把"是否原子"这个语义决定从调用方手里拿走；要原子性请显式 `BEGIN … COMMIT`（ADR-029）。这里只补"失败时说不出写了几条"的那一半。
- 在 mysql/oracle 上用 `RowsAffected()` 估算已应用行数：该 API 在失败语句上返回的含义按驱动而异，
  用它填 `partial` 等于把"不知道"包装成数字。
- 让 `unknown command "<kind>"` 保持不变、只在文档里写清楚：agent 读不到文档，它读的是命令树和 `schema`。

**后果**：`ok:true` 不再可能是"按你的字符串新建了一个库"；`ok:false` 不再可能是"但已经写了一条"；
"装了却调不到"从"宿主不认识这种协议族"变成"这个实例没配"。四条都只改"说不说得准"，
`error.code` 的分类不变（db 层业务错误仍是 `GENERIC` + 目标系统原文，见 `docs/01-requirements.md` 与 ADR-064/079）。
`partial` 是新的对外可见字段，契约见 `docs/03-agent-contract.md` §4.1；验收读数见 `docs/09-acceptance.md` §8.69。

**不做**：不开 `--default` / `--allow-missing` 之类绕过 `${VAR}` 展开的开关；不给 `partial` 加"回滚建议"字段；
不把 `cache` 加进 `builtinFallbacks`（兜底表只服务"无实例也要让宿主边界先于插件定位"的 kind，ADR-020）。

### ADR-106 复测第二轮：partial 按真实事务结局算、affected 与 commands 分开、SCAN 游标自述、doctor 的 ok 不再缺席（0.5.6，2026-12-12）

**背景**：0.5.5 复测（12 项已修、Redis 跨进程写入由用户用本机 127.0.0.1:6379 补齐）后，剩下的是
**0.5.5 自己引入或没说完的话**，不是老缺陷：

1. `partial.rolled_back` 是按"语句执行到第几条"写的常量 `false`。调用方显式写
   `BEGIN; INSERT 9400; INSERT 9400; COMMIT;` 时，第二条撞唯一约束，驱动让事务停在未提交状态，
   连接随进程结束关闭 → 数据库回滚，`SELECT count(*)` 是 0，而信封说 `rolled_back:false`。
   **这是我方造出来的误导**，必须修。
2. `db.write` 的 `affected` 在 Redis 上数的是**命令条数**：`DEL k1 k2 k3` 真删了 3 个键，信封报 1；
   在 SQL 驱动上数的是**行数**。同一个键名两种含义，agent 拿它核对必然算错。
3. `db.query` 跑 `SCAN` 时，回复 `[游标, 键列表]` 被按结构原样映射成两行，游标 `"0"` 与键名同形，
   agent 可能把 `0` 当键名去 GET。（`db.scan` 是对的，但 `db.query` 没拦住。）
4. `doctor` 的 `instance_binary:<id>` 成功时只写了 `detail`、没写 `ok`：机器读 `.ok` 得到 null，
   会被当成 false 或忽略——"通过"不能靠字段缺席表达。
5. 超时信封的 message 被宿主改写成 `rpc call Invoke cancelled (soft cancel honoured)`，
   把驱动原文 `Get "https://…": context deadline exceeded` 里的 **URL** 抹掉了：
   知道超时，不知道超的是哪个请求。
6. `cache.get` / `cache.del` 没有"进程内、跨调用不存在"的提示，只有 `cache.set` 有；
   先 `get` 的 agent 看到的是裸的 `found:false`。

**决定**：

- **D1（`db:file` 0.1.5 / `db:postgres` 0.1.9）`rolled_back` 按真实结局算**：
  `db:file` 失败后在同一条 `*sql.Conn` 上发一次 `ROLLBACK`，让数据库回答有没有活事务：
  成功 ⇒ 有未提交事务，已回滚，行没留下 → `true`；报 `cannot rollback - no transaction is active`
  ⇒ 自动提交模式下每条已完成语句已各自提交 → `false`。这不是"替调用方回滚"：这条连接在本调用
  结束后就关闭，未提交事务无论如何都会被回滚，探测只是把同一个结局提前读出来。
  `db:postgres` 用服务端维护的 `PgConn().TxStatus()`：`'I'` = 不在事务里（行已留下）→ `false`；
  `'T'`/`'E'` = 仍在事务里（关闭即丢弃）→ `true`。**两边都是驱动给的读数，不是猜的。**
- **D2（`db:redis` 0.6.5）`affected` 与 `commands` 分开**：`affected` = 各命令**整数回复**之和
  （`DEL k1 k2 k3` → 3）；`commands` = 实际执行的命令条数；出参 schema 与入参描述同步写清。
  `SET` 回 `OK`，没有计数 → `affected:0, commands:1`——Redis 没有行，能被计数的只有整数回复。
- **D3（`db:redis`）`SCAN` 家族补一条 warning**：说清 `rows[0][0]` 是游标（`"0"` = 本轮扫完），
  不是键名，要续扫用 `db scan`。**形状不改**——改形状等于替 agent 解释协议（ADR-029 的同一条口径）。
- **D4（宿主 `internal/cli/status.go`）doctor 每项都有 `ok`**：成功项显式 `ok:true`，
  与 `verifies:"binary_present_and_executable"` 一起读：`ok` 只回答"这条检查过没过"，
  `verifies` 回答"过的是哪件事"。
- **D5（`sdk/client`）软取消保留插件原文**：插件在宽限期内返回错误时，用它的 message
  （带 URL / 语句 / 路径），码仍按 ctx 结局定。理由是 I4 的延伸：**"我方时钟到了"是宿主的分类，
  "超的是哪个请求"只有插件说得清。**
- **D6（`cache-memory` 0.1.3）`get`/`del` 也带那条 warning**：`found:false` 是事实，
  但"为什么什么都没有"（进程内 map + 一次调用一个进程）必须一起说。

**被否决的方案**：

- **给 db 业务错误细分类**（报告建议的 `CONSTRAINT_VIOLATION` / `TYPE_MISMATCH` / `QUERY_FAILED` 等）：
  违反 AGENTS §1.1 零号原则与 I5——目标系统**本来就知道**"这条错是什么"，它把原文给了我们；
  我们再自造一套分类，只会得到一张永远追不上驱动版本、且拦不住 `SELECT my_writing_func()` 的映射表。
  agent 需要"该改 SQL 还是该停"的判断，靠的是 `error.message` 的驱动原文（`UNIQUE constraint failed`、
  `WRONGTYPE`、`wrong number of arguments` 都是可判的），不是靠我方重新命名。**这一条不做，且不改口径。**
- 用 `RowsAffected()` 给多语句失败"估"已应用行数：`mysql`/`oracle` 的该 API 在失败语句上的含义按驱动而异。
- 把 SCAN 的游标从 `rows` 里挪走/重排：那是替 agent 解释 Redis 协议，`db.scan` 已给了结构化游标。
- 把 `cache:memory` 改成落盘驱动：ADR-104 已记录被否决（改动面与收益不成比例）。

**后果**：`partial` 从"数字对、结论错"变成"数字与结论都来自驱动"；同名的 `affected` 在 Redis 上
与 SQL 上不再指两件事；`doctor` 的机器读法从"字段缺席"变成"显式 true/false"；超时信封重新带上
"超的是哪个请求"。db 错误码仍是 `GENERIC` + 目标系统原文（ADR-064/079 不动）。
验收读数见 `docs/09-acceptance.md` §8.70。

### ADR-107 真后端验证轮：PG 的 rolled_back 按服务端事务语义、MySQL 的失败不再重跑（0.5.7，2026-12-12）

**背景**：前两轮的验证面是 Windows 本机（SQLite、Redis、httpbin）；PG/MySQL/Kafka/MQTT/SFTP
的成功路径一直没有真后端证据。这一轮在云主机上把真后端全部拉起来重跑（PG 16.4@5433、
MySQL 8.0.40@3310、Redis 7.2.5@6390、MongoDB@27018、Kafka 3.7 KRaft@9092、
mosquitto@1883、OpenSSH sshd@2222），**两处只有真后端才暴露的缺陷**：

1. **PG 的 `rolled_back` 判反了**（ADR-106 的 D1 用 `TxStatus()`）。真 PG 把一条 Query 里
   的多条语句放在**同一个隐式事务**里执行，报错后整批回滚、连接回到 `'I'`——于是
   `INSERT 1; INSERT 1`（无 BEGIN）失败时信封说 `rolled_back:false`，而 `count(*)` 是 0。
   显式事务 `BEGIN; …; COMMIT` 中途失败同样是"整批不在库里"，`'I'` 也照样骗人。
2. **MySQL 失败批会被执行两次**。`db:mysql` 的 `write` 先走 `Raw` 取 `AllRowsAffected`，
   失败时返回 `ok=false`，调用方**降级到 `ExecContext` 再跑一遍同一条语句串**：真 MySQL 上
   `INSERT 8001; INSERT 8001` 失败后，第一行被写了两遍（`count(*)=2`，应为 1）。
   同一路径还漏了一件事：`BEGIN` 之后失败，会话可能停在事务里，而连接会被还回连接池——
   下一个使用方继承一个未结束的事务。

**决定**：

- **D1（`db:postgres` 0.1.10）`rolled_back` 只认服务端的 COMMIT**：一次 `Query` 的多条语句
  共享隐式事务，唯一让已完成语句落库的服务端信号是它确实回过 `COMMIT`。因此
  `rolled_back = !(results 里出现过 COMMIT)`；`applied` 与 `rows` 只统计**非事务控制**语句
  （`BEGIN`/`COMMIT`/`ROLLBACK`/`SAVEPOINT`/`RELEASE` 不计），判定集中在纯函数
  `summarizeCompleted`，单测锁住五种形态。真 PG 三种形态实测：
  `BEGIN;INSERT;INSERT;COMMIT`（失败）→ `applied:1 rolled_back:true`，`count(*)=0`；
  `INSERT;INSERT`（失败）→ `true`，`count(*)=0`；`INSERT;COMMIT;INSERT`（失败）→
  `false`，`count(*)=1`。
- **D2（`db:mysql` 0.1.9）`rawAffected` 返回三态**：`(sum,true,nil)` 成功；
  `(0,false,nil)` 驱动没有 `sqldriver.Execer` 通道，**只有这种**才允许降级到 `ExecContext`；
  `(0,false,err)` 语句已被执行并失败，**直接返回错误、不重跑**。失败时在同一条连接上
  发一次 `ROLLBACK`，不把未结束的事务还回连接池。真 MySQL 实测：显式事务失败后
  `count(*)=0`；`INSERT 8001; INSERT 8001` 失败后 `count(*)=1`（修前是 2）。

**被否决的方案**：

- **把 PG 的 `rolled_back` 改成 SQLite 那样的 `ROLLBACK` 探测**：MySQL 的 `ROLLBACK` 在没有事务时
  也返回成功，探测本身无法区分"有活事务"与"无事务"；PG 上 `'I'` 又恰好把"隐式事务已回滚"和
  "自动提交已落库"混为一谈。**驱动状态在这里不是可信读数，服务端的 COMMIT 回执才是。**
- **给 MySQL 也补 `partial`**：`go-sql-driver` 的 `Execer.Exec` 在 multiStatements 中途失败时
  只回 `(nil, err)`，没有逐条计数；按"可能已写入"编一个数字违反 ADR-105 的"只报读数"。
  因此 MySQL 不给 `partial`，需要精确读数就拆成独立调用（也算进了 §03 的口径）。

**后果**：`partial` 在真 PG 上三种事务形态都与 `count(*)` 一致；`db:mysql` 的失败批只执行一次、
会话不再带事务还池。两个新发现的**环境前提**写进了验收文档（MySQL 多语句需 DSN
`multiStatements=true`；SFTP 实例 `root=/home/<user>` 时列根目录要写绝对路径，`/` 本身在
root 之外 → `PATH_VIOLATION`）。

验收读数见 `docs/09-acceptance.md` §8.71。

### ADR-108 复测第三轮：partial 单位统一、误导性 hint 两处、权限位按八进制惯例（0.5.8，2026-12-13）

**背景**：0.5.7 的复测报告在本机真后端上逐条重跑后，报出六处问题。其中一处（MySQL 失败批
没有 `partial`）经查是**驱动边界**而不是本项目的取舍，其余五处都是"承诺与兑现之间的缝"。

**决定**：

- **D1（`db:postgres` 0.1.11 + `docs/03`）`partial` 的单位统一为行。**
  上一轮 PG 报 `applied`=语句数、`unit:"statements"`，SQLite 报 `applied`=行数、`unit:"rows"`——
  同一个字段在两个驱动里单位不同，agent 拿它做核对会算错。现在 PG 的 `applied` 改成
  `summarizeCompleted` 里的**行数之和**、`unit:"rows"`，另加可选的 `statements` 条数
  保留"执行到第几条"这一信息；SQLite 不变。
- **D2（宿主 `internal/cli`）动词拼错优先于 unknown flag。**
  `loom db qery --max-rows 3` 会被 cobra 先报成 `unknown flag: --max-rows`（`--max-rows`
  属于 `db query`，不属于群组 `db`），于是原本在 `group.RunE` 里那段"能力名拼错"的修正位
  根本没机会执行，hint 把 agent 引向"换个 flag"。现在在 `applyArgHint` 里先按命令树
  **重走一遍参数**（`unknownVerb`：认识的名字往下走，flag 连同 `--k v` 的值一起跳过），
  第一个既不是子命令、也不像 flag 值的词就是拼错的动词，修正位指向能力名 + 该能力的
  `expected.commands`。
- **D3（宿主 `internal/cli`）配置坏掉时不再补"子命令不存在"。**
  config 解析失败 → 命令树为空 → 任何能力名都会"不存在"，此时补动词 hint 等于把根因
  （配置不可用）降级成手误。`applyArgHint` 现在只在 `treeErr == nil` 时执行。
- **D4（`file:sftp` 0.3.3）`--mode` 按 chmod 惯例读八进制。**
  旧口径只收十进制 0..511，`--mode 600` 被当成十进制 600 拒掉，必须写 384——把"权限位是
  八进制"这件行业常识丢给调用方。现在 `fileModeParam` 默认按八进制解析（600→0o600、
  644→0o644、0755→0o755），数字里含 8/9（384、493）或写 `0o` 前缀时按字面进制，
  再统一校验到 0..0777；入参 schema 上限相应放宽到 7777，用法在 description 里写明。
- **D5（`db:mysql` 0.1.10）`db.query` 的 `result_set_count` / `result_sets` 进 manifest 出参 schema。**
  ADR-095 实现了多结果集，`docs/03` 也写了，但 manifest 的 `output_schemas` 没跟着加，
  宿主于是把**已声明的成功字段**判成"未声明键"，每次多语句查询都自带两条假警告——
  等于工具自己制造"信封不可信"。补进 schema 后成功路径 warnings 归零。

**被否决的方案**：

- **给 MySQL 编一个 `partial`**：`go-sql-driver/mysql@v1.9.3` 的
  `mysqlConn.Exec`（connection.go:340）在失败时是 `return nil, mc.markBadConn(err)`，
  逐条 `affectedRows` 只累积在**未导出**的 `mc.result`；`*mysqlResult` 仅在成功路径返回。
  可靠拿到"执行到第几条"只有两条路：把语句串重跑一遍去数（二次写入，ADR-107 已否决），
  或用反射/unsafe 读私有字段（依赖上游实现细节）。两条都违反"只报读数"。
  因此 MySQL **继续省略 `partial`**，`docs/03` 里把驱动源码位置写清楚，并给出正确用法：
  要精确读数就拆成独立 `db.write`。
- **把 `partial.unit` 统一成 `statements`**：SQLite 的 `total_changes()` 只有行数，
  统一到语句数就得在 SQLite 上编数字；统一到行数则三个 SQL 驱动都能如实报（MySQL 除外，
  按上一条省略）。选 `rows`。

**后果**：`partial` 在两个真后端（SQLite / PG）上单位一致、可与库内行数逐条对账；
两类误导性 hint 消失；`file.chmod --mode 600` 直接可用；MySQL 多语句查询不再自带假警告。

### ADR-109 复测第四轮：`-i` 的值不再被当成动词、message 与 hint 同源（0.5.9，2026-12-13）

**背景**：0.5.8 的 D2 修好了"拼错动词丢建议"，但顺手引入两处新问题（复测报告 D-09 / D-10）：

- 只要命令带 `-i <实例>` 且在解析期报错，信封会多出
  `hint: "pg 不是 db.query 下的子命令"` + `expected.commands: null`。
  根因是 `unknownVerb` 重走参数时只跳 `--flag value`：`-i` 是短 flag，它的值 `pg`
  没被吃掉，成了"第一个不像 flag 值的词"，于是实例名被当成多余的位置参数。
  触发面覆盖 `--output yaml`、未知 flag、`--max-rows abc` 等**所有解析期错误**，
  频次远高于它要修的"动词拼错"。
- 动词拼错时 `hint` 已指向 `qery → query`，`error.message` 却还是 cobra 的
  `unknown flag: --max-rows`——只读 message 的调用方拿到的是后果，不是根因。

**决定**：

- **D6（宿主 `internal/cli`）`unknownVerb` 按"这个 flag 吃不吃值"成对跳过。**
  新增 `takesValue`：认识的 flag 查 `Flags`/`InheritedFlags`/根 `PersistentFlags`，
  短名只在长度为 1 时用 `ShorthandLookup`（pflag 对多字符短名直接 panic）；
  布尔或带 `NoOptDefVal` 的不吃值，查不到的未知 flag 按值型处理（`--max-rows 3` 里的 3
  是它的值）。`--name=value` / `-i=pg` 自带值。已识别的 flag 值从此不参与动词判定。
- **D7（宿主 `internal/cli`）动词根因时 message 与 hint 同源。**
  `applyArgHint` 在"未知动词优先"分支里，若原 message 不是 cobra 的 `unknown command`
  （即先撞上了 flag/取值错误），把 `error.message` 改写为本命令树的根因文案
  `unknown command "qery" for "loom db"（可用: …）`，与 `hint`/`expected` 指同一件事。
  根因不是动词时 message 保持原文（I4 不变）。

**被否决的方案**：

- **只在 `expected.commands` 非空时才发 hint**：能消掉 `commands:null` 的悬空指针，
  但 `pg 不是 db.query 下的子命令` 这句错误诊断仍在，agent 还是会去改命令名。
  治标不治本——判定本身错在把 flag 值当位置参数，必须修判定。
- **解析期错误一律不改写 message**：与 I4 的"错误文本零加工"看似一致，但 I4 保护的是
  **目标系统/驱动原文**；这里是宿主自己的参数解析，cobra 的 `unknown flag` 在"动词拼错"
  场景下描述的是后果而非根因，保留它等于让 message 与 hint 互相打架。

**后果**：带 `-i` 的四类解析期错误（`--output` 非法、未知 flag、类型转换失败、`-i` 换位置）
信封里只剩真实原因，没有假 hint、没有悬空 `commands`；`db qery --max-rows 3` 的
message 与 hint 同源。插件无改动，仅宿主。

### ADR-110 复测第四轮（续）：宿主元命令的"静默成功"与假因果（0.5.10，2026-12-13）

**背景**：0.5.9 的解析层修好后，复测把矛头转向宿主**自带**的命令（不是插件层），
发现一组同一性质的问题：**看起来成功，实际什么都没做**，以及**把一种错误说成另一种**。

- **D-14（P1）** `plugin zzz` / `audit zzz` / `config zzz` → stdout 0 B、stderr 打用法、**exit 0**。
  根因：这三个分组没有 `RunE`，cobra 对"不可运行的父命令 + 不认识的子命令"返回 `flag.ErrHelp`，
  `ExecuteC` 把它吞成 nil。动态分组（db/cache/mq/file/http）一直是对的：发信封 + exit 2。
- **D-11（P2）** `echo -i mem hello --bogus` → 只报 `unknown command hello`，`commands:null`。
  根因：`unknownVerb` 重走参数时把"命令树上没有匹配"的**任何**词都当动词，叶子命令的位置参数
  （echo `<message>`）也被吞进去；`applyVerbHint` 在候选为空时仍发 hint。
- **D-15（P2）** `status zzz` / `doctor zzz` / `plugin list extra` → 位置参数被静默丢弃、`ok:true`。
- **D-12（P3）** `db query ... extra` → cobra.NoArgs 报成 `unknown command "extra"`，
  把"多给了一个位置参数"说成"命令名拼错"，hint 指向空清单。
- **D-13（P3）** 同一根因两套文案：动态分组"不是 db 下的能力；你是不是指 query" vs
  重走参数"不是子命令；最接近的是 query"。
- **D-16（P3）** `schema zzz` → `SERVICE_NOT_AVAILABLE/4`，其余分组同类错误是 `BAD_ARGUMENT/2`。
- **D-07（P3）** 配置里的未知键静默忽略（`path:` 不告警，调用时才炸在"dsn 必须提供"）。
- **D-08（P3）** `plugins/db-postgres/main.go` 的 `params` 描述仍写"语句须单条"。

**决定**：

- **D-14：纯分组建 `attachGroupRunE`**（plugin/config/audit 各一行）。无子命令参数 → 用法
  （stderr，exit 0，与 `loom` 一致）；有不认识的子命令 → `BAD_ARGUMENT/2` 信封 + `expected.commands`。
  动态分组改成复用同一入口，不再各写一套。
- **D-11：`unknownVerb` 在叶子命令处停止判定**——`cur` 没有可见子命令时，剩余非 flag 词是
  该命令自己的位置参数，不是拼错的动词。`applyVerbHint` 在候选为空时**直接不发** hint，
  消灭 `expected.commands:null`。
- **D-15/D-12：`noPositional` 拒绝一切位置参数**，message 写明"本命令只接受 flag，不接受位置参数"。
  用于 version/init/status/doctor/config show/plugin list/audit list·verify·export/plugin
  install·build·check·init 与全部能力命令；`echo` 保持 `MaximumNArgs(1)`、`schema` 用
  `MaximumNArgs(2)`、`plugin adopt` 用 `MaximumNArgs(1)`（它们确实有位置参数）。
- **D-13：文案只有一套**（`applyVerbHint`）：`X 不是 <path> 下的子命令；最接近的是 Y`；
  无近似时 `…；可用子命令见 expected.commands`。message 由 `verbMessage` 生成，与 hint 同源。
- **D-16：`schema <cap>` 分两种"查不到"**：名字在命令树里存在 / 配置声明了该 kind 但插件全缺
  → `SERVICE_NOT_AVAILABLE/4`（装插件、配实例）；名字根本不存在 → `BAD_ARGUMENT/2` +
  `expected.commands` 候选清单。判据是命令树 + 配置声明 + 插件二进制是否可发现，不维护能力白名单。
- **D-07：配置未知键 fail-closed**。`config.Load` 先解析成 `yaml.Node`，校验顶层键
  （version/instances）与实例键（id/plugin/config/credentials/root），未知键直接
  `CONFIG_INVALID` 并点名键与所在实例；`config:` 内容属于驱动自述，不校验。
- **D-08：改写 `params` 描述**：把"语句须单条"从**我们的规矩**改成**协议事实**——
  extended 协议本身只装一条语句，多语句由服务端原文报错，插件不预判；要执行多语句请省略 params。

**被否决的方案**：

- **只给静态分组补 `Args` 而不补 `RunE`**：`Args` 只在 RunE 之前跑，分组没有 RunE 时
  cobra 直接走 ErrHelp，仍然 exit 0——治不了 D-14。
- **让服务端/驱动去拒多余位置参数**：位置参数在 cobra 解析层就被丢弃，到不了插件；
  必须在宿主拒绝，否则"看起来成功"无法消除。
- **把 schema 的未知能力统一改成 BAD_ARGUMENT**：会把"插件没装导致能力缺席"也说成调用方写错，
  与 ADR-041"自省必须真实"冲突（`TestSchemaMissingPlugin` 锁的就是这个）。

**后果**：静态分组与动态分组的失败语义一致；任何多给的位置参数、任何拼错的子命令都得到
失败信封 + exit 2 + 可执行修正位；`expected.commands` 不再为 null；配置拼错的键在解析期报出；
`schema` 的"写错"与"没装"分开。插件侧只有 db-postgres 的 description 文案变化（0.1.12）。
### ADR-111 复测第五轮：剩余 P3 的"口径统一"（0.5.11，2026-12-13）

**背景**：0.5.10 的八条在真环境逐条通过后，复测给出剩余五条 P3（R-1…R-5）与一处文档漂移。
层级判定：R-1/R-2 属**插件层**的截断自述，R-3 是 ADR-110 已划定的驱动自述边界，本轮只收
**宿主层**的三项（R-4、R-5）与文档漂移；R-1/R-2 留待驱动侧对照表出来后再动。

- **R-5** `TIMEOUT/6` 的 `message` 只有底层原文 `context canceled`，`--timeout 30s` 却只看到
  `duration_ms:1041`，窗口长度只能反推。这是宿主自己的契约参数，属于"修正位"缺失，不是目标系统原文。
- **R-4** 同一台坏配置的 home 上，`db query`/`status` → `CONFIG_INVALID/2`，`config show` →
  `BAD_ARGUMENT/2`，`plugin list` → `ok:true` 且无 warning。三种口径让 agent 无法判断环境状态。
- **文档漂移** `audit export` 用的 `USAGE` 错误码在 docs/03 §3.1 的枚举里没有，只出现在 docs/02/05。

**决定**：

- **R-5：`attachTimeoutFact`**。`message` 保持原文（I4）；仅当 `error.code == TIMEOUT` 且插件未给
  hint 时，补 `hint`（写明生效 `--timeout` 值 + "这是宿主窗口到期，不是目标系统报错"）与
  `expected.timeout`（时长字符串，如 `"500ms"`）。判据是 code 恒等，不靠 message 匹配。
- **R-4：读配置的命令统一 `CONFIG_INVALID/2`**——`config show` 从 `BAD_ARGUMENT` 改为
  `CONFIG_INVALID`；不读配置的 `plugin list` 保持正常输出，但配置不可解析时在 `warnings` 追加
  `config not parseable: …`（`os.ErrNotExist` 除外：文件不存在是首启正常状态）。
- **文档：`USAGE` 进 docs/03 §3.1 枚举**（exit 2，命令自身声明的必需输入缺失），并注明出处 05 §4.3。

**被否决的方案**：

- **把生效超时拼进 message**：违反 I4（message 是目标系统/底层原文）；agent 若按 message 做
  字符串匹配会与窗口长度耦合。放 `expected.timeout` 才是机器可读位置。
- **`plugin list` 在坏配置时直接报错**：它不依赖配置也能列出插件，报错等于替调用方决定
  "必须先把配置修好"；但静默也不行——取"正常输出 + warning"。
- **在宿主里校验 `config:` 内的键（R-3）**：那属于驱动自述（ADR-110），宿主不持有方言知识；
  要收只能由插件按 `config_schema` 自检，属插件层改动。
- **本轮顺手改 R-1/R-2**：六个驱动的截断自述要逐个对真实驱动行为（ADR-097），
  没有六驱动 warnings 形状对照表就动手会造新口径。

**后果**：超时可从 `expected.timeout` 取窗口长度；同一 home 上不再出现"一个报错、一个说没问题、
一个连警告都没有"。R-1/R-2/R-3 明确留待插件层。

### ADR-112 复测第六轮：审计锁不设上限 = 假超时（0.5.12，2026-12-13）

**背景**：只读扫描把并发瓶颈定位到审计锁，且它伪造了错误归因。

- 同一条 SQLite 查询单跑 ~30ms；10 并发 echo 出现 1048/1074/3089/7138ms 的台阶，
  20 并发 SQLite wall 123s；对照 20 并发 `version`（不写审计）196ms。
- 云主机 `/home` 是 hpvs_fs：独立探针 8 进程抢 flock，单次等待 1–7 秒。而
  `runInvoke` 在拉起插件**之前**写 invoke 审计，`audit.lockedAppend` 的 flock
  是阻塞式（注释写"取不到锁不阻断调用"，实际无限期等），每次调用写 2 条，
  延迟按 1s/3s/7s/15s/31s/62s 逐级放大。
- 连带后果：`--timeout 30s` 吐出的 TIMEOUT 信封 `duration_ms` 是 61945 /
  122618ms，message 是 `plugin handshake timed out`——插件根本没来得及起，
  是审计锁先把窗口吃光；0.5.11 刚加的 hint 反而把排查引向插件。
- 另外：20 并发里出现过 2 个进程 stdout 为空、非信封（未复现），怀疑与长时间
  阻塞后被外部 harness 掐断有关。

**决定**：

1. **锁有上限**：`lockExclusive` 改为 `LOCK_NB` 轮询 + 指数退避，最多等
   `DefaultLockWait = 3s`（Windows 用 `LOCKFILE_FAIL_IMMEDIATELY` 同构）。
   超时返回 `ErrLockTimeout`，**本条记录跳过**（不写就不会产生分支，链仍 valid）。
2. **跳过必须可见**：`Store.Log` / `LogOutcome` 返回错误；`runInvoke` 把错误收进
   信封 `warnings`（`audit: cross-process audit lock not acquired within wait
   window`），`Healthy()` 同步置 false（doctor 可观测）。审计是可观测记录，
   不是授权层：宁可缺一条记录，也不能把宿主变成串行队列。
3. **审计不占 `--timeout` 预算**：session 只建可取消基 ctx；带超时的操作 ctx
   在 `runInvoke` 里、**审计写入之后**才创建，`instReq(ctx)` 的 deadline 随之从
   操作起点算。审计自己的等待上限（3s/条）是宿主自保时间，不计入目标系统窗口。
4. **TIME OUT 的 `duration_ms` 说清楚**：`attachTimeoutFact` 的 hint 补一句
   "duration_ms 还包含超时后的进程回收（最长 2s），不等于窗口长度"——那是
   go-plugin 的固定 grace（Quit 等 2s 再强杀），不是审计，也不是窗口被吃。

**被否决的方案**：

- **保留阻塞 flock + 调大池**：没有池可调——一调用一进程是硬约束；无限期等锁
  就是把 CLI 退化成文件锁排队器。
- **把两条记录合并成一次加锁**：invoke 记录必须在调用**前**落盘（崩溃也要留下
  "尝试过"的痕迹），结果记录必然在后，合并 = 要么丢前一条，要么事后补写改变语义。
- **等不到锁就不记但也不告知**：那正是本轮要消灭的"看起来成功"；`warnings` 是
  机器可读位置，必须写。
- **把 `duration_ms` 改成"截断到 timeout"**：那是伪造读数（I2/metrics 必须是真实
  耗时）；只能如实报告并用 hint 解释多出来的那 2s 回收窗口。

**后果**：并发不再按 1/3/7/15s 台阶串行；审计锁的代价被钉死在 ≤3s/条且可见；
`--timeout` 真正只覆盖目标系统调用窗口；TIMEOUT 的 hint 不再把审计/回收误报成
插件问题。R-1/R-2/R-3（截断自述、`config:` 自检）仍在插件层，本轮未动。

### ADR-113 复测第七轮：超时不许穿"版本不匹配"的外衣（0.5.13，2026-12-13）

**背景**：0.5.12 的并发修复在 hpvs_fs 上被确认生效，但 100 并发 / 极小窗口暴露出两类
信封不诚实：

1. `echo -i ec hi --timeout 20ms` 偶发（15 次 1 次）返回
   `code=SDK_VERSION_MISMATCH, exit=4, message="...handshake failed: TIMEOUT: rpc call SdkVersion cancelled"`。
   根因在 `internal/runtime/runtime.go` 的握手：`SdkVersion` 返回**任何**错误都直接映射
   `ErrSdkVersionMismatch`，没先看底层是不是 ctx 结局。envelope 自相矛盾（message 写 TIMEOUT、
   code 说版本不匹配），并给出"重装插件"的错误指引——与 D-09/D-10 同一类。
2. 审计锁跳过一条 invoke 后，result 仍会写：链 valid，但"一次调用 = invoke + result 一对"
   的不变式被打破（100 并发轮 15 条孤儿 result）。`audit verify` 只校验链，`doctor` 的
   audit 检查只读进程内 `Healthy()`，事后都看不见。

**决定**：

- **握手错误先认账再归类**：新增 `sdkVersionErr(plugin, err)`——先看 `types.FromError(err)`
  是否已带 `TIMEOUT`/`CANCELLED`，再看 `types.CtxCodeOf(err)` 是否裹着 ctx 结局；两者任一都
  **原样透传**（message 保留 `rpc call SdkVersion cancelled…`，不前缀 `sdk version handshake failed`），
  其余才落 `SDK_VERSION_MISMATCH`。信封侧因此自动拿到 `TIMEOUT/6` + `hint` + `expected.timeout`
  （0.5.11 的 `attachTimeoutFact` 已覆盖）。
- **跳过 attempt 就跳过 result**（`runInvoke`）：审计写 invoke 失败时不再写结果记录。
  取舍是"整对消失"而不是"半对留着"——配对不变式比"尝试痕迹"更重要：孤儿 result 会让
  按配对统计/回放的下游静默算错，而丢了一对记录至少计数自洽。
- **配对成为可观测的第二条不变式**：`audit.Store.Pairing()` 数 `invoke|write_invoke` 与
  `invoke_result|write_result`；`audit verify` 增加 `pairing{attempt,result,unpaired,balanced}`
  并在不配对时给 warning（`valid` 仍只表示哈希链）；`doctor` 的 audit 检查改为读文件算配对，
  `unpaired>0` 时 `ok:false` + 说明——这样"别的进程跳过过"在事后也看得见。
- **`--timeout` 语义写明**：`--timeout` 只约束目标系统调用窗口；审计落盘不占窗口，墙钟最多
  可多超约 6s（2×3s 锁等待）+ ≤2s 进程回收。帮助文案与 docs/03 都写明，避免 Agent 侧按 2s
  设看门狗误杀。

**被否决的方案**：

- **"握手错误一律保留原码"**：`SDK_VERSION_MISMATCH` 对真正的版本不一致仍是正确分类；
  全放开等于删掉这个码。
- **补一条显式 `invoke_skipped` 记录**：跳过本来就发生在"拿不到锁"的时刻，写这条同样要锁，
  等于把降级路径再押一次 3s；且链上多一种事件类型，收益只是"痕迹"，不如配对自洽。
- **持久化"跳过计数"文件**：多一份需要加锁的状态去记录"没拿到锁"，自相矛盾；从审计文件
  直接算配对是同一事实的唯一来源。
- **压制 go-plugin/yamux 的 stderr 噪声**：stdout 才是契约（I1）；stderr 归库所有，
  去改第三方日志等于给宿主加"日志过滤器"职责。改为在文档里说明 `2>&1` 可能看到库噪声。

**后果**：极小窗口不再产出自相矛盾的信封码；审计"链 valid"与"配对完整"分开报告、都可事后
核对；`--timeout` 的真实含义在帮助与契约里都有字。R-1/R-2/R-3、`--max-bytes` 默认不限本轮未动；
其中 `--max-bytes` 默认 0（不限）**已决维持现状**（§1.1 零号原则，见 `09-acceptance.md` §8.90 → D4）。

**实测修正（同日，0.5.13 未发布前）**：150 并发（hpvs_fs）跑出 `attempt:190 / result:165 /
unpaired:25 / missing:result`——原稿"跳过 attempt 就跳过 result，因此不会产生孤儿"只对
`result` 方向成立；跳过是**逐条**发生的，invoke 成功而结果落盘失败时仍会留下"有尝试、无结果"。
因此配对读数补 `missing` 方向，文档不再声称"必然成对"，只声称"缺口必须可见"。**不给结果记录
单独重试或延长等待**：那会把 `--timeout` 之外的墙钟上限从 8s 推向 14s，且仍不能保证成功——
如实报告比"看起来成对"更符合信封诚实性。

### ADR-114 复测第八轮：配对要逐条算、健康要分窗口（0.5.14，2026-12-13）

**背景**：0.5.13 的三处修复被确认（5ms/8ms 40 次 0 误报、100 并发 0 新增缺口、verify/doctor
有配对读数），但读数本身有两处不成立：

1. `Pairing()` 用的是**净差** `|attempt-result|`。150 并发那轮旧账 result 多 57 条，新增
   25 条"有尝试无结果"后，`unpaired` 从 57 掉到 32、方向还报反——历史欠账把新账吃掉了。
2. `doctor` 拿整份文件判红，0.5.12 留下的 57 条让升级后的 doctor **永久红**，红黄不分，
   "当前是否健康"失去信息量。

**决定**：

- **栈式逐条配对**：记录按写入顺序排列，一次调用的 attempt 必在它的 result 之前。维护两条
  栈（写/非写互不配对）；result 到达时若栈顶同类则配对出栈，否则记 `result_only`；扫描结束
  栈里剩下的记 `attempt_only`。读数变为 `attempt/result/attempt_only/result_only/balanced`，
  两个方向各自累加，不再互相抵消。
- **`audit verify --since`**：相对时长（`2h`/`30m`）或 RFC3339 时间，决定配对统计的起算点；
  其它写法（含"昨天"这类自然语言）→ `BAD_ARGUMENT/2`。链校验仍覆盖整份文件——窗口只影响配对。
- **`doctor` 按 24h 窗口判红**：`audit.pairing` 报窗口内读数并决定 `ok`，`pairing_all` 只作
  读数给出历史总量。要看更长窗口用 `audit verify --since`。这样"升级后最近一天是否健康"
  一眼可见，旧账不冒充当下的病，也不会被藏起来。
- **统一 8s 算术**：`--timeout` 的墙钟上界 = 2×3s 锁等待 + ≤2s 回收 = 8s；0.5.13 的
  `--timeout` 帮助文案写成"约 6s=2×3s+2s"自相矛盾，已改正，docs/03 同口径。
- **写明审计是采样**：极端并发下覆盖率不足一半（150 并发 143/300 = 48%，91 个信封带跳过告警）。
  这对 ADR-112 是设计（宁可缺一条，不阻塞调用），但"用审计做用量统计会系统性偏低"必须写进
  docs/05：审计是**尽力而为的可观测证据**，不是账本/计费依据；要账本级数据用目标系统自己的
  计数（`affected`、`total_changes()`、`CommandComplete`）。

**被否决的方案**：

- **保留净差、只加 `--since`**：窗口能掩盖旧账，但在窗口内新欠账仍可能互相抵消（一次跳过
  invoke + 一次跳过 result 会把两个方向的缺口都吃掉），读数继续骗人。
- **用时间戳做配对**：一次调用的 attempt/result 由不同进程、不同毫秒写入，时间戳只在
  `detail` 里没有强标识；顺序栈是审计文件自身就有的、零成本的判据。
- **doctor 判红改成 warn**：`ok:false` 的信息量就在"这窗口内有缺口"，降级成 warning
  等于把已知问题变成背景噪声。
- **给 result 记录单独延长等待/重试**：把墙钟上界从 8s 推向 14s，且仍不能保证成功；
  覆盖率的真实提升只能靠在锁外排队，那又是 ADR-112 否决过的串行化。

**后果**：配对读数在任何历史背景下都能指出"新欠了多少、缺在哪个方向"；doctor 的红只代表
最近 24h；`--timeout` 的算术三处一致；审计的采样性质不再被误读成账本。

### ADR-115 复测第九轮：读写混跑不许假缺口，空审计不是断链（0.5.15，2026-12-14）

**背景**：0.5.14 的栈式配对在**纯读/纯写**下正确，但读写混跑时两侧同时虚增：10 写 + 10 读并发
（全部 ok）报 `attempt_only:5 / result_only:5`，40+40 报 55+55，`doctor` 直接 `ok:false`。
根因是只有**一条带 kind 标记的栈**：读结果撞上未闭合的写 attempt 时，栈顶 kind 不匹配 →
判 `result_only`；对面那条 `write_invoke` 永远留在栈里 → 判 `attempt_only`。一次错配在两侧各记一笔。
docs/03 写的"两条序列互不配对"在实现里并没有两条序列。

同一轮还有两处口径问题：

- **没有 `audit.jsonl` 时 `audit verify` 报"链断了"**（`GENERIC/1`），而 `doctor` 说 ok、`audit list`
  说 `records:[]`、0 字节文件也是 `valid`。新装机 / CI 首跑必然撞上。
- **`--since ""` 静默当"无窗口"**，而 `0s` / `-1h` 都报 `BAD_ARGUMENT`；非法值还有两套文案模板。
  带 `--since` 时 `records` 是全文件行数，与窗口内 `pairing` 同信封不同口径。

**决定**：

- **读写各一条未闭合计数**：`openRead` / `openWrite` 分开累加，`invoke_result` 只回填读、`write_result`
  只回填写；`attempt_only = openRead + openWrite`。混跑时不再出现"读结果吞掉写 attempt"的错配。
- **文件不存在 = 空链 valid**：`audit.Store.Verify()` 对 `os.IsNotExist` 返回 `(0,0,nil)`，与 0 字节文件
  同口径——"还没写过审计"不是"链断了"。真断链仍按原错误报。
- **`--since` 只认显式合法值**：只要 flag 出现过就必须给值；传空串 → `BAD_ARGUMENT/2`（与 `0s`/`-1h`/
  自然语言同一错误码）；非法值**只有一条文案模板**（`--since 需要一个正值：正时长（如 2h/30m）或
  RFC3339 时间…`）。
- **窗口口径显式化**：带 `--since` 时额外给 `records_in_window`（= 窗口内 `attempt + result`），
  `records` 保持"整份文件（链的范围）"，避免被读成"窗口内 records 条"。

**被否决的方案**：

- **按 kind 回填到最早的同类 attempt（FIFO）**：并发写入的落盘顺序不等于调用顺序，FIFO 会给出
  假的"配对成功"，比"两侧各记一笔"更难发现。
- **没有审计文件时让 verify 返回 warning + ok**：`ok:false` 会让 CI 首跑红；`ok:true` 假；
  空链本来就是 `records:0 / valid:true` 的正确语义，不需要新状态。
- **`--since ""` 当默认值处理**：显式传参却静默改变语义，正是 0.5.10 起在治的"看起来做了"。
- **把 `records` 直接改成窗口内条数**：那个字段的既有语义是"链校验了多少条"；改语义会破坏
  已有消费者，加字段比改字段诚实。

**后果**：读写混跑（10+10、40+40）配对 balanced；空 home 的 `audit verify` 与 `doctor` / `audit list`
口径一致；`--since` 的空值与非法值走同一条路、同一句话；同信封里的两个记录数各有名字。

### ADR-116 六个 db 驱动的截断自述：说了就要说完（0.5.16，2026-12-14）

**背景**：复测第九轮之后仍然挂着 R-1/R-2。逐个驱动核对代码后，事实是：

| 驱动 | 行数上限截断（`truncated=true`） | 字节上限截断 |
|---|---|---|
| db-file | 有 warnings，含"下一步" | 有 warnings，但只有数字，没有下一步 |
| db-postgres | **没有任何 warnings** | 有，含"下一步"（唯一完整的） |
| db-mysql | **没有任何 warnings** | 只有数字，没有下一步 |
| db-oracle | **没有任何 warnings**（且本版本不支持 `max_bytes`） | — |
| db-mongo | **没有任何 warnings** | 只有数字，没有下一步（单位"个文档"） |
| db-redis | **没有任何 warnings**（`rowCut` 只翻标志） | 只有数字，没有下一步 |

也就是说：五个驱动在"行数到顶"时**只把 `truncated` 翻成 true 而不说话**，agent 只看到
`row_count: 1000 / truncated: true`，拿不到"还有多少、怎么多取一点"。这正是 ADR-061 与
ADR-090/091 一直在治的"不声不响地少给"，只是这次少给发生在插件层而不是宿主层。

**决定**：

- 文案只有一份事实，放在 `sdk/types/budget.go`：`TruncRowWarning(maxRows, unit)` 与
  `TruncBytesWarning(maxBytes, count, used, unit)`。`unit` 由驱动给（"行"/"文档"），
  其余措辞完全相同——六个驱动共用同一句话，不再各写一套。
- **不变式**：`db.query` 结果里 `truncated=true` 必然伴随非空 `warnings`，且这条 warnings
  必须带三样东西：上限的当前值（`max_rows=N` / `--max-bytes=N`）、还能怎么办（调大上限，
  或 `--max-rows 0` 不限）、以及"下一条放不下就停了"这类结果状态。只翻标志不说话视为缺陷。
- 六个 `db.query` 的**出参 schema 补声明 `warnings`**（此前除 db-file 外都没声明），
  让 `loom schema` 与实际 result 一致；描述里写明"仅 truncated=true 时出现"。
- 字节截断文案统一采用 db-postgres 那句——它是唯一带"下一步"的版本：其他驱动是
  "已返回 N 行 / 约 M 字节（ADR-097）"就结束，agent 得自己去翻帮助才知道该调哪个参数。
- 单位按驱动语义给：mongo 说"文档"，其余说"行"。不把 mongo 的 documents 硬说成 rows
  （那会让 agent 按行去理解游标语义）。

**被否决的方案**：

- **把文案留在各插件里、只保证字面一致**：同一句话六份拷贝，下一次改动必然再次漂移，
  这次的不一致就是这么来的；`sdk/types` 已经是"常量与共享判定"的唯一事实源，文案属于常量。
- **把 warnings 交给宿主统一生成**：宿主不知道这次是行还是文档、上限是多少、字节用了多少；
  它只能复述插件已知的事实，等于让插件先撒谎再让宿主猜。
- **在 `truncated=true` 时再执行一次 `COUNT(*)` 补"还有多少行"**：代价与副作用不可控
  （任意 SQL、任意方言、可能触发全表扫描或再执行一次 DML），ADR-061 已否决。
- **给 Oracle 补 `max_bytes` 一起做**：Oracle 的行读取是逐行扫描，加字节预算要改读取循环；
  本轮只统一"已有的上限怎么说"，能力缺口单独记（Oracle 至今无实例，加了也验不了）。

**后果**：任一驱动 `max_rows` 到顶，信封 warnings 里都能读到同一句、同一个形状；agent 不必
按驱动名分支就知道"该调 `--max-rows` 还是 `--max-bytes`"。`sdk/types` 新增两个纯格式化
函数，不涉及 I/O、不改协议、不 bump `SDKVersion` 握手常量（插件重编即用）。

### ADR-117 命令面比能力面宽的两处：flag 归属要写在 help 里，数组要收两种写法（0.5.17，2026-12-14）

**背景**：ADR-116 收尾后复测命中两条"宿主层"的诚实性问题，都不是新缺陷，是同一能力多插件
声明下的老结构留下的：

1. **命令面 flag 是并集，但 help 不说谁收。** `loom db query --help` 里能看到 `--sql`（描述写着
   "PostgreSQL 方言"），在 mongo 实例上照着抄必然 `BAD_ARGUMENT: --sql 未由插件 db:mongo 声明
   （该参数属于同一能力的兄弟插件）`。并集本身是对的——能力名是命令面的唯一键，不能让后声明的
   插件的参数从 CLI 消失——但"能看见"和"能用"之间的差，必须在 agent 读 help 时就知道。
2. **对象数组入参照抄 JSON 的自然写法就报错。** `--documents '[{"a":1},{"a":2}]'` 被当成**一个**
   元素喂下去，插件只能回"documents[0] 不是 JSON 对象"。调用方给的就是"对象数组"，宿主却要求
   重复 flag——这不是能力天花板，是表达方式缺失。

**决定**：

- `capabilitySpec` 记 `propOwners`（入参键 → 声明它的插件引用，排序后）。生成 flag 时，若某键
  只有**部分**兄弟插件声明，描述末尾追加 `仅 <refs> 声明；其他驱动会 BAD_ARGUMENT`；全体声明的
  键（如 `max_rows`）不加这句，避免噪声。
- 运行期行为不变：仍是 fail-closed 的 `BAD_ARGUMENT`，宿主不"帮你挑一个驱动"。
- 对象数组入参（`items.type=object`）同时接受两种写法：重复 flag，或**唯一一个**以 `[` 开头的值
  按 JSON 数组展开。判定从严：只有一个值 + 以 `[` 开头才展开；解析失败/空数组都报
  `BAD_ARGUMENT`（不静默当成一个元素，也不把"清空"理解成"不传"）。
- 只对对象数组生效。字符串数组仍走 CSV/重复 flag——`--paths '[1,2]'` 对它是合法路径字面量，
  展开会变成"改写用户数据"。

**被否决的方案**：

- **按实例拆命令面（每个驱动一条子命令）**：能力名是命令面的唯一键（`loom mq publish` 只有一条，
  ADR-041/046），拆开就等于让"能力"随插件数量长出 N 个名字，agent 的自省视图随之漂移。
- **运行期把兄弟 flag 静默丢掉**：§2.1 明确禁止"不静默忽略"。用户给了 `--sql` 就是表达了意图。
- **在 help 里按当前 config 过滤只剩本实例声明的 flag**：help 是命令面事实，不是运行期事实；
  `--help` 不该依赖 config 里恰好配了哪个实例（同一份二进制在不同 home 下 help 长得不一样）。
- **字符串数组也接受 JSON 数组文本**：会把"路径字面量里带方括号"的合法输入改写成别的意思，
  属于替用户重写数据。

**后果**：`db query --help` 上 `--sql`/`--params` 自带归属，`--max-rows` 不带；mongo 的
`--documents`/`--pipeline` 两种写法等价，schema 描述同步写明。宿主版本 0.5.17，db-mongo 0.1.7
（仅描述变化）。

### ADR-118 0.5.17 复测命中的四处补口（0.5.18，2026-12-14）

**背景**：用户复测 0.5.17 通过，但带出四条同一层的小口子，外加一条"部署不一致"：
云主机上同时存在旧快照 `/home/user/loom-056/dist2`（0.5.8 宿主 + 0.1.5 mongo）与
当前构建 `/home/user/loom-vm-056/plugins`，两条路径都能跑，用旧的那条会让 0.5.16 的
截断自述直接消失。四条口子分别是：混用两种数组写法时报"第 0 个元素不是对象"（错位怪罪）、
兄弟 flag 拒绝只有 message 没有 hint/expected.flags、`--pipeline '[]'` 用着"要清空请别传"
这句宿主并不知道的话、help 里每条归属标记长到把单行撑成两行。

**决定**：

1. **混用单独报错**：`expandJSONArrayFlag` 先看"有没有值以 `[` 开头"，有且不止一个值就
   报「不要混用数组文本与逐元素写法」。两段输入各自合法，错的是混用——这个"错在哪"
   只有 flag 层说得清；再往下走，插件只会说"documents[0] 不是对象"，把根因指错。
2. **空数组不判语义**：`[]` 展开成**零个元素**并照常下发，判不判由插件按自己的能力
   语义决定（§6.1.1）。mongo 里 `insert --documents '[]'` 无可写而 `aggregate --pipeline '[]'`
   等于全表——同一个"空"在两种能力上含义相反，宿主没有资格替它们编一句话。
   对应地，`docsParam` 把 `required`（没给）与 `allowEmpty`（给了但为空）拆开：
   documents `(true,false)`，pipeline `(true,true)`——**空管道合法**（MongoDB 接受空 pipeline，
   等价于不加阶段），这是 0.5.17 之前插件自己加的约束，属能力天花板，删掉。
3. **兄弟参数拒绝补 hint + expected.flags**：同一类错误的两面必须一样可修。message 说
   "不归我"，hint 指 `--help` 的归属标记，`expected.flags` 给本实例真正能用的那几张表，
   agent 不必再跑一次 `--help`。
4. **归属标记压成短记号** `[仅 mongo]` / `[仅 file/mysql/oracle/postgres]`：去掉 `db:` 前缀和"其他驱动会 BAD_ARGUMENT"这句复述——记号的唯一含义在 docs/03 定义一次即可（DRY）。
   help 是 80 列里给人（和 agent）读的，同一条信息写两遍只是噪声。

**部署口径（同轮处理）**：复验只用 `--home /home/user/loom-vm-056 --plugin-dir
/home/user/loom-vm-056/plugins`，`/home/user/loom-056/dist2` 删除；docs/09 的复验命令写死这两个路径。
仓库里不放构建产物是既有约定，云主机上"顺手解到源码树"正是这次不一致的来源。

**被否决的方案**：

- **让宿主按能力名特判"空 pipeline 合法"**：那是把 mongo 的语义写进宿主（§3 明令禁止）。
- **空数组仍统一拒绝，文案改成中性**：会把"空管道 = 全表"这个合法用法变成不可能。
- **help 按"本驱动可用 / 兄弟专属"分两组显示**：同一张 flag 表被拆成两段，`--help` 的
  解析成本反而更高；短记号已经够。
- **把 `[仅 …]` 的含义写进每条 flag 的描述里**：一句话重复六遍，正是要消除的噪声。

**后果**：宿主 0.5.18，db-mongo 0.1.8（空管道放行 + `docsParam` 拆参）。`--documents '[]'`
仍被拒（"documents 必须提供非空数组"，由插件说），`--pipeline '[]'` 出全表。

### ADR-119 0.5.18 复测命中的四点：参数错的类别、expected.flags 的口径（0.5.19，2026-12-14）

**背景**：用户复测 0.5.18 通过，带出四点，前两点会直接把 agent 引向错误的修法：

1. **同一个命令，错误类别取决于后端活不活**。真库上 `--documents '[]'` 回 `BAD_ARGUMENT`
   （28ms），死角本 `:1` + `--timeout 2s` 回 `TIMEOUT/6`（2002ms）；"不给 documents"、
   "不给 pipeline"同样。28ms 正是 mongo 建连耗时——必填/非空校验排在建连之后。后果是
   agent 看到"本次生效超时 2s…先判断窗口太小"的 hint，去调大 `--timeout`，而真因是少参数。
2. **`expected.flags` 同名字段两种口径**：兄弟 flag 拒绝给 7 个无 `--` 前缀、不含全局 flag；
   unknown flag 给 16 个带 `--`、含全局 flag。而兄弟拒绝的 hint 写"本实例能用的 flag 见
   expected.flags"，列表里却没有 `--timeout`/`--output`/`--config`，字面不符。
3. **`--pipeline ''` 静默等价 `[]`**（返回全表），而 `--documents ''` 报 `BAD_ARGUMENT`
   ——同为空值两种处置。
4. **插件层必填文案无前缀无 hint**：`documents 必须提供非空数组`，与宿主 `--documents: …`
   不统一，agent 拿到后无法直接知道该传哪个 flag。

**决定**：

1. **required / minItems 由宿主按插件声明判，且在拉起插件之前**。插件在 `config_schemas`
   里已经声明了 `required` 与标准关键字 `minItems`（draft-07），宿主按声明查"键在不在、
   合不合法、够不够数"，不改写语义、不设默认值。这不是替插件做业务判断（§6.1.1 的
   边界是"语义"），而是**把契约错与运行时错分成两类**：参数错永远是 `BAD_ARGUMENT/2`，
   与后端是否可达无关。`missingRequired` 还拒绝"required 但给了空串"（`--sql ''`）。
2. **db-mongo 的 `Connect` 不再 `Ping`**。Connect 只做本地准备（解析 DSN、建客户端句柄），
   探测后端属于调用本身。驱动是懒连接的，真正的不可达仍在操作时以 `CONNECT_FAILED` 报出。
   这一条是上面第 1 点的必要条件：只要 Connect 先探后端，任何"少参数"都仍会被
   `TIMEOUT`/`CONNECT_FAILED` 抢先。
3. **`expected.flags` 统一成"本命令的完整 flag 表"**：本地 + 继承、带 `--`、去重、排序，
   由 `cmdFlags(cmd)` 一处产生（`knownFlags` 也改为调它）。与 unknown flag 那条同源同格式，
   agent 只要认一种解析法。顺带删掉 `effFlagList`（它存在的唯一目的就是这条错误的
   expected.flags，而它给的是一张"解析口径不同"的表）。
4. **空元素在 flag 层拒绝**：数组入参里出现空串（`--documents ''`、`--pipeline ''`）即报
   「数组元素不能为空；要表达空数组请显式写 []」。显式空串和"什么都没给"不是一件事，
   而"空管道 = 全表"这条语义要靠**显式写 `[]`** 表达，才不会被误读成"忘传了"。
5. **参数错一律带 hint + expected.flags**：`paramViolation` 命中时与"兄弟 flag 拒绝"、
   "unknown flag" 用同一副手段——message 说错在哪，hint 说怎么改，expected.flags 给表。

**为什么不把插件侧的 `BAD_ARGUMENT` 也统一挂 hint**：插件产生的语义错（如
`documents[0] 不是 JSON 对象`、`op 必须是 insert/update/delete`）需要的是"这一条数据哪里
不对"，而 flag 表对它没有帮助；给所有插件错都挂一张 16 项的表只是噪声。宿主侧契约错
（少 flag、flag 值不合法）才需要 flag 表。**这条仍是开着的**：若复测认为也该给，
再按"错误码 = BAD_ARGUMENT 且 source = host"这一条加。

**被否决的方案**：

- **在每个插件的 `Invoke` 里把参数检查提到 Connect 之前**：要在六个插件各写一遍
  "先查参数再连库"，而 `required`/`minItems` 本就在 manifest 里声明——同一份事实在宿主
  读一次就够了（DRY）。且插件内排序仍然让"参数错 vs 连不上"的判定散在六处。
- **让 Connect 完全不去碰后端的同时，把"死库"的探测推迟到第一次操作**：本来就是驱动的
  默认行为，不需要额外机制；反过来若 Connect 什么都不做也不探测，则"启动即验"的语义就
  没有了——loom 没有这个语义，`plugin install`/`doctor` 也不依赖它。
- **`expected.flags` 改名 `expected.instance_flags` 保留"仅本实例入参"语义**：字段名相同
  而格式不同才是问题；改名会让同一条错误的两个产出物（unknown flag 与兄弟拒绝）继续用
  两个名字，agent 仍要分支。统一成全集更省。
- **`--pipeline ''` 单独写一句"空管道请写 []"**：它与 `--documents ''` 是同一类错
  （空元素），一句话覆盖两处，不必按能力再编一条。
- **`minItems` 只由插件判、宿主不认 standard keyword**：那就是第 1 点本身。

**后果**：宿主版本 0.5.19；db-mongo 0.1.9（`documents` schema 加 `minItems: 1`、Connect 去
Ping）。`--documents '[]'`、不给 `--documents`、不给 `--pipeline` 在**后端不可达**时也是
`BAD_ARGUMENT/2`（≈0ms）；`--pipeline ''` / `--documents ''` 同报空元素；兄弟 flag 拒绝与
unknown flag 的 `expected.flags` 都是带 `--` 的 16 项全集。合法路径不变：`--pipeline '[]'`
仍是全表、`--documents '[{…},{…}]'` 仍一次写多条。
### ADR-120 0.5.19 复测的五条：入参顶层类型、params 个数、flag 解析错的信封、本实例 flag 表（0.5.20，2026-12-14）

**背景**：0.5.19 的复测报告给出 5 条"必须修"、4 条"待拍板"、5 条"可以不改"。
真正会**产出错误结果**的是两条：① 标量/数组被当成文档塞进 `--filter`/`--sort`，
② `--params` 个数不匹配时 SQLite 静默成功。其余三条是信封不诚实（错误类别或可修手段缺失）。

**问题**（复测读数，Windows 0.5.19 + 云主机真后端）：

1. **标量 JSON 入参没有顶层类型校验，同插件内还不一致**。同一个 `db query --filter`，
   `--filter '[]'`、`'null'` 在活库上**返回全表**（被当"无条件"），`--filter '5'` 漏出
   BSON 类型名并以 `GENERIC/1` 报错；`--sort '[]'` 排序静默失效。而死库上同一句只报
   `TIMEOUT/6`——参数错与连不上仍然是两件事没分开。
2. **`--params` 个数不匹配**：SQLite `select ? as a` + `--params '[1,2]'` **静默成功**
   （驱动只绑前 n 个，多余的丢掉）；少给则回 `GENERIC/1 missing argument with index 2`；
   PG 多给 `GENERIC/1 unused argument: 1`、少给 `insufficient arguments`、MySQL
   `sql: expected 1 arguments, got 2` 同样落 `GENERIC/1`。**"参数写错了"被报成"后端出错"**。
3. **数值 flag 解析错误不对称**：`--max-rows -1`（越界）有 hint + 16 项 flag 表，
   `--max-rows abc`（非数字）只有 pflag 英文原文、无 hint、无 expected、`instance` 为空。
4. **`--params` 内容解析仍在连库之后**：活 SQLite 上 `--params notjson` 是
   `BAD_ARGUMENT` 但要 233ms（`--sql ''` 是 1ms）——坏 JSON 跟后端没关系，不该等连接。
5. **`--pipeline ''` / `--documents ''` 一类错没有 hint/expected**（0.5.19 遗留，仍在）。

**决定**：

1. **顶层类型由宿主按 `config_schemas` 的 `type` 判，在起插件之前**（与 ADR-119 的
   required/minItems 同一阶段）。`type: object` 的入参必须是 JSON 对象（`{}` 表示无条件），
   `null`、`[]`、`5`、"一段字符串"一律 `BAD_ARGUMENT/2`。这不是替插件做语义判断：schema 里
   已经声明了 `type`，宿主只核对调用方给的值与声明是否一致（§6.1.1 的"agent 契约"层）。
2. **插件自己再判一次顶层类型**（db-mongo 的 `docParam`）。插件是独立可调用的边界，
   manifest 与宿主都在它之上；`filter: []` 一旦漏进来就是**读全表**，代价远大于一次报错。
   两处都用同一句文案（`--filter 必须是 JSON 对象（如 {"a":1}）；无条件请显式写 {}`），
   agent 不会因为"谁判的"看到两种说法。
3. **`filter: null` 直接拒**（复测提出的待拍板点，此处拍板）。`null` 在 JSON 里是"没有值"，
   但落到 filter 上等于"无条件"——一个**写全表/全量删**的语义靠"少写一个字段"表达，
   是典型的静默放大。无条件请显式写 `{}`：`null` 与 `{}` 看起来等价，写出来的人却知道
   自己在做什么。
4. **`--params` 的个数不匹配归 `BAD_ARGUMENT`，message 用驱动原文**（`sdk/types.BindArgs`
   旁边新增 `BindCountViolation`，一处判定、四个驱动共用）。只认驱动自己的固定措辞
   （`missing argument with index` / `unused argument` / `insufficient arguments` /
   `expected … arguments, got …`），不猜、不改写原文。
5. **`params` 的 JSON 内容在宿主侧预校验**：四个 SQL 驱动的 `params` schema 加
   `contentMediaType: application/json`，宿主按它做 `json.Valid` 校验，坏 JSON 在
   **0ms** 拒（不再等建连的 233ms），message 用 Go 解码器原文。schema 是唯一真相：没有声明
   的入参不做校验。
6. **pflag 取值错误走同一副信封**：`invalid argument "abc" for "--max-rows" flag:` 与
   `flag needs an argument: --timeout` 两种形态都摘出 flag 名，补 `hint`（按声明的类型改值）
   与 `expected.flags`。此前这条路径连 `instance` 都是空的，等于"错误没有归属"。
7. **`expected.flags` 与 `expected.instance_flags` 两个字段并存**（待拍板点，此处拍板）：
   - `flags`：本命令的**完整** flag 表（本地 + 继承、带 `--`），仍是 `cmdFlags(cmd)` 一处产出；
   - `instance_flags`：**本实例真正收**的入参（来自 manifest 的 `config_schemas`，带 `--`，
     复活 `effFlagList`）。hint 指向后者——"照这张表改调用"。
   保留全集是因为"表里有没有这个 flag"本身是信息（未知 flag 与兄弟 flag 的差别要靠它说清）；
   但"照着重试"必须用本实例那张，否则 agent 会撞上兄弟拒绝、再拿到同一张表，**循环**。
   两个字段格式一致（都带 `--`），agent 只写一套解析。

**为什么不改的（维持现状，附理由）**：

- **`documents` 在 `op=update/delete` 下仍按 `minItems: 1` 拦**：这是 schema 说的，宿主按声明判
  （ADR-119）。要放宽就得把 schema 写成 `if/then` 或让宿主按 `op` 特判——前者把 draft-07 的
  条件声明引进 manifest（每个驱动作者都要学），后者让宿主认识 `op` 的取值（§6.2 方言知识
  进宿主）。两种代价都大于"update/delete 少写一个 `--documents`"的收益，且当前报错说的是
  "至少要 1 个元素"，agent 照做即可。
- **`--max-bytes` 默认 `0`（不限）保留**：改 1MiB 会让"没要求截断"的调用**静默少返回**，
  而 `truncated` + `warnings` 只在它自己声明上限时才有意义。上限是调用方的选择，不是宿主的
  默认策略（§1.1 第 3 条：不替用户把关）。
- **`--pipeline ''` 已按 ADR-119 拒绝**（"空元素"），本轮只在两处错误上补 `hint`/`expected`
  ——语义没变，仍然是"要全表请显式写 `[]`"。

**被否决的方案**：

- **让插件在自己内部把参数检查提到 Connect 之前（逐个插件手写）**：`required`/`minItems`/
  `type`/`contentMediaType` 都是 manifest 已声明的事实，宿主读一次就够（DRY）；在每个插件
  再写一遍只会让"参数错 vs 连不上"的判定散成六份。
- **自己数 SQL 里的 `?`/`$1` 来判 `--params` 个数**：`'?'` 字面量、注释里的 `?`、
  `$1` 重复引用都会数错，而**数错的方向是拒绝合法调用**——比现在的"多给静默"更糟。
  §4 的 Library-First 也不允许：个数属于驱动（SQLite 自己就有
  `sqlite3_bind_parameter_count`），只是 `database/sql` 不转出来（见"后果"里的缺口）。
- **只让插件判、宿主不按 schema 判 `type`**：那就回到"参数错要等连接"，第 1 条等于没做；
  而且死库上会继续把参数错包装成 `TIMEOUT`。
- **`expected.flags` 改名为 `expected.instance_flags` 单独存在**：这样"未知 flag"那条就没有
  表可给了（它要说的正是"全集里也没有"）。两个字段并存、hint 指向本实例表，才同时满足
  "能修"与"不循环"。
- **`instance_flags` 保持无 `--` 前缀（沿用 0.5.18 的 7 项形态）**：同名不同格式正是这轮
  报的"两种口径"，agent 会拼出 `--collection` 或漏 `--timeout`；统一格式是这条的全部意义。
- **把 pflag 的英文原文改写成中文**：原文是唯一能指向"哪个值、哪种语法"的信息
  （I4：不改写、不加前缀），改写只会丢定位信息。

**后果**：宿主 0.5.20；db-mongo 0.1.10（`docParam` 顶层断言）、db-file 0.1.7（`params`
个数错归 `BAD_ARGUMENT`）、db-postgres 0.1.14 / db-mysql 0.1.12 / db-oracle 0.1.8（同一条
映射 + `params` schema 加 `contentMediaType`）。

**开着的账（如实记为缺口，不算修好）**：

- **SQLite 的"多给参数"仍静默**：`select ? as a` + `--params '[1,2]'` 依旧成功。判它需要
  拿到 SQLite 自己的 bind 参数个数，而 `database/sql` 不暴露、modernc 的
  `driver.Stmt.NumInput()` 恒返回 `-1`（源码 `stmt.go` 明确 `return -1`）；唯一剩下的是自己
  数占位符，见上面被否决的理由。已写入 docs/09 的覆盖缺口，不假称已验。
  （"少给"已修：`missing argument with index N` → `BAD_ARGUMENT/2`。）
- **插件侧语义 `BAD_ARGUMENT` 仍不带 hint**（ADR-119 就开着）：`--documents 必须提供非空数组`
  这类错给 flag 表是噪声。
- 字符串数组"不展开"仍只有单测；Oracle 无实例；审计采样 44–48%；R-3；`--max-bytes` 默认 0
  ——同前轮，未动。

### ADR-121 审计链因中文 detail 截断自毁：按 rune 边界截断 + doctor 纳入链校验（0.5.21，2026-12-14）

**背景**：0.5.20 的复测（五条修复全通过）在并发回归里撞出一个**自证损坏**：干净 home 上
一条 64 个汉字的 SQL，`db query` 之后 `audit verify` 就报
`GENERIC/1 audit chain broken: line 3: hash mismatch`；云主机跑完 100 并发后
`line 1022` 断在同一处（那条记录的 detail 正是被截到 200 字节的中文错误消息）。Windows
同样复现。这不是 0.5.20 引入的（`detail = detail[:200]` 是 v0.4 就有的老逻辑），但 0.5.20
新增的中文错误文案把触发概率拉满：**只要 detail 超过 200 字节且落在多字节字符中间，
链就必然断，而且断了不能自愈**——`audit verify` 从此对整份文件报 `GENERIC`，
"审计不可篡改"这个卖点当场作废。

**根因**（Go 标准库行为，非猜测）：

1. `internal/audit/audit.go` 的 `sanitize` 用 `detail[:200]` 按**字节**切；`detail` 是 UTF-8
   中文，切点落在 3 字节字符中间就产出**非法 UTF-8 前缀**。
2. 写盘走 `mustMarshal`（`encoding/json`）。`encoding/json` 遇到非法 UTF-8 字节时不报错，
   而是走**转义分支**，把坏字节输出成 `\ufffd`（6 个 ASCII 字节）。
3. 校验走 `Verify`：读回文件 → 解码（那里 `\ufffd` 变成**真正的 U+FFFD 字符**）→ 用同一个
   `compactJSON` 重算哈希。此时再序列化 U+FFFD，`encoding/json` 按"合法非 ASCII"原样输出
   `EF BF BD`（3 字节）。
4. 于是**同一份逻辑内容在盘上和参与哈希的字节串不是同一串**——哈希必不匹配。
   （本地实测：坏行 `lenDetail=202`、尾部 `"一�"`；把旧二进制跑出的行重算一次就复现。）

**决定**：

1. **截断按 rune 边界**：`sanitize` 改为 `truncBytes(detail, 200)`，内部用
   `utf8.RuneStart` 回退到最近一个字符起点；末尾再兜一层 `strings.ToValidUTF8(detail, "")`。
   上限仍是 **200 字节**（信封体积是硬约束），变的是"不切开字符"。
2. **补回归**：`TestLongChineseDetailKeepsChainValid`（64 汉字 + 前缀 → 两条 valid 记录 →
   重新打开 → `Verify()` 必过；落盘文件 `utf8.Valid`；每条 detail ≤ 200 字节）与
   `TestTruncBytesRuneBoundary`（6 组边界，含 `{"中",1,0}` 这类字节/字符边界不重合的构造）。
3. **doctor 把"链能否校验"纳入判定**：`doctor` 的 audit 项此前只看"配对是否平衡"，
   于是断链 home 上 `audit verify` 全线报错、`doctor` 却是绿的——自检说好、校验说坏，比
   没有自检更糟。现在在 `checks[audit]` 里调 `st.Verify()`：失败则 `ok:false`、
   `detail` 写明"审计链损坏"及坏行号、`chain{valid:false,records,bad_line}`；成功则
   `chain{valid:true,…}`。
4. **不覆盖更具体的 detail**：若 audit 项已经因为"存储不可写/曾降级"红了，`Verify` 的失败
   不会把 `detail` 改写成语义更泛的"链损坏"——那种 home 的链确实校验不了，但根因是存储
   不可用，说清楚根因优先级更高（`TestAuditDegrade_InvokeSurvivesAndDoctorSeesIt` 钉住）。

**被否决的方案**：

- **把上限改成按字符数（200 runes）**：中英混排的实际字节数浮动，信封体积就不再可控
  （中文 600 字节）。上限的意义是"信封不被一条 detail 撑爆"，所以单位必须是字节；
  要修的是"别切在字符中间"，不是"换个单位"。
- **不截断，让 detail 完整落盘**：detail 里可能有整条 SQL 与整段驱动报错，200 字节之外
  的东西对"事后复核"几乎没有增量信息，却让审计文件随调用量膨胀到不可用。
- **截断时把非法字节替换成 `\ufffd` 再写入**：那只是把"字节不一致"从写盘挪到哈希前，
  下次校验仍然算不出同一串；必须**在截断处就不产生非法 UTF-8**。
- **doctor 保留只看配对、另开一个子检查报链状态**：两条读数分家后，"doctor 全绿但 verify
  全红"依然成立；一个 home 的健康是合取，不该把最容易坏的子项排除在外。

**后果**：宿主 0.5.21（`internal/audit` + `internal/cli/status.go`）。
`docs/03` 的审计段补一条"detail 上限 200 字节、按 rune 边界截断"。

### ADR-122 参数先行：显式空值一律拒、JSON 文本入参的顶层由插件声明、连接延迟到第一次真正用到（0.5.21，2026-12-14）

**背景**：0.5.20 让"required / minItems / 顶层 type"在宿主、在起插件之前判（ADR-119/120），
但复测又挖出三个同类的口子——**同一个"参数写坏了"，读数和后端是否可达仍然有关**：

1. `--params '{}'`（合法 JSON、顶层类型错）仍在**连库之后**才判：活 SQLite 62ms（VM）/
   184ms（Windows），message 没有 `--params` 前缀、没有 `hint`；**打死库直接变
   `CONNECT_FAILED`**——agent 会去查数据库，而真正要改的是一个 flag。
   `contentMediaType` 只校验语法，不校验形状。
2. `--filter ''`（真空串）：**读路径**被当成"没传"，等价于无条件 → 返回全表
   （`--filter ' '` 反而 `BAD_ARGUMENT`）；写路径 `''` 被拒。同一种"给了个空的"两副处置，
   且"少写一个引号"就能读到全库。
3. db-file 的 `Connect` 里直接 `sql.Open` + `PingContext`：DSN 死掉时，**任何**参数错都会
   被 `CONNECT_FAILED` 抢先。mongo 在 ADR-119 已改成"Connect 不 Ping"，db-file 当时漏了。

**决定**：

1. **显式空值不等于"没给"**（宿主 + 插件两处判，同一句文案）：
   - 宿主 `dynamic.go` 的 object 分支：`cmd.Flags().Changed(fl)` 且 trim 后为空 →
     `--<flag>: 不能为空；无条件请显式写 {}`，不下发；
   - db-mongo 的 `docParam` 对**显式** `''`/`'   '` 报同一句（此前返回 `nil`，与"缺省"合流）。
   "缺省 = 不限"仍然成立——差别只在"调用方是否显式写了一个空的"。
2. **JSON 文本入参的顶层形状由插件声明、宿主核对**：schema 新增声明式键
   `x-loom-json-top: "array" | "object"`。`params` 在 schema 里是 `type: string`（承载 JSON
   文本），光看 `type` 判不出"这段文本该是什么形状"；而"该是什么"只有插件知道。
   宿主只做一手事：按声明的名字比对顶层类型，不一致就 `BAD_ARGUMENT/2`（带 `--params`
   前缀、`hint`、`expected.flags` + `expected.instance_flags`、`given`），**在起插件之前**。
   `jsonTopKind` 把"收到的顶层是对象/数组/字符串/数字/布尔/null"写进 message，agent 一眼
   看到差在哪。声明缺席 → 不做形状校验（不猜）。
3. **db-file 的 Connect 只记住 URI，不打开**：`engine` 增 `handle(ctx)`，第一次真正用到才
   `sql.Open` + `Ping`；`Close` 只关已建立的。这样"DSN 打不开"与"参数写错了"不再抢同一个
   出口，而连接失败的读数（`CONNECT_FAILED`）仍然来自真正执行的那一次调用。
4. **`--params` 三类错统一带 `--params` 前缀**（`sdk/types/bind.go` 的
   `--params 必须是 JSON 数组文本，收到 %T` / `--params 不是合法 JSON 数组: …` /
   `--params 在 JSON 数组之后还有多余内容`）。

**被否决的方案**：

- **让宿主自己判断"这个 flag 应该是数组"**：唯一的线索是 `description` 里的中文（"JSON 数组
  文本"），靠读描述判调用形状等于把自然语言当契约。声明一个键、插件自己写下来，才是
  "声明 vs 实现"（I6）的正解。
- **把 `params` 的 schema 改成 `type: array`**：那会让它变成 `StringArray` flag（`--params`
  可重复），CLI 面与"一段 JSON 文本"的既有契约同时崩；`contentMediaType` 也没处落脚。
- **`--params ''` 也拒**：`--params` 是"可选参数列表"，空串与缺省在语义上是同一件事
  （都不绑定），且它排在 SQL 之后按位置对应——没有"空 = 全表"这种放大风险。
  与 `--filter ''` 的区别正在这里：后者空串等于**读全表**。
- **db-file 保持 Connect 建连、只在参数错时特殊处理**：那要在每个能力入口先判参数再
  看连接，等于把"参数先行"重复实现五遍（DRY）；惰性打开是同一目标的最小实现。
- **统一在插件里判顶层形状（宿主不判）**：死 DSN 上 `Connect` 之后就轮到连接错误，
  参数错依旧会被 `CONNECT_FAILED` 抢先——这正是本条要消掉的现象。

**后果**：宿主 0.5.21（`internal/cli/dynamic.go`、`sdk/types/bind.go`）；
db-file 0.1.8（惰性连接 + `params` 声明 `x-loom-json-top`）、db-mongo 0.1.11
（`docParam` 显式空值）、db-postgres 0.1.15 / db-mysql 0.1.13 / db-oracle 0.1.9（同一份
`x-loom-json-top` 声明）。
`docs/03` 补两条：显式空值一律拒（要"无条件"请写 `{}`）、`x-loom-json-top` 的语义。

### ADR-123 "空数组"提示必须跟该参数自己的声明走；元素级错自带 flag 名（0.5.22，2026-12-14）

**背景**：0.5.21 复测发现两处"提示与事实相反 / 提示缺主语"的文案问题，都不是分类错，
而是**宿主替参数说话时说错了话**。

1. `--documents ''` 报「数组元素不能为空；要表达空数组请显式写 []」，可 `documents`
   在 `config_schemas` 里声明了 `minItems: 1`——agent 照这句改成 `--documents '[]'`
   会被**同一个宿主**再拒一次（「至少要 1 个元素（minItems 声明），收到 0 个」）。
   照提示改还是错，等于把人推进死循环；这是最坏的一类提示，比不给提示更贵。
2. `--params '[{"a":1}]'` 报「params[0] 是嵌套对象……」，没有 `--params` 前缀。
   这条错产生在**插件侧**（`sdk/types.BindArgs`，元素级类型判定），宿主的语义是
   "插件说什么就转什么"（I4 原文保真），不会替它加前缀；于是信封里只有一个不带
   主语的 `params[0]`，agent 无法确定该改哪个 flag。

**决策**：

- **空数组/空元素的提示文案按该参数自身的 `minItems` 分岔**（宿主，`emptyArrayMsg`）：
  - `minItems ≥ 1` → `--<flag>: 不能为空，也不接受空数组（minItems N）；至少给 N 个元素`；
  - 未声明 `minItems` → 保留 `--<flag>: 数组元素不能为空；要表达空数组请显式写 []`
    （`pipeline` 的 `[]` 确实合法 = 全表，这条建议是对的）。
  两处触发点（`explicitEmptyValue` 与"展开了但元素是空串"）共用同一函数，不许各写一份。
- **元素级错的 message 自带 `--params ` 前缀**（SDK，`bind.go` 五处）：插件侧不挂 hint
  （`types.PluginError` 没有 `Hint` 字段，加字段＝改传输契约，见下），就靠 message 自述
  主语 + 修法（二进制写 `{"$b64":"…"}`、文档字面量先自行序列化成字符串）。

**被否决的方案**：

- *宿主按能力名统一改写 `documents` 的文案*：又一次"宿主认识具体参数/具体能力"的特例分支，
  与 §1 零号原则（不制造能力天花板）和 §3 分层相违；文案必须由声明推导。
- *给 `types.PluginError` 加 `Hint` 字段让插件也带 hint + `expected`*：插件侧 hint 要能引用
  宿主命令面（flags/instance_flags），那是宿主的职责；插件只有 `params` 一个入参，加 hint
  只会产生第二份命令面事实。插件侧错的修法写在 message 里已经够（agent 读 message 即可）。
- *把元素级类型判定前移到宿主*：那要求宿主理解每个 `--params` 元素的 schema 语义（BSON 特例、
  `$b64` 约定全在插件里），属 §6.1.1 的"插件该拥有的翻译"。顶层形状前移（ADR-122）是因为
  `x-loom-json-top` 是**声明式**的；元素级不是。
- *把 `--documents '[]'` 也放行、交给插件报错*：`minItems` 已由宿主按声明判（ADR-119），
  放行等于同一约束判两次且口径可能分叉。

**后果**：宿主 0.5.22（`internal/cli/dynamic.go` 的 `emptyArrayMsg`）；SDK `bind.go` 五处文案
（插件内嵌 SDK，随二进制再生效）。插件版本不 bump——能力、参数、声明一律未变，变的只是
错误文本的**主语**，且它由 SDK 单点供给，五个驱动共用一份。
`docs/03` 补一条：空值/空数组的提示必须与该参数声明一致（不许给出会被同一宿主再拒的建议）；
插件侧语义错的 message 必须自带 flag 名。

### ADR-124 ADR-071 的"EOF 排空"随 ADR-085 失效：Kill 之前补一段有界排空（0.5.22，2026-12-14）

**背景**：`TestEchoChaos` 在 run `49290299663` 的 macos-latest job 上再次漏判——插件
`Invoke` 期间写了一行非 JSON，宿主却拿到 `ok:true` 的正常信封（`duration_ms:42`）。
不是新 bug，是 **ADR-071 的决策已被 ADR-085 悄悄撤销而没有替代**：ADR-071 说
「`Control.Quit` 之后、`mux.Close()` 之前先等 `c.stdoutDone`（`io.Copy` EOF）」，
那套 `stdoutDone` 属于自研客户端；换成官方 go-plugin 后它连同 `io.Copy` 一起删掉了，
现在的 `StdoutOK` 只在 `Count()>0` 时才等 80ms，而**丢字节的场景恰好是 `Count()==0`**。

字节从插件到校验器跨**两段异步 `io.Copy`**：插件侧 `copyStream(mux流, os.Stdout管道)`
（`rpc_server.go`）与宿主侧 `copyStream(SyncStdout, mux流)`（`rpc_client.go`）。RPC 一返回
就 `Kill`，库立即关 mux，流缓冲区里没被读走的字节随流丢弃；插件进程同时退出，它那侧
管道里没被搬走的字节也一并消失。哪一段先丢取决于调度，于是同一条断言在 Linux/Windows
稳定判红、在 macOS runner 偶发判绿。

**决策**：在 `Kill` **之前**加一段有界排空（`Client.DrainStdout`，宿主 `internal/runtime`）：

- 等到"第一字节"窗口 `stdoutDrainFirst`（10ms）：给两段转发各一次调度机会；
- 出现过字节后，连续 `stdoutDrainIdle`（2ms）无新字节即视为排空；
- 整段不超过 `stdoutDrainMax`（300ms），插件刷屏时不无限等；
- 顺序固定为 `DrainStdout → Kill → StdoutOK`（`internal/cli/session.go` 的 `runInvoke`），
  后两步沿用原有语义，`StdoutOK` 保留 `Count()>0` 时的静默窗口兜 Kill 期间的尾字节。

**被否决的方案**：

- *固定 `sleep(20ms)`*：不判有没有字节一律硬等，正常调用白付；且睡眠盖竞态，换机器还要再调。
- *把判定挪到 Kill 之前、不做排空*：判定时字节仍可能在两段在途，等于换个位置继续赌调度。
- *让插件侧 `os.Stdout` 换成自研管道再由 SDK 同步 flush*：插件侧"管道→yamux 流"那一段仍归
  go-plugin，自研一层只是把异步挪个位置，还引入第二份 stdout 路径（§4 Library-First）。
- *放宽测试断言 / 标记已知缺口*：I1 是硬不变量（Agent-First 的信封纯净），把它降级成
  "通常能判对"就是给 agent 一个会偶发说谎的契约。
- *自研客户端拿回 EOF 信号*：ADR-085 已明确撤销自研传输层，不为一条断言回退依赖方向。

**归属**：两段 `io.Copy` 与 mux 生命周期属 go-plugin；"什么时候可以判定"这个产品语义属宿主。
插件零改动（`LOOM_ECHO_CHAOS` 只是测试钩子）。

**代价**：每次成功调用多付 `stdoutDrainFirst`（10ms，有界常量：无字节就只付这一格）；
污染/崩溃路径上不多付（有字节时 2ms 即返回）。端到端读数（`metrics.duration_ms`，
**未做"去掉排空"的对照跑**，所以下面是加上限后的绝对值，不是实测差）：云主机 echo ×12
均值 40.9ms（min 39 / max 43，抖动 <5ms）；Windows 本机 ×10 均值 332.5ms（min 268 / max 491，
该机逐进程回收整体慢）。10ms 是这次改动的**上界**，落在噪声内。

**回归**：`internal/runtime` 新增 `TestDrainWaitsLateBytes`（晚到 3ms 的污染行必须被记下）
与 `TestDrainBoundedWhenNoBytes`（无字节时只付第一字节窗口、不许等到 max）；
CI 三个平台的 build/test job 加 `go test ./internal/cli -run TestEchoChaos -count=10`
（这条竞态的高重复取样），macos-latest 必须连绿。


### ADR-125 一份 spec 长出一棵命令树：能力声明下沉到实例，协议语义仍留在驱动（0.5.24，2026-12-17）

**背景**：外部评审给了两条批评与一个愿景，需要逐条判、而不是照抄：

1. 「loom 的定位是协议层，却把宿主↔插件的进程间通讯做成了 RPC（gRPC），应该用 stdin/stdout」；
2. 「应该以 HTTP 为核心，凭一份 OpenAPI/Swagger 文档就能生成 CLI 命令接入别的系统」；
3. 「其他协议不要每套都手写代码，找一种更优雅的、声明式的扩展方式」。

**先纠正一个事实**：loom 从来没有 gRPC。`internal/runtime` 的 `AllowedProtocols` 只开 `netrpc`
（gob over yamux，官方 go-plugin 的默认协议）；`go.mod` 里出现的 `google.golang.org/grpc` /
`protobuf` / `yamux` 是 go-plugin 自己 `require` 进来的**间接依赖**，loom 一行都没调用。
所以批评 1 有一半是想象出来的对象——但它的另一半（"是不是该换成管道上的纯文本问答"）是真问题，
见下面第 3 节。

**决策 1：能力是数据，spec 派生的声明落在 instance 上（不是插件二进制，也不是宿主）。**

数据流（一条命令的真实路径，宿主全程不知道 OpenAPI 是什么）：

```
  petstore.yaml ──(插件 `spec` 子命令)──▶ 能力声明（input/output schema + write）
                                             │  用户/脚本贴进 config.yaml 或独立声明文件
                                             ▼
   config.yaml: instances.pets.capabilities{http.list_pets: {...}}   ← 宿主读它，原样聚合进命令树
                                             │
                                             ▼
   loom http list-pets --pi-d… ──▶ 宿主（只认"能力名 + 声明"）──▶ 插件 Connect：读 spec、核对摘要
                                                                    Invoke：参数 → 一次真实请求
```

- **新增配置键**（`internal/config`）：`instance.capabilities`（内联）与 `instance.capabilities_file`
  （外部文件，路径**相对 config 所在目录**解析）**二选一**；同时给 → 解析期报错（谁是事实源不能靠猜）；
  文件读不到 / 解析不了 → 解析期报错（声明面 fail-closed，不做"没有就当空"的降级）。
  `CapabilityDecl` 只有三个字段 `input` / `output` / `write`，**不含任何协议语义**。
- **为什么不能落在宿主**：宿主一旦解析 OpenAPI，就等于"宿主认识具体协议族"，直接违反 §3
  与 §1.1（下一步必然是 `if hasOpenAPIPaths` 这类方言分支）。宿主读到的只能是"I/O schema + 写标记"
  这种与协议无关的形状。
- **为什么不"每份 API 生成一个插件二进制"**：那是代码生成，把"能力"从数据变回代码（ADR-041 元驱动
  的反面）；接入一个业务系统的成本会从"写一行配置"变成"发一个插件版本"。
- **为什么不做"实例感知 manifest"**（插件 `validate` 接收实例配置，manifest 因实例而异）：manifest
  会变成 `(binary, config)` 的函数，缓存键（`路径+size+mtime`）失效、8 处调用点连带改，且失败形态是
  "能力静默消失"（`unknown command`）——比"声明在、实现没跟上"（`SERVICE_NOT_AVAILABLE`）坏得多。
- **运行期一致性**：声明是生成物，spec 是事实源。`instance.config.spec` + `spec_sha256` 由插件在
  `Connect` 期核对，不符即 `CONNECT_FAILED`，message 直接给出重新生成的命令
  （`loom-plugin-http-raw spec --file <spec>`）。这是**唯一**要 agent 照做一次的失败形态。
- **命名**：能力名是**声明键**，统一 `[a-z0-9_-]` 全小写（与 `registry.validCapability` 同一字符集；
  两处各写一份是依赖方向使然，边界由 `TestCapabilityDeclLeafCharset` 盯）；命令名是人按的，由同一条
  替换规则 `_ → -` 得到（`http.list_pets` → `loom http list-pets`）。没有 `operationId` 时按
  `method + path` 派生（`GET /pets/{petId}` → `get_pets_by_pet_id`）；归一后撞名 → 生成期报错。
- **入参投影**：spec 的具名参数 → flag（`--limit` / `--pet-id` / `--x-trace`），对象参数走 JSON 文本，
  **requestBody 不展开属性**：body 是 `--body` 原文（插件不重编码、不补默认值）。spec 声明
  `required` 的参数由宿主在起插件之前判一次（`BAD_ARGUMENT`，0ms）。
- **出参**：复用 `http.get`/`http.send` 的 `httpOutputSchema`。响应体原文透传（ADR-088），spec 的
  `responses` schema **不**用来"结构化"结果——两份事实会让 agent 挑一个信。
- **写分类**：`GET/HEAD/OPTIONS` 读、其余写，只喂审计，不是授权（§1.1：能不能写由目标系统决定）。
- **`$ref`**：只展开本地 JSON Pointer（深度上限 16）。外链**参数**引用直接报错（静默跳过等于声明里
  凭空少一个 flag）；外链 **schema** 引用保留为"自由对象"（我们不假装知道它长什么样）。
- 插件侧只加了一个子命令与三个文件：`plugins/http/spec` 子命令 ← `spec` 子命令（JSON 全量 / `--yaml`
  只出 `capabilities:` 段），`openapi.go`（读 → 索引）/ `openapi_declare.go`（索引 → 声明）/
  `openapi_invoke.go`（参数 → 请求）。插件版本 0.3.3 → 0.4.0，宿主 0.5.22 → 0.5.24。

**决策 2：哪些协议能被"声明化"，边界在哪（回应批评 3）。**

能声明的是**能力面**（命令、入参/出参 schema、写分类、可达边界）；不能声明的是**wire 语义**
（§4 Library-First：协议实现必须来自成熟库）。所以"不每套手写代码"的正确形态不是"用一份 spec
描述所有协议"，而是：**凡存在一份外部契约文档的协议族，都能用同一条流水线（文档 → 声明）派生命令面；
wire 仍由驱动库执行。**

| 协议族 | 已有的"契约文档" | 派生成本 | 现状 |
|---|---|---|---|
| HTTP/REST | OpenAPI 3.x / Swagger 2.0 | 已落（`plugins/http` 的 spec 子命令） | ✅ 本轮 |
| SQL | `information_schema`（表/列/类型） | 已落（`db.schema` 能力） | ✅ 已有 |
| MongoDB | 无 schema（文档库），能力是通道 | 不需要派生 | ✅ 直传 |
| Redis / Kafka / MQTT | 无"(命令 × 参数)"契约文档 | 不需要派生：能力就是"通道" | ✅ 直传 |
| gRPC | `.proto` / server reflection | 需要新插件 + 一个 proto 读取器；**声明形状与 HTTP 完全一致** | ⏳ 候选（写 ADR 前置） |
| SFTP/FTP | 无契约文档 | 不需要派生 | ✅ 已有 |

判据（新增协议族时先答这一句）：**这个系统有没有一份"外部可读的契约文档"？** 有 → 派生能力面，
驱动只做 wire；没有 → 能力就是通道，直传即可。两条路都不需要改宿主。

**决策 3：传输层要不要从 netrpc 换成管道上的纯文本问答（回应批评 1 的另一半）。**

事实：一次调用付约 4 次往返（handshake → Dispense → `SdkVersion` → `Connect` → `Invoke` → `Close`），
多路复用永远用不上；而 go-plugin 的 RPC 本来就跑在 stdin/stdout 上（yamux 套管道）。

判断：**方向成立，但本轮不做，且必须先写 ADR。** 理由三条：
① §4 明令"有成熟库时手写协议"——换掉 go-plugin 等于自研握手与流序，前提是"go-plugin 的语义在这里
不成立"，而当前它成立（只是多付几次往返）；
② 换协议要同时做三处保真补偿才不降级：SDK 版本必须进信封字段、插件必须按 `timeout_ms` 自建 ctx
（否则驱动原文会被我方的 deadline 盖掉）、宿主必须在自超时之上留 ~2s 的 kill 宽限；
③ 收益是"删掉一整类竞态"（ADR-124 的排空机制与 macOS `TestEchoChaos` 那条），属于架构整洁，
不属于当前的可测瓶颈。
退出条件：**（a）单次调用的传输开销成为可测瓶颈，或（b）出现"插件零依赖 go-plugin"的分发形态。**
触发任一条再写 ADR。

**被否决的方案**：
- *宿主解析 OpenAPI*：违反 §3/§1.1，宿主腐化的第一步。
- *每份 API 生成一个插件二进制*：代码生成，能力从数据变回代码（ADR-041 反面）。
- *实例感知 manifest（`validate` 带实例上下文）*：manifest 变成 `(binary, config)` 的函数，缓存键与
  8 处调用点连带改，失败变"静默消失"。
- *`capabilities` 与 `capabilities_file` 同时生效（合并）*：同一事实两个来源，报错更诚实。
- *插件侧新增 `CONFIG_INVALID` 错误码*：不自扩错误码词汇表（`types` 是唯一来源），用 `GENERIC` +
  精确 message + 给出照做的命令。
- *把 requestBody 属性展开成 flag*：等于替用户决定"这个字段该是个 flag"，且与 `--body` 原文透传冲突。
- *把 spec 的 response schema 解析成"类型化结果"*：ADR-088 原文透传，不接受第二份事实。
- *远程 `$ref` 解析*：会把"读一份 spec"变成"一次网络抓取"，命令树构建路径上不许有网络。
- *能力名允许大小写混写*：`listPets` 与 `list_pets` 会变成两个命令，声明面必须只有一个写法。
- *另一条被明确记下但不改的历史遗留*：宿主级 go-plugin 客户端在进程收尾期偶发往 **stderr** 打一行
  `yamux: Failed to write header`（60 次调用中 1 次）。根因是 go-plugin 用 `yamux.Client(conn, nil)`
  ——配置为 nil 时 yamux 自己 `log.New(os.Stderr, …)`，日志器在**宿主进程**里、绕过了插件侧的噪音过滤。
  要修就得在宿主进程里换掉 `os.Stderr`（会连带吞掉别的真实 stderr），代价大于收益，记为已知缺口（09 §8.91）。

**影响面**：`internal/config`（三个键 + 声明校验 + 声明文件加载）、`internal/cli`（声明进命令树、
`bind` 承认两类声明、命令名 kebab）、`plugins/http`（spec 子命令 + 三个新文件 + `Connect` 读 spec）。
宿主不认识 HTTP/OpenAPI 的任何词汇；SDK 零改动；其余 11 个插件零改动。

**回归**：`internal/config` 8 条（内联/文件/缺文件/二选一/前缀/字符集/非 object/未实现不算错）、
`internal/cli` 3 条（声明进命令树、manifest 与声明不重复记实例、`bind` 放行）、
`plugins/http` 11 条（夹具四 operation、声明形状、撞名、外链参数引用、空 paths、派生名、
请求还原四类冲突、查表、schema 裁剪、Swagger 2 body、spec 子命令退出码）；
端到端 `scripts/acceptance-http-openapi.sh` 23 条断言（ADR-126 扩到 32 条）（真起 HTTP 对端，逐项核对 method/path/header/
cookie/body），已进 CI。

---

### ADR-126 0.5.24 复核：声明面五处"看起来对、实际错"的边界（0.5.25，2026-12-18）

**背景**：ADR-125 落地后按"用敌对 spec 打自己"的方式复核了一遍（`operationId` 取内建名、同名参数
跨位置、参数名撞通用修饰、Swagger 2.0 的 `basePath`、path item 的 `$ref`、路径参数带空格/百分号/
斜杠）。五处都**不是解析失败**，而是解析成功但结果与调用方想的不一样——这类错误最贵：命令能跑、
响应 200，唯独打到了另一个资源、或少了那一个参数。

**决定性事实（实测，非推理）**：

1. 路径参数 `a b` 发出的 request-target 是 `/pets/a%2520b`。原因链：插件先 `url.PathEscape`
   一次，传输层把它写进 `url.URL.Path`（**已解码**形态）再由 `net/url` 编码一次。服务端解码得到
   字面量 `a%20b`——一条完全合法、指向另一个资源的请求。`100%` → `%2525`、`a/b` → `%252F`（同上）。
2. `operationId: get` 的 spec 生成 `http.get` 声明，宿主把它当作 http 插件 `http.get` 的**另一个
   变体**合并。于是 `--path` 被划给"兄弟插件"，`loom http get --path /x` 报
   `--path 未由插件 http:raw 声明（该参数属于同一能力的兄弟插件）`——**内建能力当场失效**，
   而报错读起来像调用方拼错了 flag。
3. spec 里 query 的 `id` 与 header 的 `id` 归一后都是 flag `id`：声明里后者静默覆盖前者，
   命令面上少一个参数，agent 会得出"这个 API 不需要它"。参数名撞 `query` / `headers` /
   `body` / `content_type` / `max_bytes` 时同样被通用修饰静默盖掉。
4. Swagger 2.0 的 `basePath` 没有拼进路径：整份 spec 的请求少一层前缀，落到 404 上，
   而 404 在 loom 里是**数据**（ADR-059）——于是它不是错误，是一份看起来正常的空响应。
5. path item 本身可以是 `$ref`：不跟进去，整条路径**静默消失**，声明的条数与 spec 的 operation
   数不一致，而没人对账。

**决策 1 —— 路径参数不预先转义，结构字符 fail-closed（插件）**

值原样代入，编码只发生在 `net/url` 一处。代价是 `/` `?` `#` 与 CR/LF/NUL 必须拒绝：它们改变的是
URL 的**结构**而不是值的内容，转义它们等于让调用方以为发出去的是 A、实际落到 B。
错误码 `BAD_ARGUMENT`，message 点名 flag 与那个字符。

被否：把 `/` 编码成 `%2F` 保留（Go 的 `URL.Path` 表达不了"段内斜杠"，要引入 `RawPath` 双写——
为一个少见入参把传输层改成两套路径表示，收益与风险不成比例）；自动把值塞进 `RawPath`。

**决策 2 —— 声明不得顶替插件自身的能力（插件生成期拒 + 宿主解析期拒）**

- 插件侧：`spec` 生成声明时，`http.get` / `http.send` 这两个内建名字直接报错，message 要求换
  `operationId`。它们是审计分类（read/write）的锚点（ADR-043/059），顶替等于让分类与真实方法脱钩。
- 宿主侧：实例声明里出现"同一插件 manifest 已声明的能力名" → `CONFIG_INVALID`，命令树照建但
  **能力命令一律不执行**（`root` 的 `PreRun` 守卫，靠 `loom.kind` annotation 只作用于能力子树；
  `version` / `audit` / `plugin` 这些元命令不受影响——配置坏了排障工具反而更该能用）。
- 为什么必须硬失败而不是 warning：合并后的命令是"两种 flag 表取并集、归属按变体切分"，
  它不只是少了能力，而是**多出一个会误报参数错的假象**。半棵命令树的结果不可信。

被否：宿主给冲突的声明自动改名（`--header-id`）；把冲突降级成 `warnings` 继续跑；
"只保留 manifest 的、丢掉声明的"（都是静默取舍，只是换个地方静默）。

**决策 3 —— 声明不得静默丢参（插件生成期拒）**

同一 operation 内两个参数归一后同名 → 报错并说明是哪个位置撞了哪个位置；参数名与通用修饰
（`query`/`headers`/`body`/`content_type`/`max_bytes`）同名 → 报错。理由与决策 2 同一条：
少一个 flag 在 agent 眼里等价于"这个 API 不需要它"，那是把缺陷伪装成事实。

**决策 4 —— Swagger 2.0 的 `basePath` 拼进路径；path item 的 `$ref` 展开**

`basePath` 是路径的一部分（OAS3 用 `servers`，那是 `base_url` 的事，归实例配置，插件不碰）。
path item 的 `$ref` 与参数 `$ref` 一样按本地指针展开，外链仍 fail-closed。

**决策 5 —— 声明里的 `spec` 路径写绝对路径；"能力不在索引里"要说清楚**

声明产物里的 `spec_file` / `instance_config.spec` 是绝对路径：它们会被原样抄进
`instance.config.spec`，而那个路径按进程 cwd 解析——相对路径意味着"换个目录敲命令就找不到 spec"。
另外，实例声明了能力但 `config.spec` 缺失时，原来的 `http.x not implemented` 换成两句可执行的诊断
（缺 `config.spec` / 索引里没有该 operation，提示重跑 `spec` 并同步摘要）。

**影响面**：插件 `spec` 输出形状不变（仍 `spec_file`/`spec_sha256`/`capabilities`/`instance_config`），
只是值从相对变绝对、并新增两类生成期错误；宿主新增 `catalog.err` 与能力命令的 `PreRun` 守卫，
元命令行为不变；`bind` 不变。**唯一行为变化向"更早报错"方向移动**，没有新增静默路径。

**回归**：`plugins/http` 新增 8 条（不双重编码、结构字符拒绝、顶替内建名、同名参数、
通用修饰名、basePath、path item `$ref`、spec 绝对路径），`internal/cli` 新增 2 条
（声明与 manifest 撞名、命令名归一撞车）；端到端脚本从 23 条扩到 **32 条**，新增
`4.8/4.9`（线上 request-target 只编码一次）、`5.5/5.6/5.7`（结构字符与 cookie 注入拒绝）、
`5b.1/5b.2/5b.3`（生成期错误与 Swagger2 basePath 真实请求）。

### ADR-127 宿主 stderr 过滤：一条只做转发的管道（0.6.0，2026-12-18）

**结论**：宿主在 `cmd/loom/main.go` 第一行装一层 stderr 过滤——`os.Pipe()` 后把包级变量
`os.Stderr` 设为**管道写端**，goroutine 按行读另一端，命中 `hostNoise` allowlist 的行丢弃，
其余原样按序写给保存下来的真 stderr。退出前 `FlushHostStderr()` 用唯一标记握手，确保管道里
未读的字节不被进程退出吞掉。

**依据**：ADR-125 记下的缺口是 go-plugin 用 `yamux.Client(conn, nil)`，yamux 自己
`log.New(os.Stderr, …)`，日志落在**宿主进程**，收尾期偶发 `yamux: Failed to write header`
（实测 60 次 1 次）。ADR-125 当时判断"要换掉 os.Stderr、代价大于收益"——这个判断的前提错了：
不必丢整条流，只需要一条**只做转发**的管道，过滤是"按行丢噪音"，不是"关掉诊断"。

**三条实测踩出来的约束（写进注释，不要重新发明）**：

1. `os.Stderr` 是 `*os.File` 类型的包级变量，不能赋值 wrapper（编译不过）；yamux 在建会话那一刻
   读它并永久持有 → 只能把变量指向管道写端。
2. 因为变成异步转发，进程退出会丢管道里未读字节 → **不在 `init` 装**，由 `main` 显式装、显式 Flush
   （`init` 阶段无并发，但库用法/`go test` 没人 Flush，最后一行诊断会被吞）。
3. 标记握手有三个坑：① 标记先塞进回报 channel 再写 → `select` 立刻命中自己，Flush 空转（185 µs
   返回、stderr 一个字没有）；② 标记被 allowlist 吞掉 → 永远等满 2 s；③ 前一写者没换行时标记落在
   **同一行**，按"行首"匹配会漏到真 stderr → 改为"标记出现在行内任意位置"，左侧保留、标记及右侧丢弃。

**被否**：把 yamux 的 logger 换掉（要 fork/打补丁 go-plugin）；`os.Stderr = nil` 或关掉（连真诊断一起丢）；
只用 `godotenv` 式的"启动时重定向到文件"（丢实时性，且 agent 读不到 stderr）。

**影响面**：只在宿主进程内生效；插件子进程的 stderr 不受影响（仍按 §3 的握手/诊断通道）。
不覆盖直接 `write(2)` 的写者与 SIGKILL（如实列进 09 §8.92 缺口清单）。

**回归**：`internal/runtime` 新增 5 条单测（跨块切分、部分行 flush、超大无换行、行内标记、已装上），
`go test ./internal/runtime -race` 绿；实测 80 次真实 CLI 调用抓 stderr，yamux 行数 **0**，
`B: keep me` / `C: 末行中文摘要` 原样到达，Flush 耗时 235 µs；`loom --help` 仍能经 stderr 输出。

### ADR-128 第二个协议、零行宿主改动：gRPC 声明式驱动（0.6.0，2026-12-18）

**结论**：新增插件 `plugins/grpc`（kind `grpc`，driver `raw`，0.1.0），把 gRPC 服务**反射**出的
`FileDescriptorSet` 投影成与 `http` 插件**逐字同形**的能力声明（`spec_file` / `spec_sha256` /
`capabilities` / `instance_config`，另加 `skipped`）。宿主不认识 gRPC，也没有为此改一行宿主代码——
"能力=数据"这句话在第二个协议上得到兑现。

**事实源**：描述符集，不是 `.proto` 文本。两条入口：`spec --target host:port`（服务反射，v1 优先、
`codes.Unimplemented` 才降级 v1alpha）、`spec --file x.pb`（protoc 产物）。**被否：解析 `.proto` 文本**
——那等于重实现半个 protoc（import、option、map entry、reserved、语法版本），而反射与 protoc 都能
直接给出官方二进制形态；同一份描述符集两条入口生成的声明**逐字相同**（摘要即幂等判据，CI 断言）。

**能力命名**：`grpc.<pkg>_<svc>_<method>` 全小写、非字母数字归一成 `_`
（`echo.v1.Echo.Say` → `grpc.echo_v1_echo_say`）。归一后两处撞车 → 声明期 `BAD_ARGUMENT`
（与 ADR-126 决策 3 同一条：不许静默丢能力）。流式方法（含双向）**不进**能力面，但进 `skipped`：
"看见并记下"不是"静默消失"。反射自带的基础设施服务（`grpc.reflection.v1*`）用 `skipService()` 过滤，
否则声明里会冒出"反射反射"的能力；health checking **不**过滤（它是对端真实能力）。

**入参**：顶层**标量**字段展开成 flag（string / 整型 / 浮点 / bool / bytes(base64) / enum）；
message / repeated / map 一律走 `--request`（整条 protojson）。另有两个通用旋钮 `--request`、
`--metadata`；字段 flag 撞这两个名字在声明期就拒。`--request` 与字段 flag **互斥**，不静默合并
（"我改了哪个字段"不该变成需要猜的事）；同一个 oneof 给两个成员也报错。

边界（如实记录，进 09 §8.93）：宿主对 bool flag **总是**下发（不判 `Changed`："没写 `--x`"与
"`--x=false`"在语义上就是同一件事），所以插件把 `false` 一律按"没给"处理——否则每个带 bool 字段的
方法都会和 `--request` 假冲突（真踩过）；空字符串同理。显式"给了 false / 空串"在 flag 层不可区分。

**gRPC 状态码是数据**（ADR-004/059 的同一条精神）：只有传输层失败才是 error ——
`Unavailable`→`CONNECT_FAILED`、`DeadlineExceeded`→`TIMEOUT`、`Canceled`→`CANCELLED`（ctx 优先归因）；
其余（`NotFound` / `InvalidArgument` / `PermissionDenied` …）→ `ok=true` + `result.status_code` /
`status_message`，exit 0。gRPC 没有读写动词，审计分类**保守取 write**，注释写明"要精确分类在实例
声明里手写 `write: false` 覆盖"。内建的 `grpc.call`（`--method` + `--request`）保留在 manifest 里，
声明期拒同名顶替（ADR-126 决策 2 的同一道闸）。

**描述符漂移**：调用前校验 `config.spec` 的 sha256 与声明里的 `spec_sha256`，不符即
`CONNECT_FAILED` 并给出照做的修法（重跑 `spec` 同步摘要）。理由与 http 插件同：一份旧描述符
配新声明，发出的是**另一种消息**，而它可能被对端当成正常请求接受。

**影响面**：宿主零改动（只有一个新增插件模块进 `go.work`、一个 CI job、一份验收脚本；
宿主版本 0.5.25→**0.6.0** 表明能力面扩展）；`check-plugin-versions.sh` 从 12 个模块变 13 个。
**回归**：`plugins/grpc` 11 条单测（命名归一、kebab、声明形状含 skipped、反射落盘回读、标量 flag、
`--request`、互斥、非 OK 即数据、Unavailable 即错误、摘要不符、归一撞车）+ 端到端
`scripts/acceptance-grpc-declarative.sh` **26 条断言**（真起仓库内 testserver，反射与 `--file`
逐字相同、命令树、标量与 `--request`/`--metadata` 真调、状态码即数据、服务停掉才 `CONNECT_FAILED`）。

### ADR-129 类型边界的保真：flag 层不许静默改值（0.6.0，`grpc:raw` 0.1.1，2026-12-18）

**结论**：`grpc:raw` 在把 flag 写进消息前做**范围检查**，越界一律 `BAD_ARGUMENT`：int32/sint32/
sfixed32 必须在 `-2^31..2^31-1`、uint32/fixed32 在 `0..2^32-1`、uint64/fixed64 不得为负
（> 2^63-1 的中间值 flag 表达不了，message 直接指向 `--request`）、float32 的绝对值不得超过
`MaxFloat32`。`asInt` 对 `float64` 也加了"必须是整数且在 int64 范围内"的把关。

**依据**：这一轮按 ADR-126 的口径对 gRPC 做了一次"敌对输入"复核，四处都是**解析成功、值已经变了**：

| 输入 | 修前 | 后果 |
|---|---|---|
| `--small 5000000000`（int32 字段） | 静默环绕成 `705032704` | 请求发出去了、对端正常回话，调用方以为"填对了却查不到" |
| `--big -1`（uint64 字段） | 静默变成 `18446744073709551615` | 同上，且值大到一眼看不出是负数绕出来的 |
| `--small-ratio 1e300`（float32） | 静默变成 `+Inf` | 对端只看到"无穷大"，错误归因落在服务端 |
| `--request '{"big":9223372036854775807}'` 经 float64 中转 | 四舍五入进位成 `2^63` → int64 溢出成 `MinInt64` | 给了个最大正整数，对端收到负的最小值 |

这类缺陷与 ADR-126 的五处同型：**命令能跑、响应正常，只有值不对**。靠"打通了"的验收永远抓不到，
只能靠"发出去的到底是什么"来断言（09 §8.95 的回显落点）。

**被否**：把越界值按 Go 的截断语义发出去、让对端去校验——proto3 的标量没有"范围错误"这个概念，
越界在编码层就已经被截断/环绕，对端拿到的是一个**合法的另一个值**，它没有能力发现。也不能靠
"给 flag 加 pattern"：范围是类型属性，写在声明里等于让每个方法的声明都重复一遍 proto 的类型系统。

**影响面**：只影响 `grpc:raw` 的具名 flag 路径（`--request` 走 protojson，本来就精确）；错误在
**碰网络之前**返回（`BAD_ARGUMENT`/exit 2），不会发出半条消息。声明形状不变（越界仍是同一批 flag），
所以宿主零改动、命令面零变化。

**回归**：`plugins/grpc` 新增 2 条单测（4 个越界用例 + 枚举名/bytes 正向路径与两个非法值），
端到端断言从 26 条扩到 **32 条**（新增 4.6 枚举/bytes/边界值真发、5.5–5.9 四类越界与非法值）。

### ADR-130 声明面收进 SDK：`sdk/declare` 一处定义、两个协议共用（0.6.0，2026-12-18）

**结论**：新增 `sdk/declare` 包，作为"能力声明"的**唯一形状与唯一字节形态**——`Declaration` /
`Capability` / `Skipped` 三个类型，加上 `YAML()`（`capabilities:` 段的稳定字节）、`JSON()`、
`SHA256File()`、`Abs()`、`Name()`（能力名归一）、`Kebab()`（flag 名归一）。`plugins/http` 与
`plugins/grpc` 都改成它的别名 + 调用，各自只剩"协议怎么投影成能力"这一层协议知识。

**依据**：ADR-125 定了声明形状，ADR-128 让第二个协议复用同一形状，但**代码是抄的**——两个插件各有一份
`declaration`/`capabilityDecl` 结构、各自的 YAML 生成、各自的摘要与路径处理。抄的代价已经显形：

| 事项 | http（前） | grpc（前） | 后果 |
|---|---|---|---|
| `--yaml` 字节形态 | `yaml.v3` 编码，块状多行 | 手写，`input:` 后跟内联 JSON | 两份"同形"的文件 diff 全不一样；"同形"这句话无法被验证 |
| 能力名归一 | 各自实现 | 各自实现 | 归一规则漂移即命名漂移（能力名是配置与日志里的标识符） |
| 摘要/绝对路径 | 各自实现 | 各自实现 | 一处漏了 `Abs` 就回到"换个目录敲命令找不到 spec"（ADR-126 决策 5） |

**边界（为什么只搬机械部分）**：`declare` **不认识** OpenAPI，也**不认识** gRPC——它只处理
"已经是数据的声明"。协议知识（operation/`$ref`/`basePath`、描述符集/反射/方法）留在各自插件里。
把协议塞进 SDK 等于让 SDK 认识所有协议，正撞 §1.1 零号原则与 §3 分层。

**被否**：

- 让宿主提供"声明构造 API"——宿主不认识协议，构造声明的输入（spec）它读不懂。
- 每个协议生成一份独立的"声明生成器"二进制——多一个交付物、多一条版本线，收益为零。
- 用 `yaml.v3` 统一（让 grpc 也引入 yaml 依赖）——包里多一个第三方依赖，而这段形状是固定的，
  手写渲染的字节更可控（确定性由 `TestYAMLDeterministic` 钉住）。

**影响面**：`http:raw` 0.4.1→**0.4.2**、`grpc:raw` 0.1.2→**0.1.3**（`--yaml` 输出从块状/内联两种
形态统一成一种；JSON 全量声明字节不变，字段顺序与 `omitempty` 语义都不变）；`sdk` 是**纯新增包**，
不改 `types.SDKVersion`（对外可用性随下一次 `sdk/vX.Y.Z` tag，本仓库各插件用 `replace ../sdk` 走本地）；
宿主零改动。`plugins/http` 的 `yaml.v3` 用法仍保留在 spec 解析侧（它要读 YAML spec），只是不再用于产物。

**回归**：`sdk/declare` 5 组单测（YAML 确定性且按字典序、JSON 形状与 `skipped` 省略、`SHA256File`
对已知值 + 缺失文件报错、`Abs` 空路径/相对/绝对、`Name`/`Kebab`）；两个插件的既有单测全绿未改断言
（形状未变）；两份端到端脚本全绿（http 32 条 / grpc 33 条）。

### ADR-131 实例配置层的拼写错误必须报错（0.6.0，`http:raw` 0.4.3 / `grpc:raw` 0.1.4，2026-12-18）

**结论**：两个协议插件都显式列出自己认的 `config:` 键（`instanceKeys`），出现不认识的键时报
`BAD_ARGUMENT`，message 同时给出**拼错的键**与**认识的键**全表。

**依据**：宿主只校验 instance 顶层的键（`id` / `plugin` / `config` / …），`config:` 那一层原样交给插件。
插件此前**不检查**：`spec_sha_256`、`max_recv_byte` 这类拼写错误被静默忽略。后果不是"少一个配置项"，
而是**功能被关掉了而用户以为开着**——`spec_sha256` 拼错的直接效果是"描述符/spec 漂移检测没开"，
于是旧描述符配新声明照常发请求（ADR-126/128 专门为这件事做了 fail-closed）。同一件事在 flag 层
早已定过口径：ADR-118 写明"拼错的键不会被静默忽略"，配置层不该比 flag 层更宽松。

**被否**：在宿主侧统一校验 `config:` 键——宿主不认识协议，键表只有插件知道；由 manifest 声明
"允许键"再让宿主校验——那是把插件的配置语义搬进宿主（§1.1 零号原则），且多一份要同步的真相。

**影响面**：行为只向"更早报错"移动。两个插件的键表都是从各自代码里 `p["…"]` 的实际读取点枚举出来的，
单测各加一条（拼错的键报错 + 正确拼写不报错），三份端到端脚本（http 14 条、http-openapi 32 条、
grpc 33 条）全绿；`docs/12-connectors.md` 里的示例配置未使用表外键。

**已知缺口**：键表是**手工枚举**的，新增配置项时必须同时加进 `instanceKeys` 与 `docs/12` 的示例——
这条靠 review 与端到端脚本保证，没有自动对账（代码里不存在"读到的键"这回事，无法反射出来）。

### ADR-132 服务端流能力化：有界采集，已收到的数据不丢

- **背景**：ADR-128 把"流式方法（含双向）"整包推给 `skipped`，理由是一元模型。实测下来这条把事情做少了：
  服务端流（`stream Resp`）在真实 gRPC 里极常见（watch/list/订阅快照），而它对 Agent 的语义与"一次取一页"
  是同一个东西——**只要给它一个上限**。真正无解的是客户端流/双向流（"一次调用一个进程"里没有"分多次发"的位置）。
- **决策**：
  1. **服务端流进能力面**，入参多一个 `max_messages`（默认 100，`>=1`）。收满即 `CloseSend` 并返回
     `truncated:true`；收到 `io.EOF` 即 `complete:true`。进程一定退出（不挂死 Agent）。
  2. **客户端流/双向流仍进 `skipped`**，理由文案改成可执行的事实："一次调用一个进程，没法分多次发送"。
  3. **已收到的数据不丢**：流中途失败时，`messages` 照返、`complete:false`，错误码进
     `result.error_status_code` / `error_message`（`ok:true`、exit 0）。只有**一条都没收到**时才按传输层
     错误（`transportFailure`）升级成 `error`——这与 I4 一致：到过线上的数据是事实，把事实换成异常是丢证。
- **依据**：§2.1 不静默重试/降级；I4 保真（这里保的是"收到的消息"）；ADR-009 一次调用一个进程；
  ADR-075 的 `mq.consume --max-messages` 已是同一形状（"有界批量返回，不做长驻流"），本 ADR 只是把它
  推广到 gRPC 服务端流，形状对齐而非发明。
- **被否**：(a) 提供"真流式"（长连接持续输出）——等于换产品形态为常驻 daemon，ADR-009/010 早已否；
  (b) 流式方法一律 `skipped`——把真实可用的能力判死，且 `max_messages` 这个上限在别的连接器里已证明可行；
  (c) 半途失败时把整个调用当 `error` 返回——把已到手的 N 条消息扔掉。
- **影响面**：`plugins/grpc` 0.1.4 → **0.2.0**（新能力形态，非破坏：一元调用与已有能力命令不变）；
  `spec.go`（声明）、`descriptor.go`（能力索引）、`transport.go`（`callStream`）、`testserver`（`Watch` 真发 N 条）。
  宿主**零改动**——这正是 ADR-128 之后"能力=数据"的兑现。
- **回归**：单测 `TestDeclarationShape`（watch 进 capabilities、带 `max_messages`、一元无该旋钮、`skipped` 空）；
  `scripts/acceptance-grpc-declarative.sh` 33 → **37** 条断言（自然结束 / 收满关流 / 原文透传 / `max_messages 0`）。

### ADR-133 第三方 spec 的参数撞名：加 `p_` 前缀，不拒整份文档（`http:raw` 0.5.0）

- **背景**：ADR-126 规定 spec 参数与通用请求修饰（`--query` / `--headers` / `--body` /
  `--content-type` / `--max-bytes`）撞名时**拒绝整份 spec**——理由是"静默丢参比报错更坏"。
  对自家 spec 成立；对**厂商官方文档**不成立：Jira Cloud 官方 OpenAPI（631 个 operation）
  里就有参数名叫 `query`，一行报错让 2500 KB 的官方文档一个命令都长不出来。
- **决策**：撞名时给**参数**加位置前缀 `p_`（`query` → `p_query`），线上名（`Wire`）保持原样，
  schema 的 `description` 写明"原参数名 query（与通用请求修饰 --query 撞名，按位置加 p_ 前缀；线上仍发 query）"。
  通用旋钮保留原样（`--query` 仍是"附加查询参数"）。
- **依据**：§1.1 零号原则（能力是数据，不替厂商改文档）；I10 声明式边界（改名必须**显式**、
  出现在声明里、可被 agent 读到，不能静默）；ADR-126 的原意是"不许静默丢参"，
  改名+写明原名满足这条，而"拒整份文档"把可用性也一起丢了。
- **被否**：(a) 维持拒绝——官方 spec 直接不可用；(b) 让通用旋钮退让/按能力改名——
  同一个旋钮在不同能力上叫不同名字，agent 无法建立稳定心智；(c) 静默丢参——ADR-126 已否。
- **影响面**：`plugins/http` 0.4.3 → **0.5.0**；`openapi.go` 的参数归一化处加一行前缀逻辑；
  未撞名的参数命令面**零变化**（`p_` 前缀只在撞名时出现，因此不是全局改名）。
- **回归**：单测 `TestGenericPropCollisionRenamesParamWithPrefix`（改名 + `Wire` 不变 + help 带原名 +
  通用旋钮未被顶掉）；`scripts/acceptance-http-openapi.sh` 32 条、`acceptance-http.sh` 14 条全绿；
  三份真实官方 spec 实跑见 09 §8.100。

### ADR-134 同名参数在不同位置：按位置优先级保留短名（`http:raw` 0.6.0）

- **背景**：ADR-133 修掉"参数撞通用修饰"后，7 份公开 spec（GitHub / k8s / DigitalOcean / Stripe /
  Slack / petstore 2 与 3）里还剩一类硬失败：k8s 官方 swagger 的
  `/api/v1/namespaces/{namespace}/pods/{name}/proxy/{path}` 同时有 **query 的 `path`** 与
  **path 的 `path`**，归一后都是 flag `path` → ADR-126 的"同名即拒绝"让这份 588 条 path 的官方文档
  全废（实测 exit 2，0 个能力）。
- **决策**：同名参数落在**不同位置**时，按优先级 `path > query > header > cookie` 保留短名，
  其余按位置加前缀（`query_path` / `header_x` / `cookie_x`），`description` 追加"位置 query
  （与另一处的同名参数区分，线上名仍是 path）"。**同一位置内**的重名（`Foo-Bar` 与 `foo_bar` 都是
  query）仍是真歧义，继续 `BAD_ARGUMENT`。
- **依据**：k8s 的 proxy 路径里"URL 里那段 path"比"query 里的 path"更接近人读命令时的直觉，
  保留短名给它是可解释的规则，而不是任选一个；I10 声明式边界要求改名**可见**（help 里写明位置与原名），
  不做静默择一。
- **被否**：(a) 维持"同名即拒"——官方文档不可用；(b) 一律加位置前缀（`path_path` / `query_path`）——
  读起来别扭且和 ADR-133 的 `p_` 前缀叠加后命令面噪音更大；(c) 同位置重名也自动编号（`x_2`）——
  真歧义被藏起来，agent 会以为两个不同参数是两个东西。
- **影响面**：`plugins/http` 0.5.0 → **0.6.0**；`openapi.go` 的 buildOp 加一段按位置消歧；
  不撞名的参数**零变化**。新增 CI job `e2e-http-spec-corpus`（自带 petstore，零外网）与
  `scripts/acceptance-http-spec-corpus.sh`（可指向任意 spec 目录）。
- **回归**：单测 `TestSameNameDifferentLocationGetsLocationPrefix`（`id` + `query_id`）、
  `TestSameLocationDuplicateStillRejected`（仍报错）；7 份公开 spec 语料 28 条断言全绿（09 §8.101）。

### ADR-135 请求预演与管道请求体：`--dry-run`、`--body -`（`http:raw` 0.7.0，2026-12-30）

- **问题**：能力从 spec 派生之后，一个命令"要打到哪个 URL、带哪些头、body 多长"只有发出去才知道——
  对着生产系统试错是错的；而 agent 拼大 JSON 时只能把整段塞进 `--body`，shell 引号与长度都很难受。
- **决策**：每个 HTTP 能力（内建 `http.get`/`http.send` 与全部 spec 派生命令）都多两个通用修饰：
  ① `--dry-run`：`buildRequest` 之后、发请求之前截住，返回
  `{dry_run:true, sent:false, request:{method,url}, headers:{名:"***"}, body_bytes, max_bytes[, content_type], note}`；
  ② `--body -`：请求体取标准输入，上限 `stdinBodyLimit = 16 MiB`，超限 `BAD_ARGUMENT`，不截断发送。
- **依据**：I4（保真）——`--dry-run` 给的是"将要发出的请求"，不是"一次模拟响应"，所以响应态独有键
  一个都不编；`headers` 只给名字、值统一 `***`，因为执行前核对不该顺手把凭据回显一遍（凭据脱敏已在
  `request.url`、日志与审计里做过，这里是第四处，不能漏）。§3 分层——method/URL/body 的拼装只有驱动知道，
  宿主不可能替它预演。命令变多但**没有变复杂**：两个旋钮对所有能力一视同仁，agent 只需知道一次。
- **被否**：(a) 让 `--dry-run` 回一个假响应体（`status:0`/`body:""`）——那是编数据，且会把
  "响应态必给"的键变成谎言；(b) 在宿主里做预演——宿主将被迫认识 HTTP 的 method/URL 语义（违反零号原则）；
  (c) `--body @file`——文件读取比 stdin 更"Loom 特有"，管道是通用约定，agent 侧成本更低；
  (d) 把 `--dry-run` 限制为"只对写操作"——读操作预演同样有用（核对路径参数是否拼错），且按方法分叉
  会让旋钮变成"有时在有时不在"。
- **出参 schema 的两态化（连带改动）**：`httpOutputSchema` 的 `required` 收窄为 `["request"]`，响应态独有键
  （`status`/`headers`/`body`/`encoding`/`size`/`truncated`/`bytes_total`）降为 properties 并由
  `description` 说明"响应态一定存在"。原因：JSON Schema 的 `required` 表达不了「两种态二选一必给」，
  硬钉会让每次 `--dry-run` 吐一串"result 缺少 required 键"的假警报。代价如实记录：这些键的必给
  从机检退到人读。
- **影响面**：`plugins/http` 0.6.0 → **0.7.0**；`transport.go`（`stdinBodyLimit`、`dryRun()`、`do()` 拦截、
  `--body -`）、`openapi_invoke.go`（`buildSpecRequest` 把 `dry_run` 带进新构造的 params——漏这一步
  就是"flag 被静默吞掉"，而吞掉的正是"别发网络"）、`openapi_declare.go` + `main.go`（声明面与内建 schema
  补 `dry_run`）。宿主零改动。
- **回归**：`dryrun_stdin_test.go` 四条观察型断言（对端计数 0、凭据 `***`、stdin 逐字节一致、超限
  `BAD_ARGUMENT` 且不发出）；`acceptance-http.sh` 5A.1–5A.4（14 → 18 条）；petstore3 / httpbin 真调
  （`--dry-run` 回 URL 而 `--headers '{"Authorization":…}'` 只回 `***`；`printf … | --body -` 被 httpbin
  原样回显）。
- **同型问题的第二处（同 ADR-135）**：`--dry-run` 第一版是"先 build 再截住"，而 `buildRequest` 里
  oauth2 会去打 `token_url`、Jenkins 会去取 CSRF crumb——两处都是**真网络往返**，于是"不发网络"在
  oauth2 实例上是一句谎话。现改为把 `dry` 传进 `buildRequest`：跳过这两处，并把跳过了什么写进
  `result.credentials_skipped`（不写会被误读成"这个实例没配认证"）。
- **一条教训**：`--dry-run` 第一版通过"结果里有 `dry_run:true`"的断言我以为是好的，实际对 spec 派生能力
  **一次都没生效**——因为断言只看形状不看"对端有没有被打到"。凡是"不该发生的事"，断言必须落在观察点上
  （计数、时间、字节），不能落在返回值上。

### ADR-136 能力声明带上"人话"与废弃标记：description / deprecated（`http:raw` 0.7.0，2026-12-30）

- **问题**：spec 派生的命令在 `--help` 里只有 `http.add_pet` 这种"能力名复读"，agent 与人都没有
  一句可读的说明；spec 里明写着 `deprecated: true` 的 operation 与参数也被无声吞掉——调用方在
  一个正在退役的接口上建立工作流，而 loom 什么都没说。两者都是**事实已在上游、只是没搬过来**。
- **决策**：声明形状加两个可选键——`description`（一句话人话）与 `deprecated`（布尔事实），
  链路是「spec 的 summary/description 首行 + deprecated → 插件声明 → 宿主 config 的
  `capabilities:` → 命令 Short 与 `loom schema`」。宿主侧只多一个展示字段，判定逻辑一行没动。
- **依据**：这两个字段是**协议无关**的（OpenAPI 与 gRPC 都有"说明"和"废弃"的概念），所以放进
  `sdk/declare` 与宿主不违反"宿主不认识协议"——宿主仍然不知道 operation、method、path 是什么。
  `description` 只在真有时输出，因此**没有 summary 的 spec 生成字节与之前逐字相同**（"同形"
  这件事还得由字节证明，不能靠"我加了 omitempty"的口头承诺）。
- **被否**：(a) 把 `deprecated` 做成"隐藏该命令"——隐藏等于替调用方做取舍，且会让已写在脚本里的
  调用突然变成"未知命令"（报错点离原因更远）；(b) 只在 `--help` 里标注、不进 `loom schema`——
  程序化选能力的一侧就会漏掉这条事实，两处不一致比没有更糟；(c) 让宿主从 spec 里取 summary——
  宿主将被迫认识 OpenAPI（零号原则）；(d) 把 description 截断的责任放宿主——那需要宿主猜
  "一行能放多少字"，这是排版知识，属于输出侧。
- **影响面**：`sdk/declare`（`Capability.Description/Deprecated` + YAML 两行可选输出）、
  `internal/config`（`CapabilityDecl` 两个可选项）、`internal/cli`（`capabilitySpec.short()`、
  `serviceSchema` 的 `description`/`deprecated`）、`plugins/http`（`opTitle()` 取 summary→description
  首行、截 120 字符；参数级 deprecated 标在该 flag 的说明开头）。`deprecated` 只标注、不阻断。
- **回归**：`TestDeclarationCarriesDescriptionAndDeprecated`（三种情形：有 summary / 只有 description /
  operation 与参数各自 deprecated）、`TestDeclaredCapDescriptionReachesHelpAndSchema`（Short、
  cobra 命令、schema 三处一致）、`TestYAMLDescriptionOmittedWhenEmpty`（空元数据不影响既有字节）；
  `acceptance-http-openapi.sh` 3.0a/3.0b（32 → **34** 条）。
- **同批修掉的静默忽略**：能力级声明此前只校验实例级键，`deprected: true` 这种拼写会被无声忽略——
  命令照常出现、只是永远不带"已废弃"标记，而写的人以为标上了。现 `input/output/write/description/deprecated`
  之外一律解析期报错，内联 `capabilities:` 与 `capabilities_file` 两条路径共用同一份校验（它们是同一件
  东西的两个存放位置，规则不一致等于只抓住一半）。
- **真实读数**：petstore3 的 19 个命令在 `loom http --help` 里从此是
  `add-pet  Add a new pet to the store.` 这样的人话；Jira Cloud 的 631 个命令同理。

### ADR-137 候选清单要截断，但必须如实标注（宿主 0.7.0，2026-12-30）

- **问题**：一个拼错的命令名会把 `expected.commands` 的全量清单塞进信封。1307 条能力的
  GitHub 实例上，`loom http qery` 的信封是 **48 KB**——agent 的上下文被一个拼写错误占满；
  `loom schema http` 的同类错误是 56 KB。清单的用途只是"指出最接近的那几个"，不是"证明我全都知道"。
- **决策**：`expected.commands` 只列前 **40** 个，同时给 `commands_total`（真实总数）与
  `commands_truncated:true`；**message 与 hint 两处都截**（只截 hint 等于省下来的字节从 message
  漏回来），并在两处都指路"完整清单见 `<命令> --help`"。`nearestMatch`/`uniquePrefix` 仍在**全量**
  名字上算——截断的是展示，不是推断。
- **依据**：I4 保真——截断必须自述（与 `--max-bytes` 的 `truncated` 同一条口径：调用方要能
  分辨"只有 40 个候选"和"候选有 1317 个、这里只列了 40 个"）。40 这个数字是排版判断，
  不是协议知识：一行提示里 agent 真会读的候选不超过这个量级，多了等于没给。
- **被否**：(a) 继续给全量——真实复现是 48 KB/56 KB，且随 spec 规模线性增长；(b) 只给"最接近的
  一个"——`qery` 这类拼写能命中，但 `exec` 这种"同义词幻觉"就没有任何候选可看（ADR-109 的
  原始诉求）；(c) 按 kind 分组输出——分组要靠猜业务方怎么分，ADR-134 已同理由否过。
- **影响面**：`internal/cli`（`capNames` / `withCommandList` / `verbMessage` / `applyVerbHint` /
  `schema.go` 的 unknown-capability 分支），宿主 0.7.0；无配置或声明格式变化。
- **回归**：`TestCapNamesTruncatesAndReportsTotal`、`TestApplyVerbHintTruncatesBothHintAndMessage`
  （200 个子命令下 message < 4 KB 且带完整清单入口）；实测 1307 能力实例上 `loom http qery`
  48 KB → **3.7 KB**、`loom schema http` 56 KB → **2.1 KB**。

### ADR-138 请求体三种形态：原文 / urlencoded / multipart（`http:raw` 0.8.0，2026-12-30）

- **背景**：请求体在此之前只有一条路——`--body` 原文。JSON 够用，但**上传类接口**在 CLI 侧
  没有可用形态：Jira/Confluence 附件、Nexus 构件上传都是 `multipart/form-data`，boundary
  必须由客户端生成，手拼的 `--body` 根本发不出去。于是 agent 对这些系统只能"看到命令、
  调不通"——这是能力缺口，不是打磨问题（0.7.0 的 spec 派生面把命令长出来了，请求体这一环却卡住）。
- **决策**：在 `http` 驱动里把请求体收敛成**三种互斥形态**，一次调用只能选一种：
  | 形态 | 入参 | Content-Type |
  |---|---|---|
  | 原文 | `--body <文本>` / `--body -`（stdin） | `--content-type`，缺省 `application/json` |
  | 表单 | `--form '{"k":"v","k2":["a","b"]}'` | `application/x-www-form-urlencoded`（键按字典序） |
  | multipart | `--multipart '{"note":"hi","upload":{"file":"/abs/a.png"}}'` | `multipart/form-data; boundary=…` |
  - `--multipart` 的键是字段名，值是标量（文本段）、标量数组（同名多段）或
    `{"file":"<本地路径>"}`（文件段，可带 `filename` / `content_type`；缺省取 basename 与按扩展名
    嗅探的类型，拿不到就是 `application/octet-stream`）。**数组元素也可以是文件对象**
    （0.8.1，ADR-138 的形态补完）：`{"attachments":[{"file":"a.log"},{"file":"b.log"}]}` 发同名两段，
    每段用自己对象里的 `filename`/`content_type`——`attachments[]` 这类"一次传多个附件"的真实接口
    此前在 CLI 侧无形态可用，逼调用方手拼 body 而 boundary 是拼不出来的（正是 ADR-138 的起因）。
  - **fail-closed（不静默取舍）**：三种形态两两互斥，同时给 `BAD_ARGUMENT`；`--form`/`--multipart`
    自带 Content-Type，再给 `--content-type` 报错（boundary 与编码方式只能一处生成）；
    文件不存在/是目录/对象里有不认识的键（`fileName` 这类拼错）一律 `BAD_ARGUMENT` 并点名路径与键；
    整份 multipart body 上限 **64 MiB**，超限报错而不是截断发送（ADR-088 同口径）；
    `http.get` 拒 `--body/--form/--multipart`（GET 的 payload 无定义语义，RFC 9110）。
  - **声明面同步**：`form` / `multipart` 出现在 `http.send` 与**所有 spec 派生且声明了 requestBody**
    的能力的 `input.properties` 里（宿主 `additionalProperties:false`，不写就调不了）；没有 requestBody
    的 operation 不露这两个键，传了就是 `BAD_ARGUMENT`。`genericProps` 同时把这两个名字加进
    "通用修饰保留字"——第三方 spec 里恰好有个参数叫 `form` 时按 ADR-133 的 `p_` 前缀消歧，
    而不是整份文档卡死。
  - **`--dry-run` 跟着升级**：预演报 `body_kind`（`text` / `form` / `multipart`）与 `body_bytes`，
    两者都取自**已构造**的请求体（multipart 的 boundary 长度固定，因此字节数稳定、可与真实发送对账），
    不再"再读一遍 body 数出来"。
- **为什么不是别的**：
  - **`--form` 用 `application/x-www-form-urlencoded` 而不是 multipart**：两者是不同编码，
    混成一个旋钮就得靠 Content-Type 猜语义；分开后"我发的是哪种"写在参数名里。
  - **不做 `--file field=path` 的重复 flag**：文件段还要能改文件名与类型，重复 flag 无法表达
    "这个 key 是文件"，只能靠后缀约定去猜。一个 JSON 对象把"哪段是文件"写明白。
  - **不扩写 requestBody 的属性成 flag**：仍然不做（ADR-125 的边界）。`--multipart` 是**传输旋钮**，
    不是把 spec 的 schema 铺成命令行——字段名由调用方给，插件不解释业务含义。
  - **不把文件内容 base64 塞进参数**：命令行长度与转义都会成为新的失败源；给路径、驱动读盘。
- **代价**：请求体在进程内存里成形（上限 64 MiB）；`--dry-run` 会读一次待上传文件以给出准确
  `body_bytes`（不发网络、不取凭据）。文件内容不进任何 `result`/`error`（I4 不变）。
- **验收**：`plugins/http` 单测 8 组（真实 httptest 按 RFC 7578 解 multipart、urlencoded 编解码、
  互斥/缺文件/拼错键的 fail-closed、GET 拒收、dry-run 字节对账、spec 派生能力的声明与调用）；
  `scripts/acceptance-http.sh` 新增 **5B**（6 条：文本段+文件段经真实宿主进程与真实对端、
  urlencoded 字典序与转义、两条互斥 fail-closed、文件不存在、dry-run 对账），脚本 **18 → 24 PASS / 0 FAIL / 1 N/A**。

### ADR-139 用量视图从审计链派生，不落第二份计数（宿主 0.7.0，2026-12-30）

- **问题**：agent 在长会话里最常问的两件事是"这个实例上我平时用哪几条能力"和"哪几条最容易失败"。
  这两件事的数据宿主**已经逐条记过**（05 §4 的哈希链），但只有"最近 N 条原文"（`audit` /
  `audit list`）与"链是否完好"（`audit verify`）两种视图——要汇总就得自己 `jq` 一遍，
  而 agent 侧做聚合等于把统计口径分散到每个调用方。
- **决策**：新增 `loom audit stats [--top N] [--since 2h|RFC3339]`，扫一遍既有 `audit.jsonl`，
  输出三块：能力用量（`calls` / `results` / `failures` / `avg_ms`）、失败分布（按 `exit_code`
  直方图）、以及记录的规模读数（`records` / `records_in_window` / `unparsable`）。
  **零新增状态**：不写第二份计数文件、不在写路径上加任何代价；删掉本命令不影响任何已有行为。
- **口径（必须自述，否则数字会被读错）**：
  - `calls` 数的是**尝试**事件（`invoke` / `write_invoke`），与 `audit verify` 的配对口径同源；
    `failures` 只在**结果**事件上有意义（尝试事件没有 `exit_code`），因此 `failures ≤ results ≤ calls`。
  - `error_codes` 用的是记录里真实存在的 `exit_code` 数字，**不**在这里重新定义 `error.code` 映射
    （那是 03 §3.1 的事，重定义就有两套真值）。
  - **分组键是"能力 + 实例"**：同一能力在两个实例上是两行。只按能力名合并、再塞一个"首个见到的
    实例名"，等于拿 A 的读数为 B 的调用背书——读数会把 agent 指到错的机器上。
  - 排序：`calls` 降序，同数按能力名升序、再按实例名升序——同一份审计文件任何时候得到同一个顺序。
  - `--top` 截断必须自述：给 `commands_total` 与 `commands_truncated`（ADR-137 同口径）。
    `--top 0` = 全列。
  - `--since` 复用 `audit verify` 的解析（正时长或 RFC3339），并且**整份文件行数
    `records` 与窗口内行数 `records_in_window` 分开给**（ADR-114/115 同口径）。
  - 解析不了的行不静默丢：计 `unparsable` 并出 warning——"这行读不懂"与"没有这条记录"是两件事。
  - 结果里 `chain_verified: false` 与一条 `note` 是**刻意的**：本命令不验链（那是 `audit verify`
    的职责），且审计是采样（ADR-114），所以这些数是**下界**，不是账本。想证明链完好另跑 verify。
- **为什么不是别的**：
  - **不写独立计数文件**（`stats.json` / 内存累加器）：第二份真值必然与审计链漂移（锁跳过、
    崩溃半写、手改审计），而"两个数不一致时信哪个"没有答案。
  - **不在写路径上累加**：审计已经在锁争用下尽力而为（ADR-114），再挂一个累加器只会放大争用。
  - **不做时间序列 / 图表**：宿主输出结构化信封，画图是调用方的事（同 `audit export` 的归属划分）。
  - **不做按实例/插件的多维钻取**：一份 home 的审计本来就按实例可筛（`--instance` 属于调用侧过滤，
    且命令过多本来就是这样），先给最有用的两问；需要更多维度就用 `audit export` + 外部工具。
  - **不改 `audit` 的默认行为**：`loom audit` 仍是"列最近 N 条原文"，stats 是独立子命令
    （`audit` 家族整体豁免、自身不写审计）。
- **代价**：`audit stats` 要读整份文件（8 MiB 单行上限 + 逐行 `json.Unmarshal`）。审计文件按
  05 §4.3 由外部轮转，规模由使用者控制；本命令是 O(文件行数) 的一次性扫描，不进调用路径。
- **验收**：`internal/cli/audit_stats_test.go` 五格（计数/均值/失败数/排序、`--top` 截断自述、
  `--since` 双读数、缺文件空视图、坏行计入并告警）；真实后端 e2e 在 09 §8.106 留读数
  （5 次真实 `http.get`，其中一个对端闭端口 → 1 条 `exit_code:5`，`avg_ms` 与直方图与手工核对一致）。

### ADR-140 索引视图可过滤：`loom schema --filter`（宿主 0.7.0，2026-12-30）

- **问题**：一份真实厂商 spec 挂上去就是上千条能力（GitHub 官方 spec = **1317** 个，Jira 632，
  k8s 1175）。`loom schema` 无参一次给全部，一次约 1.9 s、JSON 数 MB——**能查到，但会把 agent 的
  上下文烧掉**。而 agent 的真实问题从来不是"全部有哪些"，是"**有没有跟附件/runner/issue 相关的接口**"。
- **决策**：`loom schema --filter <子串> [--limit N]` 在索引视图里按"能力名 **或** `description`
  包含该子串"（不区分大小写）过滤。输出仍是 `services` 映射（形状与无参视图同构），外加
  `filter` / `matched_total` / `capabilities_total` / `truncated`。
- **口径**：
  - `matched_total` 恒为**全量匹配数**，`--limit`（默认 40，`0`=全列）只影响展示；`truncated` 自述
    有没有截断（ADR-137 同口径：截断必须可读出来）。
  - 无匹配 → `ok:true` + `matched_total:0` + 一条 warning，**不是错误**：查一个不存在的关键词
    是正常动作，错误码会诱导 agent 去改环境而不是换词。
  - 顺序按能力名字典序：视图是 JSON 对象，键序由 `encoding/json` 排序保证，因此同一份索引
    任何时候给出同一顺序（Go map 迭代无序，正因为如此才不靠迭代序）。
  - `--filter` 与能力名（位置参数或 `--capability`）同给 → `BAD_ARGUMENT/2`，不猜"你要过滤还是精确查"；
    空 `--filter ""`（≠ 不带 flag）、负 `--limit`、无过滤却给 `--limit` 同样 `BAD_ARGUMENT/2`——
    三种都会让调用方**以为在过滤**（空串=全量、负数=不截断），默认值串要比报错更难查。
- **为什么不是别的**：
  - **不是按 OpenAPI tag 分组成子命令**（docs/13 §2 已否决）：分组要求 agent 先猜业务方怎么分类；
    而宿主不理解 tag 语义——它只认识"能力名 + 一句人话"（ADR-136），子串匹配是它能诚实提供的全部。
  - **不是 `--help | grep`**：help 是**人读**的表格（对齐、折行、颜色），程序化读取要被格式绊住；
    索引视图是结构化 JSON，agent 直接拿名字就能拼下一次调用。
  - **不在宿主里建倒排索引 / 缓存**：每次调用重建目录本来就要 1.9 s（挂载 1317 条声明），
    过滤是同一趟的 O(n) 子串匹配，加缓存只会引入"缓存与声明不同步"的新事实源。
  - **不做语义/向量检索**：那需要 embedding 与外部服务，且结果不可解释；ADR-139 的用法视图
    回答"我常用什么"，本命令回答"这台机器上有什么"，两者都不猜业务。
- **代价**：每次过滤都要重建一次目录（实测 1317 条能力 1.57–1.93 s，含插件握手与 14.7 MB spec
  摘要校验）；`description` 为空的能力只能按名字命中（spec 没给 summary 时事实就是没有，不编）。
- **验收**：`internal/cli/schema_filter_test.go` 四格（名字/说明/大小写、截断自述、无匹配空视图、
  顺序稳定）；真实 1317 能力实例读数见 09 §8.108。

### ADR-141 接入一个新系统是一条命令：`loom login`（宿主 0.7.0，2026-12-30）

- **问题**：把一台新数据库、一条消息队列、一个 HTTP 服务接进 loom，此前是**三步手工**：
  ①在 `config.yaml` 里写一条 `instances.<id>`；②把密码塞进钥匙串或 0600 文件；③自己拼一条调用
  验证它真的能用。三步里任何一步写错，报错都出现在**另一步**——wire 对不上时看到的是
  "dsn 必须提供"，凭据 ref 拼错时看到的是 `CREDENTIAL_NOT_FOUND`（像"密码不对"），
  而真正的原因（我把 `keyring:pg-password` 写成了 `keyring:pg-pwd`）藏在配置文件里。
  对 agent 更要紧：**它没有"我知道自己在哪一层错了"的直觉**，只会按报错文本去改表面那一层。
- **决策**：`loom login <id> --plugin kind:driver [--set k=v]... [--secret <name>] ...` 把三步收成一条：
  1. **写声明**：只改 `instances` 下面那一个节点（`yaml.Node`），用户的注释、顺序、空行、
     别人的实例一律不动；早期数组形态就地归一为映射形态（写入已在改文件，不留两套形态）；
  2. **存密钥**：`--secret <name>` 的值**只从标准输入**读，写进系统钥匙串（默认，service=`loom`，
     account=`<id>-<name>`）或 `<home>/secrets/<id>-<name>`（0600，`--secret-store file`）；
     `config` 里只留 `keyring:`/`file:` 引用；
  3. **自检**：拉起插件做一次 `Connect`（插件自己的握手，宿主不解释协议），
     `--probe <capability> [--probe-arg k=v]` 再补一次**真实能力调用**——"能连"与"能查"是两件事；
  4. **回下一步**：优先从**本实例的能力声明**里挑第一条**读**能力（`write:true` 的不选），
     退化到驱动 manifest 的第一条读能力，拼成 `loom <kind> <cap> -i <id>`（必填入参补成
     `--flag <占位>`），让"登录完该敲什么"不必再问一次。
  - `--capabilities <文件>`：spec 派生的能力声明（`spec --file --yaml` 的产物）拷进
    `<home>/caps/<id>.yaml`，实例里写 `capabilities_file: caps/<id>.yaml`。这一条**替掉的是本仓库
    踩过的坑**——`capabilities_file` 是实例的**同级键**，写进 `config:` 里不生效也不报错（只显示
    内建能力，人要对着"我明明声明了"查很久）。
  - `--attach key=<文件>`：把实例要读的外部文件（OpenAPI spec、schema、证书…）拷进
    `<home>/files/<id>-<key><ext>`，config 里写拷贝后的路径。键名由调用方给（`spec`、`schema`…），
    宿主不认识它的语义——因此这仍是"把文件送到驱动手里"，不是宿主在替用户拼协议参数。
    写绝对路径指向用户工程目录时，那个目录一被搬走实例就悄悄失效；拷进 `--home` 才会跟着走。
- **口径**：
  - **分离式凭据**（`dsn` 不含口令，口令走凭据存处）：`login` 的示例一直这么写
    （`--set dsn=postgres://app@db/app --secret password`），但**驱动侧此前没实现**——
    pgx/go-sql-driver/go-redis 都只认 DSN 里的口令，于是照文档做会得到"password authentication failed"。
    现在 db-postgres / db-mysql / db-redis 在组装连接时用 params（= `instance.config` 平面化 +
    凭据解析结果）里的 `password`/`user` 补空缺：**DSN 里有的以 DSN 为准，params 只补空缺**
    （同一条信息两个来源时优先级必须写死，不靠猜）。`user` 是否"DSN 里有"按 DSN 自身判断
    （URI 看 userinfo、keyword 形看 `user=`），不拿驱动填好的缺省值反推。
  - 多密钥：stdin 只够一个（`--secret<name>`，值从标准输入读），第二个起用
    `--secret-file name=<文件>`；同一个名字给两次（含与 `--cred` 之间）在**写任何东西之前**就报
    `BAD_ARGUMENT/2`。
  - 密钥永不走 argv（会进 shell history / `ps` / agent 日志），信封里报 `bytes` 而不是值——
    "贴对了吗"这件事用长度就能回答，够用且不泄漏。
  - 写入顺序是**先凭据、后 config**：config 里引用的 ref 必须此刻已经取得到值。反过来会让实例
    "看起来配好了"，直到下一次调用才炸——那正是本命令要消除的错位。
  - config 落地前先 `config.Load` 校验**临时文件**，通过才 `rename`：宁可这次登录失败，
    也不要把用户原来能用的 config 换成一个起不来的（`${VAR}` 未定义、`plugin` 引用坏都在这一步拦下）。
  - 已存在的实例默认不动（`--force` 才覆盖）：`login` 是"接入"，不是"覆盖工具"，同名静默替换
    会让"我以为加了一条，其实改了一条"成为可能。
  - 自检失败**不是**"没登录成功"：实例与密钥已落地，失败信封里用 `expected.written:true` +
    `expected.config_path` 交代这条事实，agent 才不会退回"那就再 login 一次"。
  - 写不进钥匙串（无桌面会话/无 Secret Service 的服务器、容器、CI）→ `SERVICE_NOT_AVAILABLE/4`
    + 明确指向 `--secret-store file`。**不自动降级**（ADR-003：任何源都不得自动换）：
    静默把密钥落到磁盘，是用户没同意的安全后果。
- **为什么不是别的**：
  - **不做 `--password <明文>` flag**：见上。默认值串难查，命令行的密钥是"看得见的泄漏"。
  - **不让宿主认识 `url`/`user`/`password` 这些键**：`--set k=v` 只是键值，原样落进
    `instance.config`；哪个键叫 `dsn`、`brokers` 是驱动的事（02 §1.1 宿主零驱动）。
    一旦宿主替用户拼 DSN，就同时背上了每种协议的连接字符串语法。
  - **不做交互式问答（REPL 式向导）**：loom 的调用方多数是 agent 与脚本，交互等于不可自动化；
    一次调用把参数给全，比"逐步问"更适合自动化，也没有"问了一半失败"的中间态。
  - **不做 OAuth 3LO 登录**：授权码流程需要浏览器 + 回跳 + 跨调用留存令牌，天然不是"一次调用"；
    本轮明确搁置（另立 ADR 时再谈），`login` 只覆盖"凭据一次给清"的系统。
  - **不做 `loom instance rm/list/set` 一整套 CRUD**：删改一行 YAML 用户自己会做（且能看懂 diff）；
    真正高频、真正容易错的是"第一次接进一个新系统"，那才是命令的落点。`loom status` 已能列出实例。
- **代价**：`internal/config` 从此有**写入**面（`UpsertInstance`），`internal/credentials` 有**写入**面
  （`Write`）。两者都只对"声明/密钥"这两类**用户私有数据**负责，不进运行时路径：
  调用链仍然只读（Resolve）——写入失败不会让已经能用的实例变得不能用。
- **验收**：`internal/config/write_test.go` 六格（新建/注释与邻居保留/同名替换/数组归一/坏文件不动/root+凭据原样）、
  `internal/credentials/credentials_write_test.go` 五格（0600 与父目录 0700、空行值拒绝、symlink 拒绝、
  env: 拒绝、钥匙串服务名与失败提示）、`internal/cli/login_test.go` 八格（登录后立刻可用、密钥不泄漏、
  幂等/覆盖、参数面、自检失败仍交代落地、缺插件仍写声明、spec 派生实例接线、`--set`/`--attach` 同键冲突）；CI 门禁 `e2e-login` 34 条断言；
  真实读数见 09 §8.109。

### ADR-142 通不通要能问出来：`loom status --check`（宿主 0.7.0，2026-12-30）

- **问题**：三个命令各答一半，拼起来仍有空白：
  - `doctor` 自述**不连目标系统**（ADR-104 D2 专门把射程收窄到"文件在/可执行"）；
  - `status` 只做**静态自省**（config + 插件生命周期），插件 `ready` 只表示"二进制能握手"；
  - `login` 只在**登录那一刻**做一次 `Connect`。

  于是"上周接进 Jira 的那个实例，今天还通不通"无处可问。agent 的实际路径只能是**真的发一条业务请求**
  （可能写数据、可能被业务校验拦住），或者重跑 `login`（会写 config，已存在的实例还得 `--force`）——
  两者都在用"一次有副作用的调用"回答一个只读问题。
- **决策**：`loom status --check`：对 config 里每个实例（`--instance <id>` 可只查一个）**真的拉起驱动做一次
  `Connect`**，把结果贴在**该实例自己的条目**上：

  ```json
  "check_summary": {"checked": 2, "unhealthy": 1},
  "instances": [
    {"id": "pgp", "plugin": "db:postgres", "state": "ready",
     "check": {"ok": true, "ms": 143}},
    {"id": "pgb", "plugin": "db:postgres", "state": "ready",
     "check": {"ok": false, "ms": 0, "code": "CONNECT_FAILED",
               "message": "failed SASL auth: FATAL: password authentication failed for user \"loom\""}}
  ]
  ```
  - **只读**：不写 config、不写密钥、不改实例；`--check` 与写入面（`login`）严格分开。
  - **复用 `login` 的探针**（`loginProbe` 的 `capability==""` 分支）：连接语义只有一份——宿主不解释协议，
    `Connect` 就是驱动自己的握手（PG 的 `pgx.Connect`、Redis 的 `PING`、MySQL/Oracle 的 `PingContext`、
    SFTP 的 SSH 握手、Kafka 的 broker 元数据）。`check.ms` 是**这一次真实握手**的耗时。
  - **失败分类沿用既有错误码**（`CONNECT_FAILED/5`、`AUTHORIZATION_FAILED/7`、`CREDENTIAL_NOT_FOUND/3`、
    `PLUGIN_MISSING/2`…）：同一件事在同一套码里表达，agent 不必再学第二套词汇。
  - **`state` 与 `check` 是两件事，必须并列**：插件 `ready` 而 `check.ok=false` 的正确读法是
    "插件没问题、是这个实例连不上"；把两者合成一个字段会让 agent 去重装一个没坏的插件。
  - **连不上是数据，不是命令失败**：status 自身恒 `ok:true`、`exit_code=0`，
    只在 `warnings` 里点名（`N 个实例连不上：pgb(CONNECT_FAILED)…`）+ `check_summary.unhealthy` 计数。
    理由与 03 §3（4xx/5xx 是数据）一致：这条命令问的是"现状是什么"，不是"帮我修好"。
  - **`--check` 之外一个进程都不许起**：裸 `status` 的行为与耗时保持原样（ADR-049 已拒绝"为对账而
    启动 12 个进程"），这一条由单测（`TestStatusStaticHasNoCheck`）与验收（9.1）双向守住。
  - **`--timeout` 照旧约束它**（root 持久 flag，默认 30s、上限 300s）：慢网/挂起的对端由它截断，
    报 `TIMEOUT`；`status` 自己不另立超时口径。
  - **`--instance` 拼错给 `UNKNOWN_INSTANCE/2`**（与能力命令同一口径，带 `expected.instances` 清单）：
    "检查了 0 个"是最糟的回答——它既不说"你写错了"，也不说"这里有哪些"。
  - **插件引用就写坏的实例不参与连接**（`plugin: nonsense` 这类）：`parseRef` 失败时静态段已在条目上
    写了 `state:"error"`，`--check` 不再为它起进程，`check_summary.checked` 因此只数"真的连过"的。
  - **默认串行**：一个实例一次握手，顺序与 `config` 里的顺序一致。并发会让"哪个实例把 `--timeout` 吃掉了"
    变得难解释，而 `status --check` 的目标读者主要不是"赶时间"，是"看清哪一条坏了"。
- **为什么不是别的**：
  - **不给 `status` 加"业务探针"**（`--probe <capability>`）：那要求宿主知道"哪些能力只读、入参怎么给"，
    等于把驱动语义搬进宿主（违反 02 §1.1）。要探业务能力就用 `login --probe` 或直接调那条命令。
  - **不做 `loom instance check/rm/list/set` 一整套 CRUD**：ADR-141 已定调，`status --check` 是它的
    只读补位，不是 CRUD 的入口。
  - **不做后台健康巡检 / 定时探活**：那是"常驻守护进程"的形态，与 loom"一次调用一个进程、无状态"相反。
- **代价**：`--check` 会真的花掉每个实例一次握手的时间（PG 本机 ~140 ms、Redis ~50 ms；
  远端/慢网可能到秒级，受 `--timeout` 约束）；凭据会被 `Resolve` 一次（与任何正常调用相同的审计路径，
  `audit` 里可查）。
- **验收**：`internal/cli/status_check_test.go` 五格（裸 status 无 check 字段 / 健康实例 ok+ms+汇总 /
  `--instance` 只查一个 / 拼错 `--instance` → `UNKNOWN_INSTANCE/2` + 清单 / 拿掉插件二进制后 unhealthy=1 且带 code 与 warning）；
  验收脚本 `scripts/acceptance-login.sh` §9（8 条断言，53 条总量）；真实读数见 09 §8.111。

---

## ADR-143：OAuth2 **授权码**（authorization code + PKCE）按"两段式"落在 http 驱动

- **背景**：ADR-065 只做了 `client_credentials`——服务对服务。真实企业系统里还有一大类（Jira 数据中心、
  Confluence、Jenkins OAuth、GitLab、各类 SaaS）只给授权码：需要"某个具体的人"在浏览器里点一次同意。
  loom 的形态是"一次调用一个进程"，而授权码天生有一次**人在浏览器**的往返，两者直接冲突。
  ADR-141 也否掉了"宿主替用户持有长期会话"那套（那是守护进程/账号体系，不是 CLI）。
- **决策**：把授权码做成 driver 内部的一个认证方式 `auth: oauth2-authcode`，并把那次人工往返
  **切成两次调用**，靠磁盘上的两个 0600 文件交接：
  1. `loom http auth -i <id> --action start` → 生成 `state` + PKCE `verifier/challenge`，把
     `{state, verifier, redirect_uri, authorize_url, expires_at}` 写进 `pending_file`（默认
     `<token_file>.pending`），返回**可直接打开的 `authorize_url`**；
  2. 人在浏览器里授权；回调打到 `http://127.0.0.1:<redirect_port>/callback`（默认 8787，只监听环回口）；
  3. `loom http auth -i <id> --action finish` → 起一个**只服务一次回调**的监听、校验 `state`、用
     `code + verifier` 换令牌，把 `{access_token, refresh_token, token_type, scope, expires_at}` 写成
     `token_file`（0600，原子替换），然后删除 `pending_file`；浏览器不在本机时改用
     `--action finish --code <授权码>`，不监听、直接换码。
  4. 之后所有 `http.*` 请求按 `auth: oauth2-authcode` **每次读一遍 `token_file`** 加 `Authorization: Bearer`。
- **口径**（每条都对应一个真实失败形态）：
  - **两段之间只交接 `state`/`verifier`，不交接"已签发的权限"**：`pending_file` 里没有任何可用凭据；
    拿到它只能完成"这一次"授权，且一次兑换后立刻删除。
  - **两个文件都 0600、都原子写**（`tmp` + `rename`）：半写的令牌文件比没有令牌更难查。
    Windows 没有 POSIX 权限位（`os.Chmod` 的 0600 由 ACL 继承决定，实际不生效），那里只能靠
    `%USERPROFILE%` 目录本身的 ACL——这一点在文档里说明，**不假装 0600 在 Windows 也成立**。
  - **不自动 refresh**：过期就是 `AUTHORIZATION_FAILED/7`，message 说清"重跑 start/finish"。
    静默续期会让"令牌有效期内发生了什么"变得不可解释（谁刷的、刷成了谁的身份）。
  - **`state` 不匹配的回调一律拒，且不去打 token 端点**：这是串号/CSRF 的唯一防线，
    拒的时候浏览器里给一句人能懂的话（"state 不匹配，已拒绝"）。
  - **过期留 30 秒余量**：正好卡在有效期末尾发出去，等于发一个已死令牌。
  - **清除凭据也是一条命令**（`--action logout`）：删 `token_file` 与 `pending_file` 并如实列出删掉了哪些。
    让调用方自己去 `rm` 那个路径，等于把实现细节写进使用者的脑子（也是删错的开始）。
  - **令牌只落盘，不回显**：`start`/`finish`/`status` 的出参都不含 `access_token`（`status` 只回答
    "在不在、什么时候过期"）。`--dry-run` 不读牌（它可能已过期，读它不是"预演"）。
  - **`token_file` 必须绝对路径**：相对路径会让"令牌写到哪儿"取决于调用目录。
  - **不做 OAuth 3LO 的宿主侧实现**（浏览器登录态、账号体系、多用户令牌库）：那是 ADR-141 拒绝的形态。
    宿主在这里只做两件事：把能力暴露成命令、把令牌文件当作"实例配置的一部分"。
- **审计分类是 `read`**：`http.auth` 不碰目标系统（只读写本机凭据文件），把它标成写会让
  `audit` 与 agent 的"写能力要小心"判断失真；它真正改变的是"之后那些调用带谁的令牌"，而那件事
  已经由目标系统自己的授权决定（谁同意、授了哪些 scope）。
- **为什么把这一切放进 http 驱动**：`authorize_url`/PKCE/回调都是 HTTP 家族的事实，与"哪个产品"无关；
  放进宿主就等于让宿主认识 OAuth（违反 02 §1.1 "宿主零协议认知"）。驱动内部用同一套
  `instance`/`errCode`/`redact` 机制，不新增第二条错误通道。
- **代价**：一个从来不用授权码的实例只多了一次 `buildAuthCode` 的字符串校验（`auth` 不等于该值即返回）；
  授权码实例每次请求多一次 ~0.1 ms 的文件读（换来"刚授权就生效"）。
- **验收**：`plugins/http/oauth_authcode_test.go` 八格（PKCE 形状 / logout 清理与幂等 / `--code` 换码 + 落盘 0600 +
  随后请求带 Bearer / 真 TCP 回调 / `state` 不匹配拒且不打 token 端点 / 过期与缺失 exit 7 / 非授权码实例报
  `BAD_ARGUMENT` / 五种坏配置）；`scripts/acceptance-http-authcode.sh`（38 条，真 302 回调 + 真 PKCE 换码 + logout + `client_auth` 三值各走一遍），
  CI `e2e-http` job 第二步；真实读数见 09 §8.113。

### ADR-144 `loom doctor --check-spec`：只比摘要，不解析 spec

- **问题**：`config.spec_sha256` 是"声明与 spec 是同一份"的承诺，但兑现点只在**下一次真调用**——
  `http:raw` 在取 operation 索引时才发现摘要不符、fail-closed。也就是说漂移是"跑到一半才知道"，
  而 agent 那时已经在执行任务。缺一个**提前、离线、一次问遍所有实例**的入口。
- **决策**：`loom doctor` 加可选档 `--check-spec`。对每个同时配了 `spec` 与 `spec_sha256` 的实例：
  读该文件 → 算 `sha256` → 与 `spec_sha256` 比字符串。三种结局：一致（绿，报两个摘要）、
  不一致（红，报 `declared_sha256` 与磁盘实值，并给重生成声明的命令）、文件读不到（红）。
  未写 `spec_sha256` 的实例**绿但自述"未做漂移对账"**——合法配置，但 doctor 不能把"没查"说成"查过"。
- **边界（为什么这条不破薄包装）**：算摘要不需要懂任何协议，宿主读的是**字节**，不是 `paths`/`protos`。
  "operation 还在不在、入参有没有改"仍由插件在调用期按自己的索引 fail-closed，宿主不做这件事——
  这也是 ADR-125 的立场：宿主不认识 OpenAPI，`file:`/`db:`/`mq:` 实例天然没有 `spec` 键，自动跳过。
- **默认不跑**：`--check-spec` 是加档，因为它真的会读磁盘（有的实例 spec 在网络盘、共享目录）。
  裸 `doctor` 的检查集与耗时不变；这一档只在被要求时出现，check 名统一为 `instance_spec:<id>`，
  `verifies: "spec_file_digest_matches_declaration"` 把射程写在结果里。
- **代价**：每个 spec 实例读一遍整份 spec（大 spec 几十 MB 时会慢，所以不默认跑）；相对路径按**当前工作目录**
  解析（与插件进程一致），换目录跑可能报"读不到"——detail 里带的是原始字符串，看得见。
- **验收**：`internal/cli/doctor_spec_test.go` 五格（一致绿 / 不一致红且两个摘要都在 / 文件没了红 /
  无摘要绿但自述未对账 / 不带 flag 一个都不出现）。
  真读数（09 §8.116）：本机 `pets`（petstore3）与 `bin`（httpbin）两个 spec 实例都 `ok:true` 且两个摘要相等；
  不带 `--check-spec` 时 `instance_spec:*` 条数为 0。
