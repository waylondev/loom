# loom v0.2.1 真实后端验证与收尾审计（2026-12-04）

> **更正（2026-12-04，v0.2.2 之后）**：本报告把"Kafka SASL/TLS、Redis ACL/TLS"写成了缺口，
> 措辞不准确。实际是**实现早就在**（`mq-kafka.buildDialer` 支持 `tls/tls_ca/sasl_mechanism
> plain|scram-sha-256|scram-sha-512`；`db-redis` 支持 `rediss://` 与 URL 内 `user:pass`），
> 缺的是**真实 broker 作证**。Kafka 的 TLS(CA)、TLS(skip-verify)、SASL/PLAIN、SCRAM-SHA-256
> 已于当日用本机 SASL_SSL broker 全部实测通过，记录见 `docs/09-acceptance.md`
> 「Kafka 安全层真实验证」；Redis 仍待 Redis 6+ 实例，原因与计划同节末尾。

> 承接 `audit-v0.2.0.md`（能力清单与公网矩阵）。本轮只做三件事：**用真实服务端补齐
> 四个"仅自省未实测"的驱动**、**复检源码↔源码一致性**、**把复检发现的一个真缺陷修掉**。
> 版本：`0.2.1`；宿主二进制 7,276,544 B（<10MB）；11 插件 / 37 能力不变。

## 1. 结论（先说结果）

| 项 | 结果 |
|---|---|
| 之前未验证的 4 个驱动 | **全部补齐真实后端实测**：`db:postgres`、`db:mysql`、`db:redis`、`mq:kafka`（Kafka 用 4.4 KRaft 单节点） |
| 公网真实系统矩阵 | 19/19 通过（httpbingo / api.github.com / test.rebex.net / broker.hivemq.com） |
| HTTP 认证流（本轮补） | basic 200 / basic 错 401（`ok:true`，状态码是数据）、bearer 回显 200 |
| 能力自省 | 37/37 能力的 `loom schema` 自洽（`audit_class` / `plugin` / `properties` / `output` 齐备） |
| 源码↔源码一致性复检 | 发现 **1 个真缺陷**（同能力多插件时，schema/校验归属错到兄弟插件），已修 + ADR-060 + 3 条单测 |
| 仍做不到 | `db:oracle`（无本地二进制、无公网可写实例）；CI 里 docker 起后端（本机无 docker）→ **保持现状**，不伪造替代后端 |
| 门禁 | `gofmt` / `go vet` / 根包 9 个包 / 11 个插件 module / `plugin check --strict` 11/11 / schema 37/37 / 公网 19/19 |

## 2. 四个驱动：真实后端实测（本机临时起服务端，非模拟）

服务端都是**官方二进制**，端口与数据目录一次性的，跑完即停：

| 驱动 | 服务端 | 端口 | 证据 |
|---|---|---|---|
| `db:postgres` | PostgreSQL **17.2**（zonky embedded 包里的官方 `initdb`/`pg_ctl`/`postgres`） | 55432 | `db.query SELECT version()` → `PostgreSQL 17.2 on x86_64-windows` |
| `db:mysql` | MySQL Community **8.0.28**（官方 winx64 zip） | 53306 | `SELECT VERSION()` → `8.0.28` |
| `db:redis` | Redis（Windows 移植版，见"口径声明"） | 56379 | `PING` → `PONG`；loom `SET/GET/Pipeline/Scan` 全通过 |
| `mq:kafka` | Kafka **4.4.0** KRaft 单节点（Java 21） | 59092（controller 59093） | `mq.publish` → `partition:0 offset:0`；`consume` 取回同一消息 |

### 2.1 逐项断言（同一套剧本打在四个驱动上）

| 检查 | Postgres | MySQL | Redis | Kafka |
|---|---|---|---|---|
| 读（`db.query` / `mq.consume`） | ✅ `SELECT 1, version()` | ✅ `SELECT VERSION()` | ✅ `GET k` → `v1` | ✅ `consume` → `next_offset:1` |
| 写（`db.write` / `mq.publish`） | ✅ `CREATE TABLE` `affected:0` | ✅ 同 | ✅ `SET k v1` `affected:1` | ✅ `publish` `offset:0` |
| **多语句 `affected` 聚合**（AGENTS §6.1 的"读数不是造数"） | ✅ 两条 INSERT → **2** | ✅ 两条 INSERT → **2** | —（`db.pipeline` 走 4 条命令，`results` 4 项） | — |
| 回读一致 | ✅ `count=2` | ✅ `count=2` | ✅ `GET a` | ✅ 消息体 base64 解码为 `hello-kafka` |
| 自省（`db.schema` / `mq.partitions` / `mq.offsets` / `db.scan`） | ✅ 列出 `t(id,v)` 与列类型 | ✅ 38 张系统表 + `t` | ✅ `scan pattern=*` 命中 `k` | ✅ `partitions count=3`、`offsets first:0 last:1` |
| 错误原样保真（I4） | ✅ `错误: 关系 "no_such_table" 不存在 (SQLSTATE 42P01)` exit 1 | ✅ `Error 1146 (42S02): Table 'mysql.no_such_tbl' doesn't exist` exit 1 | ✅ ``ERR unknown command `NOSUCHCOMMAND`…`` exit 1 | —（未见协议级错误） |
| 超时（`--timeout 1s`） | ✅ `pg_sleep(3)` → `TIMEOUT` exit 6 | ✅ `SLEEP(3)` → `TIMEOUT` exit 6 | — | — |

