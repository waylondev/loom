# Loom v0.2.0 收尾审计报告（2026-12-04）

> **后续（v0.2.1）**：本报告 §7.4 列的"只能靠私网实例验证"中，PostgreSQL / MySQL / Redis / Kafka
> 已用官方二进制在本机实跑补齐；同时复检发现并修掉 1 个真缺陷（同能力多插件声明归属，ADR-060）。
> 见 `audit-v0.2.1.md`。Oracle 仍无真实后端可验，保持现状。

**一句话结论**：源码与实现自洽、门禁全绿、公网真实系统 19/19 场景跑通；本轮补掉 1 个真缺陷（file:sftp 边界声明失效）+ 3 处声明面漂移（缺 plugin.yaml、sdkVersion 硬编码、apiVersion 风格），还剩 1 类已知债务（宿主错误码字面量）与 5 类"只能靠私网实例验证"的协议。按你的口径：测不了的保持现状，报告里如实标注。

## 1. 方法与口径

三条互相独立的检查，缺一条都不算验过：

1. **源码 ↔ 源码**：不看文档怎么写的，只看代码与代码/二进制 manifest 是否互相兑现（能力声明 ↔ 分派 ↔ 写分类 ↔ 边界 ↔ schema）。
2. **真实二进制 + 真实配置**：`dist\audit-home` 里 11 个插件全部现场重编译，`status`/`doctor`/`schema`/`plugin check` 全部对真实二进制跑，不用单测桩。
3. **公网真实系统**：httpbingo.org、api.github.com、test.rebex.net（公开 SFTP）、broker.hivemq.com。

口径：能在公网找到可用实例就实测；只有账号/私网才能验的（PostgreSQL、MySQL、Redis、Kafka、Oracle、Nexus、Jira、Jenkins）保持现状，标注"未验证"，不假装跑过。

## 2. 门禁结果（本轮全部实跑）

| 项 | 命令 | 结果 |
| --- | --- | --- |
| 格式化 | `gofmt -l`（committed tree，LF） | clean |
| 静态检查 | `go vet ./...` | 0 |
| 宿主测试 | `go test ./... -count=1` | 9 个包 ok（`internal/cli` 81s） |
| 插件测试 | 11 个 module 各自 `GOWORK=off go test ./...` | 11/11 ok（`echo` 无测试文件） |
| 契约自检 | `plugin check --dir <X> --strict` | 11/11，8 项全 pass |
| 安装对账 | `plugin install --dir <X>` | 11/11 通过并写 `index.json` |
| schema 自省 | 37 个能力逐个 `loom schema` | 37/37：`properties` + `output` 齐、`required ⊆ properties` |
| 二进制体积 | `dist\loom.exe` | 7,203,328 B（< 10MB 门禁） |
| 运行时自检 | `loom doctor` / `loom status` | 13 实例全 ok；`registry.consistent=true` |

## 3. 源码 ↔ 源码：一致的地方与不一致的地方

### 3.1 一致（逐条给证据，不给结论）

1. **依赖方向干净**：宿主 `internal/*`、`cmd/loom` 不 import `plugins/`、`go-plugin`、gRPC、protobuf；插件之间零互相 import。"薄宿主"是代码事实，不是口号。
2. **能力三面自洽**：11 个插件逐个比对 `Capabilities` 声明 ↔ `Invoke` 的 case/if 分派 ↔ `WriteCapabilities`，`write ⊆ caps` 全成立，能力名全是 `<kind>.<name>`。
3. **信封键集恒定**：`version` / `status` / `schema` / `config.show` / `plugin.list` / `audit.list` 六条命令顶层 10 个键完全一致。
4. **边界声明可兑现**：`file:sftp` 9 条边界，每条的 `param` 都在对应能力的入参 `properties` 里（本轮修完之后）。
5. **错误码共享面**：13 个插件侧码集中在 `sdk/types`；宿主 `error.code → exit_code` 映射集中在 `envelope.CodeForExit`。
6. **无死代码式白名单**：`plugintool_templates.go` 里 `case "db"/"mq"/"file"` 是模板默认能力，自定义 kind 走 `kind.kind` 兜底，注释已写明。

### 3.2 不一致（4 类，本轮修 3 类）

