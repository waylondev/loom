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

## 3. 插件 Manifest

**权威形态是运行期 manifest**：宿主执行 `loom-plugin-<kind>-<driver> validate` 取得一段 JSON（`registry.ReadManifest`）：

```json
{
  "kind": "db",
  "driver": "postgres",
  "version": "0.2.0",
  "sdk_version": "0.1.0",
  "capabilities": ["db.query", "db.write", "db.schema"],
  "config_schemas": {
    "db.query": {
      "type": "object",
      "required": ["sql"],
      "properties": {
        "sql":   { "type": "string" },
        "limit": { "type": "integer", "default": 100 }
      }
    }
  }
}
```

**规范条款**：

1. `capabilities`：能力名清单，格式 `<kind>.<name>`（条款 6）。声明什么，宿主才装配什么（N13）；未声明 → `SERVICE_NOT_AVAILABLE`(4)。
2. **能力声明不承载授权**：`capabilities` 只说明"这个插件能做什么"，不说明"当前是否允许做"。manifest 中**没有** `readOnly`、`guard` 之类的授权字段——授权归目标系统（ADR-027）。
3. `sdk_version`：SemVer 约束（`0.x` 要求全等），宿主启动时静态校验 + 握手时运行时核对（防 manifest 陈旧）。
4. `config_schemas`（ADR-016）：`capability → draft-07 JSON Schema`，定义**入参**契约；宿主 `loom schema <service>` 据此合成 `properties`/`required`。不声明 = 向后兼容（省略 `properties`）。**出参**由宿主从 SDK 结果类型**反射推导**（ADR-031），插件不重复声明出参（03 §4.2）。
5. **保留 flag（ADR-009）**：`--instance`/`--timeout`/`--wait`/`--output`/`--help`/`-h` 为宿主保留字；`configSchema` 属性不得同名（冲突 → 拒绝加载，exit 2）。
6. **能力名格式（ADR-013 机制化校验）**：`capabilities` 每个条目必须是 `<kind>.<name>`，且前缀等于 manifest 的 `kind`——`db` 插件只能声明 `db.*`。宿主**不按已知能力名枚举拒绝新能力**：新 kind/能力（`nosql.query`、`cache.get`…）只要格式合法 + 前缀正确即可加载，走同一条执行路径（08 §2.1 / ADR-020）。
7. `plugin.yaml`（作者侧工程文件，`loom plugin init` 生成，M4）：`apiVersion/kind/driver/binary/version/sdkVersion/description/capabilities` 的 YAML 形态，`plugin build` 时折算进运行期 manifest。同样**没有** `readOnly`/`guard` 字段。

## 4. 接口：读写分离（SDK 定义）

> **接口拆分原则（N13/H4）**：读能力与写能力是**不同 Go 接口**。插件实现读接口即编译通过；写接口为**独立可选接口**，SDK `Serve` 用**类型断言**探测插件是否实现，未实现则宿主不装配对应写服务（`SERVICE_NOT_AVAILABLE`）。Go 接口不存在"可选方法"，故不得把写方法并进读接口。

### 4.1 DB 插件

```go
// 读接口（DBQuery）：必实现
type DBQuery interface {
    Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error // 每 instance 独立连接（ADR-010）
    Query(ctx context.Context, req types.QueryRequest) (*types.QueryResult, error) // req 含 SQL/InstanceID
    Schema(ctx context.Context, req types.SchemaRequest) (*types.SchemaResult, error)
    Close(ctx context.Context, instanceID string) error
}

// 写接口（DBWrite）：可选（N13）——未实现则宿主不装配 db.write
type DBWrite interface {
    Write(ctx context.Context, req types.WriteRequest) (*types.WriteResult, error)
}
```

