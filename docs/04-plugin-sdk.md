# loom 插件 SDK 规范（第三方集成契约）

- 状态：正式（Ratified）。第三方插件必须以本文件为权威；SDK 实现（[08](08-implementation.md) §6）必须逐条落实。
- 覆盖需求：F4、F5、F11、N5、N8、N13、F10。
- 规范性语言：RFC 2119。

---

## 1. 插件是什么

插件是一个**独立可执行文件**（子进程），实现 loom-sdk 定义的窄接口，通过 go-plugin（net/rpc）与宿主通信。一个插件进程可服务多个 instance：宿主在进程内按 `plugin:instance` 注册独立 go-plugin 服务对象，每个 instance 持有**独立连接**与**独立 ConnConfig**（ADR-010）；RPC 请求结构携带 `InstanceID` 路由键。

## 2. 二进制命名与发现

```
loom-plugin-<kind>-<driver>[.exe]        # Windows 自动加 .exe
```

- `<kind>` ∈ { `db`, `mq`, `file` }（本版本；未来扩展需 ADR）
- 示例：`loom-plugin-db-postgres`、`loom-plugin-mq-kafka`、`loom-plugin-file-sftp`
- **测试专用 kind**：`echo`（`loom-plugin-echo`）仅用于 M1 打通链路与 golden 比对，不属于正式 kind，不参与生态能力定义（08 M1）。
- 发现目录（优先级）：配置 `plugin_dirs` > `~/.loom/plugins/` > 宿主同目录 `plugins/`
- 目录内每个插件带 `plugin.yaml`（与二进制同目录）；`loom plugin install` 负责校验、复制、登记 `~/.loom/plugins/index.json`
- **宿主只扫描 `loom-plugin-*` 前缀的可执行文件**；不做 `.so` 加载（E3）

## 3. 插件 Manifest（plugin.yaml）

```yaml
apiVersion: loom/v1
kind: db
driver: postgres
binary: loom-plugin-db-postgres
version: 1.2.0
sdkVersion: ">=1.0.0 <2.0.0"
description: "PostgreSQL database plugin"
capabilities:
  - service: "db.query"            # 能力名（同一能力可被宿主实例化为多个 instance）
    readOnly: true                 # SDK 定义的只读能力
    guard:                         # 宿主守卫取值声明（守卫从哪个参数取 SQL 文本）
      sqlParam: "sql"              # 必填（含 SQL 语句的能力）；守卫解析该参数并按 05 §1 分类
      dialect: "generic"           # 可选；db 能力文法方言（ADR-013）：generic/postgres/mysql/oracle/redis
                                   #   缺省 generic（向后兼容，fail-closed）；redis 表示命令文法而非 SQL
    configSchema:                  # 该能力入参 JSON Schema（draft-07）→ 供 loom schema
      type: object
      required: [sql]
      properties:
        sql: { type: string }
        limit: { type: integer, default: 100 }
  - service: "db.schema"
    readOnly: true
    configSchema: { type: object, properties: {} }   # 无 SQL 参数 → 不需 guard 声明
  # 写能力（独立声明，见 §4）：
  - service: "db.write"
    readOnly: false                # 写能力
    guard: { sqlParam: "sql" }     # 写语句同样经守卫分类 → 与策略 operations 比对（05 §1.1）
    configSchema:
      type: object
      required: [sql]
      properties:
        sql: { type: string }
```

