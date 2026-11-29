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
| SQL / 命令文本的解析、切分、改写 | **目标系统**（宿主禁解析，插件禁切分） | 请求只有 `SQL string`；`db query/write` 原样下发 |
| 多语句 `affected` 的真实值 | **目标系统**定语义 → **三方库**暴露 API → **插件**取数 | `total_changes()` 差值 / `CommandTag` 累加 |
| 谁能读写、能跑哪些语句 | **目标系统**（DB 账号 / Redis ACL / Kafka ACL / SFTP jail） | 宿主与插件零判定（ADR-027） |
| 连接建立、TLS、SASL 机制 | **三方库**提供 → **插件**按 config 构造 | `kafka.Dialer{SASLMechanism, TLS}` 等 |
| 凭据原文 | **宿主**解析 `@name` 引用 → 放入本次 `ConnConfig` | 插件只见本次报文，绝不进 env（T9） |
| 单次响应体积上限 | **宿主**（agent 契约：一个信封能装多大）→ **插件**执行截断 | `--max-bytes`；插件 `LimitReader` + `trunc` |
| 分块续读的 offset 语义 | **宿主**定义 flag 与语义 → **插件**调库 `Seek` | `--offset` → `sftp.File.Seek` |
| instance root 内的路径判定 | **宿主**声明式判定 → **插件**二次 `rel` 校验 | `internal/pathroot` + 插件 `rel()` |
| 信封字段、`exit_code`、数组归一 | **宿主**唯一写出点 | `internal/envelope.Write()` |
| 出参 schema | **宿主**从 SDK 结果类型反射 | `internal/cli/outschema.go` |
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
- **理由**：net/rpc 模式不引入 `google.golang.org/grpc` + protobuf 依赖树——该依赖树会把空载二进制推到 12–16MB，破坏 N3。go-plugin 子进程 RPC 在 Linux/macOS/Windows 行为一致（localhost TCP，非 Unix socket 专属）。
- **代价**：net/rpc 序列化为 gob，跨语言互操作受限——插件必须是 Go。
- **未来**：若需非 Go 插件，以 feature-flag 引入 `GRPCPlugin`，默认不变。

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

- **决策**：host（`./`）、sdk（`./sdk`，module `github.com/loom-cli/loom-sdk`）、各插件（`./plugins/*` 独立 module）用 `go.work` 串联。宿主模块 require loom-sdk——`sdk/types` 是**唯一共享类型源**（gob 线上类型），禁止复制类型定义。插件只 require SDK + 协议驱动，不依赖宿主内部包。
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
  1. **每 instance 一个独立 go-plugin 服务对象**：SDK 的 `Serve(meta, impls map[string]any)` 按 instance 名挂载各自 `DBQuery`/`MQConsume`/`FileRead` 实现，RPC 方法第一个参数携带 instance 路由键（请求结构含 `InstanceID`）。每一 instance 持有独立连接与独立 `ConnConfig`。
  2. **请求内携带宿主 deadline**：报文含 `DeadlineUnixNano int64`；SDK 服务端用 `context.WithDeadline` 重建 ctx 传入插件方法——取消是**软取消**（SDK 端 ctx 取消，宿主不杀进程）。
  3. **宿主侧强取消 = 进程粒度**：命令超时后宿主先发 `Cancel{InstanceID}`，若插件未在宽限期（默认 2s）内返回则关闭该插件进程连接——同进程其他 instance 的在途调用会一并中断（影响面有界于该进程；插件可自行决定每 instance 独立进程）。
- **理由**：stdlib net/rpc 无 ctx 透传，"请求带 deadline + 进程粒度强杀"是物理可行路径；每 instance 独立服务对象使连接归属明确。
- **代价**：进程内多 instance 共享进程生命周期；强杀粒度粗。

### ADR-011 宿主自研 go-plugin 兼容客户端（零协议库）

