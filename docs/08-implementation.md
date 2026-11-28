# loom 实现细节（模块布局 · 接口草案 · M1–M5 验收）

- 状态：正式（Ratified）。**后续编码唯一施工依据**；任何偏离先走 ADR + N12 文档同步。
- 覆盖需求：全部（本文件是 00–07 的具体化）。

---

## 1. 模块布局（go.work 多模块，ADR-007）

```
loom/
├── go.work                  # use . ./sdk ./plugins/*
├── go.mod                   # module github.com/loom-cli/loom；require loom-sdk（M7：唯一共享类型源，ADR-007）
├── cmd/loom/main.go         # 入口：解析 → 路由 → 信封
├── internal/
│   ├── cli/                 # Cobra 命令树（root、db/mq/file 子命令、schema、plugin、audit、doctor、version、init、config）
│   ├── config/              # 配置加载与校验（instances/plugins/policy/credentials）
│   ├── registry/            # 插件发现、manifest 校验、index.json（含 SHA-256 校验，05 §0 T7）
│   ├── runtime/             # go-plugin client 管理（spawn/handshake/退避/优雅关闭/强杀）
│   ├── guard/               # 只读守卫（sql.go/redis.go/mq.go/file.go）
│   ├── envelope/            # JSON 信封写出、退出码常量、脱敏
│   ├── policy/              # 写策略加载、R1–R6、热重载、维度匹配（§2.4）
│   ├── credentials/         # env:/file:/keyring: 解析、最小环境（05 §3.2.M）
│   └── audit/               # 审计 JSONL 写入/检索/verify（prev_hash，05 §4.2）
├── sdk/
│   ├── go.mod               # module github.com/loom-cli/loom-sdk
│   ├── plugin/              # Serve(meta, map)、handshake、stdout 保护、错误封装、类型
│   ├── types/               # ConnConfig/QueryResult/PluginError/Consume/Publish/File 类型
│   └── testing/             # mock host / mock plugin（插件作者单测）
├── plugins/                 # 各独立 module：db-file（M2 验收用文件型本地库）、db-postgres、db-mysql、db-oracle、db-redis、mq-kafka、mq-mqtt、file-sftp
├── docs/
└── testdata/golden/
```

## 2. 宿主内部关键接口草案（Go）

```go
// internal/envelope
type Envelope struct {
    OK       bool         `json:"ok"`
    Command  string       `json:"command"`
    Instance string       `json:"instance"`
    Plugin   string       `json:"plugin"`
    Result   any          `json:"result"`
    Warnings []string     `json:"warnings,omitempty"`
    Error    *EnvError    `json:"error"`
    Metrics  Metrics      `json:"metrics"`
    ExitCode int          `json:"exit_code"` // 恒等于进程退出码：成功 0，失败按 03 §3（永不 omitempty）
}
type EnvError struct { Code, Message string }
type Metrics struct { DurationMs int64 `json:"duration_ms"` }

// internal/guard
type Guard struct{ /* parsers per engine */ }
// svc 如 db.query；params 为命令参数；sqlParam 来自 manifest guard.sqlParam（04 §3.5）；
// dialect 来自 manifest guard.dialect（ADR-013）：generic/postgres/mysql/oracle/redis，缺省 generic（fail-closed）
// 返回分类后的语句类型供 db.write 维度比对（05 §1.1/§2.4）
func (g *Guard) Check(ctx context.Context, svc string, params map[string]any, sqlParam, dialect string) *guard.Result
// Result{ Allow bool; Reason string; StatementSummary string; Ops []string /* 每条语句类型 */ }

// internal/runtime
type Procs struct{ /* map[pluginID]*Client; 每 Client 内注册 instance 服务对象（ADR-010） */ }
func (p *Procs) Call(ctx context.Context, pluginID, instanceID, svc string, in any) (any, error)
// Call 内部：请求报文注入 InstanceID + DeadlineUnixNano；软取消 Cancel；宽限 2s 后 kill 进程（04 §6.4）

// internal/policy
type Policy struct{ Allow []AllowEntry }
type AllowEntry struct {
    Service    string   `yaml:"service"`
    Instance   string   `yaml:"instance,omitempty"`
    Operations []string `yaml:"operations,omitempty"`
    Topics     []string `yaml:"topics,omitempty"`
    Paths      []string `yaml:"paths,omitempty"`
}
func LoadPolicy(path string) (*Policy, error)          // R1 fail-closed
func (p *Policy) Allows(service, instance, op string) bool   // 维度匹配（05 §2.4）：op 为空=读
func (p *Policy) Watch(ctx context.Context)             // R6 热重载 + 撤销通知（05 §2 R6）
```

