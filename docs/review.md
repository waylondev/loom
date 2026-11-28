# loom 方案评审

> ⚠️ **本文件为早期方案评审基线（Phase 0 存档）**，正式文档集见 [README.md](README.md)（00–09）。本文件的发现已并入正式文档；后续评审决议记录于 [09-review-log.md](09-review-log.md)。

- 评审日期：2026-11-28
- 范围：对"Agent-First 插件化 CLI 完整方案"做一轮技术评审（架构、约束、选型、契约、里程碑），**不含代码实现**
- 结论：**方案整体成立，架构骨架合理，可以开工**。主要风险集中在三处：① SQL 解析器的 CGO 依赖与 N3/N7 的冲突；② go-plugin 默认 gRPC 传输对二进制体积的影响；③ 只读守卫的绕过面需要连接级双保险。另有若干契约缝隙需要在下笔前定稿。

---

## 0. 总体结论

| 维度 | 评价 |
|---|---|
| 架构合理性 | ✅ 宿主/插件进程边界 + SDK 契约边界 + 宿主层守卫，三点取舍互相咬合 |
| 硬约束 N1–N8 | ✅ 7 项可行，1 项（N3 体积）有条件可行，需换传输模式并明确度量口径 |
| 选型 | ⚠️ 4 处需替换为纯 Go 实现（详见表 1），已给出替代方案 |
| 契约设计 | ⚠️ 基本清晰，但有 5 处缝隙需定稿时修正（详见 §5） |
| 可实现性 | ✅ 纯 Go + 无 .so 动态加载 + 子进程隔离，在 Linux/macOS/Windows 三平台可一致落地 |

一句话：**方案的核心取舍（进程边界换隔离与可信、SDK 收拢样板、宿主守卫兜底）没有问题，问题全在"具体选什么库、怎么保住 <10MB、只读守卫怎么不被绕过"这三件执行层的事上。**

---

## 1. 硬约束逐条核查（N1–N8）

| 编号 | 状态 | 说明与建议 |
|---|---|---|
| N1 stdout 严格 JSON 信封 | ✅ 可行 | 宿主是唯一写 stdout 的进程；插件 SDK 把 os.Stdout 重定向到 stderr 的做法正确且必要。需要补充一条：**插件 stderr 日志要有统一前缀**（如 `[plugin:db-postgres] `），否则宿主日志与插件日志混在 stderr 里无法区分（见 §5.4） |
| N2 纯净 CLI | ✅ 可行 | 单一二进制 + Cobra 命令树，无服务端进程，方向正确。注意 go-plugin 的子进程是宿主拉起的，不算"服务"。 |
| N3 空载 <10MB | ⚠️ 有条件 | **风险点**。cobra + go-plugin + google.golang.org/grpc + protobuf 的依赖树实测会让空载二进制到 **12–16MB**。对策见 §3。 |
| N4 只读默认 + 写策略显式开启 | ✅ 可行 | 文件策略 + 环境变量指向，flag 不能提权，设计正确。补充：策略文件本身要校验权限（0600）并用 semver 无关的清晰语法做 diff（见 §5.9） |
| N5 宿主层守卫、插件无权/无感 | ⚠️ 有缝隙 | 方案 §3.3 的 manifest configSchema 里出现了 `read_only` 字段——这与"插件无权感知只读"矛盾。**修正：宿主在转发 config 前剥离只读相关字段；插件永远看不到 read_only**（见 §5.1） |
| N6 故障隔离 | ✅ 可行 | 进程边界正确。补充：go-plugin 的 `ClientConfig{Managed: true}` 会接管子进程生命周期与重启；插件崩溃时宿主应返回 `exit_code 4` 并记录崩溃原因 |
| N7 三平台一致 | ⚠️ 有条件 | 只要**全链纯 Go** 即可达成。方案自己承认的例外（pg_query_go 的 CGO）必须解决，见 §2 表 1；Oracle/Kafka 驱动同样有 CGO 坑，需选纯 Go 实现 |
| N8 DRY | ✅ 可行 | SDK 独立 module + 宿主零协议依赖，成立。注意用 **go.work + replace** 管理 monorepo 内的多 module（宿主 / sdk / 各插件），避免"在宿主 go.mod 里 import SDK 导致循环或耦合" |