| # | 现象 | 证据 | 处理 |
| --- | --- | --- | --- |
| 1 | `file:sftp` 声明了一条"全局 `path` 边界"（capability 留空 = 全部能力），但 `file.rename` 只有 `from`/`to`，没有 `path` | `plugin check --strict` 直接 fail：`boundary-param: file.rename 的入参里没有 path` | 改为逐能力声明（7 条带 `path` 的能力各一条 + rename 的 `from`/`to`），与 `plugin init` 生成的模板 `boundaryDecls` 写法一致；运行时行为不变 |
| 2 | 10 个一等公民插件缺 `plugin.yaml`（只有 `plugins/http` 有） | `plugin install --dir plugins/echo` → `BAD_ARGUMENT 读 plugin.yaml 失败`；`plugin check` 无对账对象，CI 只覆盖临时 smoke 插件 | 按二进制 manifest 生成 10 份（值全部取自源码常量与 `plugin show`），11/11 strict pass；反证：把 `version` 改成 0.9.9 → `MANIFEST_MISMATCH` exit 4 |
| 3 | `sdkVersion = "0.2.0"` 在 9 个 `main.go` 硬编码，只有 `plugins/http/transport.go` 用 `types.SDKVersion` | 事实源在 `sdk/types/protocol.go`，插件侧却各写一遍 | 9 处全部改为 `types.SDKVersion`，11 个 module 重编重测 |
| 4 | `apiVersion` 风格不一：模板生成 `v1`，`plugins/http/plugin.yaml` 写 `loom/v1` | `plugintool_init.go:85`、`plugintool_templates.go:518` | 统一为 `loom/v1`（init 与 example 模板同步） |

**未修、记为债务（1 类）**：宿主 `internal/cli` 里错误码仍是字面量，共 69 处（`GENERIC` 17、`BAD_ARGUMENT` 27、`PLUGIN_UNAVAILABLE` 8、`CONFIG_INVALID` 4、其余 13），而共享类型面 `sdk/types` 只覆盖插件侧码。这违反 AGENTS §6.2"错误码只在共享类型面定义"。修它是零行为变更的重构（要新增 host 侧 codes 层 + 改 5 个文件），不适合夹在收尾提交里，建议单独立 ADR 再做。

### 3.3 两处"像 bug 其实是设计"

- `cache:memory` 的 `get` 恒 `found:false`：每次调用是独立插件进程，进程内 KV 不跨调用（ADR-013 明确它只是扩展性实证件，不是可用缓存客户端）。
- `mq:mqtt` 的 `publish` 返回 `partition:0 / offset:0`：MQTT 没有 offset 语义，占位值，`output` schema 里 `retain` 字段已写明。

## 4. 能力清单（11 个插件 / 37 个能力）

| 插件（版本） | 能力 | 写能力 | 边界 | 真实验证 |
| --- | --- | --- | --- | --- |
| `cache:memory` 0.1.0 | `cache.get` `cache.set` `cache.del` | set, del | — | ✅（进程内语义，按设计） |
| `db:file` 0.1.0 | `db.query` `db.write` `db.schema` | write | — | ✅ SQLite：SELECT/DDL/INSERT/回读/schema |
| `db:mysql` 0.1.0 | 同上 | write | — | ❌ 无私网实例 |
| `db:oracle` 0.1.0 | 同上 | write | — | ❌ |
| `db:postgres` 0.1.0 | 同上 | write | — | ❌ |
| `db:redis` 0.3.0 | `db.query` `db.write` `db.schema` `db.scan` `db.pipeline` | write, pipeline | — | ❌ |
| `echo:echo` 0.1.0 | `echo.echo` | — | — | ✅（M1 链路） |
| `file:sftp` 0.2.1 | `file.list` `file.open` `file.write` `file.delete` `file.stat` `file.rename` `file.mkdir` `file.chmod` | 5 个 | `path` ×7 + `from`/`to` | ✅ test.rebex.net：list/stat/open/越界/错密码 |
| `http:raw` 0.1.0 | `http.get` `http.send` | send | — | ✅ 10 项公网语义（见 §7.2） |
| `mq:kafka` 0.2.1 | `mq.consume` `mq.publish` `mq.partitions` `mq.offsets` | publish | — | ❌ 无 broker |
| `mq:mqtt` 0.2.0 | `mq.consume` `mq.publish` | publish | — | ✅ hivemq：publish→consume 回报文（base64） |

## 5. Loom 现在能做什么（Agent 视角）

1. **只读查数据**：任意 SQL 原样下发，结果按 `columns` + `rows`（数组的数组）+ `row_count` 返回，agent 不用猜字段。
2. **写库**：`db.write` 单列一条能力（与查询分开），写调用全部落审计（`write_invoke` / `write_result`）。
3. **文件进出**：SFTP 上 list/stat/open/write/delete/rename/mkdir/chmod，`root` 之外一律 `PATH_VIOLATION`(exit 3) 并落 `boundary_deny`。
4. **调任何 HTTP/REST 系统**：`http.get` 只读、`http.send` 任意方法；认证支持 `none|basic|bearer|header|query` 与 `jenkins-crumb` 前置；企业网三件套（私有 CA、mTLS、固定代理）在配置层。
5. **发布/消费消息**：MQTT 与 Kafka 同一套 `mq.*` 能力，Kafka 额外有 `partitions`/`offsets`。
6. **审计与合规**：6 类事件 + 哈希链 `loom audit verify`，`detail` 统一脱敏，凭据只记键名。
7. **插件工程闭环**：`plugin init → build → check（报告/严格）→ install（SHA-256 登记）→ uninstall`，加上 `status` 的 orphan 视图。
8. **自省给 agent**：`loom schema <capability>` 直接给入参/出参 draft-07 schema，agent 不用读文档猜参数。
9. **多实例隔离**：同一个 kind 可挂多套系统（`gh` = api.github.com、`bin` = httpbingo 都是 `http:raw`），实例名是唯一寻址单位。