## 3. SDK 接口草案（对外，04 §4 的 Go 落地）

```go
// sdk/types
type ConnConfig struct {
    DSN          string
    Params       map[string]string
    WriteAllowed bool   // 宿主策略计算结果（ADR-005）；默认 false
    Timeout      time.Duration
}
type QueryResult struct { Columns []string; Rows [][]any; RowCount int }
type WriteResult struct { Affected int }
type PluginError struct { Code, Message string }
type ConsumeRequest struct { Topic string; Group string; MaxMessages int; Wait time.Duration } // Wait=能力语义时限（ADR-009）；宿主超时由 CLI --timeout 控制
type ConsumeResult struct { Messages []Msg }
type PublishRequest struct { Topic string; Key string; Value []byte }
type PublishResult struct { Partition int32; Offset int64 }
type ListRequest struct { Path string }
type ListResult   struct { Entries []Entry }
type OpenRequest  struct { Path string; MaxBytes int }
type ReadResult   struct { Data []byte }
type WriteRequest  struct { Path string; Data []byte }
type DeleteRequest struct { Path string }
type SchemaRequest struct{ /* 空；服务端按 instance 取元数据 */ }

// 读接口（04 §4.1）——必实现
type DBQuery interface {
    Connect(ctx context.Context, instanceID string, cfg ConnConfig) error
    Query(ctx context.Context, req QueryRequest) (*QueryResult, error)   // req 含 SQL/limit/InstanceID
    Schema(ctx context.Context, req SchemaRequest) ([]Table, error)
    Close(ctx context.Context, instanceID string) error
}
type DBWrite interface { Write(ctx context.Context, req WriteRequest) (*WriteResult, error) } // 可选（N13）

type MQConsume interface {   // 读
    Connect(ctx context.Context, instanceID string, cfg ConnConfig) error
    Consume(ctx context.Context, req ConsumeRequest) (*ConsumeResult, error)
    Close(ctx context.Context, instanceID string) error
}
type MQPublish interface { Publish(ctx context.Context, req PublishRequest) (*PublishResult, error) } // 可选

type FileRead interface {    // 读
    Connect(ctx context.Context, instanceID string, cfg ConnConfig) error
    List(ctx context.Context, req ListRequest) (*ListResult, error)
    Open(ctx context.Context, req OpenRequest) (*ReadResult, error)
    Close(ctx context.Context, instanceID string) error
}
type FileWrite interface {   // 可选
    Write(ctx context.Context, req WriteRequest) (*WriteResult, error)
    Delete(ctx context.Context, req DeleteRequest) (*Result, error)
}

// sdk/plugin
// meta 提供 kind/driver/版本（日志前缀+握手元数据，L5）
// impls 按 instanceID 映射各自实现（ADR-010：每 instance 独立服务对象/连接/ConnConfig）
func Serve(meta Meta, impls map[string]any) // 类型断言探测写接口；未实现则不注册写 RPC
```

- **Stdout 物理保护（H8，顺序关键）**：`Serve` 第一行**先捕获** `fd1 := os.NewFile(1, "stdout")` 并交给 go-plugin 握手输出配置（magic-cookie/监听地址行写 fd1），**然后**才 `os.Stdout = os.Stderr`（并 `log.SetOutput(os.Stderr)`）重定向应用层输出，最后注册服务。顺序颠倒掐断握手（消息正文置 04 §5.2）。
- **错误封装**：插件返回 `error` → SDK 转 `PluginError`（内置 `E_*` 常量映射 03 §3.2 code）。
- **handshake**：首个 RPC `SdkVersion()` → 宿主比对 manifest 范围（04 §3.3）。
- **deadline 重建**：RPC 请求报文携带 `DeadlineUnixNano`；SDK 服务端 `context.WithDeadline(context.Background(), d)` 重建 ctx（ADR-010，04 §5.6）。

