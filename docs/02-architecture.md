# loom 总体架构（含 ADR 决策记录）

- 状态：正式（Ratified）。架构决策以本文件 ADR 为权威；实现细节以 [08-implementation.md](08-implementation.md) 为准。
- 覆盖需求：N2、N3、N5、N6、N7、N8、N13；F4、F5、F9。

---

## 1. 架构图

```
┌────────────────────────────────────────────────────────────────────┐
│  loom (host binary · ~6–8MB · 纯 Go · CGO_ENABLED=0)               │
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

| 层 | 职责（只做这些） | 禁止 |
|---|---|---|
| 宿主 CLI/Config | 解析参数、加载配置（instances/plugins/policy/credentials）、发现与拉起插件 | 直接调用任何协议库 |
| 宿主 Boundary | 路径归一化到 instance root、凭据解析与可见性、参数形状校验 | 判断"这条语句该不该执行"；做授权（那是目标系统的事，ADR-027） |
| 宿主 Envelope | 包装 stdout 信封、管理退出码、脱敏 | 向 stdout 写非信封内容 |
| 宿主 Registry/Runtime | 插件发现、manifest 与 sdkVersion 校验、子进程生命周期（崩溃退避/热重载/优雅关闭） | 信任插件自报告的安全状态 |
| 插件 | 只做协议通信，返回结构化数据 | 写 stdout、判断只读、改配置、写审计 |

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
  6. Envelope 封装（metrics、exit_code 恒等）→ stdout 单行 JSON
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
    plugin: db-postgres                 # kind-driver
    config:
      dsn: "env:PROD_PG_DSN"            # 凭据引用（见 05 §4）
      conn_params: { sslmode: "verify-full" }
  events-test:
    plugin: mq-kafka
    config:
      brokers: ["env:KAFKA_BROKERS"]
      topic_prefix: "events."
  uploads:
    plugin: file-sftp
    config:
      host: "env:SFTP_HOST"
      root: "/srv/uploads"              # 文件 root（instance config 字段，04 §4.3）
```

- 命令：`loom <kind> <capability> --instance <name> [flags]`（如 `loom db query --instance prod-pg --sql "..."`）。
- `loom schema` 列出全部可用 services × instances；`loom schema db.query` 输出该 service 的 JSON Schema。
- 理由：凭据与连接参数天然绑定实例；审计按实例归属；策略按 instance 精细化（ADR-008）。

## 5. ADR 决策记录

> ADR（Architecture Decision Record）是本文档的规范性部分。任何新增 CGO 依赖或架构级变更必须先写 ADR 并经评审（N7 验收标准第 4 行、N12）。

### ADR-001 插件基座与传输模式：hashicorp/go-plugin + net/rpc 默认

- **决策**：插件基座用 hashicorp/go-plugin；传输层用其**默认 net/rpc 模式**（非 gRPC）。
- **理由**：net/rpc 模式不引入 google.golang.org/grpc + protobuf 依赖树；实测该依赖树会把空载二进制推到 12–16MB，破坏 N3（<10MB）。go-plugin 子进程 RPC 在 Linux/macOS/Windows 行为一致（localhost TCP，非 Unix socket 专属）。三平台一致由 go-plugin 自身实现兜底（N7）。
- **代价**：net/rpc 序列化为 gob，跨语言互操作受限——插件必须是 Go（本项目插件本来就是 Go，可接受）。
- **未来**：若确需 gRPC 生态（如接入非 Go 插件），以 feature-flag 引入 `GRPCPlugin`，默认不变。

### ADR-002 SQL 解析器：全链纯 Go

> ⚠️ **已被 ADR-027 废止**（宿主授权层整体下线）。本节保留作决策史；现行语义以 ADR-027/028/029 为准。

- **决策**：PostgreSQL 用 auxten/postgresql-parser（CockroachDB parser 移植，SQL:2011 覆盖）；MySQL 用 vitess sqlparser；Oracle 无成熟纯 Go 全语法解析器，用**保守分词分类器 + 连接级只读作为主防线**（限制记录于 [05-security.md](05-security.md) §1.4）。pg_query_go 仅作可选 CGO 增强（不带进默认构建与 CI）。
- **理由**：pg_query_go 依赖 C 的 libpg_query，Windows 需 MinGW/DLL，破坏 N7 且与"无 CGO 依赖"自相矛盾。
- **风险**：解析器覆盖差异 → 用回归语料 + fuzz 锁定（07/08）；连接级只读兜底。

### ADR-003 凭据存储：provider 链 + keyring 可选 CGO 例外

