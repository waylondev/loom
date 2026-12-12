# 多协议能力的扩展性评估（ADR-041 之后）

> 本文回答一个问题：**loom 能不能持续往更多协议、更深能力上长，而不用一次次改宿主。**
> 结论先说：能，边际成本已经是「一个插件」。但有三处结构性约束会在第 3–5 个协议族之后
> 依次撞墙，它们与「加插件」无关，与**信封的形状**有关。

---

## 1. 结论

| 判断 | 依据 |
|---|---|
| 加驱动（同 kind 换后端）= 零宿主改动 | `cache-memory` 实证：新 kind 也未改宿主一行 |
| 加能力（同插件加 capability）= 零宿主改动 | manifest 声明 + `Invoke` 里加一个 case |
| 加 kind（新协议族）= 零宿主改动 | 命令树由 config+manifest 动态生成（`internal/cli/dynamic.go`） |
| **真正会撞墙的不是"加"，是"表达"** | 出参被压成二维表（3.2）；入参表达力与出参对账已分别由 ADR-043 / ADR-044 补齐 |

> **更新（ADR-043/044）**：入参表达力（3.1：`array`/`object` 一等公民）**已实现**；同时写审计分类与路径边界
> 也已从宿主的 kind 判断改为 manifest 声明（`write_capabilities` / `boundaries`，见 02 ADR-043）。
> 3.3 的「声明与实现对账」已由 ADR-044 的运行期对账覆盖（差异进 `warnings`），
> 仍未补的是**插件侧 golden 门禁**（提交前拦截，而非运行期观察）。
> 仍未修的**结构性**项只有 3.2（出参公共骨架，需动信封契约）。

一句话：**扩展的"接线成本"已经解决，剩下的是"表达能力天花板"。**

---

## 2. 当前扩展链路（实测形状）

```
                      config.yaml                    插件二进制（独立 module）
                   ┌──────────────┐               ┌────────────────────────┐
   Agent ──CLI──▶  │ instances:   │               │  validate → manifest   │
                   │  - id: pg    │               │  {kind,driver,         │
                   │    plugin:   │               │   capabilities[],      │
                   │    db:postgres               │   config_schemas{},    │
                   │    config:   │               │   output_schemas{}}    │
                   └──────┬───────┘               └───────────┬────────────┘
                          │                                   │
                          ▼                                   ▼
               ┌──────────────────────────────────────────────────────┐
               │ buildCatalog：扫实例 → 读 manifest → 聚合 kind→cap   │
               │  ├ 命令树   loom db query   （flag 由 properties 推导）│
               │  └ 自省面   loom schema db.query → output 取插件自述  │
               └──────────────────────┬───────────────────────────────┘
                                      │ params map[string]any
                                      ▼
               ┌──────────────────────────────────────────────────────┐
               │ runtime.Spawn（每请求独立进程）→ Connect → Invoke     │
               │                                ctx, inst, cap, params │
               └──────────────────────┬───────────────────────────────┘
                                      ▼
               ┌──────────────────────────────────────────────────────┐
               │ 插件 Handler.Invoke：switch capability → 调成熟驱动   │
               │ 返回 any（经 gob）→ 插件侧无信封/退出码职责            │
               └──────────────────────────────────────────────────────┘
```

三层的职责边界是清楚的（宿主管契约、插件管协议、库管实现），这正是扩展成本能压到 O(插件) 的原因。

---

## 3. 四个结构性天花板

按「第几个协议族会撞到」排序，不是按严重度。

### 3.1 入参只有标量 —— 第 2 个结构化协议就撞（**已修，ADR-043**）

**现象**：命令树的 flag 从 `config_schemas.properties` 推导，但 `addFlag` 只映射
`string / integer / number / boolean`，`array` / `object` 一律按字符串注册
（`internal/cli/dynamic.go`）。插件收到的 `params` 里，数组变成 `"a,b"`、对象变成一段 JSON 文本，
**靠插件自己 `json.Unmarshal`**。

**证据**：`instances.*.config` 那一侧的数组至少有 `flattenResolved` 做了约定（序列以 `,` 连接，`session.go`）；
能力入参这一侧连约定都没有——同一份事实出现了两种转义规则。

**为什么现在没炸**：DB / Redis 的"能力"本质是**一句命令文本**（`sql` 一个字符串），
数组需求被文本协议吸收了。Kafka 的 `brokers` 走的是 instance config 而不是能力入参。