### 2.1 标准插件流程（一切皆插件 · 宿主零驱动）

所有能力（db / mq / file / echo）在宿主侧共享**唯一一条执行路径**，任何 driver 都只是这条流程上的一个"实现端点"。流程按"宿主可得信息的确定性"分五层，**层序即错误优先级**（ADR-020）：

```
L1 newSession   --instance → config.Load → findInstance → parseRef        （只依赖 config）
L2 本地守卫     guardGeneric / resolvePath / requireSQLText                 （只依赖 config，不看插件装没装）
     → BAD_ARGUMENT(2) / PATH_VIOLATION(3) / UNKNOWN_INSTANCE(2)
L3 bind         registry.Find(kind, driver) 定位 loom-plugin-<kind>-<driver>[.exe]
                → registry.ReadManifest（`validate` 子命令，manifest.Validate fail-closed：
                  db 类必须声明 guard.sql_param）→ 能力声明二分
     → PLUGIN_UNAVAILABLE(4) / SERVICE_NOT_AVAILABLE(4)
L4 方言守卫+策略 guardSQL（按 manifest guard.sql_param / guard.dialect，ADR-013）
                → policy 维度放行（宿主强制，插件无判定权）
     → POLICY_INVALID(1) / READONLY_VIOLATION(3)
L5 run          runtime.Spawn：最小环境（T9）+ cookie env + 协议行 + yamux/netrpc
                + Dispense("loom") + SdkVersion 握手（业务 RPC 服务名是 "Plugin"）
                →（连接型能力）RPC Connect → 能力 RPC Plugin.*
                → 单 JSON 信封（stdout 纯净校验，污染 → PLUGIN_CRASHED）
```

- **为什么 L2 在 L3 之前**：`--path ../../etc/passwd` 是安全判定、`--path ""` 是参数错，两者的结论都不依赖"插件二进制是否已安装"。把两者塞进 L3 之后，会让 `PLUGIN_UNAVAILABLE`（环境噪声）掩盖 `PATH_VIOLATION`（安全信号）——agent 会去查安装而不是查自己越界。因此**参数形状与本地路径边界先行，插件绑定后置**；需要 manifest 才能判的方言守卫（L4）自然留在 L3 之后。
- **Connect 是能力族前置，不是协议固定步骤**：db/mq/file 需要显式 `Connect`，echo 无连接语义（`needConnect=false`）；这是 echo 与其它 kind 的**唯一**差异点，不构成第二条执行路径。
- 宿主**不带任何驱动**：驱动 = 插件（ADR-012："一切皆插件"）；**守卫语法同样由插件自述**（ADR-013：manifest `guard.dialect` 分派 SQL/Redis 分类器，宿主零方言感知）。M1 echo、M2 db-file 与 M3 db-postgres/db-redis/mq-kafka/file-sftp 全部在这条流程上扩展，宿主代码零改动。
- 插件侧对称：sdk/plugin.Serve 是唯一服务端入口，manifest `validate` 子命令是唯一自述入口——两条标准的"插件协议面"。
- 设计约束（高内聚低耦合 / KISS / SOLID / DRY）：能力接口是唯一类型源（sdk/types，ADR-007）；流程各步单一职责（registry=发现、guard=判定、policy=授权、runtime=进程、envelope=输出）；跨模块不复制类型；**上述流程只有一个实现**（`internal/cli/session.go`），命令面只提供 flag→请求与能力语义，不得自带 spawn/RPC/信封（ADR-020 ⑤）。

## 4. 退出码常量表（03 §3 的 Go 实现）