顶层命令 13 个（`audit` `completion` `config` `db` `doctor` `echo` `file` `help` `init` `plugin` `schema` `status` `version`）。**协议命令由实例驱动**：没配置实例时 `loom http` 直接报 `unknown command "http"`——这是设计（命令树来自 manifest + 实例），不是缺命令。

## 6. 扩展性论证（含实测代价）

- **新增能力**：只改插件（manifest + Invoke 分支 + 两份 schema）。宿主零改动，命令树、`schema`、写审计分类全部自动出现——http 落地时已实测。
- **新增驱动**：新二进制 + 一份 `plugin.yaml`，宿主零改动。本轮 11 个插件走同一条 `install/check` 路径，11/11 clean，说明这条路对第三方插件同样成立。
- **新增 kind**：模板给默认能力（db/mq/file），自定义能力用 `kind.kind` 兜底，不存在白名单。
- **唯一会动到宿主的地方**：企业网代理需要把 `HTTP(S)_PROXY` / `NO_PROXY` 加进插件进程的 `MinimalEnv` 白名单（宿主决定插件能看见哪些环境变量）。这是契约层（环境/凭据），不是协议层。
- **刻意不做的**：`http.request` 万能命令、把 OpenAPI 当 driver、4xx/5xx 转 error、自动重试、跟随重定向、域名/方法白名单、为每个产品建 kind。理由在 ADR-059 / 006 等，属于设计边界，不是没做完。

## 7. 真实性验证明细

### 7.1 基础矩阵 19/19（本轮复跑 `dist\audit-real.ps1`，全部 PASS）

| 场景 | 真实目标 | 结果 |
| --- | --- | --- |
| SQLite SELECT / DDL / INSERT / 回读 / schema | 本地 `audit.db` | `row_count=1`、`affected=1`、`v=hello`、`tables=1` |
| cache set / get / del | `cache:memory` | set ok；get `found=false`（设计）；del 后仍 miss |
| echo 位置参数 | `echo:echo` | `message = "echo: hi-audit"` |
| HTTP GET ×2 | api.github.com `/octocat`、httpbingo `/json` | status 200、size 845 / 421 |
| SFTP list / stat / open / 二层目录 | test.rebex.net | 2 项 / 379 B / base64 解码 379 B 头为 `Welcome to test.rebex` / 16 项 |
| SFTP 错密码 | test.rebex.net | `CONNECT_FAILED`（`ssh: handshake failed` 原文） |
| MQTT publish retained → consume | broker.hivemq.com | `retain=true`；回读 1 条，base64 解码 = `payload-audit` |
| MQTT 死 broker | 192.0.2.99 | `CONNECT_FAILED` exit 5 |

### 7.2 HTTP 语义 10 项（httpbingo + api.github.com）

| 用例 | 期望 | 实测 |
| --- | --- | --- |
| `GET /status/404` | 数据不是错误 | `ok:true`、`status:404`、exit 0 |
| `GET /redirect/1` | 不跟随 | `status:302`、`location:/get` |
| `GET /gzip` | 自动解压 | `json.gzipped=true`、`size=570` |
| `GET /bytes/100 --max-bytes 10` | 截断不报错 | `size=10`、`truncated=true` |
| `GET /delay/4 --timeout 1s` | 超时 | `TIMEOUT` exit 6 |
| `GET --path https://example.com/` | 逃逸拒绝 | `BAD_ARGUMENT` exit 2 |
| `POST /post --body` | 原样发送 | `status:200`、回显 `json.a=1` |
| `GET --headers` 透传 | 透传 | `status:200`（`/bearer` 不校验内容） |
| `GET --query` 数组 | 多值展开 | `args.q = a,b` |
| `GET` GitHub `/octocat` | 真实第三方 API | 200、845 B |

### 7.3 失败路径分类（exit_code 全部对齐）

`BAD_ARGUMENT`/`UNKNOWN_INSTANCE`/`CONFIG_INVALID` → 2；`PATH_VIOLATION` → 3；`PLUGIN_UNAVAILABLE`/`MANIFEST_MISMATCH`/`SDK_VERSION_MISMATCH` → 4；`CONNECT_FAILED` → 5；`TIMEOUT` → 6。4xx/5xx 永远不是错误码。

