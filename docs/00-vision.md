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
| **Agent 调用方** | 无需文档即可发现能力、稳定可解析的输出、可信的只读边界 | `loom schema` 自省、严格 JSON 信封、稳定退出码、宿主层只读守卫 |
| **宿主运维方** | 极简交付、可审计、安全默认 | 单一二进制、仅依赖声明式配置、fail-closed 写策略、审计日志 |
| **第三方插件开发者** | 低门槛、契约稳定、不被宿主内部细节绑架 | 实现 3 个窄方法 + 1 个 manifest，`loom plugin init/build/install` 一条龙 |

## 3. 核心场景

1. **Agent 只读巡检**：Agent 调用 `loom db query` 巡检生产库，即使提示词被诱导注入 `DELETE`，宿主守卫拦截并返回 `READONLY_VIOLATION`（exit 3）。
2. **运维写操作（受策略保护）**：运维在策略文件中显式放行 `INSERT/UPDATE` 到指定实例后，Agent 才能调用写服务；每次写放行都有审计。
3. **异构数据集成**：Agent 通过 `loom file list` / `loom mq consume` 跨 SFTP、Kafka 取数，统一信封消费。
4. **第三方协议接入**：开发者发布 `loom-plugin-graphql-xyz`，放插件目录即被发现，Agent 立即可通过 `loom schema` 使用。

## 4. 设计原则（与需求的映射）

1. **Agent-First stdout**：stdout 只可能是 JSON 信封 → N1。
2. **安全默认**：一切只读，写需显式策略；守卫在宿主（判定过程对插件不可见，判定结果以 `WriteAllowed` 布尔传达并由连接级只读强制执行）→ N4/N5/N13。
3. **纯净极简**：单二进制、无 UI/服务、零协议依赖、<10MB 空载 → N2/N3/N8。
4. **进程隔离**：插件崩溃不拖垮宿主 → F9/N6。
5. **全链现代纯 Go**：跨三平台一致，无 CGO（唯一记录的例外见 ADR-003）→ N7/N11。
6. **契约在 SDK，不在宿主**：第三方只需依赖 loom-sdk → F5/N8/N12。

## 5. 非目标（明确不做）

- ❌ MCP Server / MCP Client、桌面端 / GUI / Web UI（需求 E1/E2）。
- ❌ 运行时 `.so` 动态加载（E3）；协议库静态进宿主（E5）。
- ❌ 让插件自行判断只读（E4）；任何默认可写路径（E6）。
- ❌ 凭据明文成瘾式落盘（E7）；引入 CGO 外部库（E8，除 ADR-003 记录的 keyring 例外）。

## 6. 成功标准（产品层）

1. 空载二进制 <10MB，`CGO_ENABLED=0` 三平台构建通过。
2. 无策略时 100% 写调用被拦截；连接级只读双保险可演示（插件恶意"假装可写"仍被拦截）。
3. 第三方插件开发者在 1 小时内用 SDK 写出可用插件（M4 的 init/build/install 提供脚手架）。
4. Agent 仅凭 `loom schema` 即可在一个回合内完成发现 → 调用 → 解析的全部闭环。