```go
package envelope
const (
    ExitOK                = 0
    ExitGeneric           = 1   // 含 POLICY_INVALID
    ExitBadArgument       = 2
    ExitReadOnlyViolation = 3   // 守卫拒绝：READONLY_VIOLATION | PATH_VIOLATION
    ExitPluginUnavailable = 4   // PLUGIN_UNAVAILABLE/SDK_VERSION_MISMATCH/SERVICE_NOT_AVAILABLE/CREDENTIAL_*/PLUGIN_CRASHED
    ExitConnectFailed     = 5
    ExitTimeout           = 6
    ExitCancelled         = ExitGeneric // 命令执行中被信号打断 → CANCELLED（N14），退出码 1；不设独立码
)
```

- **code→exit 映射（全部）**：`READONLY_VIOLATION`→3、`PATH_VIOLATION`→3（守卫拒绝路径逃逸，05 §1.7）；`SERVICE_NOT_AVAILABLE`→4（能力未声明/写接口未实现/kind 不存在——退出码二分，05 §2.3）；`TIMEOUT`→6；`CANCELLED`→1；`PLUGIN_CRASHED`→4。
- 路径相关参数错误（路径为空/非法格式）→ exit 2（BAD_ARGUMENT），**不是** PATH_VIOLATION。

## 5. M1–M5 分阶段（每阶段独立可演示，验收引用本文件）

### M1 骨架（宿主 + SDK + go-plugin 打通）

- 交付：go.work、host 二进制（`loom version`/`loom schema` 可跑）、sdk Serve、echo 插件、信封、体积基线。
- 验收：
  - [x] `go build -ldflags="-s -w" -o loom .` 后 `loom version` 输出信封；空载体积 <10MB（**实测 5.96MB**，ADR-011：宿主自研 go-plugin 兼容客户端、零协议库，记录到 §1）
  - [x] `loom schema` 列出 echo 服务；`loom schema echo.echo` 输出 draft-07 schema（ADR-016：宿主按 manifest config_schemas 合成 $schema/properties/required/output/readonly）
  - [x] `loom status` 显示 echo 插件 discovered/ready（04 §7；status 实现生命周期状态机 discovered→ready→error）
  - [x] 信封字段/退出码符合 03；stdout 单行 JSON（测试断言）
  - [x] **stdout 混沌测试（H8/ADR-006）**：echo 插件内 `fmt.Println("hello")`/写 os.Stdout/slog 直出，断言不破坏握手与信封唯一性；非 JSON stdout → 宿主判 PLUGIN_CRASHED
  - [x] 豁免命令（version/status/plugin/audit/doctor/init）信封 `instance`/`plugin` 为空串 `""`（03 §2.3）
  - [x] Taskfile/Makefile 的 build/test/lint 目标可跑（07；Taskfile.yml + Makefile 提供 build/test/lint/fuzz/golden/release）
  - [x] CI ubuntu：lint+vet+test+build+体积+golden（07 §3；ci.yml 三平台 + lint job（gofmt+govulncheck）+ fuzz-smoke job）

### M2 只读守卫 + 文件型嵌入式 SQL 库（SQLite 本地验证）