### 7.4 未验证（保持现状，如实标注）

- PostgreSQL / MySQL / Oracle / Redis / Kafka：公网无可用实例（Neon 需账号，本机 5 个端口全关，云主机上服务未运行且 Go 版本不匹配），只验到"schema 自省 + 连接失败路径"。
- Nexus / Jira / Jenkins 真实例（认证差异的最后一公里）。
- OAuth2 `exchange` 流程、`keyring:` 凭据源（Windows Credential Manager / Keychain / libsecret）。

## 8. 本轮修的"断言漂移"（我的审计脚本，不是代码缺陷）

首次跑出 4 FAIL + 37 problems，逐条核对后确认**全是脚本断言写错了字段**，代码行为符合 schema：

| 用例 | 旧断言 | 真实契约 |
| --- | --- | --- |
| `cache get` | `value == "v1"` | `found:false`（不跨调用，ADR-013） |
| `echo positional` | `message == "hi-audit"` | `message == "echo: hi-audit"`（带前缀） |
| `file.open` | `size == 379` | 只有 `data`(base64) + `offset` + `trunc` |
| `mq.consume` | `value == "payload-audit"` | `value` 是 base64（publish 收明文） |
| `schema` | `result.config` | 入参 schema 平铺在顶层 `properties`/`required` |

改完断言复跑：19/19、37/37。这件事反过来证明结论：**schema 才是唯一该被信任的形状来源**，人写的断言会漂。

## 9. 下一步建议（只列，不动手）

### 9.1 能力补强（不新增协议）

1. **统一 `mq.consume` 与 `mq.publish` 的编码**：publish 收明文、consume 出 base64，同一 kind 两种编码，agent 容易出错。建议统一成 `value` + `encoding` 两键（与 http 的 `body`/`encoding` 一致）。
2. **HTTP 认证补 OAuth2**：目前五维认证里没有 token exchange（Jira Cloud / Nexus / Azure DevOps 都要）。
3. **`db.pipeline` 部分失败语义**：现在一条失败即整批失败，企业批量场景更需要"逐条结果"。
4. **`keyring:` 凭据源实测**：三平台各验一次，否则企业环境只能退回 `env:`/`file:`。

### 9.2 协议候选（按"接入成本 × 需求密度"排序，MVP 阶段只列）

**P0（企业内网刚需，且能复用现有语义骨架）**

1. **S3 / 对象存储（S3 兼容 API、MinIO、OSS）**——与 `file.*` 天然同构，新增 `file:s3` 驱动最省力。
2. **SSH exec（远程命令）**——与 sftp 共用连接配置，运维第一需求。
3. **LDAP / AD 查询**——认证域主的目录服务。
4. **SMTP 发信**——通知闭环（配合 audit 出报告）。

**P1（数据面扩展）**

5. **WebDAV**——`file.kind` 第二个驱动，能力面完全复用。
6. **MongoDB**——`db.kind` 的文档语义驱动。
7. **Elasticsearch / OpenSearch**——HTTP 之上但语义强（`search`/`index`），适合独立 kind 或 http 之上薄封装。
8. **AMQP / RabbitMQ**——`mq.kind` 第三个驱动，与 kafka 并列。
9. **NATS**——轻量 mq，适合事件型。

**P2（平台化，成本高，MVP 不建议现在做）**

10. **Kubernetes API**——先只读（get/list/watch），写操作风险高。
11. **Prometheus 查询**——指标读取，本质是 HTTP + PromQL。
12. **gRPC 通用调用**——要 proto 反射或 codegen，宿主/构建期复杂度陡增。
13. **OpenAPI → codegen**——作者侧工具（生成 `plugin.yaml`/能力签名），不是 runtime driver，ADR-059 已定调。

排序理由：P0 全部能靠现有 kind 的语义骨架（file/mq/db）+ 一个新驱动落地，主要工作量在"认证差异"；P2 引入的是宿主或构建期复杂度，与"薄宿主 + Library-First"冲突，放到 v0.3 之后再评估。

## 10. 收尾状态

- 代码：§3.2 的 4 处已修；10 份 `plugin.yaml` 已入库；11/11 `check --strict`、11/11 `install --dir`、19/19 公网场景、37/37 schema 全绿。
- 运行期行为零变更（只有声明面/常量/样式修正），**未发版**；是否打 `v0.2.1` 建议随下一次功能改动一起发，避免为纯收尾单独发版。
- 审计脚本可重跑（`dist/` 已 gitignore）：`dist\audit-real.ps1`（19 项真实系统）、`dist\audit-schema.ps1`（37 能力 schema）。