**口径声明（不夸大）**：

- **Redis 是 Windows 移植版（tporadowski，5.0 线）**，不是官方 Linux 服务端。它能证明"RESP 客户端 +
  命令透传 + 结果映射 + 错误保真"这条链路对**真实 Redis 服务端**成立；不能证明"Redis 7 的
  新命令全部覆盖"（那取决于 `go-redis` 与命令本身的方言，不属于 loom 的职责）。
- **Kafka 是单节点 KRaft（replication_factor=1）**，证明的是生产/消费/位点/分区这四条能力路径，
  不覆盖多副本与 SASL/TLS（ADR-034 把安全层明确归插件构造，需目标集群才可验）。
- **MySQL/PG 都是"刚初始化的空库"**：`db.schema` 在 MySQL 侧返回 38 张系统表属预期，
  不是"扫了整个库"的错觉——`db.schema` 的语义就是"当前库里的表"。

## 3. 复检发现并修掉的真缺陷：同能力多插件 → schema 归属错位（ADR-060）

**症状（真实调用暴露，不是审出来的）**：向本机 Kafka 发布一条消息，

```json
{"ok":true,"result":{"offset":0,"partition":0},
 "warnings":["result 缺少 required 键 \"retain\""]}
```

一条**完全正确**的发布被记了假 warning。根因不在 Kafka 插件，在宿主：`catalog.specs[kind][capName]`
只留**一份**声明，取"配置书写顺序里第一个出现的插件"。`mq:mqtt` 的 `publish` 出参声明多一个
`retain`（Kafka 没有 retained 概念），于是 Kafka 的真实结果被 mqtt 的 schema 判成缺键。

同一个根因还有两个后果（都要修，否则只是把假告警藏起来）：

1. **能力天花板**：`--retain` 是 mqtt 独有入参，若 Kafka 在 config 里排前面，这个 flag 直接
   从 CLI 消失——真实能力因为另一个插件的书写位置而不可达（§1.1）。
2. **自省不确定**：`loom schema mq.publish` 的 `plugin` 字段随 config 顺序变，违反 03 §5.2。

**修法（三件事，见 ADR-060）**：

- 命令面 flag = 各插件声明的**并集**（只补缺不覆盖）——任一插件的入参都能出现在 CLI，且不随顺序漂移；
- 运行期校验（边界 / `enum` / 出参对账 / 写审计分类）用**本次实例所属插件**的声明；
  兄弟插件独有的参数被**显式**给出 → `BAD_ARGUMENT`（不静默忽略），未给出 → 不下发；
- 自省顶层描述**确定性 primary**（`kind:driver` 字典序最小），并在 `plugins` 数组给逐插件精确声明。

**修复后实测**（同一台 Kafka）：

| 断言 | 结果 |
|---|---|
| `mq publish --instance kafka` | `ok:true`、`warnings:[]`（假告警消失） |
| `mq publish --instance kafka --retain` | `BAD_ARGUMENT` exit 2「--retain 未由插件 mq-kafka 声明」 |
| `mq publish --instance mqtt --retain` | `ok:true retain:true`（能力未因 Kafka 的存在而消失；公网 HiveMQ 实测通过） |
| `schema mq.publish` | `plugin:"mq:kafka"`，`plugins` 两项：kafka 无 `retain`、mqtt 有 `retain`，顺序按引用字典序 |
| 单测 | `internal/cli/capability_variants_test.go` 三条（并集+primary 确定性、`forInstance` 取本插件出参、变体互不污染） |

> 修复过程中自己踩了一次"聚合对象就是 sibling"的坑（首个声明者被 primary 覆盖，两个变体都写成
> primary）——已由第三条单测钉住。这类"看起来通过、其实写着别人的声明"的问题，只有断言
> **差异**才抓得住。

## 4. 源码↔源码一致性复检（不是源码↔文档）

检查的是"同一事实在一处声明、另一处实现"的四类交叉点，全部逐条比对：