- `Connect` 以 `instanceID` 区分连接；每一 instance 一份 `ConnConfig`；同一进程内多个 instance 互不串连（ADR-010）。
- **`types.WriteRequest` 只有一个 `SQL string` 字段**（ADR-027）：调用方原始输入，插件**原样**交给驱动执行。

  | 字段 | 语义 | 插件责任 |
  |---|---|---|
  | `SQL string` | 调用方原始 SQL/命令文本 | **整串一次下发**（`Exec`/`Do`），不切分、不改写、不自行包事务 |

  宿主不切分 SQL：`CREATE TRIGGER … BEGIN …; … END`、多语句脚本、显式 `BEGIN…COMMIT` 全部由驱动/服务端解释，与 `psql`/`sqlite3` 一致（`db-file`/`db-postgres` 因此使用 simple protocol）。

  **`affected` 是该次执行在目标系统中造成的变更行数**：多语句为各语句之和，级联/触发器副作用是否计入由数据库语义决定（SQLite `total_changes()` 计入，PG `CommandTag` 只计顶层语句）。插件必须取真实总量——**不得只取最后一条语句的计数**（`database/sql` 的 `RowsAffected()` / `conn.Exec` 的 tag 在多语句时只保留最后一条，是两个驱动都要绕开的坑）。无法取得时给 0，不猜。

- **`Schema` 返回表/视图清单 + 列定义（ADR-036）**：`SchemaResult.Tables` 里每个 `Table` 带 `Columns []Column`（`Column{Name, Type}`）。列名与类型取自目标系统自身元数据（SQLite `PRAGMA table_info`、PG `information_schema.columns`），**不做跨引擎归一化**——类型是原生的（`TEXT` / `INTEGER` / `character varying`），语义归驱动。后端无列概念（如 Redis 的 key）时 `Columns` 留空，agent 仍可用 `name`+`kind` 定位。这是「完整 DB 客户端」自省能力的关键：agent 拿 `db.schema` 就能知道列类型，不必再猜或额外 `SELECT * LIMIT 0`。

- **`types.ConnConfig` 的字段与来源（ADR-018）**：

  | 字段 | 内容 | 来源 |
  |---|---|---|
  | `DSN` | 连接串（db/mq 必需；file 缺省为 `root`） | `instance.config.dsn`，或 `credentials.dsn` 解析值（后者优先） |
  | `Params` | 开放键值表：`instance.config` 全部键的**平面化**字符串（标量原样、`[]` 以 `,` 连接、嵌套用 JSON）+ `credentials` 解析值同名并入 + file 类的 `root` | 宿主组装，插件按键名取用（`brokers`/`host`/`port`/`user`/`root`/`sslmode`…） |
  | `Timeout` | 命令级超时上限 | CLI `--timeout`（ADR-010） |

- **`Params` 是宿主→插件的唯一配置通道**：宿主不认识 `brokers`/`sslmode` 这类键名（保持"零驱动感知"），插件缺键时应 **fail-closed** 报 `CONNECT_FAILED`/`BAD_ARGUMENT`，**不得**改从环境变量取值（违反 T9 最小环境，插件也拿不到）。
- **凭据值的可见面**：`instance.config` 中形如 `env:VAR` / `file:path` / `keyring:name` 的值（05 §3.2 内联引用的写法）由**宿主**在组装 `ConnConfig` 时解析为明文；明文只进入本次 RPC 报文，**绝不**进插件 `cmd.Env`（T9）。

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

- **消费位置由入参决定（ADR-035）**：`ConsumeRequest.Group`（消费组，走 broker 组位置）与
  `Offset`（`*int64` 显式绝对起点）由调用方给、插件透传，插件**不替调用方选 offset/group 路线**；
  两者都未给则用驱动默认最早。`ConsumeResult.NextOffset` 回传**不透明游标**（本批末条 +1 / 空批回显
  起点 / 未指定 -1），供调用方作为下一次 `Offset` 续读——宿主不解释该值含义（同 `file.open --offset`）。

### 4.3 文件插件

