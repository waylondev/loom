# loom Agent 运行时契约（envelope / exit code / 自省）

- 状态：正式（Ratified）。这是 Agent 与 loom 之间的**机器契约**；任何字段变更必须走 [N12 文档即契约](07-engineering-baseline.md) 并更新本文件与 05/08 一致。
- 覆盖需求：N1、F6、N10、N14；为 [05-security.md](05-security.md)、[08-implementation.md](08-implementation.md) 提供准确定义。
- 规范性语言：RFC 2119。

---

## 1. Agent 定义（调用方人格契约）

loom 的 stdout 消费者被统称为 **Agent**：可以是 LLM 工具调用器、Shell 脚本、CI pipeline、监控探针——凡通过命令行调用 loom 并解析 stdout 的自动化程序。

对 Agent 的**承诺**（本契约全部内容即承诺）：
- stdout 只可能是**恰好一个 JSON 信封**（单行，UTF-8，无 BOM）；成功与失败路径**都必须**输出信封，失败绝不静默无输出。
- 任何交互式提示**绝对禁止**：loom 不得因缺少 TTY 而停顿等待输入；所有参数必须可经命令行/配置/环境提供，行为与 TTY 无关。
- 退出码按 §3 稳定语义，Agent 可按退出码做程序化分支。
- 输出结构可经 `loom schema` 预先发现（§4），字段演进遵循 §6 兼容规则。

## 2. 信封（Envelope）规范

### 2.1 成功信封

```json
{
  "ok": true,
  "command": "db.query",
  "instance": "prod-pg",
  "plugin": "db-postgres",
  "result": { "columns": ["count"], "rows": [[1234]], "row_count": 1 },
  "warnings": [],
  "error": null,
  "metrics": { "duration_ms": 12 },
  "exit_code": 0
}
```

### 2.2 失败信封

```json
{
  "ok": false,
  "command": "db.query",
  "instance": "prod-pg",
  "plugin": "db-postgres",
  "result": null,
  "error": { "code": "READONLY_VIOLATION", "message": "DELETE not allowed in read-only mode" },
  "warnings": [],
  "metrics": { "duration_ms": 1 },
  "exit_code": 3
}
```

### 2.3 字段定义（draft-07 schema 节选）

> 完整信封 schema 见 §4.2 与 [04-plugin-sdk.md](04-plugin-sdk.md) manifest `configSchema`；退出码常量表见 [08 §4](08-implementation.md)。

| 字段 | 类型 | 语义 | 约束 |
|---|---|---|---|
| `ok` | bool | 是否成功 | 必须出现 |
| `command` | string | 命令路径：顶层命令为 `kind.capability`（如 `db.query`）；自省命令为 `schema`、`schema.<service>` 或 `schema.plugin.<plugin>`（§4） | 必须出现；与 `loom schema` 输出一致 |
| `instance` | string | 实例名 | 服务类命令必须出现（ADR-008）；**豁免命令**（无 instance 语义：`version`/`status`/`plugin *`/`audit`/`doctor`/`init`/`config show`，及无参 `schema`）输出空串 `""`（不省略字段，字段集恒定） |
| `plugin` | string | `<kind>-<driver>` | 服务类命令必须出现；豁免命令输出空串 `""` |
| `result` | object\|null | 能力返回的结构化数据 | 失败时为 null |
| `warnings` | array\<string\> | 非致命告警 | 可缺省为 `[]` |
| `error` | object\|null | `{ code, message }`，code 见 §3.1 | 成功为 null |
| `metrics` | object | `{ duration_ms }`（未来可加） | 必须出现 |
| `exit_code` | int | 成功为 0；失败时与进程退出码恒等（见 §3） | 所有信封都必须出现 |

> **恒等规则**：进程真实退出码 **必等于** 信封内 `exit_code`（成功 0、失败按 §3）；shell 脚本可用 `$?` 或解析 JSON 任一方式分支，两者永不冲突。

### 2.4 脱敏规则（N9）

