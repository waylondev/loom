# loom 实现细节（模块布局 · 接口草案 · M1–M5 验收）

- 状态：正式（Ratified）。**后续编码唯一施工依据**；任何偏离先走 ADR + N12 文档同步。
- 覆盖需求：全部（本文件是 00–07 的具体化）。

---

## 1. 模块布局（go.work 多模块，ADR-007）

```
loom/
├── go.work                  # use . ./sdk ./plugins/*
├── go.mod                   # module github.com/waylondev/loom；require loom-sdk（唯一共享类型源，ADR-007）
├── cmd/loom/main.go         # 入口：解析 → 路由 → 信封
├── internal/
│   ├── cli/                 # Cobra 命令树 + **唯一执行路径**（session.go：L1–L5）
│   ├── config/              # config.yaml 加载与校验（instances / plugins / credentials）
│   ├── registry/            # 插件发现、manifest 校验（能力名格式/保留 flag/config_schemas）
│   ├── runtime/             # 自研 go-plugin wire 客户端（spawn/handshake/退避/优雅关闭/强杀）
│   ├── pathroot/            # 声明式路径边界（root 内归一化 + 越界判定，05 §2）
│   ├── envelope/            # JSON 信封写出、退出码常量、脱敏
│   ├── credentials/         # env:/file:/keyring: 解析（zalando/go-keyring）、最小环境（05 §3）
│   └── audit/               # 审计 JSONL + prev_hash 链 + verify（05 §4）
├── sdk/
│   ├── go.mod               # module github.com/waylondev/loom/sdk
│   ├── plugin/              # Serve(meta, map)、handshake、stdout 保护、错误封装
│   ├── types/               # ConnConfig/QueryResult/PluginError/Consume/Publish/File 类型
│   └── testing/             # mock host / mock plugin（M4）
├── plugins/                 # 各独立 module：echo（测试 kind）、db-file、db-postgres、db-redis、mq-kafka、file-sftp
├── docs/
└── testdata/golden/         # version.json / echo.json
```

> **没有 `internal/guard` 与 `internal/policy`。** 授权归目标系统（ADR-027）；宿主只剩"声明式边界"（`pathroot` + 能力声明二分）。

## 2. 宿主内部关键接口草案（Go）

```go
// internal/envelope
type Envelope struct {
    EnvelopeVersion int    `json:"envelope_version"` // 信封代数（ADR-050；当前恒为 1）
    OK       bool         `json:"ok"`
    Command  string       `json:"command"`
    Instance string       `json:"instance"`
    Plugin   string       `json:"plugin"`
    Result   any          `json:"result"`
    Warnings []string     `json:"warnings"`          // 永不 omitempty；无告警时 []
    Error    *EnvError    `json:"error"`
    Metrics  Metrics      `json:"metrics"`
    ExitCode int          `json:"exit_code"`         // 恒等于进程退出码（永不 omitempty）
}
type EnvError struct { Code, Message string }   // Message = 目标系统/驱动原文（N16）
type Metrics struct { DurationMs int64 `json:"duration_ms"` }

// internal/runtime
type Procs struct{ /* map[pluginID]*Client；每 Client 内注册 instance 服务对象（ADR-010） */ }
func (p *Procs) Call(ctx context.Context, pluginID, instanceID, svc string, in any) (any, error)
// Call 内部：报文注入 InstanceID + DeadlineUnixNano；软取消 Cancel；宽限 2s 后 kill 进程（04 §6.4）

// internal/pathroot —— 唯一的"边界"，声明式，不含任何语义判定
func Within(root, p string) (string, error)   // 归一化 + 越界 → error（映射 PATH_VIOLATION）
```

> **宿主没有任何"判断这条 SQL/命令能不能执行"的函数。** 这是结构性的：函数不存在，就不会被重新加回来。

## 3. SDK 接口草案（对外，04 §4 的 Go 落地）