- **问题**：N3 要求空载宿主 <10MB；而直接 import go-plugin 客户端库的空程序实测 **10.66MB**——单这一条依赖就撞破门禁。
- **决策**：**宿主（cmd/loom + internal/ + sdk/client + sdk/types）禁止 import go-plugin / gRPC / protobuf**；在 `internal/runtime` + `sdk/client` 实现极简 net/rpc 客户端，wire 协议与 go-plugin v1.7.0 服务端**完全兼容**（插件侧零改动）：
  - 握手：magic-cookie env → 协议行 `core|api|tcp|addr|netrpc|`（无 TLS 时第 6 段空）→ `net.DialTCP` + KeepAlive → yamux 会话；
  - 流序：依次 Open control / stdout / stderr；`Control.Ping` → `Dispenser.Dispense("loom")` 取 broker id → broker 新流写 id(LE32) 读 ack(==id)；
  - 业务 RPC 服务名 `"Plugin"`（`Plugin.Query` 等，不是 `loom.*`）；首个业务 RPC 为 `SdkVersion` 握手（0.x 全等）；
  - stdout 双信道监视（yamux 流 0 + fd1 管道尾部）→ 单 JSON 信封校验（ADR-006）。
- **实测**：`CGO_ENABLED=0 go build -ldflags="-s -w"` → **6,279,168 B ≈ 6.0 MB**。
- **退出条件**：上游出现不依赖 gRPC 的轻量客户端时，整个 `internal/runtime` 客户端删除，改用上游。
- **代价**：wire 协议升级需 SDK 侧跟进；自研面仅握手与传输，不含 TLS（不注入 `PLUGIN_CLIENT_CERT`，裸 TCP 回环）。

### ADR-012 文件型 SQL 插件：plugins/db-file

- **决策**：用 `modernc.org/sqlite`（**纯 Go、CGO_ENABLED=0**）实现文件型 SQL 插件，单文件持久化、嵌入式、进程内。能力声明 `db.query` / `db.write` / `db.schema`；提供 `initdb` 子命令建库。
- **引擎是插件内部细节**：SQLite 是纯 Go 生态最成熟的嵌入式单文件 SQL 引擎；宿主对它零感知——任意 db 驱动（PG / MySQL / Oracle / OceanBase…）按同一 manifest 流程扩展，宿主零改动。这是"一切皆插件、宿主零驱动"的实证，也让全链路可在**无外部服务**的机器上验证。
- **通配实例注册**（ADR-010 细化）：`Serve(meta, impls)` 支持注册键 `"*"`——查表先精确匹配，未命中回退通配；插件内部按 `instanceID` 自管连接表。echo 等固定实例插件不受影响。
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

- **决策**：**能用成熟库解决的一律用成熟库**；自研仅当"无库"或"库违反硬约束（CGO=0 / 体积 <10MB / 依赖方向）"，且必须在 ADR 登记被否决的候选与理由。完整条款见 **AGENTS.md §4**（协作契约层）。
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

- **问题**：`result` 的形状曾经有**三份**事实来源——SDK 结果类型、命令面手写 `map[string]any`、`loom schema` 手写 `outputSchema` switch。三份已经漂了：schema 对 agent 声明 `file.write → {ok:boolean}`、`file.delete → {ok:boolean}`，实际返回 `{affected}` / `{deleted}`；`file.open` 把 `[]byte` 转成 `string`，二进制文件被静默替换为 U+FFFD。手写映射同时还在**丢字段**（`db.schema` 丢 `schema`/`kind`/`extra`，`file.list` 丢 `mod_time`）。
- **决策**：
  1. 能力 → 结果类型的映射**只留一张表**（`internal/cli/outschema.go` 的 `capabilityResultType`）；
  2. `output` 由该类型**反射推导**：json tag 为属性名，无 `omitempty` 的进 `required`，`[]byte` → `string` + `contentEncoding:base64`，`time.Time` → `string`/`date-time`，`any` → `{}`；
  3. 命令面**直接返回 SDK 结果类型**（指针），不再拼 map。
- **理由**：契约（schema）、实现（命令面）、类型（SDK）物理上共用一份定义，不一致在结构上无法产生；同时删掉每个能力一段手写 map，代码更少。
- **行为变更（记录在案）**：`file.open.data`、`mq.consume.messages[].key|value` 由"按 UTF-8 文本直出"改为 **base64**。这是修正而非退化——把任意字节当文本转出去会静默损坏数据，违反"不静默降级"（AGENTS §2.1）。
- **否决**：① 只修那三处手写 map——下一个能力照样漂；② 让插件自述出参 schema——与 ADR-016「入参自述、出参由 SDK 类型推导」重复，且无法强制校验；③ 在宿主截断/裁剪结果去迁就 schema——那是替用户改数据。
- **守护**：`TestSchemaDeclaredResultMatchesEnvelope`（真实 sqlite 跑 `db.*`，比对信封 `result` 的实际键集与 `loom schema` 声明的 `properties`/`required`）+ `TestOutputSchemaContract`（字段集与二进制编码的契约断言）。

