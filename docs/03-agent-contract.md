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
  "envelope_version": 1,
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
  "envelope_version": 1,
  "ok": false,
  "command": "db.query",
  "instance": "prod-pg",
  "plugin": "db-postgres",
  "result": null,
  "error": { "code": "GENERIC", "message": "SQL logic error: no such table: users (1)" },
  "warnings": [],
  "metrics": { "duration_ms": 1 },
  "exit_code": 1
}
```

> `error.message` 是**目标系统/驱动的原文**（N16）：不包装、不加插件名前缀、不"友好化"。
> 宿主自身产生的错误同样如此——不加 `load config failed: ` / `read manifest failed: ` 这类
> 只表达"失败了"的前缀（ADR-028）；指明"哪个 instance / 哪个文件 / 哪个 flag"的前缀属定位信息，保留。
> Agent 分支看 `code`，人看 `message`——两者职责不混。

### 2.3 字段定义（draft-07 schema 节选）

> 完整信封 schema 见 §4.2 与 [04-plugin-sdk.md](04-plugin-sdk.md) manifest `configSchema`；退出码常量表见 [08 §4](08-implementation.md)。

| 字段 | 类型 | 语义 | 约束 |
|---|---|---|---|
| `envelope_version` | int | 信封 schema 代号（本版本恒为 `1`） | 必须出现；仅在**破坏性形状变更**时递增（ADR-050 / §6） |
| `ok` | bool | 是否成功 | 必须出现 |
| `command` | string | 命令路径：顶层命令为 `kind.capability`（如 `db.query`）；自省命令为 `schema`、`schema.<service>` 或 `schema.plugin.<plugin>`（§4） | 必须出现；与 `loom schema` 输出一致 |
| `instance` | string | 实例名 | 服务类命令必须出现（ADR-008）；**豁免命令**（无 instance 语义：`version`/`status`/`plugin *`/`audit`/`doctor`/`init`/`config show`，及无参 `schema`）输出空串 `""`（不省略字段，字段集恒定） |
| `plugin` | string | `<kind>-<driver>` | 服务类命令必须出现；豁免命令输出空串 `""` |
| `result` | object\|null | 能力返回的结构化数据 | 失败时为 null |
| `warnings` | array\<string\> | 非致命告警 | 可缺省为 `[]` |
| `error` | object\|null | `{ code, message }`，可选 `hint`/`expected`（§3.2.1）、`partial`（§3.2.2）；code 见 §3.1 | 成功为 null |
| `metrics` | object | `{ duration_ms }`（未来可加） | 必须出现 |
| `exit_code` | int | 成功为 0；失败时与进程退出码恒等（见 §3） | 所有信封都必须出现 |

> **恒等规则**：进程真实退出码 **必等于** 信封内 `exit_code`（成功 0、失败按 §3）；shell 脚本可用 `$?` 或解析 JSON 任一方式分支，两者永不冲突。
>
> **多语句的附加结果集（ADR-095）**：`db.query` 的 `result` 在**驱动真的给出后续结果集时**才追加
> `result_set_count`（int，本次语句组总数）与 `result_sets`（数组，元素与 `result` 同形状，只含
> **顶层没展示的**第 2..n 组）。单语句时这两个键**不出现**——形状与旧版本逐字相同。
> 驱动给不出后续组时（PG 只暴露首个、SQLite 只暴露末个），信封用 `warnings` 说明"共 N 条、
> 本次返回第几条、要逐个取请拆成独立调用"，绝不静默丢弃。
>
> **数组恒为数组**：`warnings`、`result.columns`、`result.rows`、`result.tables`、`result.entries`、`result.messages` 等数组字段**空时是 `[]`，永不是 `null`**（ADR-030）。agent 不需要 `if x == null` 的防御分支。
>
> **`warnings` 的两个来源**：① 宿主自己发现的问题（出参声明与真实结果不一致，ADR-044）；② **插件自述的运行期告警**——插件在 `result.warnings`（字符串数组）里放一条，宿主提升到信封 `warnings` 并从 `result` 摘除（ADR-090）。约定成立的理由：`result` 是业务数据，agent 没有理由去翻它；而"结果被截断/上游只给了半份"正是 agent 必须立刻知道的。形状不对（非字符串数组）时宿主原样保留、不改写。
>
> **二进制恒为 base64**：`result.data`（`file.open`）、`result.messages[].key` / `.value`（`mq.consume`）在 JSON 里是 **base64 字符串**（ADR-031）。这是唯一不损坏数据的选择——按 UTF-8 文本直出会把二进制静默换成 U+FFFD。要文本请自行 base64 解码。
>
> **`db` 的二进制值是对象，不是裸 base64**：`db.query` 行向量里的二进制列出成 `{"$b64":"AP+A/g=="}`（ADR-084），与入参 `params` 里的 `{"$b64":...}` 完全同构——读出的字节可以原样写回去。判据由插件侧给出（驱动自述类型是 BLOB/bytea/RAW 一类，**或**类型名缺失且字节不是合法 UTF-8），agent 只认形状：**值是一个只含 `$b64` 键的对象**就是字节，否则是普通值。`file.open` / `mq.consume` 仍是裸字符串（那两处的响应体本身就是一条字节流，没有歧义）。
>
> **`db.query` 出参带 `column_types`**（ADR-083）：与 `columns` **同序等长**的驱动自述类型名数组，取不到时是空串而不是省略——它是对结果的**说明**，不是取值判据（取值判据见上一条：形状自己说话）。
>
> **`db.query` / `db.write` 的入参 `params`**（ADR-082/084）：JSON 数组文本，元素按位置绑定 SQL 占位符；元素写 `{"$b64":"..."}` 时绑定成字节，其他形状按原样绑定。多带键、base64 非法、值不是字符串一律 `BAD_ARGUMENT`(2) 并给出正确口径——不静默猜。
>
> **可选字段**：`result` 子结构里带 `omitempty` 的字段（如 `file.open.trunc`/`offset`、`file.list.entries[].size`/`mod_time`）**缺省即零值**，`loom schema` 的 `required` 只列必然出现的键。信封**顶层**字段不受此规则影响——顶层永远齐全。
>
> **结果规模：插件给缺省上限，但永不静默截断（ADR-087）**：`db.query` / `db.query`(mongo) 在**未显式**给 `max_rows` 时按缺省 `1000` 行返回，`result.truncated=true` 且 `result.row_limit` 回显生效上限；显式 `max_rows=0` 表示"我确实要全量"（ADR-032 的语句级控制仍然有效，写 `LIMIT`/`max_rows` 都行）。这是**插件侧**能力声明，不是宿主裁剪——宿主对结果零解释（02 §7.4）。缺省上限存在的理由只有一个：agent 的上下文是预算，十万行 JSON 会把预算烧光，而"不声不响给全部"和"不声不响截断"两种都是撒谎。
>
> > **形状由协议决定，不由我们发明**：redis 的 `db.query` 把回复按结构原样映射（标量→一行一列；数组→每元素一行，元素是数组时沿 `value`/`value2`… 展开），
>  因此 `SCAN`/`HSCAN`/`SSCAN`/`ZSCAN` 是 `rows[0][0]`=游标、`rows[1]`=成员列表，续取要拿游标循环到 0。
>  插件**不解释命令语义**（不给 `SCAN` 定制 `{cursor, keys}` 形状）——那是把透明换成猜测，也是"薄包装"明确不许的自研。
>  这条形状写在 `loom schema` 的 redis `db.query.sql` 描述里，agent 读一次即知。
>
**体积是第二个维度（ADR-097）**：`max_rows` 只管行数，`SELECT *` 撞上一个 500 KB 的 JSONB/日志列时形同无上限（实测信封 500,279 B、`truncated:false`）。所以 db 族（pg/mysql/file/redis/mongo，mongo 含 `db.aggregate`）另有 `max_bytes`：缺省 `0`=不限，>0 时按行/文档累计字节，超预算即停并写 `truncated=true` + `warnings`（写明上限、保留行数、实际字节、下一步）。**单行本身超预算时返回 0 行**——不为"至少给一行"而越界。该值不进 result 字段（避免未声明键噪音），只在 warnings 文本里。

> **`truncated=true` 必须说话（ADR-116）**：六个 db 驱动（file/pg/mysql/oracle/mongo/redis）的 `truncated` 标志
> 与 `warnings` 是**成对**的——标志为真而 warnings 为空即缺陷。两份文案由 `sdk/types`
> （`TruncRowWarning` / `TruncBytesWarning`）统一出具，只有单位按驱动语义变（mongo 说"文档"，其余说"行"）：
> 行数到顶 → 给出 `max_rows=N`、还有更多未返回、`--max-rows 0` 表示不限；
> 字节到顶 → 给出 `--max-bytes=N`、已返回条数与约用字节、调大上限或分页取。
> 理由：agent 不该按驱动名分支才知道"该调哪个参数"；五个驱动此前只翻标志不说话，属于"不声不响少给"。
> Oracle 本版本不支持 `max_bytes`（能力缺口，出参 schema 已如实不声明），但行数截断同样自述。

> **`db.schema` 同一条原则（ADR-102）**：schema 没有 `max_rows` 可言，所以给 `tables` 数组一个 1 MiB 的字节上限，
> 超限按**整表**从头保留、其余省略，并恒给 `truncated`（未截断为 `false`）+ `warnings`（写明保留数/总数/下一步）。
> 第一张表无论多大都保留，**不自动降级成摘要模式**，也不注入 `LIMIT`——少给多少，说清多少。
> 文件与消息流的大批量通过 `--offset` / `next_offset` 分块续读（ADR-033/035）。宿主既不截断也不改写结果——
> "这个结果集完不完整"永远由调用方能判断（`trunc`、游标回显、`truncated` + `row_limit`），而不是靠猜测。

> **二进制只有两种写法，各有判据（ADR-099）**：① **列值/字段值里的字节**（db 五家）一律
> `{"$b64":"..."}` —— 判据是驱动自述的列类型（ADR-083/084），不是 Go 类型，agent 一眼能把它与同行的
> 文本值区分开；② **整份就是字节的载荷**（`http.body`、`file.open.data`、`mq.consume` 每条 `value`）是
> 字符串 + `encoding` 字段（`utf8`|`base64`），与 `http` 同名字义。`file.open`/`mq.consume` 恒为
> `base64`（无类型信息就不猜，只自述）；`file.write`/`mq.publish` **只收 UTF-8 原文、没有 `encoding` 入参**
> ——写侧不转码是刻意的：解码是调用方的事，宿主不替它改语义。**插件不因"看起来像文本"就自动把字节转文本，
> 也不因"是二进制"就替调用方解码。**
>
> **字段顺序也算数据**：`db:mongo` 的文档按库里的顺序原样输出（`types.OrderedObject`，不按键名排序）。
>
> **HTTP 不替对端做压缩协商（ADR-099）**：默认不发 `Accept-Encoding`（与 curl 一致），对端就没理由
> 压缩；调用方显式传了 `Accept-Encoding: gzip` 时，body 按字节原样返回（`encoding=base64`），
> `content-encoding` 头原样保留——不自动解压、也不抹头。
>
### 2.4 脱敏规则（N9）

信封、warnings、error、stderr 日志、审计记录中**禁止出现** DSN、密码、token、私钥内容；SDK 与宿主对错误消息统一脱敏（`***`）。凭据引用本身（`env:PROD_PG_DSN`）可以出现。

### 2.5 HTTP 语义：状态码不是 CLI 错误

`http.auth`（OAuth2 授权码，ADR-143）是唯一一条**本地凭据动作**能力：`--action start|finish|status`，
它的 `result` 不是 HTTP 响应，而是"令牌在不在 / 下一步做什么"，且**任何动作都不回显令牌**。

`http.get` / `http.send` 的 `result` 恒有 `status` / `headers` / `body` / `encoding` / `size` / `truncated` / `request`，**HTTP 状态码不折叠成 `error.code`**。`result.body` 是**响应原文**，逐字节透传：JSON 就是 JSON 文本、XML 就是 XML、HTML 就是 HTML，插件不解析、不重排、也不另给一份"结构化副本"（ADR-088：要结构化请自己解析 body 一次）。

| 情形 | 信封 | agent 该怎么判 |
|---|---|---|
| 2xx | `ok=true`，`result.status=200/201/…` | 读 `result.body` |
| 4xx / 5xx（接口返回业务错误） | **`ok=true`、`exit_code=0`**、`result.status=401/404/500` | 按 `result.status` 分支；接口的错误体原样在 `result.body` |
| 连不上 / DNS 失败 / TLS 握手失败 | `ok=false`、`exit_code=5`、`error.code=CONNECT_FAILED` | 查地址、网络、证书；可稍后重试 |
| `--timeout` 内没回完整响应 | `ok=false`、`exit_code=6`、`error.code=TIMEOUT` | 放大 `--timeout` 或分页 |

理由：`curl -s` 在 404 时给的是"空 stdout + exit 0"，要拿状态得自己拼 `-w "%{http_code}"`；而"接口 404"和"命令挂了"在处置上是两件事，混成一个退出码会让 agent 做错动作。这不是放宽判定，是把判定放在对的位置。

### 2.6 能力不可用的三层归因

同一个 `unknown command` 现象背后有三个不同原因，处置动作完全不同：

| 现象 | `error.code` | exit | 含义 / 处置 |
|---|---|---|---|
| 命令树里没有这个能力（拼错、跨环境、能力未注册） | `BAD_ARGUMENT`（`unknown command "db"`） | 2 | 改调用；用 `loom schema` 查真实能力全集 |
| 能力**声明了**，但插件二进制/实例缺失、未装配 | `PLUGIN_UNAVAILABLE` / `SERVICE_NOT_AVAILABLE` | 4 | 装插件 / 补 config 实例 |
| config 读不出来（树为空） | `CONFIG_INVALID`（指出配置路径与解析错误） | 2 | 修配置，不要改调用 |

分界口径：**"能力在不在"由 manifest 决定，"能力能不能用"由实例与插件二进制决定**。两者都对不上时按"更靠近修复动作"的那条报（配置坏了优先报 `CONFIG_INVALID`）。

**`PLUGIN_UNAVAILABLE` 的归因规则（ADR-089）**：驱动插件没装、二进制被删、或用非插件二进制冒充插件时，该 kind 的命令节点根本不会生成，cobra 只能报 `unknown command "http"`。宿主在建树失败路径上二次归因：若这个顶层名字等于 config 里某实例声明的 kind，且该 kind 下**所有**实例的 driver 都不可用（`registry.Find` 找不到，或能找到但 manifest 读不出），就报 `PLUGIN_UNAVAILABLE`（exit 4），`hint` 给修复动作，`expected` 给 `{kind, drivers, instances, plugin_dir, builtin_drivers, driver_states}`——`drivers` 是稳定的驱动引用（`http:raw`），缺件原因单独落在 `driver_states`（`missing` = 二进制找不到，`manifest_unreadable` = 有二进制但 manifest 读不出）；两者不混，agent 才能拿 `drivers` 直接比对手册。与 `CONFIG_INVALID` 同一条道理：**别把"环境缺件"说成"我打错了"**——agent 收到 `unknown command` 会去改调用名，而它其实只需要装/修插件；同时 20 s 级的握手/读 manifest 失败也不再表现为手误。

> 例外：`file` 这类由宿主持有协议边界的 kind，插件缺失也保留兜底命令（ADR-020 L2），所以调用时得到的是 `PLUGIN_UNAVAILABLE`（会话期 bind 报），走不到本规则。

**缺 `--instance` 时的二次归因（ADR-091）**：漏 `--instance` 与"这个 kind 根本没有驱动"是两件事，报文必须分开。

| 状态 | code / exit | 报文要点 |
|---|---|---|
| 该 kind 已配置实例，只是没带 `--instance` | `BAD_ARGUMENT` / 2 | message 说明"本机已配置 N 个实例"，`expected.instances` 给 id 清单 |
| 该 kind 一个实例都没有、命令面只来自内置兜底（`file.*` 未装插件） | `PLUGIN_UNAVAILABLE` / 4 | message 说"没有可用驱动：命令面来自内置兜底声明（插件未安装）"；`hint` 给装插件 + 声明 `plugin: <kind>:<driver>`；`expected` 给 `{kind, instances: [], builtin_drivers, fix}` |

前者的"补 `--instance`"能收敛，后者永远收敛不了——把后者说成参数错误，agent 会一直在补参数。

**能力自身的旁路事实必须自述（ADR-090/091）**：插件把"你拿到的不是全量 / 这份数据只在本次调用有效"这类话写进 `result.warnings`（字符串数组），宿主提升到信封 `warnings` 并从 `result` 摘除。已落地的三类：`http` 响应体被 `--max-bytes` 截断、`db.query` 被 `max_rows`（含缺省 1000）或 `max_bytes` 截断、`db.schema` 被 1 MiB 信封上限截断。**判断标准**：agent 只看信封就要能知道"值不值得信、下一步怎么取全量"，而不是去读插件源码或 `plugin.yaml`。

> **自述不是"成功"的许可证（ADR-104）**：一个会误导决策的返回值，只能改成"明确的失败"，不能靠
> `warnings` 免责。`cache:memory` 的 `cache.set` / `cache.del` 因此不再回 `ok:true`，而是
> `SERVICE_NOT_AVAILABLE`（exit 4）——先前的"ok + 一句警告"是 agent 无法照做的形态（它已经拿到了"写成功"）。

## 3. 退出码与错误码

**错误只以结构化形态跨进程（ADR-101）**：插件侧 `types.PluginError{code,message}` 在写 wire 前编成
单行 JSON，宿主解码后落进信封 `error`。不要假设存在"`CODE: message` 文本前缀"——它只是 0.2.x
旧包的回落兼容；从 message 里切 code 会因目标系统报错自带冒号（`dial tcp 127.0.0.1:3310`）而误判。

### 3.1 退出码（进程）

| 码 | 含义 | 信封 error.code 示例 |
|---|---|---|
| 0 | 成功 | — |
| 1 | 通用错误 / 命令被中断 | `GENERIC` / `CANCELLED` |
| 2 | 参数/用法错误 | `BAD_ARGUMENT` / `UNKNOWN_INSTANCE` / `CONFIG_INVALID`（配置文件不可解析，09 §7 #13） |
| 3 | 声明式边界拒绝（路径越界） | `PATH_VIOLATION` |
| 4 | 插件不可用/版本不兼容/写能力未装配/凭据不可用/插件崩溃 | `PLUGIN_UNAVAILABLE` / `SDK_VERSION_MISMATCH` / `SERVICE_NOT_AVAILABLE` / `CREDENTIAL_NOT_FOUND` / `CREDENTIAL_VERSION_MISMATCH` / `PLUGIN_CRASHED` / `MANIFEST_MISMATCH`（ADR-048，仅 `plugin install`） |
| 5 | 连接失败 | `CONNECT_FAILED` |
| 6 | 超时 | `TIMEOUT`（归属 `host`） |
| 7 | 目标系统拒绝该身份的权限（认证已通过） | `AUTHORIZATION_FAILED`（ADR-066） |
| （默认用 1） | 命令执行中被信号打断 | `CANCELLED`（N14） |

> **中断语义（N14/M2）**：空闲时收到 SIGINT/SIGTERM → 优雅退出，退出码 0（无命令在途，不产生失败信封）；命令执行中被信号打断 → 宿主发 `CANCELLED` 失败信封并以退出码 1 退出（恒等规则保证信封 `exit_code` 与进程码一致）。管道提前关闭（SIGPIPE）→ 捕获后以 stderr 告警并非零退出（不静默死亡）。

### 3.2 error.code 稳定清单（非穷举，语义定死）

`GENERIC`（含目标系统报错，exit 1）、`BAD_ARGUMENT`、`UNKNOWN_INSTANCE`、`CONFIG_INVALID`（配置文件不可解析/不可用，exit 2；与"命令或参数不存在"分开）、`PATH_VIOLATION`（文件 root 越界，exit 3，05 §2）、`PLUGIN_UNAVAILABLE`、`SDK_VERSION_MISMATCH`、`SERVICE_NOT_AVAILABLE`（能力未声明/未实现，exit 4）、`CONNECT_FAILED`、`TIMEOUT`、`AUTHORIZATION_FAILED`（exit 7，ADR-066）、`CREDENTIAL_NOT_FOUND`、`CREDENTIAL_VERSION_MISMATCH`（exit 4，05 §3）、`PLUGIN_CRASHED`、`MANIFEST_MISMATCH`（`plugin install` 的两份声明对账，exit 4，ADR-048）、`USAGE`（命令自己声明的必需输入缺失，如 `audit export` 缺 `--out`，exit 2，05 §4.3）、`CANCELLED`。

**`AUTHORIZATION_FAILED` 与 `CONNECT_FAILED` 的分界**：两者的处置动作不同，因此不能合并。
`CONNECT_FAILED` 覆盖"连不上"、"凭据不对"（PG `28P01`、MySQL `1045`、Redis `NOAUTH`/`WRONGPASS`、SFTP 认证失败、TLS/SASL 失败）与"目标系统**暂时没就绪**"（Kafka `[15]`/`[16]`/`[14]`/`[5]`/`[6]`/`[80]`/`[41]`/`[19]`/`[20]`，见 ADR-075）——换凭据、查网络或**稍后重试**有意义；
`AUTHORIZATION_FAILED` 只覆盖"连接与认证都成功、目标系统说这个身份不许做这件事"（PG `42501`、MySQL `1044/1142/1143/1227`、Redis `NOPERM`、Oracle `ORA-01031`、Kafka `*_AUTHORIZATION_FAILED`、SFTP `SSH_FX_PERMISSION_DENIED`）——**重试永远不会好**，agent 应换身份、降操作或去请人授权。
`message` 仍是目标系统原文（I4）；分类只在插件里做，词汇只在 `sdk/types` 定义一次。

**`CONFIG_INVALID` 的归因规则**：命令树由 config 生成（ADR-041），配置读不出来时树是空的——此时任何能力命令都表现为 `unknown command`。宿主必须把它报成配置问题而不是"命令不存在"，因为 agent 的处置动作不同（前者去修/看 config，后者去改调用）。两条路径都覆盖：建树期（`execFailure`，09 §7 #13 / §8.37）与会话期（`newSession` 的 L1 config 加载、`schema` / `status` 的加载）。元命令（`version` / `init` / `doctor`）不依赖命令树，配置坏了照常可用——否则用户没有自诊断的入口。

- Agent 只依赖 `error.code` 做分支，不解析 `message`（message 仅人类可读，不保证稳定）。
- 新增 code 属于**向后兼容新增**（见 §6.2）。

### 3.2.1 error.hint / error.expected（机器可读修正位）

失败信封除了 `code` / `message`，还可以带两个**可选**字段，让 agent 一次改对下一次调用，
而不是拿自然语言 message 去猜、或再跑一遍 `schema`：

| 字段 | 类型 | 语义 |
| --- | --- | --- |
| `error.hint` | string | 一句话修正指令，人和模型都能直接读 |
| `error.expected` | object | 给程序解析的期望值，形状随场景固定（下表） |

三个已知场景（其余场景**不给**这两个字段——给不出可执行修正就不给，避免噪音）：

| 场景 | code | `hint` | `expected` |
| --- | --- | --- | --- |
| flag 名写错（含下划线代替连字符） | `BAD_ARGUMENT` | 指向最接近的合法 flag | `{"given":"--max_rows","flag":"--max-rows"}`；无近似时给 `{"given":…,"flags":[…]}` |
| 能力名写错 | `BAD_ARGUMENT` | 指向最近/唯一前缀命中的能力；都不中时给候选清单（前 40 个 + `commands_total` / `commands_truncated`，ADR-137） | `{"given":"qery","command":"query","commands":["query","schema","write"]}` |
| 实例名拼错 | `UNKNOWN_INSTANCE` | 指向最近实例 + 全量清单 | `{"given":"ape","instance":"app","instances":["app","beta",…]}` |

约定：

- 二者是**兼容新增**：不递增 `envelope_version`，无修正时字段整体省略（旧解析器逐字节兼容）。
- agent 仍应以 `error.code` 做分支主键；`hint` / `expected` 只用来决定"下一次调用怎么改"。
- **不承诺** `expected` 之外的字段，也不承诺 hint 文案稳定（文案会改，`expected` 的键稳定）。
- **命名建议只走两条纯结构规则**（ADR-096）：编辑距离最近、唯一前缀。宿主**不维护同义词/别名表**——
  命令树就是能力名（`db.query` → `loom db query`、`http.get` → `loom http get`）；
  因此 `db exec`、`http request --method` 这类"同义词幻觉"只会得到 `expected.commands` 全清单，不会被猜成某个具体命令。
- **hint 只在根因可定位时出现**（ADR-109）：判定动作为"按命令树重走参数"，
  flag 与它的值（含 `-i pg` 这类短 flag 形态）成对跳过，**已识别的 flag 值不参与动词判定**。
  配置解析失败、或给不出可执行修正时，`hint` / `expected` 整体省略——不拿空心列表充数。
- **message 与 hint 同源**（ADR-109）：根因是"动词名不存在"时，`error.message` 也写成
  `unknown command "qery" for "loom db"（可用: …）`，不再保留 cobra 先撞上的
  `unknown flag: --max-rows`。只读 `message` 的调用方拿到的因果必须与 `hint` 一致；
  根因不是动词时 message 保持原文（I4）。
- **静态分组与动态分组同一语义**（ADR-110）：`plugin` / `config` / `audit` 的分组命令遇到
  不认识的子命令，同样发 `BAD_ARGUMENT/2` 信封 + `hint` + `expected.commands`；**不得**
  只往 stderr 打用法然后 exit 0（stdout 为空 = agent 会读成"成功且无操作"）。无参数调用分组
  才打印用法（stderr，exit 0）。
- **位置参数一律显式拒绝**（ADR-110）：除 `Use` 里声明了位置参数的命令（`echo <message>`、
  `schema [capability]`、`plugin adopt [ref]`、`plugin show <ref>`、`plugin uninstall <ref>`），
  任何多给的位置参数都是 `BAD_ARGUMENT/2`，message 为
  `unexpected argument "x" for "loom status"：本命令只接受 flag，不接受位置参数`——
  不静默忽略（那会 `ok:true` 而输入被丢掉），也不说成 `unknown command`。
- **`schema <cap>` 的"查不到"分两种**（ADR-110）：能力名不在命令树里 → `BAD_ARGUMENT/2` +
  `expected.commands` 候选；名字存在、但没有任何实例声明它（含插件缺失导致节点缺失）→
  `SERVICE_NOT_AVAILABLE/4`。前者改调用，后者装插件/配实例。
- **配置未知键 fail-closed**（ADR-110）：顶层只认 `version` / `instances`，实例只认
  `id` / `plugin` / `config` / `credentials` / `root`；拼错的键在解析期报 `CONFIG_INVALID/2`
  并点名键与实例。`config` 的内容属于驱动自述，宿主不校验。
- **`TIMEOUT/6` 带生效超时值**（ADR-111 R-5）：message 保持底层原文（如 `context canceled`），
  另给 `hint` 与 `expected.timeout`（如 `"30s"`），说明"这是宿主 `--timeout` 窗口到期，
  不是目标系统报错"。只读 message 的调用方也不会把超时误判成目标系统故障——
  窗口长度从 `expected.timeout` 取，不从 `metrics.duration_ms` 反推。
- **`status` 两个形态，别混着读**（ADR-142）：裸 `status` 是**静态自省**（config + 插件生命周期，
  一个进程都不起）；`status --check` 才对每个实例**真的 `Connect` 一次**，在该实例条目上加
  `check:{ok,ms[,code,message]}`，并在 `result.check_summary` 给 `{checked,unhealthy}`。
  连不上**不让命令失败**（`ok:true`、`exit_code:0`），只在 `warnings` 里点名——所以判定要读
  `check_summary.unhealthy` 与条目上的 `check.ok`，不是读 `ok`。插件 `state:"ready"` 与 `check.ok:true`
  是两件事：前者说"这个插件能用"，后者说"这个实例现在连得上"。`--instance` 拼错给
  `UNKNOWN_INSTANCE/2`（带 `expected.instances`），不是"检查了 0 个"。
- **配置不可解析的一致性**（ADR-111 R-4）：读配置的命令（能力命令、`status`、`schema`、
  `config show`）一律 `CONFIG_INVALID/2`；不读配置的 `plugin list` / `version` / `audit` 正常
  输出，但 `plugin list` 会在 `warnings` 里写明 `config not parseable: …`——同一台 home 上
  不同命令不得出现"一个有错误、一个说没问题、一个连警告都没有"。
- **审计锁有上限，跳过要告知**（ADR-112）：跨进程追加锁最多等 3s；等不到就**跳过本条
  审计记录**（不写 → 不产生链分支，`audit verify` 仍 valid），并在信封 `warnings` 写
  `audit: cross-process audit lock not acquired within wait window`，同时 `doctor` 的
  `audit.healthy` 为 false。审计是可观测记录，不是授权层：任何情况下它都不能把调用
  变成串行队列，也不能让 agent 在"看起来成功"里看不到记录缺失。
- **`--timeout` 只覆盖目标系统调用**（ADR-112）：审计落盘（含 3s/条的锁等待）发生在
  操作窗口之外；`TIMEOUT/6` 的 `duration_ms` 仍可能比 `expected.timeout` 多最多 2s——
  那是插件进程回收（go-plugin 固定 Quit grace），hint 会说明，metric 不伪造。

### 3.2.2 error.partial（失败前已经发生的事实，ADR-105）

失败信封还可以带 **`error.partial`**：写操作在**中途**失败时，用来回答"到底改了几条"。
没有它，agent 只能按 `ok:false` 重放，而第一条可能已经落库。

| 字段 | 类型 | 语义 |
| --- | --- | --- |
| `error.partial.applied` | number | 失败前已经生效的量，**单位统一为行**（`unit:"rows"`，ADR-108） |
| `error.partial.unit` | string | 恒为 `"rows"`：`db:file` 用 `total_changes()` 差值，`db:postgres` 用已完成语句的 `CommandComplete` 行数之和 |
| `error.partial.statements` | number | 可选：已完成（非事务控制）语句条数，辅助判断"执行到第几条"（仅 `db:postgres` 给） |
| `error.partial.rolled_back` | boolean | 失败前改掉的那些**是否已不在库里**：`true` = 这批改动没留下（未提交事务回滚，或 PG 隐式事务整批回滚）；`false` = 已完成语句已经落库。SQLite 用 `ROLLBACK` 探测，**PG 以服务端是否回过 `COMMIT` 为准**（`TxStatus()` 会把"隐式事务已回滚"误读成"已提交"，ADR-107） |

约定：

- **只在确实产生副作用时出现**；单语句失败、或驱动拿不到已应用计数（mysql / oracle）时**整体省略**——
  "取不到"不等于"0 条"，不造数。MySQL 侧的原因是驱动本身：`go-sql-driver/mysql` 的
  `Conn.Exec` 在 multiStatements 中途失败时 `return nil, err`，逐条 `affectedRows` 只
  留在未导出的 `mc.result` 里（重跑一遍去数会二次写入，反射读私有字段则依赖实现细节）。
  要精确读数请**拆成独立 `db.write` 调用**，每条自己给自己报 `ok`/`affected`。
- 它**不是事务**：loom 不替调用方切分语句、不替调用方包事务（AGENTS §2.4 / ADR-029）。
  要原子性请在同一 `db.write` 里显式写 `BEGIN … COMMIT`。
- 兼容新增：不递增 `envelope_version`；agent 读到 `partial` 就知道"这次失败已经留下痕迹"，不要盲目重放整批。
  **`rolled_back: true` 时不要重放"补写"**——那些行已经被数据库回滚掉了，重放要按整批来。

### 3.2.2.1 `db.write` 的 `affected`：单位由驱动语义决定，Redis 另有 `commands`

- SQL 驱动：`affected` = **行数**（多语句用驱动自己的累计计数，不用末条语句的 `RowsAffected()`）。
- `db:redis`：`affected` = 各命令**整数回复**之和（`DEL k1 k2 k3` → 3；`SET` 回 `OK` → 不计，0），
  另有 `commands` = 实际执行的命令条数（ADR-106）。核对"删了几个键"看 `affected`，
  核对"发了几条命令"看 `commands`。
- 拿 `affected` 做业务核对时，先看 `plugin`（`db-file` / `db-postgres` / `db-redis`…）再决定它是行还是键。

### 3.2.3 配置里的 `${VAR}`（ADR-105）

`config.yaml` 的 `config:`（递归）、`credentials:`、`root:` 支持 `${NAME}` 展开，指向环境变量。
**未定义 / 未闭合 / 空名一律 `CONFIG_INVALID`(2)，message 点名变量**——绝不把 `${NAME}` 当字面量交给驱动
（那会让 SQLite 在工作目录静默造出一个名为 `${NAME}` 的空库，且探活返回 `ok:true`）。
只认 `${NAME}`：`$1`、`$$`、裸 `$` 不展开；不支持 `${NAME:-默认值}` 之类 shell 语法（配置是数据不是脚本）。

此外 03 §1 的"失败绝不静默"由**信封本身**承担：宿主不再往 stderr 复述错误
（旧版 `loom: unknown flag: --max_rows` 那 31 B 已去掉），因此"stderr 恒 0 字节"在成功与
参数错误路径上都成立（插件自身噪声仍按 `plugins` 侧过滤）。

## 4. 自省（schema）契约

### 4.1 命令

```bash
loom schema                       # 列出全部可用 services 与 instances（command=schema）
loom schema <capability>          # 该能力的 JSON Schema（draft-07）；等价写法 --capability
loom schema --capability <cap>    # 与位置参数同义（ADR-104）；两者同时给 → BAD_ARGUMENT
loom schema plugin <plugin>       # 该插件的 manifest（capabilities/configSchema）
loom schema --filter upload       # 索引视图里只保留名字/说明含该子串的能力（ADR-140）
```

- **索引过滤（ADR-140）**：`loom schema --filter <子串> [--limit N]`。只用于**无参数**的索引视图——
  匹配"能力名 **或** `description`"包含该子串（不区分大小写），输出仍是 `services` 映射，
  外加 `filter`、`matched_total`（**全量**匹配数）、`capabilities_total`、`truncated`。
  截断只按 `--limit`（默认 40，`0`=全列），且 `truncated` 与 `matched_total` 必须一起读——
  只给 5 条不说总数会让读者以为只命中 5 个。无匹配 → `ok:true` + `matched_total:0` + 一条 warning
  （不是错误：查不存在的关键词是正常动作）。`--filter` 与能力名（含 `--capability`）同给 → `BAD_ARGUMENT/2`：
  两者同给说明调用方在猜，猜出来的空视图比报错更难查。它**不是**按 tag 分组（docs/13 §2 已否决），
  宿主也不理解业务分类——只做字符串匹配。
- `loom schema <service>` 输出该能力的合成 schema：draft-07 入参 `properties` + `required`、`output`（对应信封 `result`，插件自述）、`instances` 列表、`audit_class`（`read`/`write`，审计分类）、`boundaries`（声明式边界参数）、`plugin`（能力来源插件）、`plugins`（同名能力被多个插件声明时的逐插件精确声明，见 ADR-060）。**不含任何授权字段**——`readonly`/`writable`/`policy` 已随 ADR-027 下线：账号权限只有目标系统知道，loom 不猜；`audit_class` 只回答"这次调用会不会进 write 审计"。

### 4.2 输出结构（均为信封）

`loom schema`（无参）返回**能力 → 合成 schema** 的映射：

```json
{ "envelope_version": 1, "ok": true, "command": "schema", "instance": "", "plugin": "", "result": {
  "services": {
    "db.query": {
      "$schema": "http://json-schema.org/draft-07/schema#",
      "title": "db.query",
      "type": "object",
      "capability": "db.query",
      "plugin": "db:file",
      "audit_class": "read",
      "properties": {
        "sql": { "type": "string", "description": "SQL 语句" }
      },
      "required": ["sql"],
      "output": { "type": "object", "properties": {
        "columns":   { "type": "array" },
        "rows":      { "type": "array" },
        "row_count": { "type": "integer" }
      }},
      "boundaries": [ { "param": "path", "source": "root" } ],
      "instances": [ { "id": "prod-pg", "plugin": "db:postgres" } ]
    }
  }
}, "exit_code": 0 }
```

`loom schema db.query` 返回**同一个 schema 对象**（`command` 为 `schema.db.query`）；`loom schema plugin db:postgres` 返回该插件 manifest 视图（`kind`/`driver`/`version`/`sdk_version`/`capabilities`/`config_schemas`/`output_schemas`/`write_capabilities`/`boundaries`），与 `plugin show` 同源。

- `properties`/`required` = **入参**契约，来自插件 manifest 的 `config_schemas`（ADR-016/ADR-043/045：支持 `array`/`object`/`enum`/`default`）。旧插件不声明 → 省略 `properties`。
- `output` = **出参**契约，来自 manifest 的 `output_schemas`（ADR-041）：插件自述，宿主在运行期对账（ADR-044），不一致进 `warnings`。
- `audit_class` / `boundaries` / `plugin`（ADR-046）：审计分类、边界参数、能力来源。`boundaries` 里 `param` 是必须落在 instance `root` 内的路径参数。**`plugin` 恒出现**：宿主兜底生成的能力（插件未装，ADR-020 L2）标成 `<kind>:builtin` 并附 `builtin: true`——缺字段会被 agent 误读成"这能力不需要插件"（ADR-089）。
- `plugins`（ADR-060）：**仅当同一能力被多个插件声明**时出现，为逐插件精确声明的数组（`plugin` / `audit_class` / `properties` / `required` / `output` / `boundaries`），按插件引用字典序排列。此时顶层 `plugin` / `required` / `output` 描述的是**确定性 primary**（字典序最小的插件引用）。调用方应按目标实例所属插件取对应项；把兄弟插件的 `required` 套到本插件上会得到假告警。单插件能力不产生该键（输出形状与 v0.2.0 一致）。兄弟插件独有的入参在**显式**传给不声明它的实例时 → `BAD_ARGUMENT`（不静默忽略），未显式给出则不下发。
- `instances` = 配置中声明了该能力的实例（`id` + `plugin` 引用）；内建兜底能力（如 `file.*`）在无对应实例时为 `[]`——命令存在、插件/实例缺失，调用会得到 `PLUGIN_UNAVAILABLE`。
- **没有** `readonly` / `writable` / `policy`：授权归目标系统（ADR-027）。Agent 想知道"能不能写"，答案是"能不能由目标系统决定"——直接调用，用 `error.code`/`error.message` 判读结果。

### 4.4 实例级能力声明（ADR-125）

能力的**声明来源有两处**，对 agent 是同一件事，不许出现"schema 里有、命令树里没有"：

| 来源 | 谁写 | 用于 |
|---|---|---|
| 插件 manifest `capabilities` | 插件作者 | 手写能力（`http.get` / `db.query` …） |
| `config.yaml` 的 `instance.capabilities` / `capabilities_file` | 用户或生成器（一份 OpenAPI 展开成 N 个 operation） | spec 派生的能力（`http.list_pets` …） |

- **命令面**：声明了就有命令。插件未安装也长在树上——调用时是 `PLUGIN_UNAVAILABLE`（"去装插件"），
  不是 `unknown command`（"这个能力不存在"），后者与声明自相矛盾。
- **能力名 vs 命令名**：能力名是声明键，全小写 snake（`http.list_pets`）；命令名由同一条替换规则
  `_ → -` 得到（`loom http list-pets`）。`schema` 里出现的是能力名，`--help` 里出现的是命令名。
- **调用期二分**（§2.6 的三层归因不变）：manifest 声明 **或** 实例声明 → 放行到插件；插件没实现 →
  `SERVICE_NOT_AVAILABLE`。声明不说"一定能做"，只说"这个实例自称能做"。
- **入参**：`required` 由宿主在起插件之前判（`BAD_ARGUMENT`，0ms）；读 operation 的入参声明里没有
  `body` → 宿主连 `--body` 这个 flag 都不生成（报 `unknown flag`，比"运行时再拒"更早）。
- **一致性**：spec 是事实源、声明是生成物。`instance.config.spec_sha256` 由插件在 `Connect` 期核对，
  不符即 `CONNECT_FAILED`，message 给出重新生成命令。这是唯一的"要先修配置再跑"的失败形态。
- **生成器**：`loom-plugin-http-raw spec --file <spec>`（JSON，含 `spec_sha256` 与建议的
  `instance_config`）；`--yaml` 只输出 `capabilities:` 段，stdout 是可直接落盘的数据，用法提示走 stderr。
  退出码：0 成功、2 参数/解析错误（与 `BAD_ARGUMENT` 对齐）。
- **声明不得与别处重复表达同一件事**（ADR-126，解析期硬错，`CONFIG_INVALID`）：① 同一插件 manifest
  已声明的能力名（如 `http.get`）不能再由实例声明一次——合并后 `--path` 会被划给"兄弟插件"，内建能力
  当场失效；② 两个能力名归一成同一条命令（`http.list_pets` 与 `http.list-pets`）——命令名只有一个，
  总有一条会消失。此时命令树照建（元命令仍可用），**能力命令一律不执行**（`PreRun` 守卫），
  错误信息点名实例、能力与处置动作。

### 4.3 自省必须真实

`loom schema` 必须由**宿主读 manifest + 配置实例实时合成**，不得硬编码能力清单；任何插件新增能力 → `loom schema` 立即反映（无需改宿主）。

## 5. 调用约定

- 一次性调用：`loom <kind> <capability> --instance <name> [flags]`；**无 `--json` 标志**——stdout 永远是 JSON 信封（N1），人类可读摘要只经 `LOOM_HUMAN=1` 写 stderr。
- 无交互：所有输入必须经参数/配置/环境提供；不存在确认提示（是否该写由调用方与目标系统决定）；没有 TTY 时行为一致。
- 超时：默认 30s，可用 `--timeout` 覆盖（上限 300s）；超时信封 `error.code=TIMEOUT`、`exit_code=6`、归属 `host`（不是插件）。`mq.consume` 的能力语义时限用 `--wait`（单次调用内业务等待窗，可 < 宿主超时；ADR-009），不占 `--timeout`。**非法值（`abc`）、非正值、超上限（`999s`）一律 `BAD_ARGUMENT`**，不回落默认值、不静默截断（ADR-074）。
- **保留 flag**：`--instance`/`--timeout`/`--wait`/`--output`/`--help`/`-h` 为宿主保留，插件 `configSchema` 不得声明同名（ADR-009/04 §3.6）。
- `--output`：本版本仅 `json`（默认）；人类阅读用 `LOOM_HUMAN=1` 把人类摘要写 stderr，stdout 仍信封。**非 `json` 取值（如 `yaml`）是 `BAD_ARGUMENT`**，不会"忽略并给 json"（ADR-074）。

### 5.1 非信封输出：`--help` 与用法文本
**`--help` / `-h` / 用法错误的提示文本一律写 stderr，stdout 保持 0 字节**（`root.SetOut(os.Stderr)`）。这是本契约里唯一的"人读文本"，它存在是为了人，不是为了让 agent 解析：

- agent 的自省入口是 `loom schema`（§4，机读 JSON Schema），**不是 `--help`**。help 的措辞、排版、参数顺序都不承诺稳定，任何自动化不得解析它。
- 用法错误的信封走正常失败路径（`BAD_ARGUMENT`，exit 2）；help 是显式请求，因此 exit 0 且不出信封——**这两者不要混**：agent 想"看用法"应先 `schema`，想"确认我参数写错"看失败信封的 `error.code`。
- **命令树是动态的**（ADR-041）：`loom <kind> <capability>` 由 config 实例 + 插件 manifest 生成，所以 `--help` 列出的命令只反映**当前环境已生成的**命令，不是能力全集（能力全集看 `loom schema`）。本机家目录里有没有 config/插件，会改变 `--help` 的清单，这是设计，不是漂移。
- **help 只对存在的命令成立**：没有对应实例/插件时 `loom db query --help` 不是 help，而是失败信封——分两种：config 里**没有** db 实例 → `BAD_ARGUMENT`（`unknown command "db"`，exit 2）；**有** db 实例但驱动插件不可用 → `PLUGIN_UNAVAILABLE`（exit 4，ADR-089）。判断"某能力在此环境可不可用"用 `loom schema`，不是 `--help`。
- **"命令不存在""插件缺件""config 坏了"三种必须分开报**：都表现为空命令树下的 `unknown command`，但 `error.code` 不同（`BAD_ARGUMENT` / `PLUGIN_UNAVAILABLE` / `CONFIG_INVALID`）——agent 按 code 决定"改调用 / 装插件 / 修配置"（09 §8.37）。
- 实测口径（回归测试 `TestHelpGoesToStderr` / `TestHelpOnMissingCommandIsBadArgument`，均跑在隔离 `--home` 下、不依赖跑测机器的家目录）：`loom --help`、`-h`、`plugin --help`（静态命令）、`plugin check --help`（嵌套静态命令）、`file open --help`（动态命令，最小 config 下由内建兜底生成）→ stdout `0` 字节 / stderr 非空 / exit 0；无 `db` 实例时 `db query --help` → 失败信封 / exit 2。

### 5.2 顺序与确定性

- **结果行序由目标系统决定，宿主不改写**（`db.query` 的行序由 SQL/服务端决定，`file.list` 由目录实现决定）。要稳定顺序请在目标系统侧施加（`ORDER BY`），而不是指望 loom 排一遍——排序会掩盖服务端真实行为，并让"两次调用结果不同"变得不可解释。
- **宿主自己合成的结构必须稳定排序**：`schema` 的属性名、`status` 的插件/实例列表、`plugin install`/`adopt` 的差集、审计键等都按字典序或既定主轴输出，便于 diff 与缓存。
- **`metrics.duration_ms` 是非确定值**：每次调用都在变，它不是契约的一部分，agent 不得据此做断言（要性能基线就自己采样）。
- **空数组恒为 `[]`、可选字段缺省即零值**（§2.3）：这是"确定形状"，不是"确定取值"。

### 5.3 重试与幂等（现状声明，不是承诺）

- 本版本**不提供幂等键、不提供 `--dry-run`、宿主也不自动重试**（§1.1 零号原则：不替调用方做决定）。
- 可安全重试的只有**读能力**（`audit_class=read`，见 `loom schema` 的 `audit_class`）；写能力的重试语义由目标系统决定（主键冲突、`IF NOT EXISTS`、事务边界），loom 既不拦也不替你加保护。
- 因此"这次写到底成没成"要靠 `result.affected` 与目标系统状态判定，而不是靠重试次数——`affected` 是驱动给出的真实计数（AGENTS §6.1 的「读数」边界，不是造数）。
- **不加 `destructive` / `idempotent` 之类的元数据**（决策与理由：09 §7 #11）。能力名承载的是**语句透传**——`db.write` 既可能是 `INSERT` 也可能是 `DROP TABLE`，能力级只能填保守值（≈ 无信息），语句级要填准就必须解析 SQL，那正是 ADR-027 禁止的自研分类器。这类判断留给调用方；loom 只保证 `audit_class` 如实。

### 5.4 并发模型（现状声明）

- **一次 CLI 调用 = 启动一个插件进程**（`internal/runtime.Spawn`），调用结束即回收。没有守护进程、
  没有连接复用、没有请求队列——因此**不存在"队列满"，也没有背压协商**：并发度由调用方决定
  （同时起多少个 CLI 进程），成本按次计（每次冷启动 + 建连，SQLite 单次查询约 0.5–1.3 s，09 §7 #7）。
- **每个请求自带截止时间**：`--timeout` 到点 → `TIMEOUT`(6)；信号打断 → `CANCELLED`(1)。
  一个进程的崩溃不影响另一个进程（I9 崩溃隔离），超时也不会拖住后续调用。
- **agent 侧的责任**：要吞吐就并发起多个进程；要顺序就逐条等。loom 不替你排队、不替你重试
  （§5.3），也不把"并发"包装成一个假的池。
- **资源边界同理，不设自造上限**：没有 CPU/内存配额、没有"插件跑太久就杀掉"的看门狗、
  没有熔断与自动重启。约束来自操作系统与调用方（cgroup / `ulimit` / Windows Job Object /
  起多少进程），宿主只保证一次调用一个进程、到点 `TIMEOUT`、崩溃即 `PLUGIN_CRASHED`。
  与 §1.1 同源：宿主不另造一套比操作系统更弱的资源控制，也不替调用方判断"这次是不是太慢"。

### 5.5 误用即报错（不静默修正调用方输入，ADR-074）

宿主的**唯一**输入改写是声明式边界归一化（`file.*` 的 `path` 按 instance `root` 解析成绝对路径，越界即 `PATH_VIOLATION`）。除此之外，调用方写错的任何东西都**不修正、不丢弃、不回落默认值**，一律 `BAD_ARGUMENT`(2)：

| 形态 | 行为 |
|---|---|
| `loom <kind> <拼错的能力名>` | 失败信封，message 为 `unknown command "x" for "loom <kind>"（可用: …）`——可用列表让 agent 一次就能自我纠正，不必再跑 `schema` |
| `loom <kind>`（无子命令） | 用法写 stderr、stdout 0 字节、exit 0（与 `loom` 一致：这是"看有哪些能力"的合法请求，不是误用） |
| 能力命令后的多余位置参数 | `BAD_ARGUMENT`（入参只从 flag 来；位置参数不会被"猜"成语义） |
| `--output` ≠ `json` | `BAD_ARGUMENT` |
| `--timeout` 非法/非正/超 300s | `BAD_ARGUMENT`（不回落 30s、不截断 300s） |
| 入参越出插件声明的 `minimum`/`maximum`（如 `--max-messages 5000` 声明 `[1,1000]`） | `BAD_ARGUMENT`，message 点明 `超出声明范围 [1,1000]` |
| 入参不在声明的 `enum` 内 | `BAD_ARGUMENT`（ADR-045，同一处判定） |

判定依据**只有插件自述**（`config_schemas` 的 `enum`/`minimum`/`maximum`）：宿主不发明取值范围，也不因为"看着危险"就拒绝（§1.1 零号原则）。声明没写的边界，宿主一句话都不多说。

### 5.6 接入一个新系统（`loom login`，ADR-141）

```bash
printf '%s' "$PGPASS" | loom login prod-pg --plugin db:postgres \
  --set dsn=postgres://app@db.internal:5432/app --secret password