```go
// sdk/types —— 协议级契约（ADR-041 元驱动：只承载路由键、连接描述符、通用 Invoke 信封、错误协议）
type ConnConfig struct {
    DSN     string
    Params  map[string]string
    Timeout time.Duration
}
type InstanceRequest struct { InstanceID string; DeadlineUnixNano int64 }
type InvokeRequest struct {
    InstanceRequest
    Capability string         // 能力名（如 "db.query"）
    Params     map[string]any // 能力入参（键名与 manifest 入参 schema 一致）
}
type InvokeResult struct { Result any } // 任意 JSON 友好值（形状由 output_schemas 自述）
type PluginError struct { Code ErrorCode; Message string }

// 唯一的插件能力实现接口（ADR-041）
type Handler interface {
    Connect(ctx context.Context, instanceID string, cfg ConnConfig) error
    Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error)
    Close(ctx context.Context, instanceID string) error
}

// sdk/plugin
func Serve(meta Meta, impls map[string]any) // 类型断言探测 Handler；未实现则拒绝注册
```

> **ADR-041 元驱动**：旧的每能力强类型 struct（`QueryRequest/WriteRequest/SchemaRequest/ListRequest/ConsumeRequest/PublishRequest/…`）与每 kind 一族接口（`DBQuery/DBWrite/MQConsume/MQPublish/FileRead/FileWrite/Cache`）**全部删除**。能力从「编译期代码」变为「manifest 自述数据」：入参/出参 schema 由插件 manifest（`config_schemas` + `output_schemas`）自述，运行时经通用 `Invoke` 以 `map[string]any` 承载，插件侧按 `capability` 分派。`SDKVersion = "0.2.0"`（ADR-041 当时的值；现行 0.3.0，见 ADR-101），旧插件握手时报 `SDK_VERSION_MISMATCH`（不保留迁移兼容代码）。

- **Stdout 物理保护（H8，顺序关键）**：`Serve` 第一行**先捕获** `fd1 := os.NewFile(1, "stdout")` 并交给 go-plugin 握手输出（magic-cookie/监听地址行写 fd1），**然后**才把 `os.Stdout` 重定向到 stderr，最后注册服务。顺序颠倒掐断握手（04 §5）。
- **错误封装**：插件返回 `error` → SDK 转 `PluginError`，线协议编码为 `<CODE>: <message>`；宿主 `types.DecodeWireError` 还原，`typesMsg()` 只取 `Message` 写入信封——**`<CODE>: ` 前缀不进信封**（ADR-017 + ADR-028）。
- **handshake**：首个 RPC `SdkVersion()` → 宿主比对 manifest 范围（04 §3.3）。
- **deadline 重建**：报文携带 `DeadlineUnixNano`；SDK 服务端 `context.WithDeadline` 重建 ctx（ADR-010）。

### 3.1 标准插件流程（一切皆插件 · 宿主零驱动）

所有能力（db / mq / file / echo）共享**唯一一条执行路径**；driver 只是这条流程上的一个实现端点。流程按"宿主可得信息的确定性"分层，**层序即错误优先级**（ADR-020）：

```
L1 newSession   --instance → config.Load → findInstance → parseRef        （只依赖 config）
     → BAD_ARGUMENT(2) / UNKNOWN_INSTANCE(2) / CONFIG_INVALID(2)
L2 本地校验     参数形状（空 sql/topic）/ resolvePath(pathroot.Within)      （只依赖 config，不看插件装没装）
     → BAD_ARGUMENT(2) / PATH_VIOLATION(3)
L3 bind         registry.Find(kind, driver) 定位 loom-plugin-<kind>-<driver>[.exe]
                → registry.ReadManifest（`validate` 子命令：能力名格式、保留 flag、config_schemas、output_schemas、版本）
                → 能力声明二分（声明且实现 → 进入执行；否则 SERVICE_NOT_AVAILABLE）
     → PLUGIN_UNAVAILABLE(4) / SERVICE_NOT_AVAILABLE(4)
L4 payload      请求只装调用方输入 + InstanceID + DeadlineUnixNano
                （**没有** WriteAllowed / Statements / 策略背景 —— 无授权字段可传）
L5 run          runtime.Spawn：最小环境（T9）+ cookie env + 协议行 + yamux/netrpc
                →（连接型能力）RPC Connect → 通用 RPC Invoke（capability + params）
                → SQL/命令**整串**交给驱动
                → 单 JSON 信封（stdout 纯净校验，污染 → PLUGIN_CRASHED）
```