**规范条款**：
1. `readOnly: true` 的能力为**读能力**（Agent 可无策略调用）；`readOnly: false` 为**写能力**（默认拒绝，需写策略放行，ADR-008/N13）。
2. `readOnly` 只是**能力声明**，供宿主与 Agent 了解意图；真正的守卫在宿主（N5）。
3. `sdkVersion` 用 SemVer 约束（`>=1.0.0 <2.0.0`），宿主启动时静态校验 + 握手时运行时核对（防 manifest 陈旧）。
4. `configSchema` 必须能被**宿主进程**执行 JSON Schema 校验（draft-07 子集：type/required/properties/items/enum/const 等，见 08 §4）。`configSchema` 定义**入参**结构；**出参（`output`）由 SDK 类型（如 `types.QueryResult`）经 `loom schema` 合成，插件不重复声明**（03 §4.2 锚点）。
5. `guard.sqlParam`：宿主据此定位 SQL 文本参数并做守卫分类（05 §1.1）。含 SQL 语句的能力**必须**声明它，未声明的 SQL 参数将被守卫视为"无法判定"而 fail-closed（防参数改名走私）；无 SQL 的能力（如 `db.schema`、MQ/File）不需声明。
6. `guard.dialect`（ADR-013）：db 能力声明的**文法方言**，取值 `generic`/`postgres`/`mysql`/`oracle`/`redis`。缺省 `generic`（fail-closed，向后兼容）。`redis` 表示该能力入参是 **Redis 命令**而非 SQL，守卫对 `sqlParam` 指向的参数按 Redis 白名单/拒绝表逐行分类（05 §1.3）；`db.schema`（无命令入参）不受影响。**写策略词表随方言联动（ADR-015）**：策略 `operations` 允许的值集合 = `guard.WriteOps()`（SQL 写动词 ∪ Redis 写命令，单一来源），新方言的写动词扩展分类器即自动进入策略词表，宿主 policy 零改动。任何新文法（MongoDB 查询 DSL、Cassandra CQL 等）需扩展枚举与分类器并走 ADR。
7. **能力名格式（ADR-013 机制化校验）**：`capabilities` 每个条目必须是 `<kind>.<name>`，且**前缀等于 manifest 声明的 `Kind`**——`db` 插件只能声明 `db.*`（`db.query`/`db.write`/`db.schema`…），`mq` 插件只能声明 `mq.*`，依此类推。宿主 `registry.Validate` **不按已知能力名枚举拒绝新能力**：新增 kind/能力（`nosql.query`、`cache.get`…）只要格式合法 + 前缀归属正确即可通过加载；是否具备宿主处理链路属 ADR-014（注册表驱动装配）。格式上两个段均非空、只含 `[a-z0-9._-]`、`.` 恰好一个；违规（如 `dbquery`、`query`、`mq:consume`、`db.run` 却声明 `Kind: db`）→ 拒绝加载。
8. **保留 flag（ADR-009）**：`--instance`/`--timeout`/`--wait`/`--output`/`--help`/`-h` 为宿主保留字；插件 `configSchema` 属性**不得**与之同名。manifest 校验时冲突 → 拒绝加载（宿主退出码 2，BAD_ARGUMENT 变体）。能力语义时限（如 consume 的等待窗）用宿主保留语义的次选名（如 `wait`）或自定义名，但不能占用 `--timeout`、`--instance`。
9. **`config_schemas` 顶层 map（ADR-016）**：除内嵌 `configSchema`（plugin.yaml 形态，M4 `plugin init` 生成时用）外，**运行时 manifest（`validate` 子命令输出的 JSON）以顶层 `config_schemas` map 声明入参契约**：`capability → draft-07 JSON Schema 对象`。宿主 `loom schema <service>` 据此合成 `properties`/`required`（§4.2 锚点 03）；`registry.Validate` 校验：声明的每个能力名必须也在 `capabilities` 里（防幽灵 schema）、值必须是合法 JSON 对象；**不声明 = 向后兼容**（旧插件省略 `properties`，`$schema`/`output`/`readonly` 仍输出）。宿主**不执行** JSON Schema 语义校验（校验库留 M5 决策）。

## 4. 接口：读写分离（SDK 定义）

> **接口拆分原则（N13/H4）**：读能力与写能力是**不同 Go 接口**。插件实现读接口即编译通过；写接口为**独立可选接口**，SDK `Serve` 用**类型断言**探测插件是否实现，未实现则宿主不装配对应写服务（`SERVICE_NOT_AVAILABLE`）。Go 接口不存在"可选方法"，故不得把写方法并进读接口。

### 4.1 DB 插件

```go
// 读接口（DBQuery）：必实现
type DBQuery interface {
    Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error // 每 instance 独立连接（ADR-010）
    Query(ctx context.Context, req types.QueryRequest) (*types.QueryResult, error) // req 含 SQL/limit/InstanceID
    Schema(ctx context.Context, req types.SchemaRequest) ([]types.Table, error)
    Close(ctx context.Context, instanceID string) error
}

// 写接口（DBWrite）：可选（N13）——未实现则宿主不装配 db.write
type DBWrite interface {
    Write(ctx context.Context, req types.WriteRequest) (*types.WriteResult, error)
}
```