- 交付：splitter + PG/MySQL classifier、Redis 白名单、回归语料、fuzz、连接级只读参数规范、**`plugins/db-file` 文件型 db 插件**（ADR-012：modernc.org/sqlite 纯 Go CGO=0，真实落盘 SQLite；能力 `db.query`/`db.write`/`db.schema`；`initdb` 子命令建库；manifest `guard.sql_param=sql`、`guard.dialect=generic`）。db-file 走标准插件流程，验证守卫/写放行/连接级只读不依赖真实 PG。
- 验收：
  - [x] `loom db query --instance demo --sql "DELETE ..."` → `READONLY_VIOLATION`(3)（错误信封实测；05 §1）
  - [x] 多语句 `SELECT 1; DELETE ...` 被整批拒绝（splitter 逐条）
  - [x] `SELECT ... FOR UPDATE`（含 NO KEY UPDATE/KEY SHARE）/ `WITH ... DELETE` / `EXPLAIN ANALYZE UPDATE` / `DO $$` / `SELECT INTO` / `/*! DELETE */` / `ANALYZE` 均拒绝（回归语料层已由 guard 单测跑齐：`internal/guard/guard_test.go` TestDBReadReject/TestDBWriteReject 覆盖上述全部反例）
  - [x] Redis 白名单外命令拒绝；MULTI/EVAL/FCALL/SORT STORE 拒绝（M3 db-redis 插件接入后整链验证：守卫单测 + CLI E2E `db.query SET` → READONLY_VIOLATION；SORT 整体按写命令，ADR-015）
  - [x] **方言分派（ADR-013）**：`guard.Check` 按 `manifest guard.dialect` 分派——`redis` 走 Redis 命令白名单分类器（db-redis 插件声明 `dialect=redis` 实测：`db.query GET` 放行、`db.query SET` 拒）；`generic`（缺省）走 SQL 分类器；非法 dialect → manifest 校验拒绝（PLUGIN_UNAVAILABLE）；db-file 沿用不声明即 `generic` 行为不变
  - [x] **能力名机制化校验（ADR-013）**：`registry.Validate` 不按已知能力名枚举拒绝新能力——只校验 `<kind>.<name>` 格式（两段非空、仅 `[a-z0-9._-]`、`.` 恰好一个）+ 前缀等于 manifest `Kind`（`db` 插件不得声明 `mq.consume`）；新能力（如 `nosql.query`）加载通过，宿主装配走 ADR-014
  - [x] 回归语料 + fuzz 冒烟进 CI（05 §5）；上述 H3 反例入语料（ci.yml fuzz-smoke job：`go test -fuzz=FuzzCheckDBSQL -fuzztime=60s`）
  - [x] **config_schemas（ADR-016）**：插件 manifest 声明能力入参 draft-07（echo/db-file/db-redis 全部声明）；`registry.Validate` 校验无幽灵 schema（能力名必须在 capabilities）+ JSON 合法；宿主 `loom schema` 按此合成 draft-07 schema
  - [x] **db-file 实测**：`initdb` + `INSERT`（策略放行）→ `SELECT` → 信封 rows/affected 正确；WriteAllowed=false 时连接只读参数生效（读写路径验证）
  - [x] `guard.sqlParam` 改名走私测试：插件 manifest 把 sql 参数改为非 `sql` 名 → 宿主 fail-closed 拒绝；缺失/非字符串同样拒绝（registry.Validate 强制）
  - [x] **框架收敛（ADR-011/012）**：db-file 与 echo 走完全相同的标准插件流程；宿主零驱动（不 import go-plugin/gRPC/protobuf）

### M3 第一方插件（纯 Go）

