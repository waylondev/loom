# loom 产品愿景

- 状态：正式（Ratified）——为 [01-requirements.md](01-requirements.md) 提供产品语境，不含额外规范条款。
- 联动：需求 [01](01-requirements.md) · 架构 [02](02-architecture.md) · 契约 [03](03-agent-contract.md) · SDK [04](04-plugin-sdk.md) · 安全 [05](05-security.md) · 平台 [06](06-platform.md) · 工程 [07](07-engineering-baseline.md) · 实现 [08](08-implementation.md)

---

## 1. 一句话定位

**loom 是一个 Agent-First 的插件化命令行协议工具**：宿主（host）是极简 Go 二进制，插件（plugin）是以子进程方式运行的协议适配器。宿主把 DB、MQ、文件等异构协议编织成统一的、Agent 可直接消费的 JSON 信封 CLI。

与 dsh（运行 Agent 的外壳）的关系：loom 不运行 Agent，而是为 Agent 提供"协议读写能力"——`loom db query --instance prod-pg ...` 输出一个 JSON 信封，Agent 无需理解各协议方言。

## 2. 目标用户（三类角色）

| 角色 | 需要什么 | loom 提供什么 |
|---|---|---|
| **Agent 调用方** | 无需文档即可发现能力、稳定可解析的输出、与目标系统一致的完整操作能力 | `loom schema` 自省、严格 JSON 信封、稳定退出码、SQL/命令原样下发 |
| **宿主运维方** | 极简交付、可审计、授权留在目标系统 | 单一二进制、声明式配置、审计日志；授权 = 目标系统账号 / ACL / chroot |
| **第三方插件开发者** | 低门槛、契约稳定、不被宿主内部细节绑架 | 实现 3 个窄方法 + 1 个 manifest，`loom plugin init/build/install` 一条龙 |

## 3. 核心场景

1. **巡检与写入同一条命令面**：`loom db query` 返回 `columns+rows`，`loom db write` 返回 `affected`；两者只描述**结果形态**。能否执行由 DSN 指向的账号决定——只读账号下 `DELETE` 被数据库拒绝，loom 把数据库的原始报错原样放进信封（`GENERIC` / exit 1），不做二次判定。
2. **DDL 与迁移**：`CREATE TABLE`、`ALTER TABLE`、`CREATE TRIGGER … BEGIN …; … END`、多语句脚本原样交给驱动执行，与 `sqlite3` / `psql` 行为一致。
3. **异构数据集成**：Agent 通过 `loom file list` / `loom mq consume` 跨 SFTP、Kafka 取数，统一信封消费。
4. **第三方协议接入**：开发者发布 `loom-plugin-graphql-xyz`，放插件目录即被发现，Agent 立即可通过 `loom schema` 使用。

## 4. 设计原则（与需求的映射）

1. **Agent-First stdout**：stdout 只可能是 JSON 信封 → N1。
2. **授权归目标系统**：loom 不做授权判定，也不提供绕过目标系统授权的通道；只读靠账号权限，不靠 CLI 策略 → N4。
3. **完整驱动能力**：驱动支持什么，loom 就支持什么；不维护 SQL 动词白名单、对象黑名单、危险子句清单 → F7。
4. **纯净极简**：单二进制、无 UI/服务、零协议依赖、<10MB 空载 → N2/N3/N8。
5. **进程隔离**：插件崩溃不拖垮宿主 → F9/N6。
6. **全链现代纯 Go**：跨三平台一致，无 CGO（唯一记录的例外见 ADR-003）→ N7/N11。
7. **契约在 SDK，不在宿主**：第三方只需依赖 loom-sdk → F5/N8/N12。

## 5. 非目标（明确不做）

- ❌ MCP Server / MCP Client、桌面端 / GUI / Web UI（需求 E1/E2）。
- ❌ 运行时 `.so` 动态加载（E3）；协议库静态进宿主（E5）。
- ❌ 任何一层（宿主 / 插件 / CLI flag）自行做授权判定（E4）；提供绕过目标系统授权的后门（E6）。
- ❌ 自研协议客户端（Library-First，§2.2 AGENTS）；凭据明文成瘾式落盘（E7）；引入 CGO 外部库（E8，除 ADR-003 记录的 keyring 例外）。

## 6. 成功标准（产品层）

1. 空载二进制 <10MB，`CGO_ENABLED=0` 三平台构建通过。
2. **完整客户端**：同一实例上 `CREATE TABLE` / `INSERT` / `UPDATE` / `DELETE` / 触发器体 / 多语句 / 显式事务全部可用；只读账号下写被**数据库**拒绝，且信封里的报错是数据库原文。
3. 第三方插件开发者在 1 小时内用 SDK 写出可用插件（M4 的 init/build/install 提供脚手架）。
4. Agent 仅凭 `loom schema` 即可在一个回合内完成发现 → 调用 → 解析的全部闭环。