信封、warnings、error、stderr 日志、审计记录中**禁止出现** DSN、密码、token、私钥内容；SDK 与宿主对错误消息统一脱敏（`***`）。凭据引用本身（`env:PROD_PG_DSN`）可以出现。

## 3. 退出码与错误码

### 3.1 退出码（进程）

| 码 | 含义 | 信封 error.code 示例 |
|---|---|---|
| 0 | 成功 | — |
| 1 | 通用错误（含策略文件无效） | `GENERIC` / `POLICY_INVALID` |
| 2 | 参数/用法错误 | `BAD_ARGUMENT` / `UNKNOWN_INSTANCE` |
| 3 | 守卫拒绝（只读违规或路径越界） | `READONLY_VIOLATION` / `PATH_VIOLATION` |
| 4 | 插件不可用/版本不兼容/写能力未装配/凭据不可用/插件崩溃 | `PLUGIN_UNAVAILABLE` / `SDK_VERSION_MISMATCH` / `SERVICE_NOT_AVAILABLE` / `CREDENTIAL_NOT_FOUND` / `CREDENTIAL_VERSION_MISMATCH` / `PLUGIN_CRASHED` |
| 5 | 连接失败 | `CONNECT_FAILED` |
| 6 | 超时 | `TIMEOUT`（归属 `host`） |
| （默认用 1） | 命令执行中被信号打断 | `CANCELLED`（N14） |

> **中断语义（N14/M2）**：空闲时收到 SIGINT/SIGTERM → 优雅退出，退出码 0（无命令在途，不产生失败信封）；命令执行中被信号打断 → 宿主发 `CANCELLED` 失败信封并以退出码 1 退出（恒等规则保证信封 `exit_code` 与进程码一致）。管道提前关闭（SIGPIPE）→ 捕获后以 stderr 告警并非零退出（不静默死亡）。

### 3.2 error.code 稳定清单（非穷举，语义定死）

`GENERIC`、`BAD_ARGUMENT`、`UNKNOWN_INSTANCE`、`READONLY_VIOLATION`、`PATH_VIOLATION`（文件 root 越界，exit 3，05 §1.7）、`PLUGIN_UNAVAILABLE`、`SDK_VERSION_MISMATCH`、`SERVICE_NOT_AVAILABLE`、`CONNECT_FAILED`、`TIMEOUT`、`CREDENTIAL_NOT_FOUND`、`CREDENTIAL_VERSION_MISMATCH`（exit 4，05 §3.5）、`POLICY_INVALID`（exit 1，05 §2）、`PLUGIN_CRASHED`、`CANCELLED`。

- Agent 只依赖 `error.code` 做分支，不解析 `message`（message 仅人类可读，不保证稳定）。
- 新增 code 属于**向后兼容新增**（见 §6.2）。

## 4. 自省（schema）契约

### 4.1 命令

```bash
loom schema                  # 列出全部可用 services 与 instances（command=schema）
loom schema <service> [--instance <name>]   # 该 service 的 JSON Schema（draft-07，可指定 instance 含实时 policy）
loom schema plugin <plugin>  # 该插件的 manifest（capabilities/configSchema）
```

- `loom schema <service>` **不带 `--instance`** 时：输出合成 schema（draft-07 属性/输出），但 `policy` 块与 `writable` **省略**（策略以 instance 为前提，无 instance 无法计算；Agent 需实例级判断时带 `--instance`）。

### 4.2 输出结构（均为信封）

`loom schema`（无参）返回：

```json
{ "ok": true, "command": "schema", "result": {
  "services": [
    { "service": "db.query", "instance": "prod-pg", "plugin": "db-postgres",
      "readonly": true, "writable": false },
    { "service": "mq.publish", "instance": "events-test", "plugin": "mq-kafka",
      "readonly": false, "writable": true }
  ],
  "instances": ["prod-pg", "events-test"]
}}
```

`loom schema db.query --instance prod-pg` 返回完整 draft-07 schema：

