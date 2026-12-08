# loom 需求规格书（硬性需求）

- 文档状态：**正式（Ratified）** —— 后续架构、实现、测试必须严格遵守；任何偏离需经评审并更新本需求与其追溯矩阵。
- 规范性语言遵循 [RFC 2119](https://www.rfc-editor.org/rfc/rfc2119)：**MUST（必须）** / **MUST NOT（禁止）** / **SHOULD（应当）** / **SHOULD NOT（不应当）** / **MAY（可以）**。
- 每条需求带唯一编号与可验收标准。验收标准可用 `loom` 命令结果、构建产物属性、或自动化测试断言表达。
- 排除项（§5）同样具有规范性：**实现不得反向加入排除项**。

---

## 1. 产品定位

loom 是一个 Agent-First 的插件化命令行协议工具。宿主（host）是一个极简 Go 二进制；插件（plugin）是以子进程方式运行的协议适配器。宿主把 DB、MQ、文件等异构协议编织成统一的、Agent 可直接消费的 JSON 信封 CLI。

- 本项目名 `loom`；宿主二进制与命令均为 `loom`。
- SDK 独立 module：`github.com/waylondev/loom/sdk`。
- 三类角色：**Agent 调用方**、**宿主运维方**、**第三方插件开发者**。

---

## 2. 功能性需求（F）

### F1 多数据库支持

**MUST** 通过插件支持 PostgreSQL、MySQL、Oracle、Redis、MongoDB 五类数据库；**MUST** 支持通过第三方插件扩展更多数据库。

| 验收标准 |
|---|
| `loom schema` 在安装对应插件后列出四类数据库的服务 |
| 每类数据库暴露 `query` / `write` / `schema`（驱动支持即实现，见 F7） |
| 新建一个符合 SDK 规范的第三方数据库插件即可被自动发现（无需改宿主） |

### F2 多消息队列支持

**MUST** 通过插件支持 Kafka 与 MQTT；**MUST** 支持第三方插件扩展。

| 验收标准 |
|---|
| `loom schema` 在安装对应插件后列出 `mq-kafka` 与 `mq-mqtt` |
| 每类 MQ 至少暴露 `consume` 能力；`publish` 是否可用由 broker 的 ACL 决定（N4） |

### F3 文件协议支持

**MUST** 通过插件支持 SFTP；**MUST** 支持第三方插件扩展（如 S3、FTP）。

| 验收标准 |
|---|
| `loom schema` 列出 `file-sftp` |
| 暴露 `list`/`open`/`write`/`delete`；可写范围由 `root` 边界与服务端权限决定（F8/N4） |

### F4 插件热装配

**MUST** 通过配置文件声明启用哪些插件，改动配置不重新编译宿主。

| 验收标准 |
|---|
| 编辑 `~/.loom/config.yaml` 中 `plugins` 列表后，重启 `loom` 即生效 |
| 宿主二进制自始至终未重新编译 |

### F5 第三方插件易集成

**MUST** 按 loom-sdk 规范（见 [04-plugin-sdk.md](04-plugin-sdk.md)）实现接口 + 提供 manifest，放入插件目录即被自动发现。

| 验收标准 |
|---|
| 第三方插件仅需导入 `github.com/waylondev/loom/sdk`，不依赖宿主内部包 |
| 插件实现对应 kind 的窄接口 + 1 个 `plugin.yaml` manifest，放入插件目录即被自动发现 |
| 从 SDK 生命周期方法到 `plugin.Serve` 全部由 SDK 承载；插件作者不写 gRPC/传输层代码 |

### F6 命令自省

**MUST** 每个命令向 Agent 暴露 JSON Schema，使 Agent 在调用前可发现参数与输出结构。

| 验收标准 |
|---|
| `loom schema` 输出所有可用服务（能力）清单 |
| `loom schema <service>` 输出该服务的 JSON Schema（draft-07），含入参 schema 与出参 envelope schema |
| 输出遵循 [03-agent-contract.md](03-agent-contract.md) 的 JSON 信封；Agent 无需文档即可构造一个合法调用 |

### F7 完整客户端能力

**MUST** 让驱动支持的一切语法通过：SQL / 命令原样交给官方驱动执行；宿主 **MUST NOT** 维护动词白名单、对象黑名单或危险子句清单。

| 验收标准 |
|---|
| 同一 db 实例上 `CREATE TABLE` / `INSERT` / `UPDATE` / `DELETE` / `CREATE TRIGGER … BEGIN …; … END` / 多语句脚本 / 显式事务均执行成功 |
| `db query` 与 `db write` 的区别只有结果形态（`columns+rows` vs `affected`），不承载权限语义 |
| 宿主源码不存在 SQL/Redis 分类器与写策略引擎（ADR-027） |

### F8 声明式边界（不是规则引擎）

**MUST** 只执行两类**声明式**边界：文件类 instance 的 `root` 内路径判定；manifest 能力声明与接口实现的一致性。宿主 **MUST NOT** 对 SQL/命令做语义分类，也 **MUST NOT** 判断"这条语句该不该执行"。

| 验收标准 |
|---|
| `file:*` 的 `open`/`write`/`delete` 目标越出 instance `root` → `PATH_VIOLATION` + exit 3 |
| `db:*` 的任意 SQL（含 DDL/DCL/过程/维护语句）不产生宿主侧拒绝 |
| 能力未声明/未实现 → `SERVICE_NOT_AVAILABLE` + exit 4（N13） |

### F9 故障隔离

**MUST** 插件崩溃不得拖垮宿主；宿主**MUST** 能回收并重启崩溃插件。

| 验收标准 |
|---|
| 杀死任意插件子进程后，宿主进程存活，其余插件服务可用 |
| 对崩溃插件的下一次调用返回明确错误与退出码（见 03 契约） |
| 宿主对插件重启有退避（backoff），不做密集重启风暴 |

### F10 日志与可观测性

**MUST** 宿主与插件日志统一输出到 stderr；**MUST** 每条日志带来源前缀与可解析结构。

| 验收标准 |
|---|
| 宿主日志前缀 `[host]`；插件日志前缀 `[plugin:<kind>-<driver>]` |
| 日志行格式固定（时间戳 + 级别 + 前缀 + 消息），可通过脚本过滤 |
| 审计日志（边界拒绝、写调用、凭据加载）独立于普通日志可检索（见 N15） |

### F11 插件生命周期管理

**MUST** 提供插件脚手架、构建、安装与状态查询命令。

| 验收标准 |
|---|
| `loom plugin init --kind db --driver mydb` 生成可运行的项目骨架 |
| `loom plugin build` 产出符合命名规范的二进制 |
| `loom plugin install` 校验 manifest、复制二进制、更新插件索引 |
| `loom plugin uninstall <plugin>` 从插件目录与索引移除 |
| `loom status` 展示插件发现/加载/存活状态 |

---

## 3. 非功能性需求（N）

> 编号延续原方案 N1–N8，新增 N9–N17。每项均 MUST 级别（除非注明 SHOULD）。

### N1 Agent-First stdout

**MUST** stdout 仅输出严格 JSON 信封；人类可读信息一律 stderr。

| 验收标准 |
|---|
| `loom <command>` 在成功、参数错误、驱动报错、超时、崩溃等所有路径下，stdout 均为符合 03 契约的 JSON 信封 |
| 无任何明文日志、横幅、帮助文字泄漏到 stdout |
| 自动化断言：抓取 stdout 并 `json.Unmarshal` 成功；stderr 非空时不影响 stdout 结构 |

### N2 纯净 CLI

**MUST** 单一宿主二进制；**MUST NOT** 内嵌 GUI、Web 服务或 MCP Server/Client。

| 验收标准 |
|---|
| 交付物为一个可执行文件 + 文档 |
| 宿主无监听端口（go-plugin 的本地回环传输除外）；无 Web 路由 |
| 依赖树（`go.mod`）中不含 Web/MCP 框架 |

### N3 默认极简（无外置运行时）

**MUST** 宿主是单个二进制、不依赖任何外置运行时（无 JVM / Node / Python / 常驻服务）；**MUST** 宿主不静态链接任何**业务驱动**（pgx / go-ora / kafka / sftp / redis 等）——能力全部长在插件里。

体积**不设门禁**（ADR-085 撤销了原「空载 < 10MB」条款：那条门禁把 Library-First 逼成了自研 go-plugin 客户端，与 N17 直接冲突）。

| 验收标准 |
|---|
| `loom version` 在无插件、无配置文件时可直接运行（单二进制） |
| 宿主 `go.mod` 的**直接**依赖只有白名单（CLI / 配置 / 凭据 / 插件传输 / SDK），由 `scripts/check-host-deps.sh` 断言 |
| 宿主体积只记录不设阈值（CI 打印实测字节数） |

### N4 授权归目标系统

**MUST NOT** 由 loom 的任何一层（宿主 / 插件 / CLI flag / 配置文件）执行写授权判定。**MUST** 由目标系统的账号与权限模型决定可执行范围：数据库账号权限、Redis ACL、Kafka ACL、SFTP chroot/只读角色。

> 需要"默认只读"时，给 loom 一个只读账号——这是唯一权威实现方式（§6）。

| 验收标准 |
|---|
| 宿主源码不含写授权判定：无策略解析、无授权字段、无只读错误码 |
| 仓库无策略文件与相关环境变量 |
| 只读账号下写调用由目标系统拒绝：信封 `GENERIC` + 目标系统原文，非 loom 自造码 |
| 无任何策略文件时 `db.write` 可直接执行（证明宿主未设闸门） |

### N5 宿主与插件都不做授权判定

**MUST** 保持"协议客户端"定位：插件只把请求交给官方驱动，宿主只做路由与信封化。**MUST NOT** 在 RPC 报文中携带任何写授权字段、策略信息或判定输入。设计与实现的强制执行点在 [05-security.md](05-security.md)。

| 验收标准 |
|---|
| `types.ConnConfig` / 通用 `InvokeRequest` 的 `Params` 不含任何授权字段 |
| 插件二进制与 SDK 不含 SQL/Redis 分类器、策略匹配逻辑 |
| 对插件进程做行为审计：RPC 报文中无 `write_allowed`、`read_only`、策略字段 |

### N6 故障隔离

**MUST** 插件崩溃不影响宿主与其他插件（进程边界）；参见 F9。

| 验收标准 |
|---|
| 见 F9 验收标准 |

### N7 跨平台一致性

**MUST** Linux / macOS / Windows 三平台行为一致；**MUST** 全链纯 Go，无 CGO 与外部动态库依赖。

| 验收标准 |
|---|
| 三平台上 `loom version`、`loom schema`、mock 插件调用输出逐字节一致（除路径分隔符/换行符等平台固有差异，见 06-platform.md） |
| `CGO_ENABLED=0` 构建成功并可通过全部测试 |
| 插件的可执行后缀按平台处理（Windows `.exe`），宿主自动识别 |
| 任何新增依赖若引入 CGO/外部库，必须在 ADR 中记录并获评审通过 |

### N8 DRY（唯一协议依赖点）

**MUST** 协议客户端库只在插件侧 import；宿主零协议依赖。

| 验收标准 |
|---|
| 宿主 `go.mod` 通过依赖审查（grep 断言无协议库 import） |
| 协议适配层只存在于插件模块内，宿主不出现 `pgx.`/`kafka.`/`sftp.` 等直接调用 |
| 插件模块 `go.mod` 只 `require` SDK，不得依赖宿主模块（04 §8 CI import 审查） |

### N9 凭据安全

**MUST** 凭据不落明文、不落日志、不回显；**MUST** 支持从环境变量读取；**MUST** 支持可选的平台密钥链（`-tags keyring` 构建，ADR-003），未启用时 `keyring:` 引用必须明确报错而非静默降级（见 05-security.md §3）。

| 验收标准 |
|---|
| 配置支持 `env:<VAR>`、`file:<path>` 与 `keyring:<name>` 引用；DSN 内联明文仅允许在权限 0600 的配置文件中 |
| 任何日志、信封 warnings/error、stdout/stderr 不回显 DSN/密码（脱敏断言） |
| 默认构建（无 `-tags keyring`）下 `keyring:` 引用返回明确错误（`CREDENTIAL_NOT_FOUND`/提示），绝不降级为读取明文 |
| 配置文件默认权限 0600；`loom init` 创建后即校验 |

### N10 超时与控制

**MUST** 所有命令有宿主侧超时；超时以明确退出码（6）表达，且超时归属宿主。

| 验收标准 |
|---|
| 默认命令超时 30s（可 per-command 覆盖）；超时后宿主返回超时信封并终止调用 |
| 请求在 RPC 报文内携带宿主 deadline，SDK 服务端用 `context.WithDeadline` 重建 ctx；宿主侧取消粒度 = 关闭该插件进程连接，同一进程上的其他调用会一同中断（ADR-010，权威定义 04 §6.4） |
| 超时不误报为插件错误：envelope 标明 `TIMEOUT` 且归属 `host` |

### N11 现代性（工程基线）

**MUST** 遵循 [07-engineering-baseline.md](07-engineering-baseline.md)：Go >= 1.22、静态分析、CI、模糊测试、发布构建断言、SemVer 兼容策略。

| 验收标准 |
|---|
| CI 全绿：`go vet`、`staticcheck`、`golangci-lint`、单元 + 集成测试、`-race`、fuzz 冒烟 |
| 发布构建执行 `CGO_ENABLED=0` 断言；体积只记录（ADR-085） |
| 语义版本号在 manifest 与 SDK 中一致解析（semver/v3） |

### N12 文档即契约（文档同步强制）

**MUST** 实现任何行为变更同步更新 docs/ 对应文档与追溯矩阵；**MUST NOT** 出现"代码已变但文档未变"的漂移。

| 验收标准 |
|---|
| 每个 PR 若触碰行为（信封字段/退出码/能力/安全策略/平台行为）则必须附带 docs 变更 |
| CI 检查 docs/README.md 追溯矩阵中的需求编号均有关联实现引用 |
| 发布 changelog 引用需求编号 |

### N13 能力声明二分

**MUST** 对"能力是否存在"给出稳定二分：manifest 已声明且插件已实现 → 调用**进入执行**（成败由目标系统决定）；未声明 / 未实现 / kind 不存在 → `SERVICE_NOT_AVAILABLE`(4)，宿主不装配该服务。

| 验收标准 |
|---|
| SDK 中读能力与写能力为不同 Go 接口；插件未实现写接口（类型断言不成立）则宿主不装配写服务 |
| 已声明的写能力在任何授权状态下都进入执行路径（宿主不预拒） |
| 未声明/未实现/kind 不存在的能力调用 → `SERVICE_NOT_AVAILABLE` + exit 4 |

### N14 优雅退出与信号

**MUST** 宿主在 SIGINT/SIGTERM 下优雅退出：停止接收新命令、通知插件关闭、释放连接。

| 验收标准 |
|---|
| 发送 SIGTERM 后：插件子进程收到关闭、宿主在超时上限内退出、无孤儿进程 |
| 空闲时收到信号 → 优雅退出 0（成功信封或无信封的结束，03 §3.4）；命令执行中被信号打断 → `CANCELLED` 信封 + 明确退出码（03 §3.1）；退出码恒等于信封 `exit_code` |
| 管道提前关闭（`loom ... | head -1`、SIGPIPE）时不静默死亡：宿主捕获 SIGPIPE，信封写失败时以 stderr 告警并非零退出（03 §3.4） |

### N15 审计日志

**MUST** 记录三类审计事件：边界拒绝（`PATH_VIOLATION`）、写调用与结果、凭据加载；审计日志与普通日志分离且可检索；记录含 prev_hash 哈希链。

> 审计是**观测**，不是闸门：loom 不因审计写入失败而拒绝业务调用（ADR-027）。

| 验收标准 |
|---|
| 每次 `PATH_VIOLATION` 产生一条 `boundary_deny` 记录 |
| 每次写调用产生 `write_invoke` / `write_result` 记录（不含查询内机密） |
| 每次凭据加载产生 `credential_load` 记录（不包含凭据本身） |
| 审计文件拒绝符号链接目标；`loom audit verify` 可检出链篡改（05 §4.2） |

### N16 错误原样保真

**MUST** 让 `error.message` 恒为目标系统/驱动/协议的**原始报错文本**：不截断、不改写、不加插件名前缀、不做"友好化"。类别只由 `error.code` 表达。唯一允许的改写：DSN 中的凭据密文替换为 `***`（ADR-028）。

| 验收标准 |
|---|
| `error.message` 与驱动原始 `err.Error()` 逐字一致（除脱敏） |
| 无 `"<plugin>: "`、`"write failed: "`、`"<CODE>: "` 前缀（`<CODE>: ` 只存在于跨进程线协议，不进入信封） |
| 单测断言：主键冲突 / 表不存在 / 语法错误的信封 message 含数据库原文关键词且不含插件名前缀 |

### N17 Library-First（不自研客户端）

**MUST** 用官方或事实标准库与外部系统对话（pgx / go-redis / kafka-go / pkg-sftp / modernc-sqlite …）。**MUST NOT** 自研协议实现：RESP 编解码、MySQL/PG 握手、HTTP 分帧、SQL 解析器、YAML 解析器。宿主插件传输层不再自研：直接用 `hashicorp/go-plugin` 官方客户端（ADR-085 取代了 ADR-011 的例外）。

| 验收标准 |
|---|
| 插件 `go.mod` 的协议依赖均为官方/事实标准库 |
| 仓库不存在自写协议编解码（无手写 RESP / 握手帧 / SQL parser） |
| 不再存在自研协议层；若为某个库破例，须在 `docs/02` 有 ADR 记录，写明被否决的候选与退出条件 |

> N 系列总述：以上 17 项非功能需求为**硬性约束**，架构评审（02）、安全设计（05）、平台设计（06）、工程基线（07）与测试计划必须逐项覆盖。

---

## 4. 名词与度量口径

| 术语 | 定义 |
|---|---|
| 空载二进制 | 宿主源码 + cobra + yaml.v3 + go-plugin 官方客户端（仅 netrpc，ADR-085）+ go-keyring + SDK；不含任何业务驱动；不带插件、不带配置文件的 `loom` 可执行文件 |
| 空载体积 | 上述二进制 `-ldflags="-s -w"` 构建后的文件大小——**只记录，不设阈值**（ADR-085） |
| 平台固有差异白名单 | 见 [06-platform.md](06-platform.md)：路径分隔符、换行符、可执行扩展名；除此之外行为必须一致 |

---

## 5. 明确排除项（规范性）

**MUST NOT** 实现以下内容：

| 编号 | 排除项 |
|---|---|
| E1 | MCP Server / MCP Client |
| E2 | 桌面端 / GUI / Web UI |
| E3 | 运行时动态加载 `.so`（禁止插件以共享库形式加载） |
| E4 | 任何一层自行决定或改写授权（授权只能来自目标系统） |
| E5 | 宿主侧任何协议客户端直接调用（N8） |
| E6 | 提供绕过目标系统授权的后门（强制可写开关、忽略 ACL 的连接参数等） |
| E7 | 凭据明文落盘（N9 例外：0600 配置文件内联） |
| E8 | 任何依赖引入 CGO/外部动态库（无例外；当前全部依赖均为纯 Go） |

---

## 6. 授权模型（N4 的规范性定义）

> loom 没有"写策略文件"。授权表达在**连接的目标系统**上。

```yaml
# ~/.loom/config.yaml —— 这里没有"允许什么"，只有"连哪个账号"
instances:
  - id: prod-pg-ro
    plugin: "db:postgres"
    config:
      dsn: "env:PROD_PG_RO_DSN"     # 该账号在 PG 侧只有 SELECT 权限
  - id: prod-pg-rw
    plugin: "db:postgres"
    config:
      dsn: "env:PROD_PG_RW_DSN"     # 迁移账号：DDL/DML 由 PG 授予
  - id: cache-ro
    plugin: "db:redis"
    config:
      dsn: "env:REDIS_RO_DSN"       # ACL SETUSER 只给 +@read
```

规范性规则（权威语义见 [05-security.md](05-security.md) §1）：

1. **G1** 宿主与插件**不得**解析或缓存任何"允许什么"的本地声明；能力是否存在只由 manifest 声明 + 接口实现决定（N13）。
2. **G2** CLI flag **不得**提升权限：不存在 `--force` / `--allow-write` 之类开关；未知 flag → `BAD_ARGUMENT`。
3. **G3** 只读语义的实现方式是**账号**：给 loom 只读账号，写调用由目标系统拒绝并原样返回其报错（N16）。
4. **G4** 路径边界是声明式的：`file:*` 的 `root` 由 instance config 声明，越界 → `PATH_VIOLATION`；远程侧仍应以 chroot/jail 收敛（05 §2）。
5. **G5** 审计不改变调用结果：审计失败只置健康标志，不拒绝业务调用（N15）。

---

## 7. 验收路径（最高层）

- 全部 F/N 需求在 [docs/README.md](README.md) 的**需求追溯矩阵（RTM）**中有一一对应的验收测试或实现引用。
- 最小端到端演示的验收见 [08-implementation.md](08-implementation.md) M1：`loom schema` → echo 插件调用 → stdout 统一信封（三平台 golden 比对）。