### ADR-032 删除 `QueryRequest.Limit`：上限属于语句，不属于宿主

- **问题**：SDK 曾有 `QueryRequest.Limit`，但既没有 CLI flag，也没有任何插件读取——是纯预留字段。
- **决策**：删除该字段。要限制行数，在 SQL 里写 `LIMIT`。
- **理由**：留着它等于留了一个**陷阱**——将来要实现只能选两条路：宿主截断结果（违反「不静默截断」，且让"这个结果集完不完整"变成宿主说了算），或改写用户 SQL 加 `LIMIT`（违反「原样下发」，判定集再次与执行集分离）。AGENTS §6.2 的 YAGNI 条款在这里同时是架构约束。

### ADR-033 `file.open` 支持 offset 续读：单块上限 ≠ 能力天花板

- **问题**：`OpenRequest` 只有 `path`/`max_bytes`，没有 `offset`；`ReadResult.Offset` 字段存在但恒为 `0`（死字段）；`--max-bytes` 上界 16 MiB 且超限直接 `BAD_ARGUMENT`。三者叠加的后果是**大于 16 MiB 的文件永远读不完**——`sftp get` 能拿任意大小文件，loom 拿不了。这是能力天花板，不是参数收紧。
- **决策**：`OpenRequest` 增 `Offset int64`；`ReadResult.Offset` 定为**本次读取的起始偏移**（回显，供调用方对账）；CLI 增 `--offset`。插件用三方库的 `Seek` 定位后按 `max_bytes` 读一块。单块上限保留（16 MiB）。
- **理由**：按 §2.2，`offset` 语义属宿主（agent 契约：一次信封装多少），`Seek` 属插件（语义翻译），`sftp.File.Seek` 属三方库。有了续读，单块上限就降级为**吞吐参数**而非能力上界——判断标准是「任意大小的文件能否被读完」，答案变为能。`ReadResult.Offset` 也从死字段变为真实契约。
- **代价**：调用方需自行为大文件循环翻页（`trunc:true` 时以 `offset + len(data)` 续读）。这比"一次返回整个文件"更贴合 agent 场景：base64 让体积膨胀 33%，单信封塞大文件对模型上下文没有意义。

### ADR-034 Kafka SASL/TLS 由插件构造：宿主不感知安全层

- **问题**：`mq-kafka` 只建 `kafka.Dialer{Timeout}`（PLAINTEXT），manifest 无 SASL/TLS 配置键。公网托管 Kafka（Aiven / Confluent / Redpanda / IBM）**一律要求 SASL_SSL**，故 loom 实际连不上任何托管 Kafka。
- **决策**：插件新增四个 config 键——`sasl_mechanism`（`plain` / `scram-sha-256` / `scram-sha-512`）、`sasl_user`、`sasl_password`（支持 `@credName` 引用）、`tls`（`true` / `skip-verify`，可选 `tls_ca` 指定 CA 文件）。机制构造全部在插件内，`kafka.Dialer` / `ReaderConfig.Dialer` / `DialLeader` 共用同一个 dialer。
- **理由**：按 §2.3 第 1 问，「SASL 是属于哪一家的知识」——它只对 Kafka 成立，因此是**插件**知识，宿主不感知（宿主源码里不出现 `sasl`/`tls` 字样）。机制实现由三方库提供（`kafka-go/sasl/plain`、`/scram`），插件不复刻。`sasl_password` 的 `@name` 引用仍由**宿主**解析（凭据是横切关注点，ADR-003/T9），插件收到的只是本次 `ConnConfig.Params` 明文。
- **代价**：插件多一层 config 校验（机制名非法 → `BAD_ARGUMENT`，缺密码 → `CREDENTIAL_NOT_FOUND`）。

### ADR-035 消费位置由入参决定：宿主透传，不选 offset/group 路线

