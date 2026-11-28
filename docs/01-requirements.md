# loom 需求规格书（硬性需求）

- 文档状态：**正式（Ratified）** —— 后续架构、实现、测试必须严格遵守；任何偏离需经评审并更新本需求与其追溯矩阵。
- 规范性语言遵循 [RFC 2119](https://www.rfc-editor.org/rfc/rfc2119)：**MUST（必须）** / **MUST NOT（禁止）** / **SHOULD（应当）** / **SHOULD NOT（不应当）** / **MAY（可以）**。
- 每条需求带唯一编号与可验收标准。验收标准可用 `loom` 命令结果、构建产物属性、或自动化测试断言表达。
- 排除项（§5）同样具有规范性：**实现不得反向加入排除项**。

---

## 1. 产品定位

loom 是一个 Agent-First 的插件化命令行协议工具。宿主（host）是一个极简 Go 二进制；插件（plugin）是以子进程方式运行的协议适配器。宿主把 DB、MQ、文件等异构协议编织成统一的、Agent 可直接消费的 JSON 信封 CLI。

- 本项目名 `loom`；宿主二进制与命令均为 `loom`。
- SDK 独立 module：`github.com/loom-cli/loom-sdk`。
- 三类角色：**Agent 调用方**、**宿主运维方**、**第三方插件开发者**。

---

## 2. 功能性需求（F）

### F1 多数据库支持

**MUST** 通过插件支持 PostgreSQL、MySQL、Oracle、Redis 四类数据库；**MUST** 支持通过第三方插件扩展更多数据库。

| 验收标准 |
|---|
| `loom schema` 在安装对应插件后列出四类数据库的服务 |
| 每类数据库至少暴露 `query` 与 `schema` 两个能力 |
| 新建一个符合 SDK 规范的第三方数据库插件即可被自动发现（无需改宿主） |

### F2 多消息队列支持

**MUST** 通过插件支持 Kafka 与 MQTT；**MUST** 支持第三方插件扩展。

| 验收标准 |
|---|
| `loom schema` 在安装对应插件后列出 `mq-kafka` 与 `mq-mqtt` |
| 每类 MQ 至少暴露 `consume` 能力；`publish` 能力必须受写策略约束（见 N13） |

### F3 文件协议支持

**MUST** 通过插件支持 SFTP；**MUST** 支持第三方插件扩展（如 S3、FTP）。

| 验收标准 |
|---|
| `loom schema` 列出 `file-sftp` |
| 暴露 `list` 与 `open` 能力；`write`/`delete` 能力必须受写策略约束（见 N13） |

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
| 第三方插件仅需导入 `github.com/loom-cli/loom-sdk`，不依赖宿主内部包 |
| 插件实现对应 kind 的窄接口 + 1 个 `plugin.yaml` manifest，放入插件目录即被自动发现 |
| 从 SDK 生命周期方法到 `plugin.Serve` 全部由 SDK 承载；插件作者不写 gRPC/传输层代码 |

### F6 命令自省

**MUST** 每个命令向 Agent 暴露 JSON Schema，使 Agent 在调用前可发现参数与输出结构。

| 验收标准 |
|---|
| `loom schema` 输出所有可用服务（能力）清单 |
| `loom schema <service>` 输出该服务的 JSON Schema（draft-07），含入参 schema 与出参 envelope schema |
| 输出遵循 [03-agent-contract.md](03-agent-contract.md) 的 JSON 信封；Agent 无需文档即可构造一个合法调用 |

### F7 只读默认

**MUST** 所有连接默认 `read_only: true`；**MUST NOT** 存在任何默认可写的路径。

| 验收标准 |
|---|
| 无写策略文件时，任何写性服务调用返回 `READONLY_VIOLATION`（exit 3） |
| 审计日志记录每次被拦截的写尝试（见 N15） |

### F8 宿主层只读守卫

**MUST** 只读判定在宿主路由层执行；插件**MUST NOT** 绕过、影响或预见判定过程。

| 验收标准 |
|---|
| 宿主对到达插件的所有命令首先执行只读守卫；违规命令不进传输层 |
| 插件接口除宿主计算的连接属性 `WriteAllowed`（见 N5）外，不存在任何只读判定字段、判定输入或策略参数；插件无法影响判定结果 |
| 写能力（如 `mq.publish`、`file.write`）在无策略时同样被守卫拦截 |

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
| 审计日志（仅读拦截、写放行、凭据加载）独立于普通日志可检索（见 N15） |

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

> 编号延续原方案 N1–N8，新增 N9–N15。每项均 MUST 级别（除非注明 SHOULD）。

### N1 Agent-First stdout

**MUST** stdout 仅输出严格 JSON 信封；人类可读信息一律 stderr。

| 验收标准 |
|---|
| `loom <command>` 在成功、失败、守卫拦截、超时等所有路径下，stdout 均为符合 03 契约的 JSON 信封 |
| 无任何明文日志、横幅、帮助文字泄漏到 stdout |
| 自动化断言：抓取 stdout 并 `json.Unmarshal` 成功；stderr 非空时不影响 stdout 结构 |

### N2 纯净 CLI

**MUST** 单一宿主二进制；**MUST NOT** 内嵌 GUI、Web 服务或 MCP Server/Client。

| 验收标准 |
|---|
| 交付物为一个可执行文件 + 文档 |
| 宿主无监听端口（go-plugin 的本地回环传输除外）；无 Web 路由 |
| 依赖树（`go.mod`）中不含 Web/MCP 框架 |

### N3 默认极简 / 空载体积

**MUST** 宿主不静态链接任何协议库；**MUST** 空载启动体积 < 10 MB（度量口径见 §4）。

| 验收标准 |
|---|
| `loom version` 的空载二进制（无插件、无写策略，`-ldflags="-s -w"` 构建）压缩前 < 10 MB |
| 宿主 `go.mod` 不含任何协议驱动依赖（pgx / go-ora / kafka / sftp / redis 等） |
| CI 在发布构建中对二进制体积做断言，超过即失败 |

### N4 只读默认 + 写策略显式开启

**MUST** 所有连接默认只读；写操作**MUST** 通过独立写策略文件显式开启；命令行 flag **MUST NOT** 能提升写权限。

| 验收标准 |
|---|
| 无写策略文件（`LOOM_WRITE_POLICY` 或默认路径均无）时一切写性调用被守卫拦截 |
| 策略文件按 §6.2 语法声明后，仅策略允许的服务/操作被放行 |
| 对同一命令追加任意 flag 无法绕过策略（含 `--force` 等自造 flag 亦被忽略/拒绝） |

### N5 宿主层守卫

**MUST** 只读判定由宿主独占权限；插件**MUST NOT** 参与判定、不能让调用方指定判定结果、不能影响判定结论。插件可以接收宿主计算出的连接属性结果（`WriteAllowed`，见 05 §1.6 论证与 04 §4.1）——判定**过程与输入**对插件不可见，判定**结果**以布尔连接属性形式传递（这是连接级只读第二道防线的前提，ADR-005）。设计与实现的强制执行点在 [05-security.md](05-security.md)。

| 验收标准 |
|---|
| 插件二进制与 SDK 不含任何只读判定代码（无解析器、无策略匹配、无判定输入） |
| 对插件进程做行为审计：RPC 消息中除 `WriteAllowed`（宿主计算的布尔结论）外，无 `read_only`、无策略信息、无判定过程输入 |
| 白盒测试：构造"忽略 WriteAllowed 强行写"的插件，宿主仍执行守卫并拦截（守卫是第一道防线，不依赖插件） |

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
| 发布构建执行体积断言、`CGO_ENABLED=0` 断言 |
| 语义版本号在 manifest 与 SDK 中一致解析（semver/v3） |

### N12 文档即契约（文档同步强制）

**MUST** 实现任何行为变更同步更新 docs/ 对应文档与追溯矩阵；**MUST NOT** 出现"代码已变但文档未变"的漂移。

| 验收标准 |
|---|
| 每个 PR 若触碰行为（信封字段/退出码/能力/安全策略/平台行为）则必须附带 docs 变更 |
| CI 检查 docs/README.md 追溯矩阵中的需求编号均有关联实现引用 |
| 发布 changelog 引用需求编号 |

### N13 写能力收口

**MUST** 所有写能力（`db.write`、`mq.publish`、`file.write`、`file.delete` 等）在 SDK 接口层显式为**独立写接口**（Go 组成式接口：读接口 + 可选写接口，04 §4）；宿主按写策略决定是否装配写路径。

| 验收标准 |
|---|
| SDK 中读取类能力与写类能力为不同接口；插件若不实现写接口（类型断言不成立）则宿主不装配其写服务 |
| 能力在 manifest 中声明但策略未放行 → `READONLY_VIOLATION` + exit 3（05 §1.1）；能力未声明/接口未实现/kind 不存在 → `SERVICE_NOT_AVAILABLE` + exit 4（两者语义二分，05 §2.3） |
| 写能力清单与写策略 allow 列表的交集 = 实际可用的写服务 |

### N14 优雅退出与信号

**MUST** 宿主在 SIGINT/SIGTERM 下优雅退出：停止接收新命令、通知插件关闭、释放连接。

| 验收标准 |
|---|
| 发送 SIGTERM 后：插件子进程收到关闭、宿主在超时上限内退出、无孤儿进程 |
| 空闲时收到信号 → 优雅退出 0（成功信封或无信封的结束，03 §3.4）；命令执行中被信号打断 → `CANCELLED` 信封 + 明确退出码（03 §3.1）；退出码恒等于信封 `exit_code` |
| 管道提前关闭（`loom ... | head -1`、SIGPIPE）时不静默死亡：宿主捕获 SIGPIPE，信封写失败时以 stderr 告警并非零退出（03 §3.4） |

### N15 审计日志

**MUST** 记录三类审计事件：只读拦截、写放行、凭据加载；审计日志与普通日志分离且可检索；审计记录防篡改、审计写失败时拒绝写放行（fail-closed，05 §4）。

| 验收标准 |
|---|
| 每次 `READONLY_VIOLATION` 产生一条审计记录（时间/调用方/命令/目标/策略背景） |
| 每次写放行产生一条审计记录（含策略匹配条目，不含查询内机密，05 §4） |
| 每次凭据加载产生一条审计记录（不包含凭据本身） |
| 审计写入独立文件或独立标记，可被 `loom audit` 检索；审计文件拒绝符号链接目标；记录含 prev_hash 哈希链（05 §4.2） |

> N 系列总述：以上 15 项非功能需求为**硬性约束**，架构评审（02）、安全设计（05）、平台设计（06）、工程基线（07）与测试计划必须逐项覆盖。

---

## 4. 名词与度量口径

| 术语 | 定义 |
|---|---|
| 空载二进制 | 宿主源码 + cobra + go-plugin（net/rpc）+ yaml 解析；不含任何协议驱动；不带插件、不带配置文件的 `loom` 可执行文件 |
| 空载体积 | 上述二进制 `-ldflags="-s -w"` 构建后的文件大小（压缩前） |
| 平台固有差异白名单 | 见 [06-platform.md](06-platform.md)：路径分隔符、换行符、可执行扩展名；除此之外行为必须一致 |

---

## 5. 明确排除项（规范性）

**MUST NOT** 实现以下内容：

| 编号 | 排除项 |
|---|---|
| E1 | MCP Server / MCP Client |
| E2 | 桌面端 / GUI / Web UI |
| E3 | 运行时动态加载 `.so`（禁止插件以共享库形式加载） |
| E4 | 插件自行决定只读策略（只读判定只能由宿主执行） |
| E5 | 宿主侧任何协议客户端直接调用（N8） |
| E6 | 写操作在任何默认路径下可用（无策略即只读） |
| E7 | 凭据明文落盘（N9 例外：0600 配置文件内联） |
| E8 | 任何依赖引入 CGO/外部动态库（N7 白名单内例外需 ADR+评审；本项目唯一例外为 ADR-003 的 keyring `-tags` 构建，且不参与默认 CGO=0 断言） |

---

## 6. 写策略语法（N4 的规范性定义）

> 完整语义与实现细节在 [05-security.md](05-security.md) §2。

```yaml
# LOOM_WRITE_POLICY 指向的文件（权威语法见 05-security.md §2，本处仅示例）
allow:
  - service: "db.write"            # 写能力名（与 loom schema 一致；只读能力如 db.query 无需也不应在此放行）
    instance: "prod-pg"            # 可选；缺省=所有实例（审计标记宽泛授权）
    operations: ["INSERT", "UPDATE"]
  - service: "mq.publish"
    instance: "events-test"
    topics: ["events.test.*"]      # 通配符仅允许尾缀 *，逐段匹配
  - service: "file.write"
    instance: "upload-host"
    paths: ["/data/upload/*"]
```

规范性规则（权威语义见 05-security.md §2）：

1. **R1** 空策略/无文件 ⇒ 全只读；策略解析失败 ⇒ **拒绝启动**（fail-closed，绝不降级为全放行）。
2. **R2** 命令行 flag 永远不能提升权限；`--force` 等未知 flag 直接拒绝。
3. **R3** `operations`/`topics`/`paths` 缺省 ⇒ 该条拒绝放行该维度（fail-closed）；宽泛授权必须显式 `"*"`/`all` 并在审计标记。
4. **R4** 通配符仅允许段尾 `*`（不跨段；多段子树用 `**`），任意位置 `*` 非法（R1 拒绝启动）。
5. **R5** 策略文件权限要求 0600；启动校验 + 审计；不满足默认拒绝启动（可配置 `strict_perms` 放宽为告警）。
6. **R6** 策略热重载：文件修改后宿主重新加载；加载失败保持上一有效版本并记录告警（绝不以空策略重启）；撤销写授权后宿主通知插件重建只读连接（05 §2 R6）。

---

## 7. 验收路径（最高层）

- 全部 F/N 需求在 [docs/README.md](README.md) 的**需求追溯矩阵（RTM）**中有一一对应的验收测试或实现引用。
- 最小端到端演示的验收见 [08-implementation.md](08-implementation.md) M1：`loom schema` → echo 插件调用 → stdout 统一信封（三平台 golden 比对）。