- `Connect` 以 `instanceID` 区分连接；每一 instance 一份 `ConnConfig`（含各自 `WriteAllowed`）；同一进程内多个 instance 互不串连（ADR-010）。
- **`types.WriteRequest` 的字段（ADR-022）**：

  | 字段 | 语义 | 插件责任 |
  |---|---|---|
  | `SQL string` | 调用方原始输入（审计/错误消息用） | 仅用于展示，**不要**据此切分后执行 |
  | `Statements []string` | 宿主守卫**已放行**的语句序列（切分、分类、过策略的同一份） | 非空时**按序逐条执行**（同一事务、累加 `affected`）；**不得重新切分/增删/重排** |

  非空 `Statements` 是常态（宿主总会填）；为空仅用于兼容旧宿主，此时回退 `SQL` 单串。
  该字段的存在使「守卫判定的语句集 == 插件执行的语句集」成为协议级保证，而不是靠两边切分器"碰巧一致"。

- `types.ConnConfig` 含 `WriteAllowed bool`（宿主计算的策略结果，见 ADR-005）。**这是插件感知"当前是否放行写"的唯一通道**，且是宿主给予的结论（判定过程与输入对插件不可见——N5 语义）。
- **`types.ConnConfig` 的字段与来源（ADR-018）**：

  | 字段 | 内容 | 来源 |
  |---|---|---|
  | `DSN` | 连接串（db/mq 必需；file 缺省为 `root`） | `instance.config.dsn`，或 `credentials.dsn` 解析值（后者优先） |
  | `Params` | 开放键值表：`instance.config` 全部键的**平面化**字符串（标量原样、`[]` 以 `,` 连接、嵌套用 JSON）+ `credentials` 解析值同名并入 + file 类的 `root` | 宿主组装，插件按键名取用（`brokers`/`host`/`port`/`user`/`root`/`sslmode`…） |
  | `WriteAllowed` | 宿主策略结论 | guard + policy（ADR-005） |
  | `Timeout` | 命令级超时上限 | CLI `--timeout`（ADR-010） |

- **`Params` 是宿主→插件的唯一配置通道**：宿主不认识 `brokers`/`sslmode` 这类键名（保持"零驱动感知"），插件缺键时应 **fail-closed** 报 `CONNECT_FAILED`/`BAD_ARGUMENT`，**不得**改从环境变量取值（违反 T9 最小环境，插件也拿不到）。
- **凭据值的可见面**：`instance.config` 中形如 `env:VAR` / `file:path` / `keyring:name` 的值（05 §3.2 内联引用的写法）由**宿主**在组装 `ConnConfig` 时解析为明文；明文只进入本次 RPC 报文，**绝不**进插件 `cmd.Env`（T9）。
- **守卫交互**：宿主读取 manifest `guard.sqlParam` 取值，经 AST 分类器判定后，将 `WriteAllowed=false/true` 写入该 instance 的 `ConnConfig`。插件不得自行从 SQL 判断是否可写。

### 4.2 MQ 插件

```go
// 读接口（MQConsume）：必实现
type MQConsume interface {
    Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error
    Consume(ctx context.Context, req types.ConsumeRequest) (*types.ConsumeResult, error)  // 一次性有界（ADR-009）
    Close(ctx context.Context, instanceID string) error
}

// 写接口（MQPublish）：可选（N13）——未实现则宿主不装配 mq.publish
type MQPublish interface {
    Publish(ctx context.Context, req types.PublishRequest) (*types.PublishResult, error)
}
```

### 4.3 文件插件

```go
// 读接口（FileRead）：必实现
type FileRead interface {
    Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error  // cfg 含 root（见下）
    List(ctx context.Context, req types.ListRequest) (*types.ListResult, error)
    Open(ctx context.Context, req types.OpenRequest) (*types.ReadResult, error)  // 内容默认截断/限量
    Close(ctx context.Context, instanceID string) error
}

// 写接口（FileWrite）：可选（N13）——未实现则宿主不装配 file.write/file.delete
type FileWrite interface {
    Write(ctx context.Context, req types.WriteRequest) (*types.WriteResult, error)
    Delete(ctx context.Context, req types.DeleteRequest) (*types.Result, error)
}
```

- **`root` 归属**：`root`（允许访问的根目录）是 **instance config 字段**（`~/.loom/config.yaml` 的 instance 级配置，与 dsn/brokers 同级），不是连接参数也不是能力入参。定义见 05 §1.7。
- **路径安全**：宿主 guard 层对 List/Open/Write/Delete 的目标做根内归一化校验（05 §1.7）；远程符号链接不受本地校验约束，依赖服务端 chroot/jail（05 §1.7）。

### 4.4 `Connect` 的统一语义（三种 kind 共用同一 RPC）