- **没有"L4 方言守卫 + 策略"这一层**（ADR-027）。理由有两层：(a) SQL/Redis 分类器作为安全控制不成立——绕过面无穷，判定集永远追不上执行集；(b) 它制造能力天花板——驱动支持 DDL/过程/维护语句，宿主一刀切拒绝，等于用一层不可靠的解析器换掉一个成熟驱动的全部能力。
- **一致性由"原样下发"保证**：宿主不切分、插件不切分，请求里也不存在语句列表字段——只有 `sql` 字符串入参（能力入参 map 的 `sql` 键）。既然不存在"清单"，就不存在"清单 ≠ 执行集"的缝。真实影响行数由目标系统自己的计数给出（SQLite `total_changes()`、PG 逐条 `CommandComplete`），见 04 §9。
- **为什么 L2 在 L3 之前**：`--path ../../etc/passwd` 是边界判定、`--path ""` 是参数错，结论都不依赖"插件是否已安装"。放到 L3 之后会让 `PLUGIN_UNAVAILABLE`（环境噪声）掩盖 `PATH_VIOLATION`（边界信号）。
- **Connect 是能力族前置，不是协议固定步骤**：db/mq/file 需要显式 `Connect`，echo 无连接语义（`needConnect=false`）；这是 echo 与其它 kind 的唯一差异点。
- 设计约束（高内聚低耦合 / KISS / SOLID / DRY）：`types.Handler` 是唯一能力接口（`sdk/types`）；各步单一职责（registry=发现、pathroot=边界、runtime=进程、envelope=输出、plugin=协议）；跨模块不复制类型；**上述流程只有一个实现**（`internal/cli/session.go`），命令面只提供 flag→params 映射，不得自带 spawn/RPC/信封（ADR-020 ⑤）。能力签名（入参/出参 schema）由插件 manifest 自述（ADR-041），宿主不硬编码能力类型。

## 4. 退出码常量表（03 §3 的 Go 实现）

```go
package envelope
const (
    ExitOK               = 0
    ExitGeneric          = 1   // GENERIC（含目标系统报错）/ CANCELLED
    ExitBadArgs          = 2   // BAD_ARGUMENT / UNKNOWN_INSTANCE / CONFIG_INVALID
    ExitPathDenied       = 3   // PATH_VIOLATION（声明式路径边界）
    ExitPluginUnavailable = 4  // PLUGIN_UNAVAILABLE/SDK_VERSION_MISMATCH/SERVICE_NOT_AVAILABLE/CREDENTIAL_*/PLUGIN_CRASHED
    ExitConnectFailed    = 5   // CONNECT_FAILED
    ExitTimeout          = 6   // TIMEOUT
)
```

- **code→exit 映射（全部，权威实现 `internal/envelope/exit.go`）**：`GENERIC` / `CANCELLED` → 1；`BAD_ARGUMENT` / `UNKNOWN_INSTANCE` / `CONFIG_INVALID` → 2（配置不可解析与「命令/参数不存在」是不同的 code，见 09 §7 #13）；`PATH_VIOLATION` → 3；`PLUGIN_UNAVAILABLE` / `SDK_VERSION_MISMATCH` / `SERVICE_NOT_AVAILABLE`（能力未声明/未实现/kind 不存在，05 §2）/ `CREDENTIAL_NOT_FOUND` / `CREDENTIAL_VERSION_MISMATCH` / `PLUGIN_CRASHED` / `MANIFEST_MISMATCH` → 4；`CONNECT_FAILED` → 5；`TIMEOUT` → 6；`AUTHORIZATION_FAILED` → 7（ADR-066）；未知 code 按 1 兜底。目标系统/驱动的拒绝与语句失败归 `GENERIC` → 1，`message` 为原始报错。
- 路径相关参数错误（路径为空/非法格式）→ exit 2（`BAD_ARGUMENT`），**不是** `PATH_VIOLATION`。

## 5. M1–M5 分阶段（每阶段独立可演示）

### M1 骨架（宿主 + SDK + go-plugin 打通）