- **问题**：`ConsumeRequest` 只有 `Group`（消费组），没有显式起点；`mq-kafka` 每次以 `StartOffset: kafka.FirstOffset` 起步。结果 `--max-messages`（≤1000）成了能力上界——超过 1000 条的流永远取不完（重复读同一批）。
- **决策**：位置**完全由入参决定**，宿主只透传、不替调用方选路线：`--group` 走 broker 组位置（消费后 `CommitMessages`，at-least-once），`--offset` 走显式绝对起点（per-partition），两者都未给则 `kafka.FirstOffset`。`ConsumeResult.NextOffset` 回传**不透明游标**（本批末条 +1 / 空批回显起点 / 未指定 -1），调用方把它作为下一次 `--offset` 即可翻页取完长流。
- **理由**：按 §2.2，位置语义（offset 存哪、commit 时机、rebalance、at-least-once）是 Kafka 独有的知识 → 归**插件/三方库**（`kafka-go` 的 `Seek`/`ReadOffset`/`CommitMessages` + broker coordinator），宿主不解释 offset 含义；而「一次信封装多少、结果里能不能拿到『读到哪』」是 **agent 契约** → 归宿主（`--offset` flag 与 `next_offset` 字段的形状）。这与 ADR-033 的 `file.open --offset` 完全同构：值对宿主无意义，宿主只保证能原样回传。
- **代价**：`Offset` 用 `*int64` 而非 `int64`（`0` 是合法 offset，不能用零值当「未指定」）；`NextOffset` 在多分区组消费时仅供观测（位置由 broker 保管）。

### ADR-036 db.schema 返回列定义：自省信息量对齐成熟客户端

- **问题**：`db.schema` 只返回表名/视图名清单（`sqlite_master` / `information_schema.tables`），没有列定义。agent 拿 `db.schema` 只知道「有哪些表」，却不知道「每张表有哪些列、各是什么类型」——信息量远少于 `sqlite3` 的 `.schema` / `psql` 的 `\d`。后果是 agent 要么猜列名，要么再发一次 `SELECT * LIMIT 0` 探测，而后者对无行表、视图、有副作用列都不可靠。
- **决策**：`Table` 增 `Columns []Column`（`Column{Name, Type}`）。`db-file` 用 `PRAGMA table_info` 逐表取列（视图同样返回列清单），`db-postgres` 用 `information_schema.columns` JOIN；`db-redis` 无列概念，`Columns` 留空。字段带 `omitempty`，故 `db.schema` 的顶层 result 键仍恒为 `tables`（契约不变）。
- **理由**：按 §2.2 三问——「列名与类型是哪一家的知识」只对目标系统成立 → 归**插件**（它知道该查什么系统表）；「result 里能不能稳定拿到列定义」是 **agent 契约** → 归宿主（`Column` 结构的形状）。类型**不做跨引擎归一化**（SQLite `TEXT` 与 PG `character varying` 各是各的），语义归驱动，宿主只搬运字符串——归一化会制造一个需要跨引擎维护的类型字典，是宿主越界。
- **代价**：`db.schema` 从 O(1) 查询变为 O(表数) 查询（每表一次 `PRAGMA table_info`）；大库可能变慢，但自省是低频操作，且换取的是 agent 无需二次探测的确定性。`Columns` 为空对 agent 是「该后端无列」而非「出错」。


## 6. 架构对需求的覆盖自查

| 需求 | 落点 |
|---|---|
| N1 信封 | 单行 JSON + 字段集恒定；数组恒为 `[]`（ADR-030） |
| N2 纯净 CLI | 单二进制；无服务/UI/Web；go-plugin 仅 localhost 回环 |
| N3 空载 <10MB | ADR-011；CI 体积断言（07 §4） |
| N5 授权模型 | 目标系统授权（DB 账号/ACL/chroot）；loom 只做边界与传输（ADR-027） |
| N6 故障隔离 | go-plugin 子进程；崩溃退避（04 §6） |
| N7 跨平台 | 06 平台矩阵；CGO=0 由 ADR-003/ADR-024 的库选型保证 |
| N8 DRY | ADR-007；宿主 go.mod 零协议依赖断言 |
| N13 能力声明二分 | ADR-013 + manifest 能力声明 + 宿主按声明装配（04 §4）；已声明即进入执行 |
| N16 错误原样保真 | ADR-028：`code` 表类别、`message` 原文透传 |
| N17 Library-First | ADR-024 + ADR-011（唯一自研例外） |