- 三种 kind 的连接语义不同（db 建连接 / mq 建 client / file 建 SSH+SFTP 会话），但对宿主是**同一个** `Plugin.Connect` RPC：请求带 `InstanceID` + `ConnConfig`，实现由 SDK **按插件自身 `meta.Kind` 分派**到 `db` / `mq` / `file` 实现集（插件作者无需感知，也不会拿到别的 kind 的实现集）。
- **`Connect` 是连接型能力的前置，不是协议固定步骤**：db/mq/file 命令必须 `Connect`；`echo`（测试 kind）没有连接语义，宿主侧跳过这一步（08 §2.1 L5）。宿主不会为 echo 调用 Connect，插件也不需要为它实现空 `Connect`。
- `Connect` 必须**幂等可重入**（重复调用先释放旧句柄）：宿主按 instance 复用进程，超时硬取消后会重建。

## 5. SDK 职责（插件作者不用写的部分）

`plugin.Serve(&meta, map[string]any{...})` 一行完成（`meta` 提供 kind/driver/版本——SDK 据此生成日志前缀与握手元数据，插件二进制无需自省 manifest 路径，L5）：

1. gRPC/netrpc 服务注册与生命周期（基于 hashicorp/go-plugin）。
2. **stdout 保护（顺序关键，H8）**：Serve 内**先捕获真实 fd1**（`fd1 := os.NewFile(1, "stdout")`），把它交给 go-plugin 的握手输出——net/rpc 握手的 magic-cookie 行与监听地址行**必须写真实 stdout（fd1）**，宿主从 StdoutPipe 读取；**随后**才把包级 `os.Stdout` 重定向到 stderr，保护应用层输出。顺序颠倒会掐断握手，插件起不来（08 M1 有 stdout 混沌测试）。
3. Handshake 与版本协商：静态（manifest）+ 运行时版本交换（SDK 版本 → 宿主比对）。
4. 结构化错误封装：插件返回 `error` → SDK 转 `types.PluginError{Code, Message}` 跨进程回传（SDK 内置 `E_*` 常量对应 §3.2 稳定 code）。
5. **连接级只读强制**：依据 `cfg.WriteAllowed`，DB 插件在 Connect 时施加连接参数（PG `options=-c default_transaction_read_only=on` 等，见 05 §1.5）。
6. deadline 重建 ctx（ADR-010）：请求报文携带宿主 `DeadlineUnixNano`；SDK 服务端用 `context.WithDeadline(context.Background(), deadline)` 重建 ctx 传入插件的 `Query(ctx, …)` 等方法。取消是**软取消**；宿主侧强杀是进程粒度（见 6.4）。
7. 日志前缀：SDK 的 logger 自动加 `[plugin:<kind>-<driver>]`（来自 `meta`）并输出到 stderr。

## 6. 插件生命周期（宿主管理）

```
discovered → manifest 校验通过 → spawned（进程拉起）→ handshake（版本协商）
   → ready → serving requests
   → crash（子进程退出）→ backoff（指数退避，最大 30s）→ respawn
   → 宿主优雅退出 → 通知 Close → 进程退出
```

- 宿主对每个 `plugin` 启动一个进程；进程内按 `plugin:instance` 注册独立 go-plugin 服务对象（ADR-010）。进程在宿主生命周期内保持（请求期间与空闲均不回收），直到宿主优雅退出或崩溃后按退避重启。空闲回收列为未来优化，不在本版本。
- 崩溃恢复：`PLUGIN_CRASHED`(4) 信封 + stderr 记录崩溃原因 + 退避重启（F9/N6）。
- 优雅退出（N14）：宿主收到 SIGINT/SIGTERM → 停止接收新命令 → 通知所有插件 `Close` → 释放 → 退出 0。
- **6.4 超时与取消（ADR-010 权威定义）**：
  - 宿主命令超时（默认 30s，上限 300s）到达 → 宿主向插件发 `Cancel{InstanceID}`（软取消，SDK 端 ctx 取消）；
  - 插件未在宽限期（默认 2s）内返回 → 宿主**关闭该插件进程连接**（硬取消，进程粒度）——同一进程上其他 instance 的在途调用会一并中断（影响面 = 该插件进程，文档明示）；
  - 插件若需要 instance 间完全隔离，可自行把每个 instance 部署为独立进程（插件方选择）；宿主不承诺同进程隔离。

## 7. 生态工具：loom plugin 子命令