loom db query -i prod-pg --sql 'select 1'        # 之后所有调用复用这次登录
```

- **一条命令做三件事**：写实例声明（`instances.<id>`，保留用户 config 的注释/顺序）、存密钥
  （默认钥匙串 `keyring:<id>-<name>`，或 `--secret-store file` 落 `<home>/secrets/` 0600）、
  做一次连接自检（插件 `Connect`；`--probe <capability>` 再真实调一次）。
- **密钥只从 stdin 读**：永不走 argv（第二个及以后的密钥用 `--secret-file name=<文件>`；
  同名给两次 → `BAD_ARGUMENT/2`，且在写任何东西之前）。`result.credentials[].bytes` 报长度供核对，信封里没有明文。
- **回一条 next**：`result.next` 优先取**本实例能力声明**里的第一条读能力（`write:true` 的不选），
  退化到驱动 manifest 的第一条读能力；必填入参补成 `--flag <占位>`，可以照着直接跑。
- **spec 派生实例**：`--capabilities <声明文件>` 拷进 `<home>/caps/<id>.yaml` 并写
  `capabilities_file: caps/<id>.yaml`（实例**同级键**，不是 `config:` 里的键）；
  `--attach key=<文件>`（如 `spec=/path/api.json`）把文件拷进 `<home>/files/` 并写 `config.<key>`
  为拷贝后的路径。两者都在写盘前校验，冲突（`--set` 与 `--attach` 同键）→ `BAD_ARGUMENT/2`。
- **幂等**：实例已存在 → `BAD_ARGUMENT/2`（提示换名或 `--force`）；`--force` 才覆盖，且不产生第二条。
- **自检失败 ≠ 没登录**：实例与密钥已落地，失败信封的 `error.expected` 带
  `{"written":true,"config_path":…,"instance":…}`——修凭据后直接调用即可，不必重登录。
- **不可写的源**：`env:`（改环境不是本命令的职责）、空值/多行值、符号链接目标。写不进钥匙串
  （无桌面会话）→ `SERVICE_NOT_AVAILABLE/4` + 指向 `--secret-store file`，**不自动降级**。
- **豁免命令**：信封 `instance`/`plugin` 字段留空，真实名字在 `result` 里（03 §2.3）。

## 6. 契约演进规则（稳定性承诺）

**只承诺最新版本。** loom 不做多版本共存、不设弃用期、不产生 `deprecated` 标记或"两套形状并行"的过渡态——项目年轻，存量消费方没有需要被照顾的历史形状，任何过渡期都只会变成第二份真相（AGENTS §1）。变异只有两种：**兼容新增**（旧读法照样成立）与**破坏性变更**（一次切换，旧形状同版本即消失）。

1. **向后兼容新增**：新增可选字段（如 `metrics` 增键）、新增 error.code、新增服务/能力 —— 允许，且必须同步本文件与 08；**不递增 `envelope_version`**。
2. **禁止**：重命名字段、改变已有字段类型、改变退出码含义、让成功信封缺 `result`（可 null）。
3. **破坏性变更**：必须走 ADR + 文档变更（N12）+ 主版本号提升（SemVer），并**递增 `envelope_version`**（ADR-050）。切换是原子的：同一次发布里旧字段删除、新形状到位，**不留 `$comment` 弃用注释、不留兼容分支、不留"读旧写新"**。
4. **Agent 端建议**：只解析你需要的字段；对未知字段保持容忍（`additionalProperties` 允许）；升级时以 `envelope_version` 判断代数，而非探测字段是否存在。

### 6.1 对外可依赖的三个面（给"把 loom 当依赖"的项目）

别人可以依赖 loom 的只有这三层，且每层的稳定承诺不同——别把第三层当成第一层用：

| 面 | 载体 | 稳定承诺 | 怎么用 |
|---|---|---|---|
| ① CLI 信封 | `loom` 二进制 + stdout 一行 JSON | `envelope_version` 只在破坏性变更时递增；`error.code` 只增不改语义；退出码表（§3.1）不动 | 跨语言都走这条：读 stdout + 退出码，**不解析 `message`、不解析 `--help`** |
| ② SDK 模块 | 独立 module `github.com/waylondev/loom/sdk`，tag `sdk/vX.Y.Z`（当前已发布 `sdk/v0.3.0`，本批 SDK 改动待发 `sdk/v0.3.1`） | 只依赖 `sdk/*` 自身，永不 import `internal/*`（`scripts/check-sdk-external.sh` 守着）；`SDKVersion` 握手与 manifest `sdk_version` 对齐 | 写插件：`loom plugin init` → `go mod tidy` → `loom plugin build/install` |
| ③ 宿主进程内嵌入 | `pkg/loomhost`（可选能力，不是契约的一部分） | 无承诺（随主模块走），因为它耦合宿主的内部生命周期 | 只有"一轮里要跑几十个命令"才值得；默认走 ① |

**两个版本号不要合并**：`sdk/vX.Y.Z` 是**模块版本**（管 `go get` 解析，Go 的子模块语义，已发布的号不能回收）；`types.SDKVersion`（现 0.3.0，见 ADR-101）是**握手版本**（管插件二进制与宿主协议自洽）。混用只会二选一地出问题：动握手号会打断所有已装插件，动模块号回退则让 go.mod 指向旧代码。骨架 `go.mod` 写模块版本，manifest 写握手版本。

**发布节奏是硬约束**：SDK tag 与宿主 release 必须**成对**。宿主 `SDK_VERSION` 常量做握手，插件声明不一致直接 `SDK_VERSION_MISMATCH`(4)——这不是灵活性缺失，是"插件二进制与宿主协议必须自洽"的唯一可执行表达。

## 7. 与 05/08 的一致性锚点

- 信封 `exit_code` 常量定义在 [08 §4](08-implementation.md)（Go 常量表）；05/03 引用同一表。
- 路径边界（05 §2）产生 `PATH_VIOLATION`(3)；能力未声明/未实现产生 `SERVICE_NOT_AVAILABLE`(4)。
- 目标系统拒绝或语句失败统一是 `GENERIC`(1)，`message` 为原始报错（N16/ADR-028）——**不是** loom 自造的只读错误码。
- 插件崩溃（04 §5）产生 `PLUGIN_CRASHED`(4)。
- 超时/取消（ADR-010）：宿主命令超时 → `TIMEOUT`(6)；信号打断 → `CANCELLED`(1)。

## 8. 对齐的外部标准（参考，不是承诺）

本契约不是凭空来的，也不是把某个外部标准全盘照搬。下表说明**每条标准的哪一部分被采纳、哪一部分在这里不成立**——按 AGENTS §2.4 的纪律，"我们觉得更好"不是理由，"那里的语义在这里不成立"才是。

| 标准 | 链接 | 采纳 | 不采纳（及原因） |
|---|---|---|---|
| **POSIX Utility Conventions**（`XBD 12.2`） | [pubs.opengroup.org/…/V1_chap12.html](https://pubs.opengroup.org/onlinepubs/9699919799/basedefs/V1_chap12.html) | 退出状态表达成功/失败、`--` 终止选项、`-h` 短选项与长选项并存 | 单字符捆绑选项（`-abc`）与纯操作数（operand）语法——loom 是子命令树（借 kubectl/gh），能力名必须可发现且稳定 |
| **Command Line Interface Guidelines** | [clig.dev](https://clig.dev/) | stdout 放数据、stderr 放日志与提示；退出码映射到失败模式；help 可发现 | ① `--json` 开关：stdout **永远**是信封，不存在"文本模式"（§5）；② `--plain`/`-q` 抑制输出：反向由 `LOOM_HUMAN=1` 打开人读摘要；③ 人类友好的默认输出——默认必须机器可读 |
| **MCP Tools**（server 规范） | [modelcontextprotocol.io/…/server/tools](https://modelcontextprotocol.io/specification/2025-06-18/server/tools) | `inputSchema`/`outputSchema` 自述 + 结构化结果 + 结果按 schema 校验；能力名即工具名 | ① `annotations`（`readOnlyHint`/`destructiveHint` 等）：等同于客户端侧策略判断，ADR-027 已下线，授权归目标系统（AGENTS §1.1）；② MCP 的传输与运行时——loom 只要自己的 JSON 信封 |
| **Anthropic · Writing effective tools for agents** | [anthropic.com/engineering/writing-tools-for-agents](https://www.anthropic.com/engineering/writing-tools-for-agents) | 命名空间化（`kind.capability`）、返回有意义的上下文、`token` 效率（信封紧凑，`loom version` 实测 193 B）、用 eval 而非拍脑袋定工具边界 | "为 LLM 写工具描述/提示词"的部分——loom 的自省走 `schema` 机读，不靠自然语言劝说 |

使用这张表的纪律与 AGENTS §2.4 相同：新增一条对外行为前，先指出它落在哪个标准、为什么那一行在这里成立，再动代码。**外部链接只作为"我们抄的是哪个决策"的溯源，不构成对 loom 的规范约束**；约束只有本文件与 AGENTS。
- **握手超时不许穿"版本不匹配"的外衣**（ADR-113）：`SDK_VERSION_MISMATCH/4` 只用于"插件声明的
  SDK 版本与宿主常量真的不一致"。握手 RPC 因 ctx 到期/取消而失败时，错误原样透传为
  `TIMEOUT/6` / `CANCELLED`，信封带 hint 与 `expected.timeout`；message 仍是
  `rpc call SdkVersion cancelled…`，不加 `sdk version handshake failed` 前缀。
- **审计配对是第二条不变式，逐条算、分方向**（ADR-114/115）：链 `valid:true` 只表示"记录没被改过"。
  一次读调用产生 `invoke` + `invoke_result`，一次写调用产生 `write_invoke` + `write_result`；
  **读写各一条独立未闭合序列**（读结果只回填读 attempt，写结果只回填写 attempt），因此读写
  混跑不会互相错配。输出 `pairing{attempt,result,attempt_only,result_only,balanced}`：
  `attempt_only` = 调用发生了但结局没记上（下游会少算），`result_only` = 有结局没有尝试
  （正常路径不应出现）。**不要**用 `attempt - result` 之类的净差做方向判断——历史欠账会把新账吃掉。
  `audit verify --since <2h|RFC3339>` 只统计窗口内的记录（链校验仍覆盖整份文件），此时额外给
  `records_in_window`（窗口内 attempt+result）；`records` 始终是整份文件的行数。
  `--since` 后不给值（空串）与 `0s`/`-1h`/自然语言同样回 `BAD_ARGUMENT/2`，文案只有一条。
  `doctor` 的 `audit.pairing` 按最近 24h 判 `ok`，`audit.pairing_all` 只是历史总量读数。
- **没有 `audit.jsonl` = 空链 valid**（ADR-115）：`audit verify` 在文件不存在时返回
  `records:0 / valid:true / pairing 全 0`，与 0 字节文件、`audit list`、`doctor` 一致；
  "还没写过审计"不是"链断了"，真断链仍报 `GENERIC/1`。
- **审计记录里的 detail 上限 200 字节，按字符边界截断**（ADR-121）：每条记录的 `detail`
  不超过 200 个 UTF-8 **字节**（信封体积是硬约束），但截断落在字符起点上、且写盘前后
  字节一致——否则链会自证损坏（`audit verify` 对整份文件报 `GENERIC/1 hash mismatch`，
  且不可自愈）。`doctor` 的 audit 项把"链能否校验"一并纳入判定：`chain{valid,records,bad_line}`
  给出读数，`valid:false` 时 `ok:false`。
- **审计是采样，不是账本**（ADR-114）：锁争用极端时审计只保证"尽力而为、且缺口可见"。
  按审计做用量/计费统计会系统性偏低；账本级数字请取目标系统自己的计数（`affected`、
  `total_changes()`、`CommandComplete`）。
  **掉多少主要取决于 home 所在的文件系统，不是宿主逻辑**（ADR-121 补充实测）：同一个
  home、同一批调用，`overlay`（`/tmp` 这类本地盘）上 100 并发 = **200/200 记录、0 跳过**；
  换成网络型挂载（`fs-…` 型 `/home/user`）同一批 = 177/200 记录（attempt 89 / result 88，
  约 11 条整对没落）。早期那批"150 并发约 48%"是在网络盘上测的，不能读成"loom 自己丢账"。
  上两条（`detail` 上限 200 字节、网络盘采样丢行）的**口径裁定与退出条件**见 `09-acceptance.md`
  §8.90：两条都维持现状，且都是**声明行为 / 有界副本**，不是待定项——`error.message` 才是
  I4 的保真对象，审计 `detail` 是有界采样。

- **`--timeout` 是操作时限，不是进程时限**（ADR-113）：审计落盘不占窗口，且单条最多等 3s、
  两条最多 6s，加上 ≤2s 进程回收，**墙钟最多可超 `--timeout` 约 8s**。Agent 侧看门狗的余量要按
  这个上限留；`duration_ms` 如实包含审计等待与回收，不截断。
- **stderr 不属于信封契约**（ADR-113）：stdout 只允许一行信封（I1）；stderr 可能含 go-plugin /
  yamux 的内部噪声（高并发下偶发 `broken pipe`、`stream closed`）。消费方**不要**用 `2>&1`
  合并流判断信封合法性，只看 stdout。





> **同能力多插件时，flag 并集必须在 help 里说清归属（ADR-117）**：一个能力名只有一条命令（`loom db query`），
> 但入参是插件自述的——所以 mongo 实例下也能看到 `--sql`。凡是只有部分兄弟插件声明的键，help 描述末尾会带
> `仅 db:postgres 声明；其他驱动会 BAD_ARGUMENT`；全体声明的键（`--max-rows`）不带这句。运行期仍是
> fail-closed：显式给了兄弟插件的参数即 `BAD_ARGUMENT`，宿主不替你挑驱动、也不静默丢弃。

> **对象数组入参收两种等价写法（ADR-117）**：`items.type=object` 的数组入参（如 mongo 的 `--documents` /
> `--pipeline`）既可以重复 flag，也可以**一次**给一整段 JSON 数组文本：`--documents '[{"a":1},{"a":2}]'`。
> 判定从严：只有一个值、且以 `[` 开头才按数组展开；JSON 残缺或空数组都是 `BAD_ARGUMENT`——不把"给了数组"
> 说成"元素不是对象"，也不把"清空"理解成"不传"。字符串数组不走这条（CSV/重复 flag 才是它的形状），
> 否则会改写"带方括号的路径字面量"。

> **help 里的归属记号 `[仅 xxx]`（ADR-117/118）**：同一能力多插件声明时，只有部分兄弟插件声明的入参，
> 描述末尾带一个短记号 `[仅 mongo]` / `[仅 file/mysql/oracle/postgres]`。记号的唯一含义就是：
> **这几种驱动收，其余驱动给了就 `BAD_ARGUMENT`**（全体声明的键不带记号）。运行期仍 fail-closed，
> 宿主不挑驱动、不静默丢弃；给错驱动的参数会回 `BAD_ARGUMENT` + `hint` + `expected.flags`（本实例
> 真正能用的 flag 表），不必再跑一次 `--help`。

> **对象数组入参的两种写法与两种错误（ADR-117/118）**：`items.type=object` 的数组入参既可以重复 flag，
> 也可以**一次**给整段 JSON 数组文本（`--documents '[{"a":1},{"a":2}]'`，允许前导空白）。两种写法
> **不能混用**——同一次调用里既有数组文本又有别的值，回 `BAD_ARGUMENT`「不要混用数组文本与逐元素写法」
> （两段各自合法，错在混用，由 flag 层说清根因）。残缺的数组文本回「数组文本不是合法 JSON」。
> 空数组 `[]` 展开成零个元素并照常下发，**合不合法由插件按自己的能力语义判**：`documents '[]'` 无可写
> 被拒（宿主按 schema 的 `minItems:1` 判，见下条），`pipeline '[]'` 在 MongoDB 里等于全表而放行。字符串数组不走这条
> （CSV/重复 flag 才是它的形状），否则会改写"带方括号的路径字面量"。


> **参数错永远是 `BAD_ARGUMENT/2`，与后端活不活无关（ADR-119）**：`required` 与数组的
> `minItems` 由**宿主**按插件 `config_schemas` 的声明、在拉起插件**之前**判。所以"少传
> `--documents`""不给 `--pipeline`""`--documents '[]'`"在后端不可达时也是 `BAD_ARGUMENT`
> （约 0ms），**不会**被你设的 `--timeout` 吞成 `TIMEOUT/6`——反过来，看到 `TIMEOUT` 就该调
> `--timeout`，看到 `BAD_ARGUMENT` 就该改参数，两者不再互相冒充。`required` 项给了空串
> （`--sql ''`）同样按"没给"处理。数组入参里出现**空元素**（`--documents ''`、`--pipeline ''`）
> 的文案**跟着该参数自己的声明走（ADR-123）**：声明了 `minItems: 1` 的参数（`documents`）回
> 「不能为空，也不接受空数组（minItems N）；至少给 N 个元素」——不会再劝你去写 `[]`，因为
> 那里的 `[]` 会被同一条 `minItems` 再拒一次；没有 `minItems` 的参数（`pipeline`）才回
> 「要表达空数组请显式写 []」。"空管道 = 全表"这种语义必须靠显式 `[]` 表达，不靠"传了个空串"。
>
> **`expected.flags` 只有一个口径（ADR-119）**：无论"给了兄弟插件的参数"还是"未知 flag"，
> `expected.flags` 都是**本命令的完整 flag 表**——本地 + 继承、带 `--` 前缀、去重、按名排序
> （当前 `db query` 为 16 项，含 `--config`/`--timeout`/`--output`）。agent 按一种格式解析即可，
> 不必为两种来源写分支。
>
> **覆盖缺口（如实标注）**："字符串数组不被当成 JSON 数组文本展开"这条**只有单测覆盖**
> （`TestExpandJSONArrayFlag`），端到端造不出入口：全库没有任何"入参是字符串数组"的 flag
> （`--keys` 只出现在出参 schema 里）。不要把它当成"已验过"。
> **入参的顶层类型只看 schema，`null` 不是"无条件"（ADR-120）**：`config_schemas` 声明
> `type: object` 的入参，宿主在起插件前就核对顶层类型——`--filter '[]'`、`--filter 'null'`、
> `--filter '5'`、`--sort '[]'` 都是 `BAD_ARGUMENT/2`（0–1ms，与后端活不活无关），不再"读到
> 全表"或"排序静默失效"。无条件请**显式写 `{}`**：`null` 与 `{}` 语义相近，但 `null` 更像
> "少写了一个字段"，写 `{}` 的人则是明确表态。db-mongo 的 `docParam` 用同一句文案再判一次
> （插件是独立可调用的边界，`filter: []` 漏进来就等于读全表）。

> **`params` 的个数与内容都在起插件前判（ADR-120）**：四个 SQL 驱动的 `params` schema 带
> `contentMediaType: application/json`，宿主按它做 JSON 语法校验——`--params notjson` **0ms**
> 拒（不再等建连的 233ms），message 用 Go 解码器原文。个数不匹配（`missing argument with
> index N` / `unused argument` / `insufficient arguments` / `expected N arguments, got M`）由
> `sdk/types.BindCountViolation` 一处判定，四个驱动统一回 `BAD_ARGUMENT/2`（message 是驱动
> 原文），不再落 `GENERIC/1`（"参数写错了"不再被报成"后端出错"）。
> **缺口**：SQLite 的**多给**仍静默（`select ? as a` + `--params '[1,2]'` 返回 1）。判它需要
> SQLite 自己的 bind 参数个数，而 `database/sql` 不暴露、modernc `driver.Stmt.NumInput()` 恒为
> `-1`；自己数 `?` 会误拒合法语句（`'?'` 字面量、注释），故不做。

> **JSON 文本入参的顶层形状由插件声明（`x-loom-json-top`，ADR-122）**：`params` 在 schema 里是
> `type: string`（承载一段 JSON 文本），光看 `type` 判不出"这段文本该是数组还是对象"；插件用
> `"x-loom-json-top": "array" | "object"` 自述，宿主在**起插件之前**只做一件事——比对顶层类型。
> `--params '{}'`、`'5'`、`'"x"'`、`'null'` 一律 `BAD_ARGUMENT/2`（0ms，与后端活不活无关），
> message 形如 `--params 必须是 JSON 数组（插件声明 x-loom-json-top=array）：收到的顶层是对象`，
> 并带 `hint`、`expected.flags`、`expected.instance_flags`、`given`。声明缺席的入参不做形状校验
> （宿主不猜）。

> **显式空值不等于"没给"（ADR-122）**：`--filter ''`、`--filter ' '`、`--sort ''`、
> `--projection ''` 都是 `BAD_ARGUMENT/2`（0–2ms），文案 `--<flag>: 不能为空；无条件请显式
> 写 {}`。mongo `--documents ''`/`'   '` 同属"显式空值"，但它是数组且声明了 `minItems: 1`，
> 文案按那条声明走（ADR-123，见上）。"省略 = 不限"不变；变的是"调用方显式写了一个空的"——
> 此前读路径上空串等价于无条件（**返回全表**），写路径上却被拒，同一种写法两副处置。`--params ''`
> 例外：它排在被绑定的 SQL 之后按位置对应，空串与省略都是"不绑定"，没有放大风险，故不拒。

> **`expected.flags` 与 `expected.instance_flags` 两个字段（ADR-120）**：
> - `expected.flags`：本命令的**完整** command 面（本地 + 继承、带 `--`、排序、去重）——
>   回答"这个 flag 到底存不存在"（未知 flag 与兄弟拒绝都靠它说清）；
> - `expected.instance_flags`：**本实例真正收**的入参（来自 `config_schemas`，带 `--`）——
>   回答"照什么重试"。
> `hint` 一律指向 `instance_flags`：照 `flags` 重试会撞上兄弟 flag 拒绝、再拿到同一张表，形成
> 循环。两个字段格式一致（都带 `--`），一种解析法吃两张表。`instance_flags` 只在"能定位到
> 具体能力"的错误里出现（与 `flags` 同现），兄弟 flag 拒绝与 `paramViolation` 都在这一档。
> pflag 取值错误只给 `flags`——那时候还没解析出能力，本实例表无从谈起。

> **flag 取值解析失败也是同一个信封（ADR-120）**：`--max-rows abc`（非数字）与
> `--timeout`（缺取值）的 message 仍是 pflag 英文原文，但补上 `hint`（"按该 flag 声明的类型
> 改值"）与 `expected.flags`，与 `--max-rows -1`（越界）同一副可修手段。
> **这两条错误的 `instance` 仍是空串**（ADR-122 更正上一轮的措辞）：flag 解析发生在
> "知道这个调用属于哪个实例"之前，此时还没有实例可填；`expected.instance_flags` 同理不出现，
> 只有 `expected.flags`（完整命令面）。这不是缺陷，是阶段顺序——要看实例归属，就先把参数
> 修对再跑一次。