- 交付：db-postgres、db-redis、mq-kafka、file-sftp（+ mysql/oracle/mqtt 视需要）。
- 验收：
  - [x] **db-postgres 接入（宿主全链已验，真实 PG 服务待环境）**：`plugins/db-postgres`（pgx v5，manifest `guard.dialect=postgres`、`guard.sql_param=sql`）；`WriteAllowed=false` 时连接注入 `default_transaction_read_only=on`（`buildConnConfig` 单测断言开/关两态）；CLI 全链实测：读语句放行后因无 PG 服务返回 `CONNECT_FAILED`(5)、写语句被宿主守卫拒 `READONLY_VIOLATION`(3)、无策略 `db.write` 拒 3、插件侧 `BAD_ARGUMENT`（缺 dsn）经 RPC 保真（ADR-017）。**真实 PG 实例的 rows 断言待有服务环境时补测**（当前本机无 PG/docker）
  - [x] `loom db schema`（redis）返回键列表；白名单拦截（db-redis 用 `DSN` 连真实 Redis；键列表语义由插件单测 `TestSchemaKeys` 覆盖——单测以 miniredis 作**测试服务端**，生产路径只走 `go-redis`，ADR-024）
  - [x] **db-redis 官方客户端接入（ADR-024 整改）**：`plugins/db-redis` 由「miniredis 内存后端 + 自研 RESP 客户端」改为 **`redis/go-redis/v9`** 真连 `ConnConfig.DSN`（`redis://[user:pass@]host:port[/db]` 或裸 `host:port`）；DSN 缺失 → `BAD_ARGUMENT`(2)、不可达 → `CONNECT_FAILED`(5)，**无本地替代后端**。守卫侧方言分派（ADR-013）与写命令词表（ADR-015）不变：`db.query GET/KEYS/TTL` 放行（TTL 归读）、`db.query SET` → `READONLY_VIOLATION`(3)、`db.write SET` 需 `operations:[SET]`；命令行支持单/双引号（`SET greeting "hello world"`），未闭合引号 → `BAD_ARGUMENT`。连接级只读双保险（`WriteAllowed=false` 插件拒写）保留
  - [x] **多语句 affected 与原子性（ADR-022）**：`WriteRequest.Statements` 下发守卫放行的语句序列，插件逐条执行并累加 `affected`、同一事务内回滚。实测 db-file：`INSERT a; INSERT b` → `affected:2`（修复前报 1）；第 2 条主键冲突 → 整体回滚，第 1 条不留残留（`WHERE id=100` 计数 0）
  - [x] **mq-kafka 接入（协议单测已验，真实 broker 待环境）**：`plugins/mq-kafka`（kafka-go v0.4.49，manifest `brokers`/`topic_prefix`/`partition`）；`Consume` 一次性有界（`MaxMessages`≤1000 + `Wait` 能力语义时限，ADR-009）；`WriteAllowed=false` 时 `Publish` 在**插件侧**再拒一次（`READONLY_VIOLATION`，连接级双保险）；brokers 缺省/topic_prefix 拼接/不可达 broker → `CONNECT_FAILED` 单测覆盖。**真实 broker 的 messages 断言待有服务环境时补测**
  - [x] **file-sftp 接入（进程内真实 SSH+SFTP 服务端）**：`plugins/file-sftp`（pkg/sftp + x/crypto/ssh）；插件单测起**真实 SSH 服务端**验证 write→list→open→delete 全链、`MaxBytes` 截断、root 越界 `PATH_VIOLATION`、host key pinning（错误 host key 拒连）、缺凭据 fail-closed；宿主侧 `guard.PathWithinRoot` 在**插件未安装时**即拒越界（ADR-020，`PATH_VIOLATION`(3)），缺 root → `BAD_ARGUMENT`(2)。SFTP 远端符号链接不受本地校验约束（05 §1.7 M11：宿主只做语法层归一化，符号链接由服务端解析）——此处为文档事实，不设本地 EvalSymlinks 断言
  - [ ] **Oracle 专项**：`SET TRANSACTION READ ONLY` + 自治事务 DML 的守卫限制用例（05 §1.4）
  - [x] 插件都是独立 module，import 审查通过（04 §8）：6 个插件 module 全部 `go.mod` 不 require 宿主 / 不互 require，源码不 import `internal|cmd`；CI 有对应 grep 门禁
  - [x] 插件进程环境最小化（05 §3.2.M/T9）：`runtime.MinimalEnv` 白名单（PATH/SYSTEMROOT/TEMP/HOME/LANG 等）+ 显式 cookie；`Spawn` 与 `registry.ReadManifest` 的 `validate` 子进程都走最小环境；单测断言 `LOOM_WRITE_POLICY`/`LOOM_HOME`/`PROD_PG_DSN` 不进插件环境。`/proc/<pid>/environ` 探针仅在 Linux CI 可跑，本机（Windows）以单测+构造断言代替
  - [x] **新增驱动零宿主改动复核**：db-postgres / mq-kafka / file-sftp 三个 module 从零接入，宿主侧只新增「命令面已有 kind」的接线（L1–L5 流程复用 `internal/cli/session.go`），无 driver/dialect 判断分支

### M4 生态工具

- 交付：`loom plugin init/build/install/uninstall/status/doctor`、sdk/testing、plugin-guide.md。
- 验收：
  - [ ] `loom plugin init --kind db --driver mydb` 生成可运行骨架（含 plugin.yaml）
  - [ ] `loom plugin build && loom plugin install` 后 `loom schema` 立即可见新能力
  - [ ] 第三方插件（示例）1 小时内从 init 到 schema 可见（文档口径）
  - [ ] sdk/testing 的 mock host 让插件无 loom 跑单测
  - [ ] `loom plugin install` 从 index.json 校验 SHA-256，篡改二进制 → 拒绝拉起（05 §0 T7）