```json
{ "ok": true, "command": "schema.db.query", "result": {
  "$schema": "http://json-schema.org/draft-07/schema#",
  "title": "db.query",
  "type": "object",
  "properties": {
    "sql":   { "type": "string", "description": "SQL 语句（只读）", "maxLength": 1048576 },
    "limit": { "type": "integer", "minimum": 1, "maximum": 10000, "default": 100 }
  },
  "required": ["sql"],
  "output": { "type": "object", "properties": {
      "columns": { "type": "array" }, "rows": { "type": "array" }, "row_count": { "type": "integer" } }
  },
  "readonly": true,
  "policy": { "service": "db.query", "instance": "prod-pg", "writable": false }
}}
```

- `properties` = 入参 schema（来自插件 manifest `configSchema`）；`output` = 该能力返回结构（对应信封 `result`，由 SDK 类型定义合成，见 04 §3）。
- `readonly`/`policy.writable` 由宿主依据写策略实时计算（Agent 可借此判断该 instance 是否可写，避免先失败再重试）。
- **侦察面注记（sec L4）**：`writable:true` 暴露了策略放行实例，对"被提示词诱导的 Agent"是可用信号——属设计权衡（Agent 需要自省能力），威胁模型 05 §0 已注明；放宽需 ADR。

### 4.3 自省必须真实

`loom schema` 必须由**宿主读 manifest + capabilities + 写策略实时合成**，不得硬编码；任何插件新增能力 → `loom schema` 立即反映（无需改宿主）。

## 5. 调用约定

- 一次性调用：`loom <kind> <capability> --instance <name> [flags]`；**无 `--json` 标志**——stdout 永远是 JSON 信封（N1），人类可读摘要只经 `LOOM_HUMAN=1` 写 stderr。
- 无交互：所有输入必须经参数/配置/环境提供；`--yes` 类确认标志应有默认（策略即确认）；没有 TTY 时行为一致。
- 超时：默认 30s，可用 `--timeout` 覆盖（上限 300s）；超时信封 `error.code=TIMEOUT`、`exit_code=6`、归属 `host`（不是插件）。`mq.consume` 的能力语义时限用 `--wait`（单次调用内业务等待窗，可 < 宿主超时；ADR-009），不占 `--timeout`。
- **保留 flag**：`--instance`/`--timeout`/`--wait`/`--output`/`--help`/`-h` 为宿主保留，插件 `configSchema` 不得声明同名（ADR-009/04 §3.6）。
- `--output`：本版本仅 `json`（默认）；人类阅读用 `LOOM_HUMAN=1` 把人类摘要写 stderr，stdout 仍信封。

## 6. 契约演进规则（稳定性承诺）

1. **向后兼容新增**：新增可选字段（如 `metrics` 增键）、新增 error.code、新增服务/能力 —— 允许，且必须同步本文件与 08。
2. **禁止**：重命名字段、改变已有字段类型、改变退出码含义、让成功信封缺 `result`（可 null）。
3. **破坏性变更**：必须走 ADR + N12 文档变更 + 主版本号提升（SemVer），且在 `loom schema` 的 `$comment` 或版本字段标注弃用期。
4. **Agent 端建议**：只解析你需要的字段；对未知字段保持容忍（`additionalProperties` 允许）。

## 7. 与 05/08 的一致性锚点

- 信封 `exit_code` 常量定义在 [08 §4](08-implementation.md)（Go 常量表）；05/03 引用同一表。
- 守卫判定（05 §1）产生 `READONLY_VIOLATION`(3)；策略文件无效（05 §2 R1）产生 `POLICY_INVALID`(1)。
- 插件崩溃（04 §5）产生 `PLUGIN_CRASHED`(4)。
- **退出码二分（05 §2.3）**：能力已声明+接口已实现但策略未放行 → `READONLY_VIOLATION`(3)（命令不进传输层）；能力未声明/写接口未实现/kind 不存在 → `SERVICE_NOT_AVAILABLE`(4)（宿主不装配该服务）。
- 超时/取消（ADR-010）：宿主命令超时 → `TIMEOUT`(6)；信号打断 → `CANCELLED`(1)。