- 交付：go.work、host 二进制（`loom version`/`loom schema` 可跑）、sdk Serve、echo 插件、信封、体积记录。
- 验收：
  - [x] `go build -ldflags="-s -w"` 后 `loom version` 输出信封；体积只记录（M1 实测 6,279,168 B；ADR-085 之后不再设门禁，当前见 09 §1）
  - [x] `loom schema` 列出 echo 服务；`loom schema echo.echo` 输出 draft-07（$schema/properties/required/output/instances，ADR-016）
  - [x] `loom status` 显示插件 discovered/ready（生命周期状态机）
  - [x] 信封字段/退出码符合 03；stdout 单行 JSON（测试断言）
  - [x] **stdout 混沌测试（H8/ADR-006）**：echo 插件内写 stdout/slog → 断言不破坏握手与信封唯一性；非 JSON stdout → `PLUGIN_CRASHED`
  - [x] 豁免命令（version/status/plugin/audit/doctor/init/config show/schema）信封 `instance`/`plugin` 为空串
  - [x] Taskfile/Makefile 的 build/test/lint 目标可跑
  - [x] CI：lint + vet + test + build + 依赖方向 + golden

### M2 文件型嵌入式 SQL 库（完整客户端 · 本地验证）

- 交付：`plugins/db-file`（ADR-012：modernc.org/sqlite 纯 Go CGO=0，真实落盘）、`internal/pathroot`、能力声明二分、`config_schemas`。
- 验收：
  - [x] **完整客户端**：`CREATE TABLE` / `INSERT` / `UPDATE` / `DELETE` / `CREATE INDEX` / `DROP TABLE` 全部可执行（无宿主侧拒绝）
  - [x] **复合语句**：`CREATE TRIGGER … BEGIN …; … END` 一次 `Exec` 交给驱动，触发器真实生效（`TestWriteCompoundTrigger`）
  - [x] **多语句**：`INSERT a; INSERT b` 整串下发不切分，`affected` 取**真实变更行数**（SQLite 用同连接 `total_changes()` 前后差值，PG 用 `PgConn().Exec().ReadAll()` 累加 `CommandTag`；`TestWriteMultiStatement` 断言 = 2）
  - [x] **显式事务**：`BEGIN; …; COMMIT` 原样下发
  - [x] **列自省（ADR-036）**：`db.schema` 返回表/视图 + 列定义（SQLite `PRAGMA table_info`，含视图；`TestSchemaColumns` 断言列名+类型按声明顺序）
  - [x] **错误原文保真**：表不存在/主键冲突 → `GENERIC` + 驱动原文（不残留 `db-file: ` 前缀，N16）
  - [x] 宿主侧不存在 `guard.sqlParam` / `dialect` 声明、splitter、classifier 或任何语句判定语料（ADR-027：授权归目标系统）
  - [x] **结构断言**：宿主 `internal/` 无 SQL 解析/分类代码；`ConnConfig` 无授权字段
  - [x] 环境最小化（T9）：`MinimalEnv` 白名单 + cookie；单测断言 `LOOM_*` 与 `PROD_PG_DSN` 不进插件环境
  - [x] 框架收敛（ADR-011/012）：db-file 与 echo 走完全相同的标准插件流程；宿主零驱动

### M3 第一方插件（纯 Go）