**什么时候炸**：第一个"结构化 API"协议——S3 的 `PutObject{Metadata, Tags}`、
Mongo 的 `filter{...}`、Kafka publish 的 `headers{...}`、file 的批量 `paths[]`。
agent 会拿到一个"要自己拼 JSON 字符串"的 CLI，等于把 schema 自省的价值抹掉。

**修法（不改宿主分层）**：`addFlag` 增 `array` / `object`（`StringSlice` + JSON 解析），
`run` 里按 schema 类型还原。这是**宿主契约层**的职责（"agent 一次能提交什么"），符合 §6.1.1 第三问。

**状态（ADR-043，已实现）**：`array` → `StringSlice`，元素按 `items.type` 还原（`arrayValues`，类型不符报
`BAD_ARGUMENT`）；`object` → JSON 文本由宿主 `json.Unmarshal`。真机验证：自定义 `demo:mem` 插件的
`--tags alpha --tags beta --meta '{"k":1,"n":[2,3]}'` 回显 `{"tags":["alpha","beta"],"meta":{"k":1,"n":[2,3]}}`。
同一 ADR 一并把写审计分类（`write_capabilities`）与路径边界（`boundaries`）也改为 manifest 声明。

### 3.2 出参被压成二维表 —— 第 3 个协议族就撞

**现象**：`db.query` 的 `columns[] / rows[][] / row_count` 被当成**唯一**结果形状，
其余能力的 `output_schemas` 各写各的 `map`。于是：

- 树形结果（S3 `ListObjects` 的前缀树、目录树）没有表达位，只能拍平成表；
- 事件流（Kafka 一条消息的 headers/timestamp/partition）要挤进 row；
- 二进制（SFTP 大块、S3 对象体）只能 base64，且必须一次装进信封（ADR-040 已把 `COPY` 显式拒绝）。

**为什么现在没炸**：`file.open` 用 `{data, offset, size}` 自己定义了形状，`mq.consume` 用
`{messages[], next_offset}`——都靠 `output_schemas` 自述绕过了表。也就是说**今天已经是"每种能力自己定形状"**，
只是 `db.*` 这一族恰好是表。

**真实风险不是形状，是一致性**：同一个 agent 要消费 8 种形状的 result，就得 8 套解析。

**修法**：把「能力结果形状」当成 schema 的一部分已经做了（`output_schemas`），
缺的是**规范化的公共骨架**——信封里 `result` 恒为对象，其中 `data` 承载主数据、
`meta` 承载形状无关的附加信息。这一条需要 ADR（改信封契约），收益是 agent 只需认一层结构。

### 3.3 出参 schema 无自动校验 —— 已经撞过一次（**运行期对账已实现，ADR-044**）

**现象**：ADR-041 删掉了 `outschema.go`（宿主从 SDK 类型反射推导出参 schema），
改为插件自述。代价是**没有东西再保证声明与实现一致**。

**证据**：`limit` 死参数——三个 db 插件的 `config_schemas` 声明了 `limit`，
宿主命令树与 `loom schema` 如实承诺，插件从不读取，`--limit 2` 返回 3 行，直到验收才发现。
这是"自述数据没有对账机制"的必然结果，不是谁写错了。

**修法（最小，纯测试）**：每个插件加一个 golden 样例（能力 + 典型参数 → 期望 result 键集），
`go test` 断言 **`output_schemas` 的 `properties`/`required` 与真实 result 键集一致**。
不放宿主、不放运行时——放插件 module 自己的测试里，失败即契约漂移。这条属于门禁，不是架构改动。

**状态（ADR-044，运行期对账已实现）**：宿主在每次成功 `Invoke` 后把真实 `result` 与
`output_schemas` 比一遍，差异进 `warnings`（`internal/schemacheck`），不改 `exit_code`。
这解决了「漂移会被看见」，对 7 个需要外部服务的插件是当前唯一可用的覆盖；插件侧 golden 门禁
仍值得补，但只能覆盖能离线构造结果的驱动（如 SQLite）。

**插件侧门禁已落地（ADR-047）**：`loom plugin init` 生成的骨架自带 `TestOutputSchemasMatchInvoke`，
遍历每个能力 Invoke 后断言 `output_schemas` 的 `required` 键齐全、无未声明键。新插件从第一天就有
这道门禁，不必记得去写——这是"声明面变厚"与"脚手架示范"两件事的合流点：作者照抄骨架即得到
正确形状，改实现忘改声明时插件自己的 `go test` 先红，而不是等宿主运行期在 `warnings` 里告警。

### 3.4 一次性有界调用 —— 结构性选择，不是缺陷

ADR-009 把「所有能力都是一次可终结调用」钉死：没有长驻流、没有订阅、没有游标式 `watch`。
Kafka 用 `next_offset` 游标模拟续读，PG 用 `--timeout` 硬上限。

