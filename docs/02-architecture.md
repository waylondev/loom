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
│  │ CLI Router │ │ Envelope Writer │ │ ReadOnly Guard (宿主独占)   │  │
│  │ (Cobra)    │ │ (stdout 唯一)    │ │ splitter+classifier+白名单 │  │
│  └────────────┘ └─────────────────┘ └───────────────────────────┘  │
│  ┌──────────────────────────────────────────────────────────────┐ │
│  │ Config (instances·plugins·policy·credentials)                 │ │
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
| 宿主 Guard | 命令级只读判定（AST/白名单）、写策略匹配 | 把判定逻辑下沉给插件 |
| 宿主 Envelope | 包装 stdout 信封、管理退出码、脱敏 | 向 stdout 写非信封内容 |
| 宿主 Registry/Runtime | 插件发现、manifest 与 sdkVersion 校验、子进程生命周期（崩溃退避/热重载/优雅关闭） | 信任插件自报告的安全状态 |
| 插件 | 只做协议通信，返回结构化数据 | 写 stdout、判断只读、改配置、写审计 |

## 3. 数据流（一次调用）

```
Agent ── loom db query --instance prod-pg --sql "SELECT ..."
  1. CLI 解析 → 定位 instance（config.yaml）与 service（db.query）
  2. Policy 加载（fail-closed）：无策略 ⇒ 全只读
  3. Guard.Check(service, params)：
       · capability 级写（mq.publish/file.write）→ 策略匹配，不匹配 → READONLY_VIOLATION(3)
       · db.query → splitter 逐语句 AST 分类 → 任一写语句 → READONLY_VIOLATION(3)
  4. Runtime 确保插件进程就绪（spawn/复用、握手、版本协商）→ RPC 调用
       · 连接描述符仅带宿主计算的 write_allowed=false（默认；Go 字段为 `types.ConnConfig.WriteAllowed`，两者同义，见 04 §4）
  5. 插件执行（连接级只读由插件按 write_allowed 强制设置）
  6. Envelope 封装（脱敏、metrics、exit_code 恒等）→ stdout 单行 JSON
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

### ADR-012 文件型本地库：plugins/db-file（h2 文件模式等价物）

- **问题**：M2 守卫验收需要 db 插件，但不可依赖真实 PG/MySQL 才能跑通全链路；需求要求"基于文件验证"（h2 是 Java 嵌入式文件库）。
- **决策**：
  1. **`plugins/db-file`**：用 modernc.org/sqlite（**纯 Go、CGO_ENABLED=0**）实现文件型嵌入式 SQL 库插件，功能对位 H2 文件模式（单文件持久化、嵌入式、SQL 子集、进程内）。能力声明 `db.query` / `db.write` / `db.schema`，manifest `guard.sql_param=sql`（H2 fail-closed 必填）。提供 `initdb` 子命令建库（插件进程内执行，等价 H2 `jdbc:h2:file:` 首次连接建库）。
  2. **引擎是插件内部细节**：宿主只按标准插件流程拉取能力，对"SQLite / H2 / PG"零感知；后续任意 db 驱动（真 H2、PG、MySQL）按同一模式扩展，宿主零改动——"一切皆插件、宿主零驱动"的实证。
  3. **通配实例注册（ADR-010 细化）**：sdk/plugin 的 `Serve(meta, impls)` 支持注册键 `"*"`（通配）：查表时先精确匹配，未命中再回退通配实现（插件内部按 `instanceID` 自管 per-instance 连接表）。单进程服务任意多实例的插件的标准写法；echo 等固定实例插件不受影响（向后兼容）。
- **理由**：db 驱动可以各自 Cert 不同、实现不同，但都必须走同一条标准插件流程（manifest → 握手 → Plugin.* RPC → 信封）；文件库验证守卫/写放行/连接级只读，不依赖 Docker 与真实服务。
- **代价**：SQLite 与 PG/MySQL 的 SQL 方言存在差异，守卫分类器采用 DialectGeneric（05 §1.2 已定义），测试用例避免方言专属语法。

### ADR-013 一切皆插件：manifest 声明的守卫方言（guard.dialect）

- **问题**：宿主 `guard.Check` 硬编码 `DialectGeneric` 分类一切 db 能力（08 §2.1 "宿主零驱动"只对**连接**成立，**守卫语法仍由宿主猜方言**）。这使 Redis 分类器（05 §1.3）无法接线、PG/MySQL/Oracle 方言差异无法表达——"新驱动 = 新增插件"在守卫这一环并不成立。
- **决策**：
  1. **manifest 新增 `guard.dialect` 字段**（04 §3.5/§8 补充）：db 能力声明其 SQL/命令文法归属哪个方言，取值枚举 `generic` / `postgres` / `mysql` / `oracle` / `redis`（与 05 §1.2/§1.3 分类器一一对应）。
  2. **缺省 `generic` fail-closed**：未声明即按 `generic` 处理（与现行为一致，向后兼容）；`redis` 是**命令文法**（非 SQL），`guard.sql_param` 指向的入参按 Redis 命令按行分类（05 §1.3）。
  3. **守卫分派在宿主**：`guard.Check(ctx, svc, params, sqlParam, dialect)`；`db.query`/`db.write` 在 `dialect=redis` 时走 Redis 白名单/拒绝表（已实现 `classifyRedis`，M3 前接线），其余方言走 SQL 分类器（按方言选择分类精度，MVP 先 `generic` 与 `redis`，PG/MySQL/Oracle 细化为后续 ADR）。
  4. **能力面保持三 kind 不变**：`db`/`mq`/`file` 是宿主命令面（CLI 子树），`guard.dialect` 是插件自述，不新增宿主命令。
  5. **能力名机制化校验（而非枚举白名单）**：`registry.Validate` 对 `capabilities` 不再使用"已知能力名枚举"拒绝新能力——新 kind/新能力（`nosql.query`、`cache.get`…）只需满足**格式 + 归属**即通过：每个能力名必须是 `<kind>.<name>`（两个非空段，仅 `[a-z0-9._-]`，`.` 恰好一个），且**前缀必须等于 manifest 声明 `Kind`**（`db` 插件不得声明 `mq.consume`，防跨 kind 伪装）。是否"该能力名有宿主处理链路"属于 ADR-014（注册表驱动装配），本 ADR 不承载。
- **理由**：守卫语法必须由插件自述而非宿主猜测，与 ADR-012 "引擎是插件内部细节"对称——宿主对 SQL 方言零感知，真正实现"一切皆插件"。dialect 是枚举而非自由字符串，防止 typo 静默回退到 generic（fail-closed）。
- **代价**：manifest 新增必填/可选字段；sdk 与插件样例需同步声明；未来出现新文法（如 MongoDB 查询 DSL、Cassandra CQL）需扩展枚举 + 分类器（走新 ADR，不动宿主架构）。

## 6. 架构对需求的覆盖自查

| 需求 | 落点 |
|---|---|
| N2 纯净 CLI | 单二进制；无服务/UI/Web；go-plugin 仅 localhost 回环 |
| N3 空载 <10MB | ADR-001；CI 体积断言（07 §4） |
| N5 宿主守卫 | §3 数据流第 3 步；ADR-005 |
| N6 故障隔离 | go-plugin 子进程；崩溃退避（04 §5） |
| N7 跨平台 | ADR-002/003；06 平台矩阵 |
| N8 DRY | ADR-007；宿主 go.mod 零协议依赖断言 |
| N13 写能力收口 | SDK 接口分离 + manifest 能力声明 + 宿主按策略装配（04 §4 / 05 §1.6） |