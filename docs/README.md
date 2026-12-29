# loom 文档集

loom：**Agent-First 插件化 CLI**——极简 Go 宿主 + 子进程插件，把 DB/MQ/文件等协议编织成 agent 可直接消费的 JSON 信封 CLI。

## 阅读顺序

1. [00-vision.md](00-vision.md) —— 愿景、角色、场景、非目标
2. [01-requirements.md](01-requirements.md) —— 硬性需求（F/N、RFC 2119、排除项）
3. [02-architecture.md](02-architecture.md) —— 总体架构 + ADR 决策记录
4. [03-agent-contract.md](03-agent-contract.md) —— Agent 运行时契约（信封/退出码/自省）
5. [04-plugin-sdk.md](04-plugin-sdk.md) —— 第三方插件 SDK 规范
6. [05-security.md](05-security.md) —— 安全规格（授权模型/凭据/边界/审计/威胁模型）
7. [06-platform.md](06-platform.md) —— 跨平台一致性
8. [07-engineering-baseline.md](07-engineering-baseline.md) —— 技术栈/工具链/CI/工程基线
9. [08-implementation.md](08-implementation.md) —— 实现细节（模块/接口/里程碑验收）
10. [09-acceptance.md](09-acceptance.md) —— 验收报告（真实回归，无 mock）
11. [11-getting-started.md](11-getting-started.md) —— 安装、配置与常见误用
12. [12-connectors.md](12-connectors.md) —— 各驱动配置（PG / Redis / Kafka / SFTP / HTTP）
13. [13-cli-comparison.md](13-cli-comparison.md) —— 与 gh / restish / aws / kubectl / mcp2cli 的逐项对比与取舍（含"为什么不抄"的理由）
14. [plugin-guide.md](plugin-guide.md) —— 第三方插件作者动手指南（init → schema 可见）

协作契约见仓库根 [AGENTS.md](../AGENTS.md)；用户入口见 [README.md](../README.md)；历史审计报告在 [audit/](audit/)。

## 术语表

| 术语 | 定义 |
|---|---|
| Agent | stdout 的消费方（LLM 工具/脚本/CI）；见 03 §1 |
| 宿主 (host) | `loom` 二进制；唯一写 stdout 的进程；路由与信封化，不做授权 |
| 插件 (plugin) | 子进程协议适配器 `loom-plugin-<kind>-<driver>`；自带 manifest |
| 能力 (capability/service) | `<kind>.<capability>`，如 `db.query`、`mq.publish` |
| instance | 一个命名连接（插件+配置+凭据）的寻址单元（ADR-008） |
| 信封 (envelope) | stdout 的唯一 JSON 结构（03 §2） |
| 授权 (authorization) | 由目标系统执行（DB 账号/ACL/chroot）；loom 不参与判定（ADR-027） |
| 边界 (boundary) | 声明式约束：`root` 内路径判定 + 能力声明二分；不含语义判定（05 §2） |
| sdkVersion | manifest 中 SDK 兼容范围（SemVer 约束）（04 §3） |

## 需求追溯矩阵（RTM）

> 用法：每项 F/N 的实现引用（08 节或测试）+ 验收标准所在文档。CI 按 07 §5 校验编号完整。

### 功能性（F）

| 需求 | 要点 | 实现引用 | 验收标准所在 |
|---|---|---|---|
| F1 | 多 DB（PG/MySQL/Oracle/Redis） | 08 §5 M3 | 01 §2 F1 |
| F2 | MQ（Kafka/MQTT） | 08 §5 M3 | 01 §2 F2 |
| F3 | SFTP + 扩展 | 08 §5 M3 | 01 §2 F3 |
| F4 | 插件热装配（配置声明） | 02 §4 / 08 §1 config | 01 §2 F4 |
| F5 | 第三方插件易集成 | 04 全篇 / 08 §3 | 01 §2 F5 |
| F6 | 命令自省 JSON Schema | 03 §4 / 08 §2 schema | 01 §2 F6 |
| F7 | 完整客户端能力 | 08 §5 M2/M3 / ADR-027 | 01 §2 F7 |
| F8 | 声明式边界（非规则引擎） | 05 §2 / internal/pathroot | 01 §2 F8 |
| F9 | 故障隔离 | 02 ADR-001 / 04 §6 | 01 §2 F9 |
| F10 | 日志与可观测 | 02 ADR-006 / 06 §1 | 01 §2 F10 |
| F11 | 插件生命周期管理 | 04 §7 / 08 §5 M4 | 01 §2 F11 |

### 非功能性（N）

| 需求 | 要点 | 实现引用 | 验收标准所在 |
|---|---|---|---|
| N1 | stdout 仅 JSON 信封 | 03 §1/§2 · 02 ADR-006 | 01 §3 N1 |
| N2 | 纯净 CLI（无 UI/服务/MCP） | 02 §2 · ADR-001 | 01 §3 N2 |
| N3 | 默认极简（无外置运行时，体积不设门禁） | 02 ADR-085 · 07 §2/§4 | 01 §3 N3 |
| N4 | 授权归目标系统 | 05 §1（G1–G5） | 01 §3 N4 |
| N5 | 宿主与插件都不做授权判定 | 05 §1 · 02 ADR-027 | 01 §3 N5 |
| N6 | 故障隔离 | 04 §6 / 02 ADR-001 | 01 §3 N6 |
| N7 | 三平台一致 + 纯 Go | 06 全篇 · ADR-003/ADR-024 | 01 §3 N7 |
| N8 | DRY（协议库只在插件侧） | 04 §8 / 07 §1 | 01 §3 N8 |
| N9 | 凭据安全 | 05 §3（引用链/脱敏/版本化） | 01 §3 N9 |
| N10 | 超时与控制 | 03 §6 / 08 §2 ctx | 01 §3 N10 |
| N11 | 现代工程基线 | 07 全篇 | 01 §3 N11 |
| N12 | 文档即契约 | 07 §5 / AGENTS §7 | 01 §3 N12 |
| N13 | 能力声明二分 | 04 §3/§4 / 08 §2.1 L3 · ADR-013 | 01 §3 N13 |
| N14 | 优雅退出/信号 | 06 §1/§5 | 01 §3 N14 |
| N15 | 审计日志 | 05 §4 · internal/audit | 01 §3 N15 |
| N16 | 错误原样保真 | 03 §2.2 / 04 §10 · 02 ADR-028 | 01 §3 N16 |
| N17 | Library-First | 02 ADR-024 / ADR-011 | 01 §3 N17 |

### 排除项（E，规范性）

见 [01 §5](01-requirements.md)：E1–E8 全部为实现禁止项。

## 文档状态

- 00–10 定稿；架构决策以 02 的 ADR 为权威，实现与文档冲突时先改文档再改代码（AGENTS §8）。
- 已实现：M1 骨架、M2 完整客户端、M3 第一方插件（db-file / db-postgres / db-mysql / db-oracle / db-redis / mq-kafka / mq-mqtt / file-sftp）、M4 生态工具（plugin init/build/install/uninstall + sdk/testing + SHA-256 完整性校验）、M5 凭据与审计闭环（审计 6 事件接线 + 哈希链 verify）；验收结论见 [09-acceptance.md](09-acceptance.md)。
- 待实跑（不是未实现）：三平台 CI 的云端结果需远端 Actions 实跑确认（本机等价门禁见 09 §8.6）；**真实服务端 E2E 只剩 Oracle**——MySQL / Redis 已由 CI `e2e-backends`、Kafka / MQTT 由 `e2e-mq`、SFTP 由 `e2e-file` 闭环（09 §5 / §7 #1）。