- **决策**：凭据引用语法 `env:<VAR>` / `file:<path>`（0600）/ `keyring:<name>`（99designs/keyring，编译 tag `keyring` 时才包含）。**默认构建 CGO_ENABLED=0 不含 keyring 后端**；当配置中出现 `keyring:` 引用而当前构建不含 keyring 后端时，**必须明确报错**（`CREDENTIAL_NOT_FOUND` + 建议安装 `-tags keyring` 版本），**绝不自动降级**为尝试 env:/file: 同名键（那正是 dbx 事故的变体，见"dbx 教训"）。env:/file: 引用在默认构建下照常解析。
- **理由**：满足 N9 的"支持平台密钥链"；同时守住 N7 的默认纯 Go。这也是本项目**唯一被记录的 CGO 例外**，必须显式声明。
- **dbx 教训（引用）**：[t8y2/dbx#10188](https://github.com/t8y2/dbx/issues/10188) 暴露 secret-store 版本迁移后 CLI 读不到 Keychain 密钥。对策：凭据记录带版本号；迁移失败时保持旧格式可读 + 明确错误码，绝不静默失败（05 §4.4）。
- **代价**：默认发行版不能使用系统钥匙串；文档与 `loom doctor` 会指导用户安装带 tags 的版本。

### ADR-004 扩展模型：进程插件为主，编译期嵌入式插件留待未来

- **决策**：插件一律是独立二进制 + manifest（`loom-plugin-<kind>-<driver>[.exe]`），放在插件目录被自动发现（F4/F5）。不实现 `.so` 动态加载（E3）。
- **借鉴 usql**：[usql](https://github.com/xo/usql/blob/main/CONTRIBUTING.md) 以 drivers 子目录 + 空导入注册、[gen.go](https://github.com/xo/usql/blob/main/gen.go) 扫描生成注册表——loom 借鉴其"元数据化 + 生成清单"思想，落到 manifest + registry/index.json，而非改写宿主代码。
- **未来 ADR 候选**：`embedded` 插件（编译期把多个插件打进宿主二进制），用于离线分发；不阻塞 M1–M5。

### ADR-005 只读守卫：AST 判定（宿主）+ 连接级只读双保险

> ⚠️ **已被 ADR-027 废止**（宿主授权层整体下线）。本节保留作决策史；现行语义以 ADR-027/028/029 为准。

- **决策**：守卫分两层：(1) 宿主 AST/白名单判定（语义级拒绝）；(2) 插件按宿主传入的 `write_allowed`（布尔，默认 false）强制设置连接级只读（PG `default_transaction_read_only=on`、MySQL `SET SESSION TRANSACTION READ ONLY`、Oracle `SET TRANSACTION READ ONLY`、Redis 只读副本/ACL `+@read`）。`write_allowed` 为 true **仅当**策略显式放行对应 instance 的写能力。
- **安全论证（与 05 §1.6 一致）**：
  1. 判定不可见：插件只收到命令参数与 `write_allowed` 结论，看不到判定过程，无法特判绕过；
  2. 接口隔离（N13）：写方法是独立接口；宿主只对策略放行的 instance+service 装配写路径，恶意插件即使实现 Write 也不暴露（`SERVICE_NOT_AVAILABLE`）；
  3. 连接级只读：即便插件忽略 `write_allowed` 并强行配置可写连接，宿主 AST 第一道防线已拦截语义写；DB 会话只读是物理兜底；
  4. manifest 能力声明：`db.query` 只对应读接口，插件无法把写逻辑伪装成读返回；
  5. 审计：任何放行有审计（N15），绕过留有异常轨迹。
- **关键澄清（N5）**：插件不参与"这条命令是否被允许"的判定；`write_allowed` 是宿主策略的**计算结果**，作为连接属性被插件强制执行（连接层唯一能做的是把它施加到连接上）。判定**过程与输入**对插件不可见；判定**结果**以布尔连接属性传递——信息论上插件必然得知"当前是否放行写"，故 N5 的"不可感知"需理解为"不可感知判定过程、不可影响判定结果"（01 §F8/N5 已按此措辞）。
- **退出码二分（与 03 §3.2、05 §2.3 一致）**：能力在 manifest 中声明、接口已实现，但策略未放行写 → `READONLY_VIOLATION`（exit 3，F7 旗舰场景，05 §1.1 为准，命令不进传输层）；能力未声明/写接口未实现/kind 不存在 → `SERVICE_NOT_AVAILABLE`（exit 4，N13 验收，宿主根本不装配该服务）。两者对应不同故障语义，Agent 可按码分支。
- **理由**：语法层解析永远存在补丁面（新 SQL 特性、解析器差异），数据库自身拒绝写事务是物理兜底。

### ADR-006 日志：标准库 log/slog，宿主定前缀

- **决策**：宿主与插件日志统一走 stderr；宿主用 `log/slog`（现代、零依赖），前缀 `[host]`；插件 SDK 自动加 `[plugin:<kind>-<driver>]` 前缀。stdout 仅信封（N1）。
- **stdout 保护（与 04 §5.2 一致）**：SDK 在 Serve 内**先捕获真实 fd1**（`os.NewFile(1, "stdout")`）交给 go-plugin 的握手输出（go-plugin net/rpc 握手必须写真实 stdout，magic-cookie + 监听地址行），**之后**才把包级 `os.Stdout` 重定向到 stderr 以保护应用层输出；顺序颠倒会掐断握手（H8，08 M1 有混沌测试）。
- **信封唯一性兜底**：宿主把插件 stdout 接独立管道，校验"恰一行 JSON 报文"；非信封即判插件故障（`PLUGIN_CRASHED`，05 §1.6）。
- **理由**：slog 为 Go ≥1.21 标准库，结构化键值对可直接脚本过滤，无需引入 zap。

### ADR-007 多模块仓库：go.work 组织

- **决策**：host（`./`）、sdk（`./sdk` 独立 module `github.com/loom-cli/loom-sdk`）、各插件（`./plugins/*` 独立 module）用 `go.work` 串联；**宿主模块 require loom-sdk**（宿主 guard/runtime 与插件共享 `sdk/types` 的 gob 线上类型，这是唯一共享类型源，禁止复制类型定义）；插件只 `require` SDK + 协议驱动，不依赖宿主内部包（F5/N8）。
- **理由**：宿主内部包可自由重构；SDK 契约稳定；插件独立发布（SemVer 解耦）；gob 靠字段名匹配，复制类型必然漂移。
- **依赖方向**：`host → sdk ← plugins`；`plugins → (sdk, 协议驱动)`；`plugins ⇏ host`。

### ADR-008 命令模型：instance 寻址 + per-instance 凭据

- **决策**：见 §4。服务调用必须显式 `--instance`；未指定或不存在 ⇒ 参数错误（exit 2）。
- **理由**：连接/凭据/策略的归属单元统一为 instance；避免"裸插件 + 裸 DSN"的模糊面；审计可按 instance 追溯。

### ADR-009 一次性调用语义（consume 有界）

- **决策**：所有服务（含 `mq.consume`）在本版本均为**一次性有界调用**：`consume --max-messages N --wait 10s` 返回一个信封内的批量结果；不提供长驻流式通道。`--wait` 是**能力语义时限**（单次调用内等待消息/累积的时长）；宿主命令超时仍由 `--timeout` 控制（03 §5）。两者分离：`--wait` 是业务等待窗口（可 < 宿主超时），`--timeout` 是硬性命令超时（03 §5 上限 300s），`--wait` 若 ≥ 宿主超时则被钳位为宿主超时 - 1s。
- **保留 flag（与 04 §3.6 一致）**：`--instance`/`--timeout`/`--wait`/`--output`/`--help`/`-h`（及未来宿主扩展）为**宿主保留 flag**，插件 `configSchema` **不得声明同名属性**；manifest 校验时冲突即拒绝加载（BAD_ARGUMENT 变体，04 §3.6）。
- **理由**：信封模型（N1）与命令超时（N10）要求每次进程调用可终结；流式/长连接列为未来 ADR。
- **代价**：不适合实时管道场景；文档明示。

### ADR-010 进程/instance 路由与超时取消粒度

- **问题**：一个插件进程可服务多个 instance（04 §1），但 net/rpc 传输无 context；stdlib `rpc.Client.Call` 无 ctx 参数，TLS/db 连接无法跨界携带 Go context。
- **决策**（三件事一并定死）：
  1. **每 instance 一个独立 go-plugin 服务对象**：宿主在插件进程内按 `plugin:instance` 注册多个服务对象（SDK 的 `Serve(meta, impls map[string]any)` 按 instance 名挂载各自 `DBQuery`/`MQConsume`/`FileRead`（+可选写接口）实现），RPC 方法第一个参数携带 instance 路由键（请求结构含 `InstanceID`）。每一 instance 持有独立连接与独立 `ConnConfig`（含各自 `WriteAllowed`）。
  2. **请求内携带宿主 deadline**：RPC 请求报文含 `DeadlineUnixNano int64`；SDK 服务端用 `context.WithDeadline(context.Background(), deadline)` 重建 ctx 传入插件的 `Query(ctx, …)` 等方法——取消是**软取消**（SDK 端 ctx 取消，宿主不杀进程）。
  3. **宿主侧强取消 = 进程粒度**：宿主命令超时（30s 默认）到达后，宿主先发 `Cancel{InstanceID}`（软取消），若插件未在短宽限（默认 2s）内返回，则**关闭该插件进程连接**——同一进程上的其他 instance 的在途调用会一并中断（有界窗口内影响面 = 该插件进程，文档明示；插件可自行决定每 instance 独立进程以获得完全隔离，属插件方选择）。
- **理由**：stdlib net/rpc 无 ctx 透传，只有"请求报文带 deadline + 进程粒度强杀"是物理可行路径；每 instance 独立服务对象使连接归属明确，避免跨 instance 串连。
- **代价**：进程内多 instance 共享进程生命周期；强杀粒度粗（同进程其他 instance 受影响）。这是 N10 超时语义的权威定义，03 §5 / 04 §5.6 / 08 §3 与此一致。

### ADR-011 宿主自研 go-plugin 兼容客户端（零协议库）

- **问题**：N3 要求空载宿主 <10MB；实测直接 require go-plugin 的 client 库会把 go-hclog / grpc / protobuf 拖进宿主，`loom version` 空载体积 14.6MB 超标（N3 违反）。
- **决策**：**宿主（cmd/loom + internal/ + sdk/client/sdk/types）禁止 import go-plugin / gRPC / protobuf**；在 `internal/runtime` + `sdk/client` 实现自研极简 net/rpc 客户端，wire 协议与 go-plugin v1.7.0 服务端**完全兼容**（插件侧零改动）：
  - 握手：magic-cookie env → 协议行 `core|api|tcp|addr|netrpc|`（无 TLS 第 6 段空）→ net.DialTCP + KeepAlive → yamux 会话；
  - 流序：依次 Open control / stdout / stderr；`Control.Ping` 存活校验 → `Dispenser.Dispense("loom")` 取 broker id → broker 新流写 id(LE32) 读 ack(==id)；
  - 业务 RPC 服务名 `"Plugin"`（`Plugin.Query` 等，不是 `loom.*`）；首个业务 RPC 为 `SdkVersion` 握手（0.x 全等）；
  - stdout 双信道监视（yamux 流 0 + fd1 管道尾部）→ 单 JSON 信封校验（ADR-006）。
  - go-plugin 仅作为**插件端**服务端依赖，只被 `sdk/plugin` 链接（插件进程内）。
- **实测**（M1）：`CGO_ENABLED=0 go build -ldflags="-s -w" -o loom.exe` → **5.93MB**（记录到 08 §1）。
- **代价**：wire 协议升级需在 SDK 侧跟进；自研面仅握手/传输，不含 TLS（不注入 `PLUGIN_CLIENT_CERT`，MV P 裸 TCP 回环）。

### ADR-012 文件型嵌入式 SQL 库：plugins/db-file（本地无服务验证载体）

- **问题**：M2 守卫验收需要 db 插件，但不可依赖真实 PG/MySQL 才能跑通全链路；需求要求"基于文件验证"——即插件骨架/守卫/写策略/连接级只读链路能在**本机无外部 DB 服务**时完成真实验证。
- **决策**：
  1. **`plugins/db-file`**：用 modernc.org/sqlite（**纯 Go、CGO_ENABLED=0**）实现文件型嵌入式 SQL 库插件，单文件持久化 `.db`、嵌入式、SQL 子集、进程内。能力声明 `db.query` / `db.write` / `db.schema`，manifest `guard.sql_param=sql`（fail-closed 必填）。提供 `initdb` 子命令建库（插件进程内执行）。
  2. **引擎是插件内部细节、选型即现有实现**：SQLite 是纯 Go 生态中最成熟的**嵌入式单文件 SQL 引擎**（零进程外依赖、进程内运行、单文件持久化，满足"基于文件本地验证"）；它是 db-file 插件的**现有实现载体**，与任何外部数据库驱动无实现/依赖/转换关系。"基于文件验证"由 SQLite 担当，引擎选型属插件内部细节（决策 3），后续可在插件内部替换为任何存储引擎而宿主零感知。
  3. **宿主对引擎零感知**：宿主只按标准插件流程拉取能力，对"SQLite / PG / MySQL / Oracle"零感知；后续任意 db 驱动（PG、MySQL、Oracle、OceanBase 等）按同一模式扩展，宿主零改动——"一切皆插件、宿主零驱动"的实证。
  4. **通配实例注册（ADR-010 细化）**：sdk/plugin 的 `Serve(meta, impls)` 支持注册键 `"*"`（通配）：查表时先精确匹配，未命中再回退通配实现（插件内部按 `instanceID` 自管 per-instance 连接表）。单进程服务任意多实例的插件的标准写法；echo 等固定实例插件不受影响（向后兼容）。
- **理由**：db 驱动可以各自 Cert 不同、实现不同，但都必须走同一条标准插件流程（manifest → 握手 → Plugin.* RPC → 信封）；文件库验证守卫/写放行/连接级只读，不依赖 Docker 与真实服务。
- **代价**：SQLite 与 PG/MySQL 的 SQL 方言存在差异，守卫分类器采用 DialectGeneric（05 §1.2 已定义），测试用例避免方言专属语法。

### ADR-013 一切皆插件：manifest 声明的守卫方言（guard.dialect）

> ⚠️ **已被 ADR-027 废止**（宿主授权层整体下线）。本节保留作决策史；现行语义以 ADR-027/028/029 为准。

- **问题**：宿主 `guard.Check` 硬编码 `DialectGeneric` 分类一切 db 能力（08 §2.1 "宿主零驱动"只对**连接**成立，**守卫语法仍由宿主猜方言**）。这使 Redis 分类器（05 §1.3）无法接线、PG/MySQL/Oracle 方言差异无法表达——"新驱动 = 新增插件"在守卫这一环并不成立。
- **决策**：
  1. **manifest 新增 `guard.dialect` 字段**（04 §3.5/§8 补充）：db 能力声明其 SQL/命令文法归属哪个方言，取值枚举 `generic` / `postgres` / `mysql` / `oracle` / `redis`（与 05 §1.2/§1.3 分类器一一对应）。
  2. **缺省 `generic` fail-closed**：未声明即按 `generic` 处理（与现行为一致，向后兼容）；`redis` 是**命令文法**（非 SQL），`guard.sql_param` 指向的入参按 Redis 命令按行分类（05 §1.3）。
  3. **守卫分派在宿主**：`guard.Check(ctx, svc, params, sqlParam, dialect)`；`db.query`/`db.write` 在 `dialect=redis` 时走 Redis 白名单/拒绝表（已实现 `classifyRedis`，M3 前接线），其余方言走 SQL 分类器（按方言选择分类精度，MVP 先 `generic` 与 `redis`，PG/MySQL/Oracle 细化为后续 ADR）。
  4. **能力面保持三 kind 不变**：`db`/`mq`/`file` 是宿主命令面（CLI 子树），`guard.dialect` 是插件自述，不新增宿主命令。
  5. **能力名机制化校验（而非枚举白名单）**：`registry.Validate` 对 `capabilities` 不再使用"已知能力名枚举"拒绝新能力——新 kind/新能力（`nosql.query`、`cache.get`…）只需满足**格式 + 归属**即通过：每个能力名必须是 `<kind>.<name>`（两个非空段，仅 `[a-z0-9._-]`，`.` 恰好一个），且**前缀必须等于 manifest 声明 `Kind`**（`db` 插件不得声明 `mq.consume`，防跨 kind 伪装）。是否"该能力名有宿主处理链路"属于 ADR-014（注册表驱动装配），本 ADR 不承载。
- **理由**：守卫语法必须由插件自述而非宿主猜测，与 ADR-012 "引擎是插件内部细节"对称——宿主对 SQL 方言零感知，真正实现"一切皆插件"。dialect 是枚举而非自由字符串，防止 typo 静默回退到 generic（fail-closed）。
- **代价**：manifest 新增必填/可选字段；sdk 与插件样例需同步声明；未来出现新文法（如 MongoDB 查询 DSL、Cassandra CQL）需扩展枚举 + 分类器（走新 ADR，不动宿主架构）。

### ADR-015 写策略词表随守卫方言机制化（db-redis 真实插件验证驱动的硬编码消除）

> ⚠️ **已被 ADR-027 废止**（宿主授权层整体下线）。本节保留作决策史；现行语义以 ADR-027/028/029 为准。

- **问题**：写策略 `operations` 词表（`internal/policy.validateOp`）硬编码 SQL 四动词 `INSERT/UPDATE/DELETE/MERGE`，而 Redis 方言守卫（ADR-013）在 `guard.Result.Ops` 中返回的是**命令名**（`SET`/`DEL`/`EXPIRE`…）。结果：**db-redis 读链路通、写链路永远无法策略放行**（`CanWriteOp(instance,"SET")` 恒 false，且 `operations: [SET]` 在策略解析期即被判非法）。"新驱动 = 新增插件 + 自述方言"在**连接**与**守卫文法**两环成立，却在**写策略词表**这一环被宿主枚举卡死——多协议（oracle/pgsql/redis/mysql/oceanbase…）的"写"注入到同一套策略体系时失效。这是 db-redis 真实插件（ADR-012 同款流程）在 M3 验证中暴露的架构缺口，属"硬编码"而非"新需求"。
- **决策**：
  1. **写词表单一来源**：`guard` 包导出 `guard.WriteOps()`（返回当前守卫认可的写动词集合 = SQL 写词表 `writeVerbs` ∪ Redis 写命令表 `redisWrite`）。`internal/policy.validateOp` 不再自持枚举，改为**校验 op ∈ guard.WriteOps()**（`*`/`all` 宽泛授权保留）。
  2. **词表演进归守卫分类器**：新方言/新写命令 = 扩展 `guard` 分类器（走新 ADR），写策略自动继承，宿主 policy 零改动。"一切皆插件"闭合到写策略层：**策略词表随方言机制化，不再复制任何文法枚举**。
  3. **缺省 fail-closed 不变**：策略 `operations` 只放行写在词表内的动词；词表外（如 DDL `DROP`、未知命令）解析期拒绝，语义与 ADR-013/H9 一致。
  4. **连带的分类器修正（G2）**：`redisWrite` 与 `redisRead` 原**同时**含 `TTL`/`PTTL`，而 `classifyRedis` 先查写表 → TTL/PTTL 被误判为写命令（`db.query TTL k` 被拒、`db.write TTL k` 反被守卫放行）。修正：TTL/PTTL 移入 `redisRead`（纯读语义，无副作用）。另文档对齐实现现状：`SORT`（含无 `STORE` 变体）整体按写命令处理（fail-closed 更保守，MVP 不做 `STORE` 变体参数级区分；无 `STORE` 放行细化走后续 ADR）。
  5. **宿主依赖不新增**：`internal/policy` 引入 `internal/guard`（两者均仅 stdlib + sdk/types，host 零协议库约束不变）。
- **理由**：写策略词表与守卫分类器高度耦合——分类器输出 `Ops` 即策略匹配输入，二者词表必须同源，否则必然出现"分类器认可但策略词表不认"的死角（本 ADR 消除的正是该死角）。机制化校验（ADR-013 能力名同思路）取代枚举，是"宿主零驱动"原则在策略层的最后一环。
- **代价**：`internal/policy` 出现对 `internal/guard` 的依赖（宿主内部，无协议库，无环形）；写策略允许的 operations 集合扩到包含 redis 命令名（行为变化，仅影响新申明；既有 SQL 策略字面相容——`INSERT/UPDATE/DELETE/MERGE` 均在 WriteOps 内）。

### ADR-016 能力入参自述：manifest config_schemas（draft-07）

- **问题**：03 §4.2 要求 `loom schema <service>` 输出 draft-07（含 `properties`/`required` 入参契约），但宿主无从得知每个能力接受哪些参数——M1 前 `loom schema db.query` 只输出 `{capability, instances}`（缺 `$schema`/`properties`/`output`/`readonly`）。若宿主硬编码参数名（如 `sql`），又与 ADR-012 "宿主零驱动、引擎是插件内部细节" 冲突——接入新驱动（oracle/pgsql/redis/mysql/oceanbase…）时宿主又要加一行枚举，"后续扩展只改插件"不成立。
- **决策**：
  1. **manifest 新增 `config_schemas` 字段**（04 §3 补充）：`capability → draft-07 JSON Schema 对象`，声明该能力的**入参**契约（`properties`/`required`/`additionalProperties` 等）。插件是入参的权威声明者，宿主不猜测。
  2. **宿主合成，不执行校验**：`loom schema <service>` 由宿主**合成**输出 draft-07——`$schema`（固定 `http://json-schema.org/draft-07/schema#`）、`title`（能力名）、`properties`/`required`（透传插件 config_schemas）、`output`（按 SDK 返回类型推导，见 03 §4.2）、`readonly`（写能力 false，其余 true；写能力集合 = `db.write`/`mq.publish`/`file.write`/`file.delete`）、`instances`。宿主不执行 JSON Schema 校验（校验库留 M5 决策，07 §1 已注明）；未知能力退回省略 `output`。
  3. **机制化校验（防幽灵 schema）**：`registry.Validate` 要求 config_schemas 声明的每个能力名**必须**也在 `capabilities` 里（防插件声明未实现能力的 schema）；值必须是合法 JSON 对象。**不声明 = 向后兼容**（旧插件省略 `properties`，`$schema`/`output`/`readonly` 仍输出）。
  4. **host 保留 flag 不冲突**：`--instance`/`--timeout` 等宿主 flag 不在 config_schemas 内声明（04 §3.6 保留 flag 约定不变）。
- **理由**：与 ADR-013（`guard.dialect` 文法自述）对称——**入参契约由插件自述**，宿主只做合成与透传；新能力 = 插件声明 config_schemas，宿主零改动。"扩展只改插件"在自省面闭环（schema 是 Agent 消费的第一入口，03 §4.1）。
- **代价**：插件 manifest 体积略增（每能力一个 schema）；宿主 `output` 仍是按已知能力合成的枚举（`db.query`/`db.write`/...，未知能力省略）——output 的结构化自述（SDK 类型反射）留 ADR-014 注册表驱动装配一并解决。

### ADR-017 插件错误码的线协议编码（net/rpc 只传 error 文本）

- **问题**：`sdk/plugin` 服务端返回 `*types.PluginError{Code, Message}`，但 go-plugin 的 net/rpc 走 gob，`error` 接口只传递 `Error()` 的**字符串**；客户端拿到的是 `errors.New(text)`，类型已蒸发。结果：插件侧 `CONNECT_FAILED` / `PATH_VIOLATION` / `SERVICE_NOT_AVAILABLE` / `READONLY_VIOLATION` 等结论跨进程后**一律退化为 `GENERIC`**，03 §3.1 的 code→exit 映射（当时为 5/4/3/3；其中 `READONLY_VIOLATION` 已由 ADR-027 删除，现为 5/4/3）全部失效——agent 只能看到"通用失败"。
- **决策**：
  1. **错误文本即编码**：`PluginError.Error()` 固定为 `<CODE>: <message>`（`": "` 分隔）。这是 SDK 侧一直在用的形态，把它提升为**协议约定**。
  2. **宿主侧还原**：`types.DecodeWireError(err)` 在 `sdk/client` 的每次调用上执行——前缀命中 `IsKnownCode` 白名单则还原为 `*PluginError`，否则降级 `GENERIC`（不把任意文本误判成码）。
  3. **gob 消息体不变**：不新增 RPC 方法、不改请求/响应结构，第三方插件**无需改动**，照旧 `return types.E(code, msg)` 即自动获得保真。
- **理由**：错误码是 agent 分支决策的唯一依据（03 §3.1），必须跨进程保真；用既有文本形态承载编码，改动面最小、向后兼容，且不违反宿主零协议库约束。
- **代价**：`message` 里若天然含有形如 `XXX: ` 的前缀且 XXX 恰是已知码，会被误识别——靠 `IsKnownCode` 白名单收敛风险；`DecodeWireError` 成为 client 的必经路径（单测覆盖）。

### ADR-018 `ConnConfig.Params`：instance.config 平面化进连接描述符

- **问题**：04 §4.1 的 `ConnConfig` 只有 `DSN`，而真实驱动需要多参数（Kafka `brokers`、SFTP `host`/`port`/`user`/`root`、PG `sslmode`）。M3 插件要么读不到配置，要么各自发明"从 env 读"的旁路——后者直接违反 T9（插件环境最小化，`cmd.Env` 只有白名单），前者让"新增驱动只改插件"不成立。
- **决策**：
  1. **宿主平面化**：`session.connConfig` 把 `instance.config` 的全部键转成字符串写进 `ConnConfig.Params`——标量原样、`[]any`/`[]string` 以 `,` 连接、其余结构 `json.Marshal`。
  2. **凭据同层**：`credentials.ResolveAll` 的解析结果按同名键并入 `Params`（`dsn` 优先取凭据解析值），凭据**值**只出现在这次 RPC 报文里，仍绝不进插件 `cmd.Env`（T9 不变）。
  3. **file 类补 `root`**：`root` 与 `dsn` 一样作为文件类连接的默认寻址（04 §4.3）。
  4. **插件只读不猜**：插件从 `Params` 取自己需要的键，缺键即 fail-closed 报 `CONNECT_FAILED`；宿主对键名零语义（不认识 `brokers` 也不认识 `sslmode`）。
- **理由**：连接描述符是宿主→插件的**唯一**配置通道；把它做成开放键值集合，才能让宿主保持"零驱动感知"而插件仍能收到完整配置。
- **代价**：`Params` 是弱类型字符串表（数值/布尔需插件自行解析）；嵌套结构退化为 JSON 字符串（M3 无人使用，若需要再走新 ADR 引入结构化 `Params`）。

### ADR-019 写策略 schema 以 `allow:` 列表为规范格式（旧 `instances:` 兼容）

> ⚠️ **已被 ADR-027 废止**（宿主授权层整体下线）。本节保留作决策史；现行语义以 ADR-027/028/029 为准。

- **问题**：05 §2 的写策略样例是顶层 `allow:` 列表（每项 `service`/`instance`/`operations`/`topics`/`paths`），与 08 §2 的 `Policy{Allow []AllowEntry}` 一致；但实现只认 `instances: <id>: allow:` 的旧写法。文档样例照抄进 `write-policy.yaml` 会被**静默解析成空策略**（= 全只读），fail-closed 方向安全但语义错位，且 agent/用户按文档写必然"写不进去"。
- **决策**：
  1. `policy.Load` **同时**接受两种顶层形态：规范 `allow:` 列表，与旧 `instances:` 映射；旧写法解析后归一化为同一 `[]AllowEntry`。
  2. **R3 缺维度拒绝不变**：条目缺 `service` 等必需维度仍报错；`operations` 词表仍取 `guard.WriteOps()`（ADR-015）。
  3. **空 `allow` 合法**（= 全只读），不视为损坏；YAML 破损/非法 op → `POLICY_INVALID`(1)，不静默降级。
  4. **通配校验前置**：`paths`/`topics` 仅允许尾部 `*`/`**`（R4），中缀通配在**解析期**拒绝，不留到匹配期。
- **理由**：文档是权威，实现向文档收敛；同时保持旧策略文件可读（不制造迁移事故）。fail-closed 语义与 R1–R6 全部不变。
- **代价**：`policy.Load` 多一层形态嗅探（单测覆盖两种形态 + 混合非法形态）。

### ADR-020 校验分层与错误优先级单调（边界检查先于插件绑定）；echo 收敛到唯一执行路径

> ⚠️ **分层顺序与 echo 收敛仍现行；第 1 点 L2/L4 的守卫与策略步骤已被 ADR-027 取代**——现行 L2 只剩参数形状、路径边界（`pathroot`）、SQL 取文本，L4 已删除。

- **问题**：M1/M2 复核发现两处"基础不牢"：
  1. **错误优先级倒置**：`newSession` 把"定位实例"和"定位插件二进制"合成一步，导致 `--path ../../etc/passwd`（越界，安全相关）在插件未安装时报 `PLUGIN_UNAVAILABLE(4)`，而 `--path ""`（参数错）也报 `PLUGIN_UNAVAILABLE`。**环境状态掩盖了输入结论**——agent 得到的是"环境坏了"，而真实原因是"你越界了/你参数错了"，安全信号被稀释。
  2. **echo 旁路**：08 §2.1 要求 db/mq/file/echo 共用唯一执行路径（M2 验收已勾选），但 `echo.go` 自行实现了 locate→spawn→RPC→信封一整条链路，且不读 manifest、不做能力声明二分。它同时是插件作者的样板——"抄 echo 抄出旁路"会直接破坏 ADR-011/012 的收敛命题。
- **决策**：
  1. **流程分层**（08 §2.1 细化为 L1–L5，顺序即错误优先级）：
     - L1 `newSession`：`--instance` → `config.Load` → `findInstance` → `parseRef` → 超时 ctx（只依赖 config）
     - L2 **本地守卫**：`guardGeneric`（参数形状/限额）、`resolvePath`（file root 边界，05 §1.7）、`requireSQLText`——**只依赖 config，不依赖插件是否安装**
     - L3 `bind`：`registry.Find` → `ReadManifest` → 能力声明二分
     - L4 **方言守卫 + 策略**：`guardSQL`（需 manifest `guard.sql_param`/`guard.dialect`）→ policy 维度放行
     - L5 `run`：Spawn →（连接型能力）Connect → 能力 RPC → stdout 纯净校验 → 信封
  2. **优先级单调**：`BAD_ARGUMENT`/`PATH_VIOLATION`/`UNKNOWN_INSTANCE` 恒先于 `PLUGIN_UNAVAILABLE`/`SERVICE_NOT_AVAILABLE`；`POLICY_INVALID` 先于任何执行。安全判定不得被环境缺失掩盖。
  3. **echo 回归唯一路径**：`echo.go` 改为使用 `session`；唯一差异点是 `needConnect=false`（echo 无连接语义，08 §2.1 的 Connect 属能力族前置而非协议固定步骤）。`session.extraEnv` 承载命令面显式声明的白名单环境变量（`LOOM_ECHO_CHAOS`），T9 语义不变。
  4. **echo 需配置实例**（ADR-008：命令以 instance 寻址）——不再有"无 config 也能 echo"的隐式旁路。
- **理由**：错误码是 agent 的决策输入，"谁的错"必须稳定可判；插件安装状态属于环境噪声，不能参与输入合法性的判定。echo 作为样板必须与生产插件同构，否则收敛命题在文档上是勾选的、在代码上是假的。
- **代价**：`echo` 从"免配置自检"变为"需配置实例"（M1 冒烟需先写 config；docs/10 验收用例同步）；`session` 增加 `bind` 阶段与 `needConnect`/`extraEnv` 两个字段；命令面需显式调用 `bind()`（漏调即无 manifest，`guardSQL` 会 panic——由 CLI 回归测试兜住）。

### ADR-021 配置面按文档归一（映射形态 / 裸写 plugin 引用 / 内联凭据引用）

- **决策**：`config.yaml` 同时接受三种文档已声明的写法，解析后归一为同一 `[]Instance`：
  1. `instances` **映射形态**（02 §4 示例：`instances: { id: {...} }`）与数组形态（`- id:`）等价；
  2. `plugin` 可**裸写驱动名**（`plugin: db-postgres`），kind 由驱动推断并与命令所属 kind 比对；仍兼容 `kind:driver`；
  3. instance `config` 内的值可**内联凭据引用**（`dsn: "env:PROD_PG_DSN"`、`brokers: ["env:KAFKA_BROKERS"]`），
     由宿主在组装 `ConnConfig` 时解析；明文**只进 RPC 报文**，绝不进插件 `cmd.Env`（T9 不变）。
- **理由**：文档是契约，实现只支持数组 + `kind:driver` + 独立 `credentials:` 段 ⇒ **照文档写配置起不来**。
  这是文档与实现的直接冲突，必须收敛到文档侧。
- **代价**：`config.ParsePluginRef` 需从驱动名推断 kind（推断失败 → `SERVICE_NOT_AVAILABLE`）；
  内联引用使"凭据声明位置"从一处变为两处（instance 级 `credentials:` 与内联），文档需明确二者并集语义。

### ADR-022 写请求下发「守卫已放行的语句序列」（切分单一来源）

> ⚠️ **已被 ADR-027 废止**（宿主授权层整体下线）。本节保留作决策史；现行语义以 ADR-027/028/029 为准。

- **决策**：`types.WriteRequest` 增加 `Statements []string`。宿主用 `guard.SplitSQL` 切分、逐条分类、
  逐条过策略后，把**同一份语句序列**随请求下发；插件按序执行、不重新切分、不增删，`affected` 为各条之和
  （多语句在同一事务内执行，任一失败整体回滚）。`Statements` 为空时插件回退为按 `SQL` 单串执行（兼容旧宿主）。
- **理由**：修复两个缺陷，同一根因。
  1. **判定集 ≠ 执行集**（安全）：宿主切分逐条分类，但下发的是原始整串，引擎/驱动会**再切一次**；
     两套切分规则一旦有差异，被守卫放行的语句与真正执行的语句就不是同一组。fail-closed 必须保证二者恒等。
  2. **`affected` 失真**（正确性）：引擎对多语句 `Exec` 只返回一条语句的 `RowsAffected`
     （实测 `INSERT a; INSERT b` 实际插入 2 行却报 `affected:1`），信封不再"即真值"。
- **替代方案**：插件内复制一份切分器 —— **否决**：引入第二套切分规则，反而放大第 1 个缺陷。
- **代价**：SDK 报文增大（语句序列重复一次 SQL 文本）；`Statements` 语义成为协议契约的一部分
  （04 §4.1 已补）；第三方插件若不读 `Statements` 则退化为旧行为（单串执行，`affected` 不保证累加）。

### ADR-023 DDL 策略化放行（修订 H9：从"一律拒绝"到"安全子集 + 策略显式放行"）

> ⚠️ **已被 ADR-027 废止**（宿主授权层整体下线）。本节保留作决策史；现行语义以 ADR-027/028/029 为准。

- **决策**：DDL 首动词（`CREATE`/`DROP`/`ALTER`/`TRUNCATE`/`RENAME`）进入**写词表**（`guard.WriteOps()`），
  可由写策略 `operations` 显式放行；但必须通过 `classifyDDL` 的**对象白名单**二次校验：
  - **可放行**：作用于 `TABLE` / `INDEX` / `VIEW` / `SEQUENCE` 的 DDL（含 `IF [NOT] EXISTS`、`OR REPLACE`、
    `UNIQUE`、`TEMP` 等修饰词）；
  - **永久拒绝（即便策略放行）**：能引入可执行体、越权或越出实例边界的语句 ——
    `CREATE FUNCTION/PROCEDURE/TRIGGER/EVENT`、`CREATE EXTENSION`、`CREATE/DROP DATABASE|SCHEMA`、
    `CREATE USER|ROLE`、`GRANT`/`REVOKE`、`ALTER TABLE … OWNER TO`、`ENABLE ROW LEVEL SECURITY`、`CREATE POLICY`、
    `CREATE FOREIGN TABLE`。
- **H9 新语义**：H9 由「DDL 无论策略如何一律拒绝」修订为「DDL 仅当**对象在安全子集内**且**策略显式放行**
  时才可执行」。**默认仍然只读**（无策略文件 ⇒ 全只读，R1 不变）。
- **理由**：H9 原设计的意图是"避免写策略变死代码"（DDL 绕过 operations 词表），代价是 agent 无法建立自己的
  表结构——**不能建表就不是完整客户端**，agent-first 的核心能力（自主建表、改结构、清理）全部缺失。
  把 DDL 纳入写词表后，H9 的意图以"词表控制"方式保住了：不放行 `CREATE` 就依然建不了表。
- **代价**：放行 `CREATE`/`DROP` 意味着策略作者承担结构变更风险（可破坏既有数据）；文档需明确
  "DDL 授权应按 instance 单独授予，不与 DML 合并"；`ALTER TABLE … OWNER TO` 等经短语检测拦截，
  属语法层启发式，非语义解析（已知局限，记录于 05 §1.2）。

### ADR-024 依赖选型：非必要不自研（M1–M5 回溯适用）

- **决策**：**能用成熟库解决的一律用成熟库**；自研仅当"无库"或"库违反硬约束（CGO=0 / 体积 <10MB / 依赖方向）"
  时才允许，并必须在 ADR 中登记「被否决的候选库 + 否决理由」。完整条款与自研登记表见
  **AGENTS.md §6**（协作契约层）与本 ADR（架构决策层）。
- **本 ADR 直接促成的两处整改**：
  1. **db-redis**：原实现为 `miniredis` 自起内存 Redis + 插件内自研 RESP 客户端（`respFrame`/`respRead`），
     且 **`ConnConfig.DSN` 被完全忽略**——配任何地址都不会连过去，数据不跨调用持久。
     违反"有成熟库却自研协议"且属"本地替代后端冒充真实客户端"。
     → 改用 **`redis/go-redis/v9`**（事实标准客户端），真连 `DSN`，连不上即 `CONNECT_FAILED`（不做降级）；
     `miniredis` 仅作为**测试服务端**保留（测试依赖，不进生产路径）。
  2. **credentials `keyring:`**：原实现"默认构建明确不支持"——属"该用库却未实现"。
     → 改用 **`zalando/go-keyring`**（Windows Credential Manager / macOS Keychain / Secret Service），
     宿主体积 5.96MB → 6.05MB（仍远低于 10MB）；**无自动降级**语义保留（ADR-003）。
- **理由**：用户明确要求"DRY、用流行库、非必要不自研、一切皆插件（插件系统也用成熟库）"。
  自研协议实现把维护责任和协议风险留在自己手里，且极易像 db-redis 那样在"能跑通"的表象下
  缺失真实能力。
- **必要自研（保留）与理由**：宿主 go-plugin 客户端（`internal/runtime`，go-plugin 客户端库会引入
  gRPC + protobuf 破体积与依赖方向）、SQL 方言分类器与切分器（无 CGO=0 + 五方言覆盖的库）、
  写策略维度匹配（私有语义）、审计哈希链（私有事件模型）。**逐项登记见 AGENTS.md §6.3**。
- **代价**：宿主新增两个纯 Go 依赖（`go-keyring` 及其 `wincred`/`dbus` 适配），体积 +0.09MB；
  db-redis 语义变更（从"内存玩具"变为"真客户端"），原有依赖"任意占位 DSN"的用法不再有效，
  docs/10 的相关验收结论需同步修订。


### ADR-027 **废止宿主授权层**：删除 SQL/Redis 分类器与写策略引擎（授权归目标系统）

- **决策**：删除 `internal/guard`（splitter + classifier + guard.Check）与 `internal/policy`（写策略），
  删除 `ConnConfig.WriteAllowed`、`WriteRequest.Statements`、`guard.sqlParam` / `guard.dialect` 声明、
  `READONLY_VIOLATION` / `POLICY_INVALID` 两个错误码与 `write-policy.yaml`。
  保留并把 `filepath.go` 提炼为独立包 `internal/pathroot`（声明式 root 边界，不是规则引擎）。
  `db query` / `db write` 退化为**结果形态选择器**（`columns+rows` vs `affected`），不再表示权限。
- **废止的 ADR**：ADR-005（AST 只读守卫）、ADR-013 的 `guard.dialect` 部分、ADR-015（写词表）、
  ADR-019（策略 schema）、ADR-022（下发语句序列）、ADR-023（DDL 策略化）。ADR-002（SQL 解析器）随之不再需要。
  保留 ADR-003/017/018/020/021/024 的其余约定（凭据、错误码线协议、参数平面化、校验分层、配置面、库优先）。
- **理由（为什么不是偏好，而是必须）**：
  1. **不安全**：词法分类器判不出 `SELECT my_writing_func()`、动态 SQL、`COPY`、存储过程体的写语义。
     它只拦"守规矩的用户"，而攻击者绕过 loom 直连即可——安全收益接近零。
  2. **伤可用**：分类器必须跟每种方言演进，误判直接砍能力。实例：`CREATE TRIGGER … BEGIN …; … END`
     被切分器在块体内分号处截断，第二段 `END` 被判为"会话控制"而拒绝（本 ADR 的直接触发点）。
  3. **重复**：目标系统已有完备且强制的授权（GRANT/RLS/只读副本/ACL/chroot）。
     "同一事实两处表达"违反 DRY，且更弱的那一处会持续制造 bug。
  4. **违背产品定位**：loom 是**完整客户端**，不是"安全沙箱"。用户要的能力是"驱动支持就能做"。
- **替代方案（已否决）**：
  - *保留只读默认、只把 DDL 放开*：仍在维护分类器，问题 1/2 不变。
  - *保留策略但改成"命令级开关"*：能挡住误连 writer 账号，但无法表达"哪个表能写"，
    且用户仍需为每个实例写一遍配置——不如直接把账号配成只读。
  - *用词法库（如 vitess sqlparser / pg_query_go）替代自研分类器*：只解决 2 不解决 1；
    pg_query_go 需 CGO，违反 I9/CGO=0。
- **代价与接受的风险**：
  - 失去"事故护栏"：若把 writer 账号交给 agent 且提示词出错，数据可能被改。
    → **缓解方式写进文档而非代码**：docs/05 §3.4 要求按用途分配专用账号（只读角色/ACL），
      这是唯一权威的授权点。这也是 psql / mysql / redis-cli 的既有立场。
  - `READONLY_VIOLATION` 从错误码表移除：驱动权限错误的原文会以 `GENERIC` + 原始 message 返回，
    agent 读 message 与目标系统文档即可决策（原文比我们的二次分类更准确）。
- **验收口径变更**：docs/08/10 中"守卫回归语料 / 分类器 fuzz / 策略 R1–R6 / WriteAllowed 绕过测试"整批下线；
  新增"完整客户端"断言：DDL、触发器体复合语句、多语句、显式事务、错误原文保真。

### ADR-028 错误消息原样保真（禁止包装）

- **决策**：`error.message` **恒为目标系统/驱动/协议的原始报错文本**——不截断、不改写、
  不加插件名前缀、不做"友好化"。结构：

  | 字段 | 职责 |
  |---|---|
  | `error.code` | 类别（连接失败/参数错误/路径越界/服务不可用/超时…），agent 据此分支 |
  | `error.message` | 目标系统原文（可能自带结构化信息：SQLSTATE、约束名、列名、行号、Kafka 错误码） |
  | `instance` / `plugin` / `command` | 定位，已在信封中，**不重复进 message** |

  唯一例外：DSN 中的口令在 message 中替换为 `***`（凭据脱敏，逐字保留其余部分）。

  **宿主自身产生的错误同样不包装**（判定规则）：`message` 只承载错误本身，
  **不得**再加 `load config failed: ` / `read manifest failed: ` / `read audit failed: ` 这类
  只表达"失败了"、不携带任何定位信息的动宾前缀——`command`/`instance`/`plugin`/`error.code`
  已经说明了是谁、哪一步、哪一类。反例与正例：

  | 形态 | 判定 |
  |---|---|
  | `load config failed: open cfg.yaml: The system cannot find the path specified.` | ❌ 无信息量包装，删前缀 |
  | `open cfg.yaml: The system cannot find the path specified.` | ✅ 原文即可读 |
  | `instance "app": missing dsn`、`parse config cfg.yaml: yaml: line 3: ...`、`--timeout invalid: time: invalid duration "x"` | ✅ 保留——前缀指明**哪个 instance / 哪个文件 / 哪个 flag**，是定位信息不是包装 |
  | `warnings[]` 内的 "plugin dir create failed: …" | ✅ 保留——warnings 无 code 字段，前缀是唯一定位来源 |
- **实现**：`types.PluginError.Error()` 仍是线协议编码 `<CODE>: <message>`（net/rpc 只传文本，ADR-017）；
  宿主侧用 `typesMsg()` 取 `PluginError.Message` 填入信封，**不再把 `<CODE>: ` 前缀写进 message**。
- **理由**：agent 需要可执行信息（哪个约束、哪一列、什么状态码）。"操作失败，请稍后重试"这类
  加工把所有可决策信息抹掉，且让跨系统排障必须回头读源码。
- **否决方案**：把驱动错误映射成我方错误码枚举——枚举必然不完备，且每次映射都是一次信息丢失。

### ADR-029 规格驱动（Spec-Driven）与借鉴成熟客户端

- **决策**：
  1. 每个对外可见行为（命令、字段、错误码、边界）必须先出现在 `docs/`，再写契约测试，最后写实现；
     三者缺一即视为未完成。
  2. 设计选择先对照成熟客户端（psql/sqlite3/redis-cli/kubectl/gh/docker/go-plugin/MCP）已有的裁决，
     说明"为什么那里不够用"，而不是"我们觉得更好"。
- **具体落地（本轮）**：
  - **SQL 语义**：学 psql/sqlite3——原样下发、不切分、不包事务、多语句与复合语句交服务端解释。
  - **PG 连接**：用 **simple protocol**（`pgx.QueryExecModeSimpleProtocol`），因为 extended protocol
    无法承载多语句；这也是 psql 的做法，且每请求一个新进程使 prepared statement 缓存无收益。
  - **Redis**：命令按行下发（redis-cli 批模式），协议实现用官方 go-redis。
  - **错误**：原文透传（ADR-028），与 Unix CLI "stderr 给人看、退出码给机器看" 的惯例一致。
- **代价**：多语句的 `affected` 由驱动口径给出（SQLite 为最后一条语句的计数），不再由我们累加。
  这是"不切分"的必然结果，写进契约（docs/04）而不是靠实现偷偷补。

### ADR-030 空数组恒为 `[]`（跨进程解码归一化）

- **问题**：gob 把零长切片编码成"长度 0"，解码端拿到的是 `nil` —— 信封里就成了 `"rows":null`。
  实测：`SELECT … WHERE 1=0` 返回 `"rows":null`；`db.query` 执行非 SELECT 语句返回 `"columns":null,"rows":null`。
  agent 必须写 `if rows == nil` 分支，违反 N1"字段集恒定、不做防御性解析"。
- **决策**：在**唯一的跨进程解码点**（`sdk/client.call`）调用 `types.NormalizeJSON(reply)`，
  用反射把解码结果结构体里的 nil 切片置为空切片。一处修复覆盖所有当前与未来结果类型，
  不在每个结果类型上重复处理（DRY）。
- **否决方案**：① 让插件返回非空占位 —— 污染数据；② 每个 client 方法各写一遍 —— 十余处重复。
- **代价**：每个结果多一次反射遍历（字段数十级，纳秒量级）；`nil` 与 `[]` 的语义差别（"没有"vs"空"）
  在协议层被放弃——这也是 03 §2.3 的既定契约：字段集恒定优先于 nil 语义。

#### 修订：归一化点从"解码点"上移到"信封写出点"

原决策把 `NormalizeJSON` 挂在 `sdk/client.call`（跨进程解码点）。实测发现这**只覆盖插件结果**——
宿主本地构造的结果根本不经过解码，照样漏：

- `loom config show` 在配置文件不存在时返回 `"instances":null`（`loadConfig` 对缺文件宽容，
  `config.File.Instances` 是 nil slice）；
- 同类风险：`status` 的实例列表、`schema` 的 instances、`audit list` 的 records。

而信封是**所有**结果的唯一汇聚点（本地构造与跨进程返回都经 `envelope.Write`），挂在那里才是单点。
原"否决方案 ①"的理由（"拿到的是 `any`，需要枚举类型"）不成立——反射能处理 `any`，
`NormalizeJSON` 已递归覆盖 struct 字段 / 切片元素 / map value。

**result 构造纪律**（配套约束）：`result` 用 `map[string]any`、切片或**指针**，不用 struct 值——
struct 值装进 `any` 后不可寻址，nil 切片补不成 `[]`（`redactConfig` 因此返回 `*configView`）。
`TestEnvelopeArraysNeverNull` 回归本地路径。

## 6. 架构对需求的覆盖自查

| 需求 | 落点 |
|---|---|
| N1 信封 | 单行 JSON + 字段集恒定；数组恒为 `[]`（ADR-030） |
| N2 纯净 CLI | 单二进制；无服务/UI/Web；go-plugin 仅 localhost 回环 |
| N3 空载 <10MB | ADR-001；CI 体积断言（07 §4） |
| N5 授权模型 | 目标系统授权（DB 账号/ACL/chroot）；loom 只做边界与传输；ADR-027 废止宿主守卫 |
| N6 故障隔离 | go-plugin 子进程；崩溃退避（04 §5） |
| N7 跨平台 | ADR-002/003；06 平台矩阵 |
| N8 DRY | ADR-007；宿主 go.mod 零协议依赖断言 |
| N16 错误原样保真 | ADR-028：`code` 表类别、`message` 原文透传 |
| N17 Library-First | ADR-024 + ADR-019（唯一自研例外：宿主 wire 兼容层） |
| N13 能力声明二分 | SDK 接口分离 + manifest 能力声明 + 宿主按声明装配（04 §4 / 05 §1）；已声明即进入执行 |