- 交付：db-postgres、db-redis、mq-kafka、file-sftp、db-mysql、db-oracle、mq-mqtt。
- 验收：
  - [x] **db-postgres**：pgx v5；`pgx.QueryExecModeSimpleProtocol`（整串 SQL 原样给 PG，与 psql 一致）；无任何只读参数注入（`TestBuildConnConfigSimpleProtocol` 断言）；连接失败 → `CONNECT_FAILED`(5)，语句失败 → `GENERIC`(1) 且 message 为 PG 原文
  - [x] **db-redis**：`redis/go-redis/v9` 真连 `ConnConfig.DSN`（无本地替代后端，ADR-024）；命令按行（redis-cli 批模式）；`affected` = 成功命令条数；权限归 Redis ACL；错误原文透传
  - [x] **mq-kafka**：kafka-go；`Consume` 一次性有界（`MaxMessages`≤1000 + `Wait` 语义时限，ADR-009）；位置**由入参决定、宿主透传**：`--group` 走 broker 组位置（消费后 `CommitMessages`，at-least-once）、`--offset` 走显式绝对起点，两者都未给则 `FirstOffset`；`ConsumeResult.NextOffset` 回传不透明游标（本批末条 +1 / 空批回显起点 / 未指定 -1）供续读；`readerConfig` + `nextCursor` 纯函数单测（`TestReaderConfigOverride` 覆盖 group/offset 优先级，`TestNextOffsetCursor` 覆盖游标三态）；`Publish` 无插件侧授权拒绝（权限归 Kafka ACL）
  - [x] **mq-kafka 安全层（ADR-034）**：SASL（`plain` / `scram-sha-256` / `scram-sha-512`）与 TLS（`true` / `skip-verify` / `tls_ca`）由**插件**按 config 构造，宿主源码零 `sasl`/`tls` 字样；探测与收发共用同一 `Dialer`（配错密码在 Connect 即暴露）；`buildDialer` 纯函数 6 项单测
  - [x] **file-sftp**：pkg/sftp + x/crypto/ssh；插件单测起真实 SSH 服务端验证 write→list→open→delete、`MaxBytes` 截断、**`offset` 分块续读**（`TestSFTPOffsetPagination` 翻页拼回完整文件，ADR-033）、root 越界 `PATH_VIOLATION`、host key pinning、缺凭据 fail-closed；宿主 `pathroot.Within` 在插件未安装时即拒越界（ADR-020）
  - [x] 插件独立 module + import 审查：6 个插件 module 均不 require 宿主、不互 require，源码不 import `internal|cmd`（CI grep 门禁）
  - [x] 新增驱动零宿主改动：db-postgres / mq-kafka / file-sftp 三个 module 从零接入，宿主仅复用既有 L1–L5，无 driver 分支
  - [x] **`db query` / `db write` 只是结果形态**：CLI E2E 用 `db.query` 执行写命令（Redis `SET`）成功 → 证明通道不承载权限
  - [ ] **真实 PG / Kafka 服务端 E2E**：rows/messages 断言待有服务环境（本机无 PG/broker；Redis 需 `LOOM_TEST_REDIS_DSN`）
  - [x] **db-mysql**：`go-sql-driver/mysql`（官方）；DSN 自动追加 `multiStatements=true`（完整客户端需多语句，驱动默认禁）；多语句 affected 用 `sql.Conn.Raw` 下探 `mysql.Result.AllRowsAffected` 逐句累加（`TestNormalizeDSNMultiStatements`）；列自省 `information_schema.tables JOIN columns`；错误分类 `CONNECT_FAILED`/`GENERIC`（`TestQueryErrClassify`）
  - [x] **db-oracle**：`sijms/go-ora`（纯 Go、免 CGO、免 Instant Client，保持 `CGO_ENABLED=0` 约束）；DSN `oracle://…`；多语句/PL/SQL 用 `BEGIN … END;` 由服务端执行；列自省 `user_tables JOIN user_tab_columns`；TNS 网络类错误（`ORA-12xxx`/`no listener`）→ `CONNECT_FAILED`（`TestQueryErrClassify`）
  - [x] **mq-mqtt**：`eclipse/paho.mqtt.golang`（Eclipse 官方）；MQTT 无 offset/partition/group 语义，`ConsumeResult.NextOffset` 如实退化为"本批收到条数"的观测游标（不伪造持久游标）；QoS 0/1/2 由 config 透传；一次性有界消费（wait 窗口内收 `MaxMessages` 条）

### M4 生态工具

- 交付：`loom plugin init/build/install/uninstall`、sdk/testing、plugin-guide.md。
- 验收：
  - [x] `loom plugin init --kind db --driver mydb` 生成可运行骨架（plugin.yaml + go.mod + main.go + main_test.go；三种 kind 模板 `go vet` 全绿）
  - [x] `loom plugin build && loom plugin install` 后 `loom schema` 立即可见新能力（实测：init → build → install → `schema plugin db:mydb` 返回 capabilities + config_schemas）
  - [x] 第三方插件（示例）从 init 到 schema 可见（plugin-guide.md §1 五步命令链，实测跑通）
  - [x] sdk/testing 的 mock host 让插件无 loom 跑单测（`sdk/testing.Host`：与 sdk/plugin/serve.go 同构的读/写二分 + 通配实例路由；骨架 main_test.go 用它验证）
  - [x] `loom plugin install` 登记 SHA-256 到 `~/.loom/index.json`；宿主 spawn 前校验，篡改二进制 → `PLUGIN_UNAVAILABLE` 拒绝拉起（实测篡改后 sha256 mismatch 报错）