### M5 策略与自省+凭据+审计

- 交付：写策略（R1–R6+热重载+维度匹配）、`loom schema` 完整（含实时 writable、service/instance 配对的 policy.writable）、凭据 provider 链（env/file/keyring-tag）、审计（含 prev_hash 链 + verify）、`loom audit`。
- 验收：
  - [ ] 策略文件放行 `db.write INSERT/UPDATE` 后，对应 instance 的写服务可用；审计有 write_allow 记录（05 §2/§4）
  - [ ] **维度强制（H4）**：`db.write --sql "DELETE ..."` 在 allow.operations 无 DELETE 时被拒（READONLY_VIOLATION）；`mq.publish --topic` 未命中 topics 拒绝；`file.write --path` 未命中 paths 拒绝——均宿主 guard 强制（05 §1.1/§2.4）
  - [x] **DDL 策略化（H9 修订，ADR-023）**：DDL 安全子集（作用 `TABLE`/`INDEX`/`VIEW`/`SEQUENCE`）进入写词表，须策略 `operations` 显式放行才执行；**默认仍只读**。实测：`operations:[CREATE]` 下 `CREATE TABLE/INDEX` 放行（exit 0）；策略仅 `[INSERT]` 时 `CREATE TABLE` → `READONLY_VIOLATION`(3)；即便放行 `CREATE`，`CREATE FUNCTION` / `DROP DATABASE` / `ALTER TABLE … OWNER TO` 恒拒（对象白名单 + 危险短语，`TestDBWriteDDLReject`）
  - [ ] 策略来源解析按 05 §2：`LOOM_WRITE_POLICY` 优先，其次默认路径；两者皆无 ⇒ 全只读；默认路径存在即自动加载
  - [ ] 损坏策略 → 启动拒绝（POLICY_INVALID）；热重载失败保持旧策略（R1/R6）；撤销写授权 → 命令级立即拒绝 + 通知插件重建只读连接（R6/M8）
  - [ ] `env:VAR`/`file:path` 解析；`keyring:` 在无 tag 构建下明确报错（05 §3）
  - [ ] DSN 含 `secret123` 时 stdout/stderr/审计无该串；guard_deny 语句摘要截断 + secret 形状脱敏（05 §3.3）
  - [ ] `loom audit --filter event=guard_deny` 可检索；`loom audit verify` 可检出中间篡改；审计写失败拒绝写放行（05 §4.2）
  - [ ] 资源限制（05 §3.6）：db.query limit 上限、file open maxbytes 上限、consume max-messages 上限生效
  - [ ] 三平台 CI：golden + 体积 + CGO=0 全绿

## 6. 实现顺序与依赖

```
M1 (go.work + host + sdk + echo) 
  → M2 (guard 对接 M1 的路由；guard-mock db 插件 M6 供守卫验收)
    → M3 (插件按 guard 接口接入)
      → M4 (生态工具依赖 registry/runtime；index SHA-256 T7)
        → M5 (policy/credentials/audit/schema 全量 + 维度强制 H4)
```

- M1 不依赖真实 DB；M2 用 **`plugins/db-file` 文件型 db 插件**（ADR-012，SQLite 嵌入式单文件）验证守卫/写放行/连接只读参数/fail-closed，无需真实 PG；`plugins/db-redis`（miniredis + 真实 RESP 协议）验证非 SQL 方言整链；M3 集成测试需要 Docker 起 PG/Redis/Kafka/SFTP（CI 可选）。
- 每阶段结束跑 07 §3 门禁；改动先同步 docs（N12）。

## 7. 与评审日志的衔接

- 任何对 00–08 的修订（含实现期微调改动）记录到 09-review-log.md 的变更条目，注明日期/原因/影响需求。
- Round 2（对抗评审）的架构/安全修订已全部落到 01–08（2026-11-28），决策记录见 09-review-log.md Round 2 条目。