---

## 2. 关键技术选型核查（表 1）

| 能力 | 方案原选型 | 风险评估 | 建议 |
|---|---|---|---|
| 子进程插件基座 | hashicorp/go-plugin | ✅ 方向正确，三平台一致（TCP localhost 通信，非 Unix-only） | 保持；但**传输层改用 go-plugin 默认的 net/rpc 模式**（gRPC 是可选模式 `GRPCPlugin`），可省掉 grpc+protobuf 依赖树，体积立减 ~8MB（见 §3） |
| PostgreSQL SQL 解析器 | pg_query_go | ❌ **CGO**（编译期链接 C 的 libpg_query），Windows 上需要 MinGW/预编译 DLL，违反 N7 且与"无 CGO 依赖"自相矛盾 | 默认改用 **auxten/postgresql-parser**（纯 Go，CockroachDB parser 移植，SQL:2011 覆盖，[GitHub](https://github.com/auxten/postgresql-parser)）；把解析器做成接口，pg_query_go 作为可选增强（有 CGO 环境的用户自行启用） |
| MySQL SQL 解析器 | vitess sqlparser | ✅ 纯 Go，安全 | 保持 |
| PostgreSQL 驱动 | pgx | ✅ 纯 Go | 保持（`jackc/pgx/v5`） |
| MySQL 驱动 | go-sql-driver/mysql | ✅ 纯 Go | 保持 |
| Oracle 驱动 | （未指定） | ⚠️ godror 需要 Oracle Instant Client（CGO），不能选 | 用 **sijms/go-ora**（v3，纯 Go，[Oracle 官方博客确认无需 Instant Client](https://blogs.oracle.com/developers/connecting-a-go-application-to-oracle-database)；[xo/oracle](https://github.com/xo/oracle) 是其 v3 的维护分支，二选一即可） |
| Kafka 客户端 | （未指定） | ⚠️ confluent-kafka-go/r franz… 注意 **confluent-kafka-go 依赖 librdkafka（CGO）**，严禁选择 | 用 **segmentio/kafka-go**（纯 Go） |
| MQTT 客户端 | （未指定） | ⚠️ 需确认实现 | 用 **eclipse/paho.mqtt.golang**（纯 Go） |
| SFTP | （未指定） | ⚠️ 需确认实现 | 用 **pkg/sftp** + golang.org/x/crypto/ssh（纯 Go） |
| Redis 客户端 | （未指定） | ⚠️ 需确认实现 | 用 **redis/go-redis/v9**（纯 Go） |
| 语义版本判断 | （未指定） | — | `Masterminds/semver/v3` 解析 `>=1.0.0 <2.0.0` 约束 |
| 命令行框架 | Cobra | ✅ 三平台一致 | 保持 |

> 统一原则：**任何需要 CGO/外部动态库的依赖一律不进宿主和第一方插件**。这一点应当写进 loom-sdk 的 CONTRIBUTING，作为插件评审的硬门槛。

---

## 3. N3「空载 <10MB」的实现口径

保守估算（Go 1.26，amd64，不压）：

| 组成 | 体积 |
|---|---|
| 空 Go 二进制（含运行时） | ~1.8–2.5MB |
| + cobra | +~1.5–2MB |
| + go-plugin（net/rpc 模式） | +~1MB |
| + yaml.v3（读 manifest / 写策略） | +~1MB |
| + 宿主自身代码 | +~0.5–1MB |
| **合计（net/rpc 模式）** | **~6–8MB ✅** |
| 若换 gRPC 模式（grpc + protobuf） | **~12–16MB ❌** |

结论与对策：

1. **传输层用 go-plugin 的 net/rpc 默认模式**，这是能否守住 <10MB 的最大杠杆。
2. 构建统一加 `-ldflags="-s -w"`，可再省 20–30%。
3. CI 里加体积断言：`stat` 空载二进制，超过 10MB 即失败。
4. 度量口径定为：**`loom version` 空载二进制（不连任何插件、不含写策略文件）的压缩前大小**。
5. 插件的体积不计入宿主空载口径（这是进程边界带来的自然解耦，方案本身正确）。

如果未来确需 gRPC（例如要接 gRPC 生态工具链），再以 feature-flag 方式引入，而不是默认路径。

---

## 4. 只读守卫：绕过面分析与双保险建议

### 4.1 已覆盖的场景（方案正确）

- SQL：拒绝 DML/DDL、`WITH … DELETE`、`EXPLAIN ANALYZE UPDATE`、`SELECT FOR UPDATE`。这些确实需要真实解析器而非正则。
- Redis：命令白名单。
- MQ：consume 只读、publish 需策略。
- File：open/list 只读、write/delete 需策略。

### 4.2 需要补的绕过面（按风险排序）

| # | 场景 | 风险 | 建议 |
|---|---|---|---|
| 1 | **多语句**：`SELECT 1; DELETE FROM users;`（pg 的简单查询协议支持多语句） | 高 | 解析前先按语句切分（pg_query 的 split 能力 / 或自定义 splitter），**逐条**过守卫，任一语句违规即整体拒绝 |
| 2 | **PL/pgSQL 过程**：`DO $$ … $$`、`CALL`、`CREATE FUNCTION` | 高 | 默认拒绝 `DO`/`CALL`/`CREATE FUNCTION`，除非写策略明确放行 |
| 3 | **旁路读取/写入**：`COPY … TO/FROM`、`pg_read_file`、`lo_*`（大对象） | 中 | 默认拒绝 COPY 与信息泄漏类函数；如需运维巡检再按策略放行 |
| 4 | **事务性读取**：`BEGIN` 后执行写再 `COMMIT` | 中 | 守卫的补丁面是"单条语句"。建议叠加**连接级只读**（见 4.3），让 DB 拒绝一切写事务，绕不过 |
| 5 | **SQL 变体**：注释/* 内嵌 */、大小写、`;\n`、`UNION` 注入到写语句的解析歧义 | 中 | 解析器天然处理注释与大小写；fuzz + 语料回归（见 4.4） |
| 6 | Redis：`EVAL`/`SCRIPT`/`SELECT <db>`/`MULTI` | 高 | 默认拒绝 EVAL/SCRIPT/MULTI（事务内写无从拦截）、SELECT 切库；白名单之外一律拒绝（白名单语义而非黑名单） |
| 7 | MQ：**commit offset 本身是写 broker**（`__consumer_offsets`），MQTT 订阅会写会话/遗嘱 | 低 | 语义上定义为只读可接受，但要在文档里写明：`consume` 的 offset 提交由插件内部完成，不属于"用户写操作"；若要求严格，提供 `fetch`（不 commit）与 `consume`（commit）两个能力 |
| 8 | File：路径穿越 `../`、符号链接到宿主敏感路径 | 中 | 插件连接配置里声明根目录，宿主校验 list/open 的目标落在根内；write/delete 再叠加写策略 |
| 9 | **插件自身可执行的写**（插件接口里没有写方法，理论上无此面） | — | SDK 的 DB/MQ/File 接口只暴露只读方法签名，写方法需要单独接口（`WriteService`），宿主按策略决定是否装配——这在接口层面就把写能力收口了，值得在 SDK 设计里显式化 |

### 4.3 双保险建议（关键）

只靠 SQL AST 一层守卫，永远存在解析器差异和未来 SQL 特性的补丁面。**建议加连接级只读**：

- PG：连接串带 `options='-c default_transaction_read_only=on'`（或事务级 `SET TRANSACTION READ ONLY`），让数据库自身拒绝任何写事务——语法层解析与数据库层强制双保险。
- MySQL：连接参数 `sql_mode` 无关，可用 `SET SESSION TRANSACTION READ ONLY` 或缺省权限用户。
- Oracle：会话 `SET TRANSACTION READ ONLY`（go-ora 连接属性支持）。
- Redis：只读副本连接或 `ACL` 只读用户（`+@read`）。
- 注意：双保险的实现位置在**插件连接代码**里，而判定在**宿主守卫**里。两者职责不同：守卫决定"这条命令允不允许"，连接层决定"就算放行也无法真的写入"。这并不违反 N5——权限判定仍是宿主独占，连接层只是物理限制。

### 4.4 守卫正确性工程

- 为 SQL 分类器建**回归语料**（合法只读 / 合法写 / 伪装写 / 生僻 SQL 特性各一箩筐），CI 全量跑。
- 上 `go test -fuzz` 对 splitter 与分类器做模糊测试（纯 Go 解析器在这点上比 CGO 方案更好做 CI）。
- 分类结果与"写策略放行后的行为"做一致性测试：guard 判定只读 ≠ 数据库真能拒绝写，用 mock 插件验证协议层。

---

## 5. 契约缝隙与修正建议（下笔前需定稿）

1. **`read_only` 泄漏（N5 缝隙）**：manifest configSchema 中有 `read_only`，但 N5 要求插件无权感知。**修正**：host 在装填插件 config 前剥离只读字段；`read_only` 只存在于宿主概念（写策略文件决定），插件接口不出现该字段。文档 §3.3 示例需同步改。

2. **`loom schema` 输出与"JSON Schema"概念混用**：§6.1 示例输出是 `{"parameters":{...}}`，而 F6 要求的是 JSON Schema（可用 json-schema draft-07 描述输入参数与输出结构）。**修正**：`loom schema db.query` 返回完整的 JSON Schema 文档（`type/object/properties/required`），Agent 可直接用于 tool-calling 的 function 声明；`parameters` 只是其中一节的别名。顺手解决："命令自省 = manifest capabilities + 每个 capability 的入参 Schema + 出参 envelope schema"，三者合一是 F6 的完整交付。

3. **信封 `exit_code` 与进程真实退出码**：信封里有 `exit_code`，宿主进程自身的退出码也应与之保持一致（`os.Exit(envelope.exit_code)`），否则 shell 脚本拿不到程序化分支。**约定**：两者恒等。

4. **插件 stderr 日志约定**：SDK 把 stdout 重定向到 stderr 后，插件日志与宿主日志混流。**约定**：SDK 提供 `sdklog`（自动加 `[plugin:<kind>-<driver>]` 前缀）；宿主日志也统一加 `[host]` 前缀。Agent 只读 stdout，人类读 stderr 时有来源可辨。

5. **超时链路**（exit 6）：宿主侧 context deadline 要贯穿到 gRPC/netrpc 调用。go-plugin 客户端 `Call` 支持传入 ctx；插件侧 `ServeConfig` 需处理 ctx 取消（连接池释放）。文档要写清"命令级默认超时"（建议 30s，可 per-command 覆盖）与日志里的超时归属（宿主报，不怪插件）。

6. **版本协商分两层**：manifest `sdkVersion` 是**静态校验**（拉插件前读 yaml，够了）；但 SDK 与宿主的握手还应有**运行时版本交换**（首个 RPC 返回 SDK 版本），防止"manifest 伪造/陈旧但二进制新"的情况。不匹配时插件以 exit 4 退出、宿主报"版本不兼容"。

7. **进程模型与多实例**：同一插件（如 db-postgres）可能被配置指向多个实例（prod-pg / staging-pg）。建议明确：**宿主按 (kind-driver, instance_key) 管理进程**，同实例复用连接池，空闲回收（LRU + idle timeout），避免每个命令拉起/杀死子进程的抖动，也避免实例数爆炸时 OOM。

8. **插件崩溃恢复**：go-plugin `Managed: true` 下子进程退出会自动重启；但"崩溃中"的命令要拿到明确错误（`PLUGIN_CRASHED` + 退出码 4）。建议宿主对每个插件维护状态机：`discovered → spawned → ready → crashed(backoff) → respawn`，并在 `loom status` 输出可见。

9. **写策略文件守护**：策略文件路径来自环境变量 `LOOM_WRITE_POLICY`，需要注意：① 环境变量本身是否由可信方设置（Agent 不能自改）；② 文件权限校验（0600）；③ 变更后热重载（挺重要，运维改了不用重启宿主）；④ 策略语法校验失败时**拒绝启动**而非降级为"全放行"或"全拒绝"（明确默认值：校验失败 = 全部只读，最安全）。

10. **多 module 仓库结构**：用 `go.work` 把 `./`（宿主）、`./sdk`、`./sdk/testing`、`./plugins/*` 串起来；SDK 以 `github.com/loom-cli/loom-sdk` 发布，插件 `require` 它。**不要在宿主 go.mod 里 require 任何协议库**（N8 的硬性检查：`go.mod` grep 无 `pgx|kafka|sftp|ora`）。

11. **命名统一**：envelope 里 `command` 与写策略里 `service` 要用同一套命名空间（如 `<kind>.<capability>`：`db.query`、`mq.publish`）。`loom schema` 输出也用它，三处一致，Agent 不会困惑。

12. **密钥处理**：DSN 内含密码，落在 `~/.loom/config.yaml`。建议：① 权限 0600；② 支持 `env:` 引用（`dsn: ${PG_DSN}`），避免明文落盘；③ 信封/warnings/日志里**严禁回显 DSN**（插件错误消息脱敏）。

---

## 6. 与 dsh 的定位差异（一句确认）

dsh 是"运行 Agent 的外壳"，loom 是"给 Agent 用的协议工具集"——两者不冲突，loom 甚至可以作为 dsh 的 Agent 工具链（Agent 通过 `loom db query` 子进程拿 JSON 信封）。**不要在 loom 里塞 MCP Server 或 Web UI**（方案已明确排除，正确；否则身份就模糊了）。

---

## 7. 里程碑工作量估算（单人，含测试）

| 阶段 | 内容 | 估算 |
|---|---|---|
| M1 | 宿主骨架 + go.work 多 module + SDK(plugin.Serve/netrpc) + echo 插件 + 信封 + 体积断言 CI | 0.5–1 天 |
| M2 | 只读守卫：splitter + 分类器（纯 Go 解析器）+ Redis 白名单 + 回归语料 + fuzz | 1–1.5 天 |
| M3 | 第一方插件：db-postgres、db-redis、mq-kafka、file-sftp（纯 Go 驱动），含 mock 宿主测试 | 1–1.5 天 |
| M4 | `loom plugin init/build/install` + index.json + SDK 测试工具 + plugin-guide.md | 0.5–1 天 |
| M5 | 写策略文件 + 热重载 + `loom schema`（含 JSON Schema 输出）+ 端到端演示脚本 | 0.5–1 天 |
| **合计** | | **4–6 个开发日** |

前置条件：本机装 `go 1.22+`（已确认 1.26.4 ✅）；不接真实 DB 也能完成 M1/M2/M4/M5（用 mock 插件与 fake driver），M3 接真库需要 Docker 起的 PG/Redis/Kafka/SFTP 镜像。

---

## 8. 下一步建议

按风险从高到低，开工前只需做三件决策：

1. **解析器定稿**：默认 `auxten/postgresql-parser`（纯 Go），pg_query_go 降级为可选 CGO 增强（文档注明）。
2. **传输定稿**：go-plugin net/rpc 默认模式 + `-ldflags="-s -w"` + CI 体积断言（<10MB）。
3. **只读双保险定稿**：AST 守卫 + 连接级只读参数，写进 SDK 的 DB 插件连接规范。

这三件定死后，M1 可以直接按本方案的结构开工；§5 的 12 条缝隙建议在第 3 步定稿时并入文档。