```go
// 读接口（FileRead）：必实现
type FileRead interface {
    Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error  // cfg 含 root（见下）
    List(ctx context.Context, req types.ListRequest) (*types.ListResult, error)
    Open(ctx context.Context, req types.OpenRequest) (*types.ReadResult, error)  // 从 req.Offset 起读一块（≤ req.MaxBytes）
    Close(ctx context.Context, instanceID string) error
}

// 写接口（FileWrite）：可选（N13）——未实现则不装配 file.write/file.delete
// 注意 Write 的入参是 FileWriteRequest（带 Data []byte），不是 db 的 WriteRequest
type FileWrite interface {
    Write(ctx context.Context, req types.FileWriteRequest) (*types.WriteResult, error)
    Delete(ctx context.Context, req types.DeleteRequest) (*types.EmptyResult, error) // 结果由宿主补 DeleteResult{deleted:true}
}
```

- **二进制安全（ADR-031）**：`ReadResult.Data` / `Msg.Key` / `Msg.Value` 是 `[]byte`，进信封时按 Go 的 JSON 惯例编码为 **base64 字符串**。插件侧照原样返回字节，**不要**自行转成字符串——由 `[]byte` 到文本的转换会把二进制静默换成 U+FFFD。

- **分块续读（ADR-033）**：`OpenRequest` 有 `offset`（起始字节偏移）与 `max_bytes`（**单块**上限）。插件须把 `offset` 交给三方库定位（如 `sftp.File.Seek`），再从该处读一块；未读完置 `trunc:true`，并回显 `ReadResult.offset` = 本次起始偏移。**单块上限是吞吐参数，不是能力上界**——任意大小的文件靠调用方以 `offset + len(data)` 翻页读完。默认 1 MiB，上界 16 MiB。

- **SASL / TLS 归插件（ADR-034）**：连接安全层（Kafka SASL 机制、TLS 校验、CA）是插件知识，宿主源码不出现 `sasl`/`tls` 字样。机制实现取自三方库（`kafka-go/sasl`），插件不复刻；`sasl_password` 里的 `@name` 引用由宿主解析后以明文进入本次 `ConnConfig`。

- **`root` 归属**：`root`（允许访问的根目录）是 **instance config 字段**（`~/.loom/config.yaml` 的 instance 级配置，与 dsn/brokers 同级），不是连接参数也不是能力入参。定义见 05 §1.7。
- **路径安全**：宿主 `internal/pathroot` 对 List/Open/Write/Delete 的目标做根内归一化校验，越界 → `PATH_VIOLATION`(3)（05 §2）；远程符号链接不受本地校验约束，依赖服务端 chroot/jail。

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
5. **不注入任何权限开关**：SDK/插件不得根据宿主给的信息改写连接权限（无 `default_transaction_read_only`、无 `query_only`）——权限来自账号（N4）。
6. deadline 重建 ctx（ADR-010）：请求报文携带宿主 `DeadlineUnixNano`；SDK 服务端用 `context.WithDeadline(context.Background(), deadline)` 重建 ctx 传入插件的 `Query(ctx, …)` 等方法。取消是**软取消**；宿主侧强杀是进程粒度（见 6.4）。
7. 日志前缀：SDK 的 logger 自动加 `[plugin:<kind>-<driver>]`（来自 `meta`）并输出到 stderr。

### 5.1 sdk/testing：插件单测 mock host

- `sdk/testing.Host` 让插件**无真实 loom 宿主**跑单测：挂载实现 → 探测能力 → 调用接口，
  与 `sdk/plugin/serve.go` 的读/写二分（N13）与通配实例路由（ADR-012）**完全同构**。
- 插件测试里 `loomtest.New(map[string]any{"*": impl})` 挂实现，`h.Query/h.Write/h.Consume/…`
  走宿主视角的调用序列；只实现读接口时 `HasDBWrite()==false`、`Write` 返回 `SERVICE_NOT_AVAILABLE`。
- 用途：验证"我的 impl 在宿主眼里行为正确"（接口行为、错误码、读/写边界），
  **不**复刻进程边界/握手/信封（那些由宿主 M1 集成测试覆盖）。
- 使用示例与完整指南见 [plugin-guide.md](plugin-guide.md) §4。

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
| `loom doctor` | 检查 go 版本、插件目录权限、配置权限、keyring 可用性 | — |