- 现状：已全部落地；`status`/`doctor` 属 M2 已交付（04 §7 复用）。

### M5 自省 + 凭据 + 审计

- 交付：`loom schema` 完整、凭据 provider 链、审计（prev_hash 链 + verify + 检索）。
- 验收：
  - [x] `loom schema`：由 manifest `config_schemas` + 配置实例实时合成（properties/required/output/instances），**无任何授权字段**（ADR-027）
  - [x] 凭据 `env:` / `file:` / `keyring:`（`zalando/go-keyring`）；`keyring` 缺失 → `CREDENTIAL_NOT_FOUND`(4) 明确报错，不降级为明文
  - [x] 凭据值只进本次 RPC 报文，**不进插件 cmd.Env**（T9，单测断言）
  - [x] 审计存储：`audit.jsonl` 0600、prev_hash 哈希链、拒绝符号链接目标、`loom audit verify` 检出中间篡改、`loom audit list` 可检索、`loom audit export` 逐字节副本 + 自证（ADR-058）、`loom audit stats` 从链派生用量视图（ADR-139）
  - [x] 凭据**写入面**：`loom login` 一条命令写实例声明（`config.UpsertInstance`，保留用户注释/顺序）+ 存密钥（`credentials.Write`，keyring 或 0600 文件，只从 stdin 读）+ 连接自检 + spec 派生实例接线（`--capabilities`/`--attach`；ADR-141；CI `e2e-login` 52 条断言）；`loom status --check` 只读连通性自检（ADR-142）
  - [x] 脱敏：DSN 中密码在信封/stderr/审计中替换为 `***`
  - [x] **审计接线**：`boundary_deny`（`resolvePath` 越界）/ `write_invoke` + `write_result`（四写命令统一走 `runWrite`）/ `credential_load`（`connConfig` 凭据解析成功，只记键名）从执行路径写入；detail 统一脱敏（200 字符 + secret 形态，`audit.sanitize`）；审计写失败只降级 `Healthy`，不阻断调用（05 §4）
  - [x] 结果上限：`--max-bytes`（file 用 `io.LimitReader` 截断并置 `trunc`，配 `--offset` 可翻页读完任意大小文件，ADR-033）、`--max-messages`（1..1000）已生效；行数上限不设（`db.query` 的 `limit` 入参已按 ADR-032 语义删除，限制行数写进 SQL 的 `LIMIT`，宿主不截断、不改写）
  - [x] 出参契约：`output` 由 SDK 结果类型反射推导，命令面直接返回 SDK 类型（一份事实，ADR-031）
  - [x] 三平台 CI：matrix 三平台（ubuntu/macos/windows）+ golden + 依赖方向 + CGO=0，build/vet/module-test 覆盖 9 个能力插件与 echo 共 10 个 module（含 M3 的 db-mysql/db-oracle/mq-mqtt）；本地等价门禁全绿（真实 GitHub Actions 需远端环境，见 09 §8.6）

## 6. 实现顺序与依赖

```
M1 (go.work + host + sdk + echo)
  → M2 (完整客户端 + pathroot + 能力二分；db-file 本地验证)
    → M3 (第一方插件按 SDK 接口接入；mysql/oracle/mqtt 剩余)
      → M4 (生态工具依赖 registry/runtime；index SHA-256)
        → M5 (schema/credentials/audit 全量 + 审计接线)
```

- M1 不依赖真实 DB；M2 用 `plugins/db-file`（SQLite 嵌入式单文件）验证完整客户端语义，无需真实 PG；M3 的真实 PG/Kafka 断言需要服务环境（CI 可选）。
- 每阶段结束跑 07 §3 门禁；改动先同步 docs（N12）。

## 7. 变更治理

- 对外可见行为（命令、字段、错误码、边界）的变更：**先改 `docs/`**（架构级变更同时补 ADR），再改实现与验收（N12、AGENTS §7）。
- 实现与文档冲突时以文档为准；不允许"先写代码后补文档"。
- 每阶段结束跑 07 §3 门禁；提交信息写清动机与影响面。