| 命令 | 行为 | 校验 |
|---|---|---|
| `loom plugin init --kind db --driver mydb [--dir ./mydb]` | 生成 plugin.yaml + `go.mod` + `main.go` 骨架（含 mock 连接与测试） | 生成后立即 `go vet` 通过 |
| `loom plugin build [--dir ./mydb]` | 构建出 `loom-plugin-db-mydb[.exe]`（CGO_ENABLED=0，-ldflags -s -w） | 产物命名合法、体积有上限告警 |
| `loom plugin install [--dir ./mydb]` | 校验 manifest → 复制二进制到插件目录 → 写 `~/.loom/plugins/index.json` | sdkVersion 匹配、二进制可执行、capabilities 合法 |
| `loom plugin uninstall <plugin>` | 从目录与 index 移除 | — |
| `loom status` | 展示插件发现/加载/存活/版本/健康 | — |
| `loom doctor` | 检查 go 版本、插件目录权限、策略文件权限、keyring 可用性 | — |

**三步走（对外口径）**：
```bash
loom plugin init --kind db --driver mydb     # 1. 模板
# 编辑 plugin.yaml + 实现接口（4.1/4.2/4.3 对应方法）
loom plugin build                             # 2. 构建
loom plugin install                           # 3. 安装 → loom schema 立即可见
```

## 8. 与宿主零耦合（N8）+ 插件间完全独立（强制）

- 插件 `go.mod` **只能** require `github.com/loom-cli/loom-sdk`（+ 所需协议驱动），**不得** require 宿主（路径或 module）。
- **插件间零依赖（完全独立）**：每个插件是独立的 Go module（`github.com/loom-cli/loom-plugin-<kind>-<driver>`）与独立二进制，**不得** import 其他插件（module 或包路径）、不得共享状态/全局变量/文件；插件间唯一的交流面是宿主（config/信封/写策略），插件彼此不可见、不可调用、不可感知对方存在。删除/替换任一插件不影响其余插件与宿主。
- CI 对插件模块做 import 审查：包路径不得匹配 `cmd/loom` / `internal/*`（宿主内部），亦不得匹配 `loom-plugin-*`（其他插件）。
- SDK 本身不含任何协议驱动；插件自行引入（DRY，N8）。

## 9. 错误码与日志（对插件作者的要求）

- 插件返回 `error`；不自行设计错误码体系（SDK 转译）。需要给出**具体**错误码时用 `types.E(code, msg)`，码值取 03 §3.2 稳定清单，其余情况交给 SDK 转译。
- **错误码跨进程保真（ADR-017）**：net/rpc（gob）只传 error 的**文本**，故 SDK 约定错误文本为 `<CODE>: <message>`；宿主 `sdk/client` 用 `types.DecodeWireError` 还原为 `*PluginError`（未知前缀降级 `GENERIC`）。插件侧**无需做任何事**——照旧 `return types.E(...)` 即保住 code→exit 映射。
- 错误语义要**可判**：连接/握手失败用 `CONNECT_FAILED`，语句执行为失败（约束冲突、类型错误）用 `GENERIC`——不得把语句错误报成连接错误，否则 agent 会按"重试连接"语义处理（ADR-024 实测发现的问题）。
- 禁止写 stdout；日志用 SDK logger（自动前缀到 stderr）。
- 错误消息中禁止包含 DSN/密码（SDK 代脱敏，另见 05 §4.5）。
- 插件不得读写 `~/.loom/` 配置或写策略文件。

## 10. 驱动实现要求：官方/事实标准客户端（ADR-024 / AGENTS §6）

- **插件必须用官方或事实标准客户端连接目标系统**，禁止自研协议实现（如自写 RESP/MySQL 握手/HTTP 分帧）。
  已批准清单见 AGENTS.md §6.2（pgx / go-redis / kafka-go / pkg-sftp / modernc-sqlite）。
- **禁止"本地替代后端"**：插件不得自起内存服务冒充连接（曾发生：db-redis 用 `miniredis` 自起空库并忽略 `DSN`，
  对外表现为"能连 Redis"但实际未拨号）。测试可用内存服务端，但**生产代码路径只允许真连 `ConnConfig.DSN`**。
- **连接失败必须 fail-closed**：`DSN` 缺失 → `BAD_ARGUMENT`(2)；连不上 → `CONNECT_FAILED`(5)；不得静默降级到本地/默认地址。
- **按 `WriteRequest.Statements` 逐条执行（ADR-022）**：非空时按序执行、同一事务、累加 `affected`；
  空时回退 `SQL` 单串（兼容旧宿主）。**不得自行重新切分语句**——切分是宿主职责（否则判定集 ≠ 执行集）。
- 若确实需要自研（无库可用），须按 AGENTS.md §6.1 在 `docs/02` 立 ADR 并登记否决候选。