| 交叉点 | 判据 | 结果 |
|---|---|---|
| manifest `capabilities` ↔ `Invoke` 实现 ↔ `loom schema` | 37 个能力逐个调用自省，`properties`/`output` 是否存在、`audit_class` 是否正确 | ✅ 37/37 |
| `plugin.yaml` ↔ 二进制 manifest（ADR-048） | `plugin check --strict` 8 项 × 11 插件 | ✅ 11/11（`failed=0 warned=0`） |
| `boundaries` 声明 ↔ 真实入参名 | `plugin check` 的 `boundary-param`；`file:rename` 用 `from`/`to` | ✅（上一轮修的就是它） |
| 动态命令树 ↔ 自省视图 | 两者必须同源（`buildCatalog` 一处） | ✅ 同一函数，本轮新增的 `siblings` 也是共用 |
| 信封字段集 ↔ 文档 §2.3 | 10 键恒定、数组恒 `[]`、`exit_code` 与进程码恒等 | ✅（本轮四个驱动的失败路径同样验过 exit 1/6） |
| 版本单一事实源 | `sdkVersion` 来自 `types.SDKVersion`；宿主版本只在 `internal/cli/misc.go` | ✅ |
| **同名能力跨插件声明** | 见 §3 | ❌ → 已修（ADR-060） |

**仍未清的历史债务（如实记录）**：宿主 `internal/cli` 里错误码仍以字符串字面量出现（69 处，
共享类型面只覆盖插件侧）。零行为变更的重构，需单独立 ADR，本轮**不动**。

## 5. 做不到 / 保持现状（不伪造）

| 项 | 为什么不做 | 现状 |
|---|---|---|
| `db:oracle` 真实后端 | Oracle 无免费可再分发的 Windows 二进制、也没有可写的公网实例；用"内存替身"冒充真实客户端违反 AGENTS §4.4 | 保持"仅自省（`db.query/write/schema`）+ 单测"，报告里明确标注未实测 |
| CI 用 docker 起 PG/MySQL/Redis/Kafka | 本机无 docker / WSL2（安装需管理员 + 重启，属系统级改动，未获授权） | 继续用"本机临时官方二进制 + `dist/` 脚本"这条可复跑路径；CI 侧留作后续（需 runner 支持 services） |
| Kafka SASL/TLS、Redis 集群、PG 逻辑复制 | 需要目标集群与凭据，不是"起个本机服务"能满足 | 保持现状 |
| NTLM/Digest/表单登录、OAuth2 refresh | ADR-059 已写明不做的理由与重估条件 | 不变 |

## 6. 协议候选清单（只列，不动手）

与 `audit-v0.2.0.md` §8 一致，按"宿主/SDK 改动量"排序，作为阶段性 MVP 之后的路线图：

| 优先级 | 方向 | 为什么是它 | 改动面 |
|---|---|---|---|
| P0 | `file:s3`（复用 `file.*` 八个能力） | 对象存储是企业里最常见的"文件系统"，能力面已经现成，只缺驱动 | 仅新插件（`boundaries` 用 `key` 前缀即可） |
| P0 | 认证补 `oauth2 client_credentials` + `401 刷新一次` | 企业 API（Jira/Confluence/Nexus）现实中大量走 OAuth2；refresh 已在 ADR-059 明确不做，这里只补无状态那半 | 仅 `plugins/http` |
| P1 | `mq:rabbitmq` / `mq:nats` | `mq.consume/publish` 契约已定，offset 是不透明游标 | 仅新插件 |
| P1 | `nosql:mongo`（新 kind） | 元驱动下新增 kind 零宿主改动，是"扩展性"的最好证明 | 仅新插件 |
| P2 | `db:clickhouse` / `db:oceanbase` | 同一 `db.*` 能力面，只需要新的 `database/sql` 驱动 | 仅新插件 |
| P2 | OpenAPI → codegen（作者侧，非运行期） | ADR-059 已定"spec 是声明的来源，不是传输"；触发条件是"需要每个 operation 一个命令" | 工具链，不影响宿主 |

## 7. 复跑方式（`dist/` 已 gitignore，脚本可重跑）

```powershell
# 服务端（一次性）
dist\pkgs\pg\bin\pg_ctl.exe   -D dist\pgdata   -o "-p 55432" -l dist\pg.log start
dist\pkgs\mysql\mysql-8.0.28-winx64\bin\mysqld.exe --datadir=dist\mysqldata --port=53306
dist\pkgs\redis\redis-server.exe --port 56379
# Kafka：dist\start-kafka.sh（KRaft，端口 59092）
# 断言
pwsh -File dist\audit-real.ps1     # 公网 19 项
pwsh -File dist\audit-schema.ps1   # 37 能力自省
```

> 实例定义都在 `dist\audit-home\config.yaml`（`pg`/`mysql`/`redis`/`kafka` 四个本机实例 +
> 公网实例），插件已 `plugin install` 登记。