**三步走（对外口径）**：
```bash
loom plugin init --kind db --driver mydb     # 1. 模板
# 编辑 plugin.yaml + 实现接口（4.1/4.2/4.3 对应方法）
loom plugin build                             # 2. 构建
loom plugin install                           # 3. 安装 → loom schema 立即可见
```

> 动手向完整指南（含 mock host 单测、常见坑）见 [plugin-guide.md](plugin-guide.md)。

## 8. 与宿主零耦合（N8）+ 插件间完全独立（强制）

- 插件 `go.mod` **只能** require `github.com/loom-cli/loom-sdk`（+ 所需协议驱动），**不得** require 宿主（路径或 module）。
- **插件间零依赖（完全独立）**：每个插件是独立的 Go module（`github.com/loom-cli/loom-plugin-<kind>-<driver>`）与独立二进制，**不得** import 其他插件（module 或包路径）、不得共享状态/全局变量/文件；插件间唯一的交流面是宿主（config/信封），插件彼此不可见、不可调用、不可感知对方存在。删除/替换任一插件不影响其余插件与宿主。
- CI 对插件模块做 import 审查：包路径不得匹配 `cmd/loom` / `internal/*`（宿主内部），亦不得匹配 `loom-plugin-*`（其他插件）。
- SDK 本身不含任何协议驱动；插件自行引入（DRY，N8）。

## 9. 错误码与日志（对插件作者的要求）

- 插件返回 `error`；不自行设计错误码体系（SDK 转译）。需要给出**具体**错误码时用 `types.E(code, msg)`，码值取 03 §3.2 稳定清单，其余情况交给 SDK 转译。
- **错误码跨进程保真（ADR-017）**：net/rpc（gob）只传 error 的**文本**，故 SDK 约定错误文本为 `<CODE>: <message>`；宿主 `sdk/client` 用 `types.DecodeWireError` 还原为 `*PluginError`（未知前缀降级 `GENERIC`）。插件侧**无需做任何事**——照旧 `return types.E(...)` 即保住 code→exit 映射。
- 错误语义要**可判**：连接/握手失败用 `CONNECT_FAILED`，语句执行为失败（约束冲突、类型错误）用 `GENERIC`——不得把语句错误报成连接错误，否则 agent 会按"重试连接"语义处理（ADR-024 实测发现的问题）。
- 禁止写 stdout；日志用 SDK logger（自动前缀到 stderr）。
- 错误消息中禁止包含 DSN/密码（SDK 代脱敏，另见 05 §4.5）。
- 插件不得读写 `~/.loom/` 配置。

## 10. 驱动实现要求：官方/事实标准客户端（ADR-024 / AGENTS §6）

- **插件必须用官方或事实标准客户端连接目标系统**，禁止自研协议实现（如自写 RESP/MySQL 握手/HTTP 分帧）。
  已批准清单见 AGENTS.md §6.2（pgx / go-redis / kafka-go / pkg-sftp / modernc-sqlite）。
- **禁止"本地替代后端"**：插件不得自起内存服务冒充连接（自起空库 + 忽略 `DSN` 会让"能连上"成为假象）。
  测试可用内存服务端，但**生产代码路径只允许真连 `ConnConfig.DSN`**。
- **连接失败必须 fail-closed**：`DSN` 缺失 → `BAD_ARGUMENT`(2)；连不上 → `CONNECT_FAILED`(5)；不得静默降级到本地/默认地址。
- **`WriteRequest.SQL` 整串一次下发**：不切分、不改写、不自行包事务。多语句/复合语句/显式事务
  由驱动与服务端解释；`affected` 取该次执行的**真实变更行数**（多语句为各句之和，含级联副作用与否依库语义），
  不得只取最后一条语句的计数；无法取得时给 0，不猜。
- **错误文本原样保留（N16/ADR-028）**：`error.message` 用驱动/目标系统的原始文本，不加插件名前缀、不"友好化"；
  只允许把 DSN 里的凭据替换为 `***`。类别由 `error.code` 表达（连接失败 `CONNECT_FAILED`，语句失败 `GENERIC`）。
- 若确实需要自研（无库可用），须按 AGENTS.md §6.1 在 `docs/02` 立 ADR 并登记否决候选。