# loom 文档集

loom：**Agent-First 插件化 CLI**——极简 Go 宿主 + 子进程插件，把 DB/MQ/文件等协议编织成 Agent 可直接消费的 JSON 信封 CLI。

## 阅读顺序

1. [00-vision.md](00-vision.md) —— 愿景、角色、场景、非目标
2. [01-requirements.md](01-requirements.md) —— 硬性需求（F/N、RFC 2119、排除项）
3. [02-architecture.md](02-architecture.md) —— 总体架构 + ADR 决策记录
4. [03-agent-contract.md](03-agent-contract.md) —— Agent 运行时契约（信封/退出码/自省）
5. [04-plugin-sdk.md](04-plugin-sdk.md) —— 第三方插件 SDK 规范
6. [05-security.md](05-security.md) —— 安全规格（授权模型/凭据/边界/审计/威胁模型）
7. [06-platform.md](06-platform.md) —— 跨平台一致性
8. [07-engineering-baseline.md](07-engineering-baseline.md) —— 技术栈/工具链/CI/工程基线
9. [08-implementation.md](08-implementation.md) —— 实现细节（模块/接口草案/M1–M5 验收）
10. [09-review-log.md](09-review-log.md) —— 评审日志（三轮评审决议 + N12 变更记录）
11. [10-acceptance.md](10-acceptance.md) —— M1–M3 验证报告（真实回归，无 mock）

## 术语表

| 术语 | 定义 |
|---|---|
| Agent | stdout 的消费方（LLM 工具/脚本/CI）；见 03 §1 |
| 宿主 (host) | `loom` 二进制；唯一写 stdout 的进程；路由与信封化，不做授权 |
| 插件 (plugin) | 子进程协议适配器 `loom-plugin-<kind>-<driver>`；自带 manifest |
| 能力 (capability/service) | `<kind>.<capability>`，如 `db.query`、`mq.publish` |
| instance | 一个命名连接（插件+配置+凭据）的寻址单元（ADR-008） |
| 信封 (envelope) | stdout 的唯一 JSON 结构（03 §2） |
| 授权 (authorization) | 由目标系统执行（DB 账号/ACL/chroot）；loom 不参与判定（05 §1） |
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
| F7 | 完整客户端能力 | 08 §5 M2/M3 / 05 §1 | 01 §2 F7 |
| F8 | 声明式边界（非规则引擎） | 05 §2 / internal/pathroot | 01 §2 F8 |
| F9 | 故障隔离 | 02 ADR-001 / 04 §6 | 01 §2 F9 |
| F10 | 日志与可观测 | 02 ADR-006 / 06 §1 | 01 §2 F10 |
| F11 | 插件生命周期管理 | 04 §7 / 08 §5 M4 | 01 §2 F11 |

### 非功能性（N）

| 需求 | 要点 | 实现引用 | 验收标准所在 |
|---|---|---|---|
| N1 | stdout 仅 JSON 信封 | 03 §1/§2 · 02 ADR-006 | 01 §3 N1 |
| N2 | 纯净 CLI（无 UI/服务/MCP） | 02 §2 · ADR-001 | 01 §3 N2 |
| N3 | 空载 <10MB | 02 ADR-001 · 07 §2/§4 | 01 §3 N3 |
| N4 | 授权归目标系统 | 05 §1（G1–G5） | 01 §3 N4 |
| N5 | 宿主与插件都不做授权判定 | 05 §1 · 02 ADR-027 | 01 §3 N5 |
| N6 | 故障隔离 | 04 §6 / 02 ADR-001 | 01 §3 N6 |
| N7 | 三平台一致 + 纯 Go | 06 全篇 · ADR-002/003 | 01 §3 N7 |
| N8 | DRY（协议库只在插件侧） | 04 §8 / 07 §1 | 01 §3 N8 |
| N9 | 凭据安全 | 05 §3（引用链/脱敏/版本化） | 01 §3 N9 |
| N10 | 超时与控制 | 03 §5 / 08 §2 ctx | 01 §3 N10 |
| N11 | 现代工程基线 | 07 全篇 | 01 §3 N11 |
| N12 | 文档即契约 | 07 §5 / 09 | 01 §3 N12 |
| N13 | 能力声明二分 | 04 §3/§4 / 08 §3.1 L3 | 01 §3 N13 |
| N14 | 优雅退出/信号 | 06 §1/§5 | 01 §3 N14 |
| N15 | 审计日志 | 05 §4 · internal/audit | 01 §3 N15 |
| N16 | 错误原样保真 | 03 §2.2 / 04 §10 · 02 ADR-028 | 01 §3 N16 |
| N17 | Library-First | 02 ADR-024/ADR-019 · AGENTS §2.2 | 01 §3 N17 |

### 排除项（E，规范性）

见 [01 §5](01-requirements.md)：E1–E8 全部为实现禁止项。

## 文档状态

- ✅ 00–10 定稿（00–09 为 Phase A 交付物 + 10 为 M1+M2 验证报告）
- ✅ 三轮评审完成：R1 自我一致性 → R2 对抗评审（安全+架构，H/M/L 全部修订落地）→ R3 就绪度核查通过（**可开工**）
- ✅ M1 骨架 + M2 完整客户端/文件型 SQL 库 + M3 第一方插件**已实现并真实回归通过**（见 [10-acceptance.md](10-acceptance.md)）
- ✅ Round 4（2026-11-28）：废止宿主授权层（ADR-027），错误原文保真（ADR-028），规格驱动（ADR-029）
- 评审决议与修订见 [09-review-log.md](09-review-log.md)