**会永久做不到的**：PG `LISTEN/NOTIFY`、Mongo change stream、Redis `SUBSCRIBE`、S3 事件通知。
**仍然可以做的**（且现在就该做）：批量、分页、offset、游标——这些是一次调用的变体。

**判断**：这不该改。信封模型（N1）与"零交互、可终结"（N10）是 loom 的立身之本；
要流式等于换一个产品形态（常驻 agent daemon）。**保持 ADR-009，并在文档里明确"流式不属于本工具"。**

---

## 4. 次要约束（记录，暂不处理）

| # | 约束 | 影响 | 何时处理 |
|---|---|---|---|
| 1 | 命令树只有一层 namespace（`loom <kind> <cap>`） | 第 6–8 个 kind 后顶层命令变长，`loom --help` 变噪音 | kind 数 > 6 时考虑分组或 `loom list` 索引 |
| 2 | 审计写分类靠能力名后缀启发式（`.write/.set/.del/...`） | ~~新能力命名不规范（如 `mq.send`）会漏记 write 审计~~ | **已解决（ADR-043）**：manifest `write_capabilities` 声明，后缀仅作旧插件回退 |
| 3 | 每请求一个进程（插件进程按需启动） | 无连接复用；大结果集靠单次信封；命令体延迟随插件数增长（`plugin list` 曾是 3.4s/11 个）| 不接受（ADR-010 明确代价：崩溃隔离 + 会话无隐藏状态）；**自省延迟已解决（ADR-104）**：manifest 磁盘缓存 + 路径归一化 + 并行握手，命中时零进程启动、命令体 0–4ms |
| 4 | `Params` 是扁平字符串表（ADR-018） | 嵌套结构靠 JSON 字符串，插件自己解 | **能力入参已解决（ADR-043）**：`array`/`object` 一等入参；instance config 侧仍扁平静态 |
| 5 | 入参无法表达取值集合，边界只能单条标量 | 格式/模式类能力只能靠试错；批量能力写不出第二个边界参数 | **已解决（ADR-045）**：`enum`/`default` 入参元数据、多边界、数组边界逐元素判定 |

---

## 5. 演进路线（按"先修表达，再加协议"）

**第一步（不改架构，只补表达）**
1. `addFlag` 支持 `array` / `object`（3.1）——**已完成（ADR-043）**
2. 每个插件加出参契约测试（3.3）——**离线部分已完成（v0.4.9）**：运行期对账已覆盖全部插件（ADR-044）；
   插件 module 内的 golden 断言先落在 `plugins/db-file`（`TestOutputSchemasMatchInvoke`，双向断言
   "required 键齐全 + 无未声明键 + 无死声明"）。需要外部服务的 7 个插件仍只有运行期对账——
   这不是没做，是**离线造不出结果**：造一个假后端来喂 golden 等于自造一个"永远正确的实现"。

**第二步（一个 ADR，改信封骨架）**
3. 评估 `result.data` / `result.meta` 公共骨架（3.2）——这是唯一需要 ADR 的改动，
   因为它动 N1（信封字段集恒定）。**必须先写 ADR 再动代码**，并给出 agent 侧的迁移面。

**第三步（纯插件增量，宿主零改动）**
4. 补协议深度——**已完成（09 §8.28）**：`file.mkdir/rename/stat/chmod`、`mq.offsets/partitions`、`db.scan/pipeline`；`db.*` 其余仍保持文本透传
4b. **参数绑定（ADR-082）**：`db.query` / `db.write` 的 `params`（JSON 数组文本）补上了
   "驱动支持、loom 没入口"的最后一种 SQL 语法——占位符绑定（`?` / `$1` / `:1`）。
   这是**纯插件增量**：解析只有一份（`sdk/types.BindArgs`），宿主命令树由既有 schema 推导
   自动长出 `--params`，宿主零改动；Redis/Mongo 不声明该入参（没有可绑定的位置位）。
5. 新协议族按需接入（S3 / Mongo / MQTT 增强 / 向量库），每个 = 一个独立 module + manifest

**不做**（会削弱优势）：宿主侧的能力白名单、结果截断、连接池、会话保持、流式通道。

---

## 6. 一句话

**"能持续增强"已经是结构事实（O(插件)）；3.1 已修、3.3 由运行期对账覆盖之后，"增强到第 N 个协议"只剩插件工作量。**
3.2 是一次契约跃迁，值得单独立 ADR；3.4 是刻意的边界，不该动。插件侧 golden 门禁是可选的加固，不改变这条结论。
