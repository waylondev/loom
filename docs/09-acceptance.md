# 09. 验收报告（真实回归，无 mock）

> **2026-12-10 三轮复跑结论（本次）**：db 四后端 + sqlite 36/36、file/echo/cache 14/14、Kafka 12/12、HTTP 14 PASS/1 N/A、
> business 15 PASS（新增 S4 字节预算）、MQTT 8~10 PASS（公网 broker 抖动已落成重试→SKIP，不再假红）、sftp 33 SKIP（缺 sshd 夹具）。
> 三轮均无 FAIL；唯一非绿项是"条件没到"的 SKIP（sftp 夹具 / 公网 broker 偶发）。
>
> **两条口径（2026-12-11 定，不要再当缺口重提）**：
> 1. **跨平台**：db 客户端本身跨平台，db 驱动以 **Linux 真机**为权威证据（36/36 ×3），不在 Windows 重复验一遍；
>    Windows 端只证明"宿主执行路径成立"，由 `e2e windows` 的 `db:file` + `http` 覆盖同一套宿主代码。
> 2. **redis 信封形状**：多 bulk 回复按结构原样映射（标量→一行一列，数组→每元素一行、元素是数组时沿 `value`/`value2`… 展开），
>    所以 `SCAN` 家族是 `rows[0][0]`=游标、`rows[1]`=成员列表。**这是 Redis 协议的形状，不是缺陷，也不改**——
>    要用"每个命令定制形状"的代价，正好是我们要避免的自研。形状已写进 `loom schema` 里 redis `db.query` 的 `sql` 描述。

## 真实 Jenkins（真产品 · 真鉴权 · 真 crumb）闭环（2026-12-11，Windows 本机）

对端是**本机真 Jenkins 2.580.3**（`jenkins.war` + `dist/jenkinshome`，`init.groovy.d/01-security.groovy` 建了
本地用户库 `admin` 并 `setAllowAnonymousRead(false)`、`useCrumbs=true`），不是夹具。实例配置一行：
`auth=basic` + `preflight=jenkins-crumb`（ADR-067 的"令牌与它所属会话必须同行"就靠这一格）。

| # | 场景 | 只用信封能看到的事实 |
|---|---|---|
| S1 | 带 Basic 鉴权的 `GET /api/json` | `status=200`、`jobs=[loom-param, loom-probe]`、`useSecurity=true`、`useCrumbs=true`、`bytes_total=-1`（chunked，自述） |
| S2 | 匿名 `GET /api/json`（匿名读已关） | `status=403` + 登录页 HTML 原文（**不是 401**——Jenkins 走 `meta refresh` 到 `/login`）；状态即数据，不假报 error |
| S3 | 错密码 | `status=401` + HTML 原文，`ok` 仍为 true（认证失败是对端语义，不是 loom 故障） |
| S4 | `POST /job/loom-probe/build`（带 crumb） | `status=201`、`location=http://127.0.0.1:8080/queue/item/5/` —— **真排上队** |
| S5 | 同一账号 `POST` 但**不带 crumb** | `status=403` + `No valid crumb` 原文（对照组，证明 preflight 真起作用，不是"Jenkins 恰好放行"） |
| S6 | 构建后 `GET /job/loom-probe/lastBuild/api/json?tree=number,result,building,url` | `{"number":1,"result":"SUCCESS","building":false}` —— 构建真跑完 |
| S7 | `GET /api/json --max-bytes 300` | `size=300`、`truncated=true`、`warnings=[…只返回前 300 字节…]` |
| S8 | `GET /job/nope/api/json` | `status=404`、85 KB Jenkins 404 HTML 原文（不猜、不摘要） |

**8/8 全部按设计**。审计侧同时核对：这 8 次调用的 `audit.jsonl` 只有 `instance/plugin/command/path/query`，
`admin:admin-pw-123` 一个字节都没落盘（ADR-098 之后的行为）。

> 边界：Jira / Confluence **没有**在这台机器上装真实产品（Atlassian 需 license + 数 GB 安装），
> 2026-12-09 那次报告里的 Jira/Confluence 是 `loom-bench/api_atlassian.py` 起**协议级服务**（请求/响应形状与官方 REST
> v2/v1 一致，含 Basic 认证、分页 `total`、401/404、POST 201）。所以这两家目前的证据性质是"契约级"，不是"真产品"；
> 认证代码路径与 Jenkins 这条同源（`auth` + `preflight`），但要"真产品"结论仍缺一台装得起的实例。

## 业务场景验收（ADR-095 之后，真后端）

验收不看接口清单，看**三个 agent 真会做的动作**能否只靠信封走通（脚本 `scripts/business-scenarios.sh`，云主机四个真后端就地起）。

| 场景 | 动作 | 判定依据（全部来自信封字段） | 结果 |
|---|---|---|---|
| S1 DB 数据整理 | 建表灌数 → `UPDATE …; SELECT count(*) …; SELECT count(*) …` 一条命令改完顺手校验 | `result_set_count=2`、首组 `rows[0][0]=1`（archived）、`result_sets[0].rows[0][0]=3`（high）；`db write` 的 `affected=1` | ✅ 5/5（改前第 2 组被静默丢弃） |
| S2 Redis 排查 | `SCAN 0 MATCH sc:*` 枚举 → `SCARD`/`HLEN` 量级比较 | `rows` 列名直读、`row_limit/truncated` 自述、游标 `0` 起步 | ✅ 3/3 |
| S3 Kafka 日志排查 | publish 3 条 JSON 日志 → 组消费 → base64 解码判 `level` | `messages[].value`（base64）、`partition/offset`、`next_offset` 续读游标 | ✅ 3/3 + 1 NOTE |

合计 **11 PASS / 0 FAIL**。其中 S1 的两条断言正是 ADR-095 的意义：改前 `ok:true` 且 `warnings:[]`，校验数根本不在信封里。

## 插件族全覆盖矩阵（2026-12-10，本机真后端）

上一节只验了三条业务链路；这一节回答另一个问题：**每个插件族自己有没有被真后端验过**，以及哪些结论其实是"CI 上有、本机没有"。

| 插件 | 本机断言 | 结果 | 证据性质 |
|---|---|---|---|
| `db:postgres` | 9 | 36/36（四后端合并计） | 本机真后端 |
| `db:mysql` | 9 | 同上 | 本机真后端（多结果集 `result_set_count` 见 ADR-095） |
| `db:mongo` | 9 | 同上 | 本机真后端 |
| `db:redis` | 9 | 同上 | 本机真后端 |
| `db:file`（SQLite） | 8 | 14/14（`probe_extra.py`，含 echo/cache） | 本机真文件 |
| `mq:kafka` | 12 + 验收 16 | 12/12；15 PASS / 1 SKIP | 本机真 broker |
| `mq:mqtt` | 10 | 10/10 | 公网真 broker |
| `http:raw` | 26（+ 授权码 38） | 26 PASS / 0 FAIL / 1 N/A；授权码 38 PASS | 本机真 HTTP 对端（含 5B 请求体三形态 §8.105、同名多文件段 §8.107）；授权码见 §8.113 |
| `file:sftp` | 33 | 本机 14 PASS / 18 FAIL（`dial 127.0.0.1:2222` 拒绝） | **CI 真 sshd 绿**；本机无 sshd 夹具（非 root、无 docker），能力面在本机没有证据 |
| `echo` | 4 | 通过 | 本机；位置参数与 flag 二选一、给两次即 `BAD_ARGUMENT` |
| `cache:memory` | 2 | 通过 | 本机；**宿主没有 `cache` 命令族**（`expected.commands` 里没有），误用会拿到完整子命令清单 |
| `db:oracle` | — | CI `e2e oracle` 真容器绿（run #181） | CI 真库；本机无 Oracle 实例 |

### 断言口径：环境差异必须落成 SKIP，不能落成红

三个验收脚本在本机跑红过，全部**不是产品缺陷**，是断言写死了夹具形状：

| 断言 | 原写法 | 为什么会假红 | 改法 |
|---|---|---|---|
| Kafka 4.1 分区数 | `"count":1` | 本机 broker `num.partitions=2`（CI 是 1） | 断言 `count ≥ 1` |
| Kafka 4.3 available | "任一分区 `available` 非零" | 消息只落一个分区，另一个分区 `available=0` 是正常的 | 断言所有分区 `available` **之和 > 0** |
| Kafka 4.5 未知 topic | 必报 `[3] Unknown Topic Or Partition` | broker 开着 `auto.create.topics.enable`，元数据请求会顺手把 topic 建出来 | 一次性 topic 名探测两轮（auto-create 是异步的，一轮会先报错后成功），走不到该路径则 `SKIP` 并说明 |

### 与原生 CLI 的相对基线（本机实测，同机同目标）

| 操作 | loom | 原生 | 说明 |
|---|---|---|---|
| 单次调用固定开销（`--version`） | p50 14.9 ms | — | 进程启动 |
| 宿主 + 插件握手（`echo`，不碰网络） | p50 48.8 ms | — | ≈35 ms 花在拉起插件 |
| 本地 SQLite 查询 | p50 56.8 ms | `sqlite3` CLI 本机未安装 | 后端几乎不占时间 |
| 本地 Redis 写 | p50 58.9 ms | `redis-py` 同命令 0.05 ms（连接复用） | 差在进程与连接重建，不在后端 |
| 本地 HTTP GET | p50 48.3 ms | `curl -s` 6.4 ms | 同上 |
| 1000 行查询信封体积 | 46 KB | 等价裸 CSV ≈ 33 KB | 1.41×；默认 `--max-rows 1000` 时 5000 行查询只回 6.2 KB |

结论：**性能上 loom 明确慢 7–8 倍**，这是每次调用拉起一个插件进程的固定成本（与后端无关）；**收益是信封自带 `ok / error.code / row_count / truncated / warnings / metrics.duration_ms`**，以及误用时的 `expected.flags / expected.commands` 全清单。

> **本轮（ADR-099）另做了一组真实公网系统的 HTTP 闭环**（不是夹具，是无认证的公开实例）：
> `ci-builds.apache.org`（真实 Jenkins：`/api/json` 14 KB 截断、106 个 job、`/job/*/api/json`、permalink
> 302 不跟随、`POST /build` 无 crumb → 403 是数据）、`issues.apache.org/jira`（Jira REST：`search` 20 KB、
> 单 issue 4,126 B 截断、匿名 `/myself` → 401 + XML 原文）、`cwiki.apache.org/confluence`（`content`
> 列表/`start&limit` 分页/`expand=body.storage`/404）。三家全部 `status` 即数据、body 原文、截断自述。

### 已知缺陷（agent 友好度口径，按影响排序）

| # | 缺陷 | 状态 |
|---|---|---|
| 1 | **命令面与能力名不一致**：能力是 `db.write` / `http.get`，直觉写法 `loom db exec`、`loom http request` 不存在，实测踩两次 | **部分处理（ADR-096）**：命令名写错只走编辑距离/唯一前缀两条结构规则（`q → query`）；**不建别名表**，`exec → write` 这类同义词仍只落到全清单 |
| 2 | **`result` 内部结构各插件自定义**（外壳统一、载荷异构）：db `rows/column_types`、mq `messages[].value`(base64)、http `body/headers/status/size/bytes_total` | **开放**。统一它要改契约（破坏性），先立 ADR 再动 |
| 3 | **`echo` 空调用不给 `hint`** | **已修（0.5.3）**：补 `hint` + `expected.flag` |
| 4 | **`cache:memory` 装了但 CLI 无入口** | **不改**（它本就是"进程内 KV 示例"、非可用缓存客户端；`plugin.yaml` 的 description 已写明）。`loom cache` → `BAD_ARGUMENT` + 14 个可用子命令，不会误执行 |
| 5 | **版本号双写**（`plugin.yaml` 与 `main.go`） | **已修 + 已有体检**：安装期 `reconcileManifest` 比 version（`MANIFEST_MISMATCH`），`plugin check` 的 `yaml-manifest` 项在装之前就能报出来 |
| 6 | **`file:sftp` 依赖外部 sshd 夹具**，本机跑不出证据 | **已修（脚本层）**：`127.0.0.1:2222` 不可连 → 整段 `SKIP 33` + `exit 3`；`STRICT=1` 下仍 `FAIL` |
| 7 | **审计 `detail` 记载荷入参原值**：`db.query params=["S3cr3t-T0ken-abc123"]` 原样落盘，形态脱敏认不出任意 token | **已修（ADR-098，0.5.3 宿主）**：`params`/`documents`/`update`/`value`/`content` 只记 `<payload N bytes>`；`sql`/`command`/`key`/`path` 等意图字段照常记 |
| 8 | **db 族缺字节上限**：`max_rows=1000` 挡不住 500 KB 单格（信封 500,279 B、`truncated:false`） | **已修（ADR-097，pg/my/file/redis/mongo 各 +1 版本）**：`--max-bytes`（缺省 0=不限），超预算 `truncated=true` + `warnings`；业务场景 S4 断言 |
| 10 | **`db:mysql` 静默改用户 DSN**：没写 `multiStatements` 就自动追加 `multiStatements=true`，替用户拆掉驱动默认的注入防护，信封里不说 | **已修（ADR-099，0.1.7）**：DSN 原样交驱动；`db.query`/`db.write` 的 `sql` 描述写明需 DSN 显式开启，多语句按驱动语义失败、错误原文透传；bench 实例改为在用户 DSN 里自己开（36/36 全绿） |
| 11 | **`db:mongo` 二进制出裸 base64**（与 pg/my/file/oracle 的 `{"$b64":…}` 不一致），agent 分不清字节与文本 | **已修（ADR-099，0.1.4）**：`bson.Binary` / `bson.Raw` 兜底改走 `types.BinaryValue`，五家同形；单测 `TestNormBinaryIsB64Tagged` |
| 12 | **`http` 自述"不自行解压"但实际没做到**：Go 传输层默认偷偷加 `Accept-Encoding: gzip` 并自动解压、抹掉 `Content-Encoding`，agent 看到的字节与请求头对不上服务端 | **已修（ADR-099，0.3.3）**：`Transport.DisableCompression=true`（与 curl 一致）；显式传 `Accept-Encoding` 时 body 按字节原样（`encoding=base64`）、`content-encoding` 保留；截断且总量未知时 warnings 补"总量未知（chunked）" |
| 13 | **`file.open` / `mq.consume` 的 base64 载荷没有 `encoding` 字段**（只在 schema 描述里说） | **已修（ADR-099，file-sftp 0.3.2 / mq-kafka 0.4.6 / mq-mqtt 0.2.4）**：出参补 `encoding:"base64"`（与 http 同名字义）。原先还给写侧加了可选 `encoding` 入参，**已撤销**——写侧只收 UTF-8 原文，不替调用方转码 |
| 14 | **`db:mongo` 丢文档字段顺序**：`bson.D` 解成 `map`，`encoding/json` 按键名重排，agent 拿到的字段顺序与库里不一致 | **已修（ADR-099，db-mongo 0.1.5）**：结果解码走 `bson.D`，信封侧用共享类型 `types.OrderedObject`（按原序 `MarshalJSON`）。真机 `{z,a,m{y,b}}` 原样回读。踩坑记录：第一版用插件私有类型，**gob 上 wire 报 `type not registered for interface: bson.E`**——跨进程的 interface 值必须是两端都注册过的类型，所以载体只能放 `sdk/types` |
| 15 | **`db.schema` 无上限**：全库全表全列，251 张 × 101 列的库信封 1,101,913 B，agent 一次吃光上下文 | **已修（ADR-102，mysql 0.1.8 / postgres 0.1.7 / oracle 0.1.6 / file 0.1.3 / redis 0.6.3）**：`tables` 数组 ≤ 1 MiB，超限按整表截断并恒给 `truncated` + `warnings`；真机 134/251 截断取证、正常库 `truncated:false` |
| 16 | **`mq:mqtt` 只有用户名密码，没有证书材料**：12 个插件里 kafka 有 SASL/mTLS、http 有客户端证书、sftp 有密码/私钥，只有 mqtt 把 TLS 全交给 paho 默认（只认系统根）；自签 broker 报 `x509: ... unknown authority`，要双向 TLS 的 broker 无路可走 | **已修（ADR-103，mq-mqtt 0.2.6）**：实例配置 `tls_ca` / `tls_cert` / `tls_key`；三条 fail-closed（`tcp://` 给证书 → `BAD_ARGUMENT`、只给一半 → `BAD_ARGUMENT`、文件读不到/非 PEM → `BAD_ARGUMENT`）；**不提供 skip-verify**。真机取证（mochi-mqtt v2.7.9 + openssl 自签，明文 `:18830` / 双向 TLS `:18883`）：正向 publish→consume 收到 `qos:1`/`retain:true`，缺 CA → `CONNECT_FAILED`(5) `x509` 原文，缺客户端证书 → `CONNECT_FAILED`(5) `tls: certificate required`，明文实例无回归 |
| 9 | **公网 MQTT broker 抖动会被判成产品失败**：同一脚本两轮全绿、第三轮 2 条 `CONNECT_FAILED` | **已修（脚本层）**：`assert_net` 同一断言重试 3 次，仍 `CONNECT_FAILED` → `SKIP`（写明次数）；其它错误照常 FAIL |


- 日期：2026-11-28（§8.10 修订 2026-11-29）· 平台：Windows amd64（Git Bash）· Go 1.26.11 · `CGO_ENABLED=0`
- 口径：**ADR-027 / ADR-028 / ADR-029**（授权归目标系统 · 错误原文保真 · 规格驱动）
- 复现：
  ```bash
  go vet ./... && go test ./...            # 宿主 + 各插件 module
  bash scripts/acceptance-db.sh sqlite     # 完整客户端验收（项数随能力面增长，最新计数见 §8.10）
  ```

---

## 1. 结论摘要

| 项 | 结果 |
|---|---|
| 宿主空载体积 | **不设阈值**（ADR-085 撤销 N3 体积门禁，I9 只保留进程模型）。当前实测 linux/amd64：`CGO_ENABLED=0 go build -ldflags="-s -w"` → **15,757,474 B ≈ 15.03 MiB**；发布形态（`-trimpath` + 版本注入）→ **15,675,554 B ≈ 14.95 MiB**（2026-12-30，Go 1.26.12，`version=0.7.0`，含 ADR-139 `audit stats` 与 ADR-140 `schema --filter`）。数值随版本变化，重测即照 `scripts/release-package.sh` 的构建参数跑一次 `stat`，不要凭记忆抄旧数。ADR-085 前的基线 7,232,000 B ≈ 6.90 MiB（Windows/amd64，自研 wire 客户端时期），涨约 2 倍即「把协议交还给官方库」的确定成本。**本节是全仓库唯一的体积权威，其余文档一律引用本节，不另记数值** |
| 宿主测试 | `go vet ./...` + `go test ./...` 全绿 ✅ |
| 完整客户端验收脚本 | ✅ **全绿（sqlite 模式，0 FAIL）**——断言项数随能力面增长，本行不记数字，最新计数见 §8.62 的实测行（**54 PASS / 0 FAIL / 0 SKIP / 0 N/A**） |
| M1 骨架 | ✅ stdout 单行信封、`exit_code` 恒等、混沌不破握手 |
| M2 完整客户端 | ✅ DDL / DML / 索引 / 触发器体 / 多语句 / 显式事务 / 维护语句全部可用，无宿主闸门 |
| M3 第一方插件 | ✅ 9 个驱动插件全落地（db-file / db-postgres / db-mysql / db-oracle / db-redis / db-mongo、mq-kafka / mq-mqtt、file-sftp），另有 `cache-memory`（新 kind 实证）、`echo`（测试 kind）与 `http`（HTTP 协议族，ADR-059；0.8.0 起请求体三形态，ADR-138），共 13 个插件 module；**真实服务端已闭环**：PG（Neon，§5）、MySQL + Redis（CI `e2e-backends` 容器，§8.18）、Kafka + MQTT（CI `e2e-mq` 真 broker，§8.28）、SFTP（CI `e2e-file` 真 sshd，run `46401497119` 全绿，§8.31）；**全部后端已闭环**（最后一块 Oracle：`e2e-oracle` 于 2026-11-30 真跑绿，run `46425102003` 十一 job 全绿，§8.33）；**安全层形态亦闭环**：Kafka `SASL_SSL`（TLS + PLAIN + SCRAM）与 MQTT 带凭据由 `e2e-mq-security` 在自建 broker 上真跑（run `46571633341`，§8.38），厂商托管实例未接（需账号，非工程缺口，§7 #8） |
| 协议契约 | ✅ 数组恒为 `[]`、失败信封带定位、错误原文无包装 |
| 出参契约 | ✅ `loom schema` 声明的 `output` 与信封 `result` 逐键一致（真实 sqlite 断言，ADR-031） |
| 里程碑 | M1 ✅ · M2 ✅ · M3 ✅（代码+单测；真实服务端闭环见上一行与 §5）· M4 ✅ · M5 ✅（凭据 provider 链 + 审计 6 事件接线 + 哈希链 verify）· CI ✅（`ci.yml` 全量 job，清单以 07 §3.1 门禁表为准并由 `TestDocsBackendStatus` 对齐，本行不再枚举，避免 job 增减时两处打架；09 §8.32）· 首发 ✅（`v0.1.0` 五档产物 + GitHub Release，§8.24）· 重发 ✅（`v0.1.1`，§8.26）· 第二版 ✅（`v0.1.2` 五档 + publish，含能力面补宽与真后端 e2e，§8.30）· 第三版 ✅（`v0.1.3`，`file` 修复 + 后端覆盖闭环，§8.35）· 第四版 ✅（`v0.1.4`，错误归因 + 安全层与游标真验，§8.40）· 第五版 ✅（`v0.1.5`，单次调用延迟：manifest 两层缓存，§8.41 / §8.42）· 后续版本见 `CHANGELOG.md`（当前 `0.7.0`：声明式能力 + `http`/`grpc` 协议族，ADR-125～137） |
| 扩展性 | 加驱动 / 加能力 / 加 kind **零宿主改动**（ADR-041 元驱动 + ADR-043 声明化，§8.2/§8.6 实证）；剩余天花板只在"表达力"（§8.3），不是宿主限制 |

## 2. 环境与产物

| 项 | 值 |
|---|---|
| 宿主二进制 | 体积见 §1 体积行（本节不重复数值，避免两份事实互相漂移）；构建参数 `CGO_ENABLED=0` + `-ldflags="-s -w"`，发布另加 `-trimpath` 与版本注入 |
| 体积 | 只记录不设门禁（ADR-085）；当前见 §1 体积行 |
| 插件 | 全部 13 个 module：`echo`（测试 kind）、`cache-memory`（首个非 db/mq/file 生态 kind）、`db-file`、`db-postgres`、`db-mysql`、`db-oracle`、`db-redis`、`db-mongo`、`mq-kafka`、`mq-mqtt`、`file-sftp`、`http`、`grpc` |
| golden | `testdata/golden/version.json`、`echo.json`（`metrics.duration_ms` 归一化） |
| 本机可用服务 | SQLite（文件型，零依赖）；**无 PG / Redis / Kafka 服务端** |

## 3. M1 骨架

| # | 验收项 | 结果 |
|---|---|---|
| 1 | `loom version` 输出信封（单二进制、无外置运行时） | ✅ 体积见 §1 体积行（只记录，不设阈值） |
| 2 | `loom schema` 列出能力并合成 draft-07（`$schema`/`properties`/`required`/`output`/`instances`，**无授权字段**） | ✅ |
| 3 | `loom status` 生命周期 discovered→ready | ✅ |
| 4 | 信封字段集恒定、`exit_code` 恒等 | ✅（含 cobra 兜底路径）；`envelope_version` 恒为 1（ADR-050，`TestEnvelopeVersion` + golden） |
| 5 | stdout 混沌（插件写 stdout / slog 直出）不破坏握手 | ✅ 非 JSON stdout → `PLUGIN_CRASHED` |
| 6 | 豁免命令 `instance`/`plugin` 为空串 | ✅ |
| 7 | Taskfile / Makefile / CI 目标可跑 | ✅ |

## 4. M2 完整客户端

同一实例、**没有任何策略文件**——以下全部实测通过（`scripts/acceptance-db.sh` B1–B12）：

| # | 操作 | 实测 |
|---|---|---|
| B1 | `CREATE TABLE notes (…)` | `"ok":true,"affected":0` |
| B2 | `CREATE INDEX … ON notes(body)` | ✅ |
| B3 | `ALTER TABLE notes ADD COLUMN tags TEXT` | ✅ |
| B4 | `INSERT … VALUES ('hello',10)` | `"affected":1` |
| B5 | `INSERT …; INSERT …`（多语句） | ✅ exit 0，**宿主不切分** |
| B6 | 两行都落库（证明未被截断） | `"rows":[[2]]` |
| B7 | `BEGIN; INSERT …; COMMIT`（显式事务） | ✅ |
| B8 | 事务内写入生效 | `"rows":[[1]]` |
| B9 | `CREATE TRIGGER … BEGIN …; … END`（复合语句） | ✅ exit 0 |
| B10 | 触发器真实生效 | `"rows":[[99]]` |
| B11 | `PRAGMA user_version = 7`（维护语句） | ✅ |
| B12 | `DROP TABLE notes` | ✅ |

实测信封原文：

```json
{"envelope_version":1,"ok":true,"command":"db.write","instance":"app","plugin":"db-file","result":{"affected":1},"warnings":[],"error":null,"metrics":{"duration_ms":1316},"exit_code":0}
```

## 5. M3 第一方插件

| 插件 | 驱动 | 单测 | 真实服务 E2E |
|---|---|---|---|
| `db-file` | modernc.org/sqlite（纯 Go） | ✅ 全绿 | ✅ 本地文件库，见 §4 |
| `db-postgres` | pgx v5（**simple protocol**） | ✅ 全绿 | ✅ **真实 Neon PG 17.12**：`acceptance-pg.ps1` 48 PASS / 0 FAIL / 2 WARN（CRUD / DDL / 事务回滚 / 列自省 / 多语句 affected / 错误保真；WARN 为 COPY 输入流与 pooler 会话断言） |
| `db-redis` | redis/go-redis/v9（官方） | ✅ 全绿（miniredis 仅作**测试服务端**） | ✅ CI `e2e-backends`（redis:7 容器）冒烟：连 / 读 / 写 / 错误原文 / 协议契约（§8.18）；完整 `acceptance-db.sh redis` 需 `REDIS_DSN`（§7 #5） |
| `mq-kafka` | segmentio/kafka-go | ✅ 全绿 | ✅ CI `e2e-mq`（真实 `apache/kafka:3.9.0` KRaft）：发布 → 回环消费（base64 逐字对账）→ partitions / offsets → 连不上 exit 5 + 原文含 refused → 协议契约（§8.28，run `46385461793`）；另由 CI `e2e-mq-security` 在**真 `SASL_SSL` 监听**（自签 CA）上验证 PLAIN / 独立 SCRAM 用户 / 缺 `tls_ca` / 错密码 / 机制串用（§8.38，run `46571633341`）；翻页（`kafka-paging`）：6 条按 `next_offset` 分 3 批读完 + 空批游标回显（§8.39，run `46579157688`，并揪出 `--offset` 被静默忽略的缺陷 → 插件 0.2.1） |
| `file-sftp` | pkg/sftp + x/crypto/ssh | ✅ 全绿（**进程内真实 SSH 服务端**：write→list→open→delete、`max_bytes` 截断、root 越界 `PATH_VIOLATION`、host key pinning） | ✅ 进程内真协议单测 + CI `e2e-file`（`atmoz/sftp` 真 sshd）：写 / 分块读 / stat / mkdir / chmod / rename / 双侧 root 边界 / 错误原文 / 协议契约；三次真跑，run `46401497119` 十 job 全绿，并揪出路径语义 bug（`file-sftp` 0.2.1，§8.31） |
| `db-mysql` | go-sql-driver/mysql（官方） | ✅ 全绿 | ✅ CI `e2e-backends`（mysql:8.0 容器）冒烟（§8.18）；`multiStatements` + `AllRowsAffected` 逐句累加已单测 |
| `db-oracle` | sijms/go-ora（纯 Go，免 CGO） | ✅ 全绿 | ✅ **真实服务端闭环**：CI `e2e-oracle` 真跑绿（run `46425102003`，11 job 全绿，§8.33）；首次 `46417733583` 揪出 `NUMBER` 以字符串呈现的断言口径问题（已修）。`user_tables`/`user_tab_columns` 列自省、TNS 错误分类已单测 |
| `mq-mqtt` | eclipse/paho.mqtt.golang（官方） | ✅ 全绿 | ✅ CI `e2e-mq`（真实 Mosquitto 2.x）：retained 发布 → 回读 → 连不上原文 → 协议契约（§8.28，run `46385461793`）；无 offset 语义如实退化为观测游标；另由 CI `e2e-mq-security` 验证 `username/password` 可发布、错密码与匿名被 `allow_anonymous=false` 拒（§8.38，run `46571633341`） |

> **本表「真实服务 E2E」列的判定口径**：只写**有记录可查**的闭环——本机实跑（§8 编号）或 CI 实跑（run id）；
> 代码 + 单测绿≠真实闭环，缺服务的如实标 ⚠️。README 的能力表是本表的指针，由 `TestDocsBackendStatus` 对齐。

插件独立性：13 个 module 均不 require 宿主、不互 require，源码不 import `internal`/`cmd`（CI grep 门禁）。

## 6. 协议契约实测

| # | 断言 | 实测 |
|---|---|---|
| F1 | 进程退出码 == 信封 `exit_code` | ✅（1/1） |
| F2 | 失败信封带 `instance`/`plugin` 定位 | ✅ |
| F3 | cobra 兜底错误信封 `command` 正确 | ✅ `"command":"db.write"` |
| C2 | 空结果集是 `[]` 不是 `null` | ✅ `"rows":[]`（ADR-030） |
| C4 | `db.schema` 返回 `tables`（含列定义） | ✅ `{"tables":[{"name":"users","kind":"table","columns":[{"name":"id","type":"INTEGER"},{"name":"name","type":"TEXT"}]}]}`（ADR-036） |
| C5 | `loom schema <cap>` 的 `output` 与 `result` 逐键一致 | ✅ `TestSchemaDeclaredResultMatchesEnvelope`（真实 sqlite，db.query/write/schema） |
| C6 | 二进制字段声明 `string` + `contentEncoding:base64` | ✅ `TestOutputSchemaBinaryIsBase64`（file.open.data / mq.consume.value） |

**错误原文保真（ADR-028）**——无插件名前缀、无 `<CODE>: ` 前缀：

```json
{"envelope_version":1,"ok":false,"command":"db.query","instance":"app","plugin":"db-file","result":null,"warnings":[],"error":{"code":"GENERIC","message":"SQL logic error: no such table: nope (1)"},"metrics":{"duration_ms":480},"exit_code":1}
```
```json
"message": "constraint failed: UNIQUE constraint failed: notes.id (1555)"
```

## 6.1 M4 生态工具（实测）

| # | 验收项 | 实测 |
|---|---|---|
| 1 | `plugin init --kind db --driver mydb` 生成可运行骨架 | ✅ 生成 plugin.yaml + go.mod + main.go + main_test.go；db/mq/file 三 kind 模板 `go vet` + `go test` 全绿 |
| 2 | `plugin build && plugin install` 后 schema 立即可见 | ✅ 实测 init → build → install → `schema plugin db:mydb` 返回 capabilities + config_schemas |
| 3 | sdk/testing mock host 让插件无 loom 跑单测 | ✅ `sdk/testing.Host` 与 sdk/plugin/serve.go 同构（读/写二分 + 通配实例）；骨架 main_test.go 用它验证 |
| 4 | install 登记 SHA-256，篡改拒绝拉起 | ✅ 实测篡改二进制 → `db.query` 返回 `PLUGIN_UNAVAILABLE`（`sha256 mismatch`，exit 4）；重装恢复 |
| 5 | `plugin uninstall` 移除 | ✅ 移除二进制 + index.json 登记 |

## 6.2 M5 审计接线（实测）

| # | 验收项 | 实测 |
|---|---|---|
| 1 | `write_invoke` / `write_result` 从执行路径写入 | ✅ `db.write` 落 2 条（invoke 记 SQL 摘要，result 记 `ok`），`db.write`/`file.write`/`file.delete`/`mq.publish` 四写命令统一走 `runWrite` 接线 |
| 2 | `credential_load` 从执行路径写入 | ✅ 带 `credentials` 的实例 → 落 `keys=dsn`（**只记键名，明文值不出现**，集成测试断言） |
| 3 | `boundary_deny` 从执行路径写入 | ✅ `file.write --path ../../etc/passwd` 越界 → 落 `boundary_deny`（含目标路径） |
| 4 | detail 脱敏 | ✅ `password=secret123` → `***`；200 字符截断 + secret 形态正则（单测 `TestSanitize`） |
| 5 | 哈希链完整 | ✅ `audit verify` 通过（prev_hash 链）；篡改检出（既有 `TestVerifyDetectsTamper`） |



| # | 缺口 | 影响 | 备注 |
|---|---|---|---|
| 1 | Oracle 真实服务端 E2E | ~~代码 + 单测绿，真实服务端断言缺授权环境~~ → **已闭环（09 §8.33）**：`e2e-oracle` 用真 `gvenzl/oracle-free:23-slim` 容器跑通（run `46425102003`，十一 job 全绿）。首次真跑 `46417733583` 揪出 `NUMBER` 以字符串呈现的断言口径问题，已改为按主键取回写入的列 | 不再需要 OCI 实例或授权镜像；最后一块后端缺口已补齐 |
| 2 | 消息游标续读的真实翻页 | ~~只有 `--offset`/`--group` + `next_offset` 的纯函数单测~~ → **已闭环（§8.39）**：`e2e-mq` 新增 `kafka-paging` 模式，在独立 topic 上发 6 条后按 `next_offset` 真翻页（3 批 × 2 条 + 1 次空批），断言载荷顺序、`next_offset = 本批末条 +1`、6 条各出现一次、空批游标原样回显（run `46579157688`）。**顺带揪出一个真缺陷**：无组单分区直读时 kafka-go 的 `StartOffset` 不生效，`--offset` 被静默忽略、每批都从最早一条重读（插件 0.2.1 已改为显式 `SetOffset`） | 组消费的翻页仍按 broker 组位置走（入参 offset 只是 fallback，语义未变）；Kafka 侧已无待验的游标路径 |
| 3 | 审计接线 | ~~`boundary_deny`/`write_invoke`/`credential_load` 未从执行路径写入~~ → **已实现**（M5）：6 事件（`boundary_deny`/`write_invoke`/`write_result`/`credential_load`/`invoke`/`invoke_result`）从执行路径写入，结果事件带 `duration_ms` + `exit_code`（ADR-054），`detail` 统一脱敏（200 字符 + secret 形态），哈希链可 verify | 已闭环，见 §6.2 / §8.17 |
| 4 | 单次响应上限 | `--max-bytes`（≤16 MiB，单个信封的体积上界）已配 `--offset` 续读 → **不是天花板**（ADR-033）；`--max-messages`（≤1000）已配游标续读 → 同上（§8.3 #2） | 已消除（能力面）；真实翻页 E2E 见 #2 |
| 5 | redis 完整 acceptance（`acceptance-db.sh redis`，非冒烟） | **已闭环（§8.36）**：`e2e-backends` 现在跑真 `redis:7` 上的完整口径 18 项断言（run `46556625973` 十一 job 全绿）。首跑红（`46546800122`）的根因是脚本自己把 `version: 1` / `instances:` 写了两遍 → YAML 重复键 → 命令树退化 → 全部 `unknown command` | 与最小闭环互补：最小闭环盯协议，完整口径盯客户端语义 |
| 6 | 多语句 `affected` | 已修正：`affected` 取真实变更行数（多语句为各句之和，触发器副作用计入与否依库语义） | 实测：2 条 INSERT → 2，3 条 → 3，1 insert + 1 trigger update → 2 |
| 7 | 单次调用延迟 | ~~db-file 单次查询信封内约 0.5–1.3s（每次新进程 + 建连）~~ → **已优化（§8.41）**：manifest 读取加两层缓存（进程内 + `<home>/cache/manifests/<binary>.json`，key = 二进制路径 + size + mtime），同一调用不再重复执行两次 `validate`。同一台机器同一 home 的 A/B：信封 358→245ms（−32%），进程级 723→398ms（−45%） | 剩下的是结构性成本（宿主启动 ~246ms、插件进程一次 ~100ms、16MB 二进制 SHA-256 ~80ms），不是可删的重复功 |

| 8 | Kafka SASL/TLS | ~~仅 PLAINTEXT~~ → **协议形态已闭环（§8.38）**：`e2e-mq-security` 在同一真 broker 的 `SASL_SSL` 监听（自签 CA + broker 证书现生成）上跑通 TLS 握手 + PLAIN 用户 + 只存在于 SCRAM 存储的用户（SCRAM-SHA-256），并断言缺 `tls_ca`（x509 原文）、错密码、SCRAM 用户串用 PLAIN 三类失败都是原文；PLAINTEXT 另由 `e2e-mq` 闭环（§8.28）。能力四键（`sasl_mechanism`/`sasl_user`/`sasl_password`/`tls`+`tls_ca`）与 `buildDialer` 单测不变 | 仅剩**厂商托管实例**未接（需账号，非工程缺口）；MQTT 的 TLS 不在 `mq-mqtt` 能力内（插件只认 `tcp://`/`ssl://` + 系统根，无 `tls_ca`），自签 CA 形态因此只验了凭据，未强行扩能力 |
| 9 | 审计轮转 / 上限 | 每次能力调用写 2 条（读也记，ADR-054），`audit.jsonl` 只追加；**ADR-058 已定为设计选择**：loom 只提供 `audit export`（逐字节副本 + 自证）与 `audit verify`，轮转/删除归外部工具 | 不是缺口；文档已显式写明"磁盘管理是使用者责任"（05 §4.3），不再列为待办 |
| 10 | SDK 不能 `go get` | ~~module path 与托管地址不匹配，tag 只是版本标记~~ → **已闭环（ADR-056）**：module 身份改为真实地址（宿主 `github.com/waylondev/loom`、SDK `.../sdk`、插件 `.../plugins/<dir>`），SDK 随仓库打 `sdk/v0.3.0`，`go get` 实测可解析（§8.25）；`sdk/v0.2.0` 作废 | 外部作者可直接 `require ... v0.3.0`，离线场景仍可 `replace`；仓库内构建一律 `replace => sdk/` |
| 11 | 能力级 `destructive` / `idempotent` 元数据（外部评审曾建议） | **不做（已定案）**：能力名是语句透传（`db.write` 可为 `INSERT` 也可为 `DROP TABLE`），能力级只能填保守值 ≈ 无信息；要填准就得解析 SQL —— 正是 ADR-027 禁止的自研分类器。宿主也不得据此限制调用（§1.1） | 不加字段、不加 `plugin check` 限制；判断留给调用方，loom 只保证 `audit_class` 如实（03 §5.3） |
| 12 | 契约弃用期 / `deprecated` 标记 / 双形状过渡 | **不做（已定案）**：只承诺最新版本。兼容新增不动 `envelope_version`；破坏性变更按 ADR-050 一次切换——旧字段删除、新形状到位，不留注释、不留兼容分支。理由是过渡期必然造出第二份真相（AGENTS §1 DRY），而本项目没有需要被照顾的存量形状 | 契约演进只有两种状态：兼容新增 / 原子切换（03 §6） |
| 13 | 配置非法时命令树整体退化 | `version: 1` 重复键的 `config.yaml` → 所有命令变成 `unknown command "db" for "loom"`，与"命令真的不存在"无法区分（I3 错误可判的弱化）。实测见 §8.36 | **已修复（§8.37）**：新增 `error.code = CONFIG_INVALID`（exit 2），建树期与会话期两条路径都按"配置不可用"归因；退出码表不变（仍属"输入/环境"层），只是 code 可分 |
| 14 | 进程池 + 帧格式 + 分页契约（外部评审建议 P0/P0.5/P1/P2） | **现在不做（条件触发，对账见 §8.43）**：① 帧格式是上游 hashicorp go-plugin v1.7.0 的 wire（magic cookie 行 + net/rpc），插件侧用官方 `Serve`，改成长度前缀 = 改 SDK + 全部插件，破坏"插件零改动"；② 分页已存在（mq `offset`/`next_offset` 真 broker 验收、结果体量 `--max-bytes`/`--offset`），`page.cursor`/`has_more` 只是命名偏好；③ 一次命令 = 一次 `Invoke`，池无复用面；④ 单次调用里进程启动约 1/3，其余是安全校验与 rpc，不是"可删的重复功" | 触发条件（任一成立再按"先定契约、再实现池"做，并写 ADR 明确破坏插件零改动的代价）：引入常驻/serve 或单会话多能力连续调用；或实测进程启动 + 哈希占比 > 单次调用的 50% |

| 15 | 审计"降级不阻断"只有 Store 级用例，`loom doctor` 从不检查审计可写性，文档却声称"doctor/审计自检可观测" | 实测：`audit.jsonl` 被目录占据时 `db query` 照常成功（降级本身是对的），但 `doctor` 五项检查里没有审计项——用户侧看不到降级。**`audit.New` 不能当探针**：它只建目录、查符号链接、读链尾，路径是目录时照样返回成功 | **已修复（§8.44）**：`audit.Writable` 只做"建目录 + 打开/创建 + 关闭"（不写记录、不污染哈希链）；`doctor` 新增第 5 项 `audit` 检查（不可写 → `ok:false` + 原因；曾写失败降级 → `ok:false`）；端到端 + 对照组用例 |

| 16 | 单次调用里 `registry.Find` 的 `exec.LookPath` 是无谓开销（dir 命中时结论必然被丢弃），且每次调用跑两次 Find（`buildCatalog` + `session.bind`） | 实测：插桩后单次 Find 21–53ms（Windows PATH × PATHEXT 全目录 stat）；`buildCatalog` 47–63ms（单实例、manifest 已命中缓存，成本几乎全在 Find） | **已优化（§8.45）**：Find 改为"先查 dir，命中即返回"，LookPath 惰性化；语义不变（dir 未命中仍走 PATH 兜底）。同一 home 交错 A/B：信封中位 302→247ms、宿主前段 173→110ms、wall 475→357ms |
| 17 | 审计哈希链在多进程并发下断裂：`lockedAppend` 只有进程内 `sync.Mutex` + `O_APPEND`，而每个进程 `New` 时各自读链尾 | 实测：6 个并发 `db query` 真进程 → `audit.jsonl` 10 条，`audit verify` 报 `line 3: prev_hash mismatch`（并发 4 时曾侥幸通过，是时序运气不是保护） | **已修复（§8.46）**：追加时对 `audit.jsonl` 自身句柄取 OS 级排他锁（Linux `flock` / Windows `LockFileEx`，Windows 锁区间在文件末尾之外、不挡 `verify`/`export` 读方），**持锁后重读链尾**再算 `prev_hash`；取不到锁降级不阻断调用（`Healthy()`=false 由 doctor 看见） |
| 18 | `pathroot.Within` 的"符号链接父目录"逃逸面（写路径） | 实测证实：`root` 内的符号链接指向外部，目标文件**尚不存在**时，`EvalSymlinks(整个目标)` 必然失败 → 旧实现跳过复核 → 放行 `root/link/new.txt`，真实写入落到 root 外（Linux 复现：`Within` 返回 "…/001/link/new.txt"，实际目标 "…/002/new.txt"） | **已修复（§8.47）**：本机存在 root 时按"最近的已存在祖先"解析符号链接，再把剩余段拼回；指向 root 外 → `PATH_VIOLATION`，指向 root 内 → 放行并返回真实路径；远端 root（本机不存在）仍是纯语法判定 |
| 19 | `doctor` 承诺检查"插件可执行"与"keyring 可用性"，实际只查文件存在性；凭据引用坏了要等调用才炸 | 实测：插件二进制 `chmod 644` 后 `loom doctor` 的 `instance:a` 仍 `ok:true`，而 `loom status` 是 `manifest invalid: fork/exec …: permission denied`，每次调用必失败；配置里 `keyring:`/`env:` 取不到时 doctor 毫无提示 | **已修复（§8.48）**：`instance:` 检查增加可执行位（Unix `mode&0o111`，Windows 无该语义跳过）；新增 `credentials:<id>` 检查，逐条 `Parse`+`Resolve` 只判"取不取得到"，失败报引用名与原因、**绝不回显值** |

## 8. 扩展性与能力边界（实测口径）

### 8.1 加驱动（同 kind 新后端）：宿主与 SDK 零改动

已验证：`db-postgres` / `db-redis` / `mq-kafka` / `file-sftp` 四个 module 从零接入，宿主未加任何 driver 分支、未改一行装配代码。结构性取证：

| 检查 | 结果 |
|---|---|
| `internal/` + `cmd/` 内出现具体驱动名/方言分支 | 0（唯一命中是报错文案里的示例字符串 `db:postgres`） |
| `go list -deps ./cmd/loom` 含协议库 | 0（无 go-plugin / grpc / protobuf / pgx / modernc / go-redis / kafka-go / sftp） |
| 插件 module 独立性与 import 方向 | 6 个 module 均不 require 宿主、不互 require、不 import `internal`/`cmd` |

### 8.2 加能力 / 加 kind：零宿主改动（ADR-041 元驱动）

能力从「编译期固定的 net/rpc 方法集」变为「manifest 自述数据 + 通用 `Invoke` 分派」。`sdk/plugin` server 用按 instance 索引的 `map[string]types.Handler` 承载实现，`register()` 只做一次 `types.Handler` 类型断言；能力调用统一走通用 `Invoke(ctx, instanceID, capability, params)`。因此**新增能力**（如 `file.mkdir`、`redis.scan`）或**全新 kind**（如 `cache` / `nosql`）只需：

1. 新插件（或给已有插件）在 manifest 声明能力（`capabilities` + `config_schemas` + `output_schemas`）；
2. 在插件 `Handler.Invoke` 里加一个 `case` 分派。

**宿主与 SDK 零改动**（ADR-041 取代 ADR-037 的「7 处接线」结论）。唯一例外是 `file` kind 的 pathroot 边界（宿主协议级安全边界）——新增 file 能力若涉及路径操作，需沿用 `path` 参数名以命中边界校验。历史记录：ADR-037 实测的「7 处清单」是元驱动改造前的真实成本基线，已随 ADR-041 作废。

### 8.3 能力天花板（持续跟踪）

| # | 项 | 状态 | 证据 / 对照 |
|---|---|---|---|
| 1 | 大文件读不完 | ✅ **已消除**（ADR-033） | `file.open` 的 `offset` 入参 + 返回值 `offset`（恒出现）；sftp 走 `File.Seek`；`TestSFTPOffsetPagination` 按 4 字节翻页把 10 字节文件完整拼回。单块上限 16 MiB 降级为**吞吐参数**。对照 `sftp get` 已等价 |
| 2 | 消息流游标续读 | ✅ **已具备** | 位置由入参决定、宿主透传：`group` 走 broker 组位置（消费后 commit）、`offset` 显式起点、都未给则 `FirstOffset`；返回值 `next_offset` 回传不透明游标供续读（末条 +1 / 空批回显 / 未指定 -1）。`readerConfig`+`nextCursor` 纯函数单测覆盖优先级与游标三态。对照 `kafka-console-consumer --offset` 已等价 |
| 3 | 公网 Kafka 连不上 | ✅ **已解除**（ADR-034；协议形态已真跑，§8.38） | 四键 `sasl_mechanism`/`sasl_user`/`sasl_password`/`tls`(+`tls_ca`)；`buildDialer` 6 项单测覆盖 PLAIN / SCRAM-256 / SCRAM-512 / 缺凭据 / 非法机制 / TLS 三模式 / SASL_SSL 组合。探测与收发共用同一 dialer，配错密码在 Connect 即暴露；`e2e-mq-security` 在真 `SASL_SSL` 监听上复核握手、机制协商与三类失败原文（§8.38） |
| 4 | ~~企业代理环境插件无法出网~~ | ✅ **归因有误，撤销** | `HTTP(S)_PROXY`/`NO_PROXY` 只被 `net/http.Transport` 读取；kafka-go / go-redis / pgx / pkg-sftp 走裸 TCP（`net.Dialer`），源码中零处读取该变量（`grep "HTTP_PROXY\|ProxyFromEnvironment"` 于两者模块缓存 = 0 命中），故加进 `inheritEnvKeys` 也不会让 Kafka 出网。真需代理时是**插件**给 SOCKS5 `DialFunc`（kafka-go `Dialer.DialFunc` / go-redis `Dialer` / pgx `DialFunc`）的显式配置——同属"驱动能力"，与宿主 env 无关 |

补充（2026-11-30 更新）：能力面仍窄于成熟客户端，但已按 §8.28 补了一批——DB 仍只有 `query`/`write`/`schema`（+ Redis 的 `scan`/`pipeline`）；Kafka 有 `partitions`/`offsets`，仍无显式 `commit`（组消费在 consume 内提交）；SFTP 已有 `stat`/`rename`/`mkdir`/`chmod`，仍无 `readlink`/`symlink`。这些仍是"能力增量"（零宿主改动），不是宿主限制。

### 8.4 元驱动迁移期遗留（ADR-042，已修并实测）

| # | 缺陷 | 修前实测 | 修后实测 |
|---|---|---|---|
| 1 | `echo` 挂载键写成固定名 `"main"` | `loom echo hi --instance ec` → `UNKNOWN_INSTANCE: no impl for instance ec`（主配置下命令完全不可用） | 改为通配 `"*"` → `{"message":"echo: hi"}` exit 0；空消息 → `BAD_ARGUMENT: echo: empty message` exit 2 |
| 2 | 三插件 manifest 声明死参数 `limit` | `--limit 2` 返回 3 行（schema 与 help 承诺，插件从不读） | 声明删除 → `--limit` 为 `unknown flag` exit 2；`loom schema db.query` 无 `limit` 键 |
| 3 | 无 file 实例时 `loom file` 命令不存在 | `unknown command "file" for "loom"`（ADR-041 承诺的 L2 先于 L3 失效） | 遍历后无条件补齐兜底 → 越界 `PATH_VIOLATION`(3)，合法路径才进入插件定位 |
| 4 | `root` 只认 instance 顶层，文档写在 `config` 下 | 照 02 §4 样例配置 → `BAD_ARGUMENT: instance 未配置 root` | `Validate` 归一化 `config.root` → 越界判定生效；顶层写法仍兼容（`TestRootFromConfigField`） |

原观察项（`db.query` 多语句结果集依驱动而定：PG 首个 / SQLite 末个）已由 ADR-095 处理：MySQL 给全部（`result_sets`），PG/SQLite 各自给出"只返回了哪一组"的 warnings；`cache-memory` 的 `set`/`get` 不跨进程（ADR-010 每请求独立进程），仅作 ADR-013 扩展模型实证，不得当作可用缓存客户端对外宣称。

### 8.5 审计链尾读取（tailHash，已修）

| 项 | 内容 |
|---|---|
| 缺陷 | `tailHash` 从文件尾部反向找 `'\n'` 后取 `last[i+1:]`，而审计文件**恒以换行结尾**，首个命中就是最后一个字节，取到空串 → 链尾哈希恒为空 → 每个新进程追加的首条记录 `prev_hash` 为空，链被切成每进程一段 |
| 为何单测没抓到 | `TestChainVerify` 在同一进程内写完 3 条再校验，链尾由内存 `lastHash` 维护，根本没走跨进程路径 |
| 修复 | 先 `strings.TrimRight(last, "\r\n")` 剥掉尾换行，再定位最后一行；新增 `TestChainSurvivesReopen`（写 2 条 → 重新 `New` → 再写 1 条 → Verify 必须全链通过） |
| 实测 | 临时 home 下 3 个独立进程各写一次：4 条记录，第 1 条 `prev_hash` 空（链头）其余非空，`audit verify` → `{"valid":true,"records":4}` exit 0 |
| 存量文件 | 历史 `audit.jsonl` 的断点已固化在文件里（8 段），代码修复不会追溯修补。要让它通过校验，需归档旧文件（重命名保留）后由新链重建——属数据操作，需人工确认 |


### 8.6 「一切皆插件」表达力验收（ADR-043，已修并实测）

| 项 | 内容 |
|---|---|
| 入参表达力 | `array`/`object` 升为一等 flag；元素按 `items.type` 还原，类型不符 `BAD_ARGUMENT`（不静默降级） |
| 写路径声明 | manifest `write_capabilities`；宿主据此记写审计，未声明才回退后缀启发式 |
| 边界声明 | manifest `boundaries{param,source=root}`；宿主只做 pathroot 机制，代码里不再有 `if kind == "file"` |
| kind 无白名单 | `config.ValidKind` 为唯一规则；命令面解析/二进制名/`plugin init`/`plugin build` 全部复用，三处 `case "echo","db","mq","file"` 删除 |
| 兜底成数据 | `builtinFallbacks` 表（kind→spec），遍历后按表补齐；`session` root 注入改判 `inst.Root != ""` |
| 骨架自洽 | `plugin init` 对任意 kind 生成可 build+test 的骨架；修 3 个存量模板缺陷（go.mod 版本非法、测试引用已删的 `HasDBQuery` 族、db/mq/file 缺 `Invoke`） |

实测命令与结果：

1. 五种 kind 骨架（db/mq/file/**demo**/**vector**）全部 `go test ./...` ok、`go build` exit 0——两个全新 kind 也能从骨架起步。
2. 自定义 `demo:mem` 插件（`plugin init --kind demo --driver mem` → 改 manifest 声明 `array`/`object` 入参与 `boundaries{path,root}` → `plugin build` + `plugin install`）：
   - `loom demo transform --instance dm --tags alpha --tags beta --meta '{"k":1,"n":[2,3]}' --path ok.txt`
     → `{"tags":["alpha","beta"],"meta":{"k":1,"n":[2,3]},"path":"<root>/ok.txt"}`
   - 同能力 `--path ../../etc/passwd` → `PATH_VIOLATION`(3)（判定来自 manifest 声明，宿主机无 kind 特判）。
3. `loom plugin show file-sftp` 如实回读 `write_capabilities:["file.write","file.delete"]` 与 `boundaries:[{"param":"path","source":"root"}]`；`plugin show cache-memory` 回读 `["cache.set","cache.del"]`。

门禁：宿主 `gofmt` clean / `go vet` 通过 / 7 包 `go test` 全绿（cli 150–360s，取决于是否重建插件）；13 个 module（sdk + 11 插件）全绿；宿主体积见 §1；`go list -deps` 无 go-plugin/grpc/protobuf/pgx/kafka-go/go-redis/sftp；`acceptance-db.sh sqlite` **31 PASS/0 FAIL**；`acceptance-pg.ps1`（Neon PG 17.12）**48 PASS/0 FAIL/2 WARN**（WARN 仍为 COPY 输入流与 pooler 会话断言，非缺陷）。

### 8.7 出参对账（ADR-044，已实现）

| 项 | 内容 |
|---|---|
| 机制 | 每次成功 `Invoke` 后把真实 `result` 与 manifest `output_schemas` 对账，差异追加进 `warnings`，不改 `exit_code`、不拦截结果 |
| 规则 | 顶层 `object` 形状、`required` 键缺失、未声明键（`additionalProperties:true` 除外）、共有键顶层类型 |
| 类型判断 | 反射（兼容 gob 解出的 `[]string`/`map[string]string` 等 Go 原生类型）；首版用类型断言导致 `columns:[]string` 误报，已留 `TestCheckGoNativeTypes` |
| 边界 | `properties` 为空 = 未声明形状，不虚构约束；schema 非法只报一条诊断，不 panic |

实测：

- `loom db query --instance local --sql "SELECT 1 AS a, 2 AS b"` → `warnings:[]`
- `loom db schema --instance local` → `warnings:[]`
- **故意制造漂移**（从 `demo` 插件声明里删掉 `tags`，实现仍返回）→
  `warnings:["result 出现未声明键 \"tags\""]`，`exit_code` 仍为 0；恢复声明后回到 `[]`

### 8.8 声明变厚：enum / default / 多边界 / 数组边界（ADR-045）

| 项 | 内容 |
|---|---|
| `enum` | `config_schemas` 声明取值集合（非空字符串数组，只挂 `string` / `array<string>`）；宿主做成员判断，违规 `BAD_ARGUMENT`，message 带集合 |
| `default` | 只进 help 文本，**不注入参数**——宿主不替调用方补值 |
| 多边界 | 一条能力可声明多条 `boundaries`；同一 `(capability, param)` 重复、或全 kind 与具体能力同参数 → manifest 校验失败 |
| 数组边界 | 边界参数为数组时逐元素归一化，**任一越界整批拒绝** |

实测（`demo:mem` 自定义 kind 插件）：

- help：`--mode string  写入模式 (可选: fast|safe) (default: safe)`
- `--mode turbo` → `{"ok":false,"error":{"code":"BAD_ARGUMENT","message":"--mode 取值 \"turbo\" 不在声明的 enum 集合 [fast safe]"},"exit_code":2}`
- `--paths a.txt --paths sub/b.txt --path ok.txt` → 两项归一化为 root 内绝对路径，`warnings:[]`，`exit_code:0`
- `--paths a.txt --paths ../../etc/passwd` → `PATH_VIOLATION`（整批拒绝），`exit_code:3`

### 8.9 自省与命令树同源（ADR-046）

| 项 | 内容 |
|---|---|
| 同源 | `serviceCatalog` 复用 `buildCatalog`——命令树有的能力，自省一定有 |
| 新字段 | `audit_class`（read/write）、`boundaries`（`[{param,source}]`）、`plugin`（能力来源） |
| 对齐 | `schema plugin <ref>` 补齐 `output_schemas`/`write_capabilities`/`boundaries`，与 `plugin show` 字段集一致 |
| 不变 | 仍无 `readonly`/`writable`/`policy`——授权归目标系统（ADR-027）；`audit_class` 不是权限 |

实测（本机 7 个能力：`db.query`/`db.schema`/`db.write`/`file.list`/`file.open`/`file.write`/`file.delete`）：

- `loom schema file.write` → `"audit_class":"write"`、`"boundaries":[{"param":"path","source":"root"}]`、`"instances":[]`（插件/实例缺失但命令存在）
- `loom schema db.query` → `"audit_class":"read"`、`"plugin":"db:file"`、`instances` 含 `local` 与 `neon`
- `loom schema plugin file:sftp` → `write_capabilities:["file.write","file.delete"]` + `boundaries:[{param:"path",source:"root"}]`

### 8.10 文档-实现一致性修订（2026-11-29）

本轮只做"消除矛盾"，不改任何对外行为（信封字段、退出码、能力面均未变）：

| # | 矛盾 | 处理 |
|---|---|---|
| 1 | CI / Makefile / Taskfile 的 fuzz 目标指向已随 ADR-027 删除的 `internal/guard`（`FuzzCheckDBSQL`）——该 job 必红 | 三处统一改为 `internal/pathroot -fuzz=FuzzWithin`，并**新增该 fuzz 目标**（断言：不 panic、成功结论必在 root 内、失败只返回 `PluginError`） |
| 2 | `07 §2` 目录树仍列 `guard` / `policy`，与 `08 §2.1`「没有 guard/policy」矛盾 | 目录树改为实际包集（audit/cli/config/credentials/envelope/pathroot/registry/runtime/schemacheck），并写明不存在 guard/policy |
| 3 | `07 §1` 依赖表缺 MySQL / Oracle / MQTT，且写"待接驱动落地时补入"——三者早已落地 | 补入三行（go-sql-driver/mysql、go-ora/v3、paho.mqtt），删除过时说明 |
| 4 | `07 §3` CI 表描述 golangci-lint / testcontainers e2e / goreleaser，实际工作流没有 | 表改为实际 4 个 job；未接入项单列 §3.1「计划中（不当门禁）」 |
| 5 | echo 插件 manifest 携带 `guard{SQL_param}`，与 04 §3.2「manifest 没有 guard 字段」矛盾 | 删除该字段与类型；宿主 `registry.Manifest` 本就不含此字段，删除后行为不变（golden/混沌测试复验） |
| 6 | M5 状态三处不一致（README ✅ / 09 §1 ⚠️ / docs/README 未实现） | 统一为「M5 ✅ 凭据+审计闭环；三平台 CI 由 ci.yml 覆盖，云端结果待实跑」 |
| 7 | `09 §5` 说 db-postgres 真实 E2E 待补，`09 §8.6` 与 README 说 Neon 48 PASS | §5 改为 ✅ 并指向 §8.6；§7 缺口表同步收窄为 Redis/Kafka（PG 已闭环） |
| 8 | 宿主体积多处不同数（历史曾出现 6,279,168 / 6,507,008 / 7,219,712 / 7,222,784 四种写法） | 已收口：**§1 体积行是唯一权威**（当前 7,232,000 B / 6.90 MiB）；各文档只写"见 09 §1"，ADR 内保留当时数值并注明"当前实测见 09" |
| 9 | README 声称 db-redis「真连 DSN、命令往返」，`09 §5` 说明本机无监听、仅 miniredis 作测试服务端 | README 改为与 09 §5 一致的表述（真实实例往返待 `REDIS_DSN`） |
| 10 | `10-capability §1` 仍以「入参只有标量 / schema 无自动校验」为待撞墙项，而 ADR-043/044 已修 | 表与结论改为只剩「出参公共骨架」（3.2），并注明 3.1/3.3 已实现 |
| 11 | `sdk/types` 注释把 gob 注册归到已被取代的 ADR-037 | 改为 ADR-039（gob 注册与 JSON 归一化的出处） |
| 12 | 上述矛盾都是"改代码忘改文档"，没有任何机制拦截 | 新增 `internal/cli/docs_test.go::TestDocsConsistentWithTree`：断言 07 §2 目录树 ↔ 磁盘 `internal/*`、`plugins/*` ↔ 07 §2 与 README 清单、已删除包名（guard/policy）只允许以否定句出现、`docs/*.md` 内部链接不 404；随 `go test ./...` 进入 CI（07 §3 build-vet-test） |

| 13 | `06 §1` 与 ADR-011 写"localhost TCP、非 Unix socket"，而 `runtime.Spawn` 实际按平台支持 unix socket（只认 tcp 会让 Linux/macOS 上每个插件停在握手） | 06 §1、ADR-011 与 `internal/runtime` 注释一并改为"Windows 用 tcp，Linux/macOS 用 unix socket，宿主两种都拨通" |
| 14 | Go 指令已升到 1.26.11（go.mod / go.work / 11 个模块），09 抬头仍写 Go 1.26.4、CI 各 job 仍钉 1.26.4 | 09 抬头改 1.26.11；CI 统一 `go-version-file: go.mod`，与 07 §1"go.mod 是版本唯一来源"一致 |

8.10 当时的复验命令：`gofmt -l .`（空）、`go vet ./...`（通过）、`go test ./...`（宿主 7 包全绿，含新增文档一致性测试）、`go test ./internal/pathroot -fuzz=FuzzWithin -fuzztime=15s`（PASS，44k execs / 0 fail）、`sdk` 与当时全部插件 module `go test ./...`（全绿）、`go build -ldflags="-s -w"`（7,219,712 B）。

### 8.11 `plugin init` 骨架即契约（ADR-047）

**已验证**（本机 go1.26.11，五种 kind 各在干净目录 `loom.exe plugin init --driver sk` 生成后 `go mod edit -replace` + `go mod tidy`）：

| kind | `gofmt -l .` | `go vet ./...` | `go test ./...` |
|---|---|---|---|
| db | 空 | 0 | ok（2.79s） |
| mq | 空 | 0 | ok（2.91s） |
| file | 空 | 0 | ok（3.81s） |
| demo | 空 | 0 | ok（3.07s） |
| vector | 空 | 0 | ok（3.35s） |

**对账机制双向有效**：把 file 骨架 `file.open` 的 `"trunc": false` 改成 `"truncated"` → `go test` 报 `file.open: result 缺少 required 键 "trunc"` + `出现未声明键 "truncated"`；复原后 ok。

**端到端**（`file:sk` 骨架 `plugin build` + `plugin install`；instance `fsk` 只配 `root`，无 `dsn`）：

- `file open --help` → `--max-bytes int (default: 1048576)`、`--offset int (default: 0)`（`scalarText` 消除了 `1.048576e+06`）
- `file open --instance fsk --path ok.txt` → `{"ok":true,...,"result":{"data":"","offset":0,"trunc":false},"exit_code":0}`（"dsn 或 params 至少一个"新判据生效，不再 `CREDENTIAL_NOT_FOUND`）
- `file open --instance fsk --path ../../etc/passwd` → `{"code":"PATH_VIOLATION",...}` exit 3
- `loom schema file.write` → `audit_class:"write"`、`boundaries:[{"param":"path","source":"root"}]`、`plugin:"file:sk"`、`instances:[]`

**门禁**：宿主 8 包全绿（`internal/cli` 181s）、全部插件 module 全绿（echo 无测试文件；当时 10 个）、`gofmt -l .` 空、`go vet ./...` 通过、体积 **7,180,288 B（6.85 MiB）**、`acceptance-db.sh sqlite` **31 PASS / 0 FAIL**。

### 8.12 安装期两份声明对账（ADR-048）

`plugin.yaml`（构建期命名）与二进制 manifest（运行期自述）是同一个插件的两份声明，`plugin install` 在对二者做四项身份事实 + 能力集合的对账，不一致即 `MANIFEST_MISMATCH`（exit 4）且不落盘。

| 变异 | 输出 | exit |
|---|---|---|
| yaml `version: 0.2.0`（manifest 0.1.0） | `{"code":"MANIFEST_MISMATCH","message":"version: plugin.yaml=\"0.2.0\" manifest=\"0.1.0\""}` | 4 |
| yaml 追加 `- file.stat`（manifest 无此能力） | `{"code":"MANIFEST_MISMATCH","message":"capabilities: 仅在 plugin.yaml file.stat"}` | 4 |
| 复原 yaml 后重装 | `{"ok":true,...,"result":{"plugin":"file:sk","version":"0.1.0",...}}` | 0 |

对账项：`kind`+`driver`（产物名与路由键）、`version`（index 登记值）、`sdkVersion`（握手）、`capabilities` 集合（顺序无关，报告单侧差集）。单测 `TestReconcileManifest` 6 组，含"顺序不同仍一致"。

### 8.13 `status` 对账 index.json ↔ 插件目录（ADR-049）

`status` 新增 `registry` 段：登记事实（index.json）与物理事实（插件目录）的偏差可见，偏差同进 `warnings`，不改 exit code。

**本机真实基线就暴露了遗留缺口**：

```json
"registry": {"registered":2,"on_disk":12,"consistent":false,
             "missing":[],"sha256_mismatch":[],
             "orphan":["loom-plugin-cache-memory.exe","loom-plugin-db-file.exe",
                        "loom-plugin-db-mysql.exe","loom-plugin-db-oracle.exe",
                        "loom-plugin-db-postgres.exe","loom-plugin-db-redis.exe",
                        "loom-plugin-echo-echo.exe","loom-plugin-file-sftp.exe",
                        "loom-plugin-mq-kafka.exe","loom-plugin-mq-mqtt.exe"]}
```

即 12 个 exe 中只有 `demo:mem`、`file:sk` 走过 `plugin install`；其余 10 个是历史手工部署，**未经 spawn 前哈希校验**（06 §3 对它们不生效）。这条在此轮之前没有任何命令能看见。

三类偏差实测（扰动全部事后复原）：

| 扰动 | `registry` 关键字段 | warnings |
|---|---|---|
| 拷入 `loom-plugin-zz-orphan.exe` | `orphan` 11 项 | "磁盘上有 11 个插件二进制未登记在 index…（走 plugin install 让宿主登记哈希）" |
| 移走 `loom-plugin-file-sk.exe` | `missing:["file:sk loom-plugin-file-sk.exe"]` | "index 登记了 1 个插件但磁盘上没有文件…（重新 plugin install，或 plugin uninstall 清登记）" |
| 用 echo 覆盖 `file-sk.exe` | `sha256_mismatch:["loom-plugin-file-sk.exe index=d1713602a513 disk=a3a782531ddf"]` | "1 个插件二进制的 sha256 与安装时登记不符（被重编译覆盖？）…（重新 plugin install 刷新登记）" |
| 全部复原 | `missing=0`、`sha256_mismatch=0`（orphan 仍 10，真实状态） | 1 条（真实遗留） |

边界：不认 `PATH` 里的插件（`on_disk` 只统计插件目录）；未登记哈希（`sha256:""`）跳过不误报；孤儿只按文件名识别、不为它 spawn 进程（12 个进程的 status 不可接受）。单测 `TestReconcile` 7 组 + `TestPluginFilePattern`。

### 8.14 `plugin adopt`：把孤儿补成有基线的正式安装（ADR-051）

`status` 看见 orphan 之后需要一条修复路径：10 个历史手工部署的插件既无源码目录（install 用不了）也无哈希登记，06 §3 的 spawn 前校验对它们从未生效。

```
loom plugin adopt --all
{"ok":true,"command":"plugin.adopt","result":{"dir":"C:\\Users\\Administrator\\.loom\\plugins",
 "adopted":[{"plugin":"cache:memory","version":"0.1.0","sha256":"29e10a323ebd…"}, …共 10 项],
 "skipped":[{"plugin":"demo:mem","reason":"已登记且哈希一致"},
            {"plugin":"file:sk","reason":"已登记且哈希一致"}]},"exit_code":0}
```

| 检查点 | 结果 |
|---|---|
| 采纳后 `status` | `consistent=true`、`registered=12`、`on_disk=12`、`warnings=[]` |
| 幂等 | 再跑 `adopt --all` → `adopted=0`、`skipped=12` |
| 身份错配（echo 拷成 `loom-plugin-foo-bar.exe`） | `skipped: "文件名与 manifest 不符：应为 loom-plugin-echo-echo.exe（manifest 自述 echo:echo）"`，`adopted=0`；该文件仍被 `status` 报 orphan |
| **基线是否真的生效** | 采纳后把 `db-file.exe` 换成另一个二进制 → `db query` 立即被拒：`PLUGIN_UNAVAILABLE "plugin binary loom-plugin-db-file.exe integrity check failed: sha256 mismatch (index=1a968b84c8fb…, disk=a3a782531ddf…)"` exit 4；复原后 `ok:true, exit 0` |

最后一项是 adopt 的全部价值所在：**同一篡改在 adopt 之前不会被发现**（无登记 = 不校验 = 06 §3 形同虚设）。单测 `TestAdoptSkip` 6 组（可采纳 / 身份不符 / sdk 不符 / 已登记一致 / 已登记哈希不同 / 旧条目空哈希允许补基线）。

### 8.15 登记元数据 ↔ manifest 自述对账（ADR-053）

第三种漂移：`index.json` 的 `version`/`sdk_version` 是 install/adopt 时的快照，二进制真实版本只有 spawn 才读得到。`status` 在**已为实例 spawn 过**的插件上顺手比一遍，差异进 `registry.manifest_drift` + `warnings`，不改 exit code。

| 步骤 | 输出 |
|---|---|
| 基线 | `{"consistent":true,"manifest_drift":[],"registered":12,"on_disk":12,...}`，`warnings=[]` |
| 把 `db:file` 登记版本改成 `0.9.9`（二进制实为 0.1.0） | `manifest_drift:["db:file index=0.9.9/0.2.0 manifest=0.1.0/0.2.0"]`；warnings：`1 个已引用插件的登记版本与 manifest 自述不符…（用 plugin install/adopt 重登）` |
| `plugin adopt db:file` | `adopted=1`，`version=0.1.0`（哈希未变，只刷新登记元数据） |
| 再查 `status` | `manifest_drift=0`、`consistent=true`、`warnings=[]` |

覆盖边界（写进代码注释，不留给读者猜）：只比被实例引用过的插件，**不为对账额外启动进程**（12 个孤儿各起一次 validate 的开销在 ADR-049 已拒绝）。顺带修正：`probes` 兼作 manifest 缓存，同插件多实例只 spawn 一次。单测 `TestManifestDrift` 5 组（一致 / 未探测不参与 / 版本漂移 / sdk 漂移 / 多条按 ref 排序）。


### 8.16 装之前的声明体检：`plugin check` 只读报告（ADR-052）

`install` 是对账的**闸门**（不通过就装不进去），`check` 是同一套事实的**体检报告**（装之前就能看见）。两者共用 ADR-048 的对账规则，另外 check 多了"声明是否互相兑现"的三项（schema 覆盖、边界参数、写能力分类）。

实测（本机，2026-11-30，临时目录内放 file-sftp 已构建二进制 + 手写 `plugin.yaml`）：

| 场景 | 结果 | exit |
|---|---|---|
| 全部一致 | `{"ok":true,"result":{"plugin":"file:sftp","failed":0,"warned":0,"checks":[8 项 pass]}}`，`duration_ms≈2916`（首次含 spawn） | 0 |
| yaml 多写 `- file.stat`（报告模式） | `ok:true`、`failed:1`，`checks[yaml-manifest] = fail: capabilities: 仅在 plugin.yaml file.stat` | 0 |
| 同上 + `--strict` | `{"ok":false,"error":{"code":"MANIFEST_MISMATCH","message":"1 项检查未通过: yaml-manifest: capabilities: 仅在 plugin.yaml file.stat"}}` | 4 |
| 缺 `plugin.yaml` / 缺二进制 | `BAD_ARGUMENT`（消息点名缺哪个文件） | 2 |

检查项固定：`manifest-validate` / `sdk-version` / `yaml-manifest` / `capabilities` / `input-schema` / `output-schema` / `boundary-param` / `write-audit`；状态只有 `pass|warn|fail`。

其中 `boundary-param` 是这个命令存在的核心理由：`boundaries` 声明的 `param` 若不在适用能力的 `config_schemas.properties` 里（或该能力压根没有入参 schema），这条边界**永远不会触发**——插件能装、能调，审计与边界都"看起来在"，但效果为零。单测 `TestAuditBoundaryParamNotDeclared` / `TestAuditBoundaryOnCapabilityWithoutSchema` 覆盖两种形态；`TestAuditSchemaCoverageWarns` 固定"省略 schema 只是 warn，不是 fail"（03 §4.2 允许省略）。

边界（刻意）：不建连、不执行任何能力（否则就是一次未声明的写操作）；不写目录（修复归 `install` / `adopt`）；运行期不参与拦截——宿主加载 manifest 仍只跑 `Validate`，Audit 是给作者与 CI 看的。





### 8.17 读调用也进审计，结果事件带耗时与退出码（ADR-054）

05 §4 原来只记"凭据 / 写 / 边界拒绝"，读调用一条不留；结果事件也没有可对账的指标。补完后的实测（本机 2026-11-30，`db:file`，一次成功 + 一次失败）：

```json
{"event":"invoke","instance":"demo","plugin":"db-file","command":"db.query","detail":"db.query sql=SELECT 1 AS one",…}
{"event":"invoke_result","…","detail":"ok","duration_ms":57,"exit_code":0,…}
{"event":"invoke_result","…","detail":"failed: SQL logic error: no such table: nope (1)","duration_ms":2,"exit_code":1,…}
```

| 检查点 | 结果 |
|---|---|
| 读调用留痕 | `db.query` → `invoke` + `invoke_result`（与写路径同一对形状，事件名分开） |
| 指标可对账 | `exit_code` 与信封一致（成功 0 / `GENERIC` 1）；`duration_ms` 只算调用本身（同一次请求信封 `metrics.duration_ms`=1555，差额=拉起进程+建连） |
| 历史文件兼容 | 旧记录无这两个字段 → 字段用 `*int`+`omitempty`（缺失≠0），`loom audit verify` 升级后仍通过（`TestLegacyRecordStaysVerifiable`） |
| 顺带修的缺陷 | `tailHash` 在**只有一条记录**的文件上取不到链尾 → 第二个进程首条记录 `prev_hash` 为空、链断；修复后单条记录文件也能续链（同一条测试覆盖） |
| 接线测试 | `TestAuditWiringReadEvents`（Windows，构建 db-file）：事件序列、`exit_code`、`duration_ms`、`verify` 四断言 |

边界：`duration_ms`/`exit_code` **只出现在结果事件**；入口事件不带指标（时间轴上在结果之前，二者相减即为"调用本身 vs 进程+建连"）。审计体积随之翻倍，轮转仍未实现（09 §7 #9）。

### 8.18 真实后端 E2E 接进 CI：`e2e-backends` + `scripts/acceptance-backend.sh`

09 §7 里"真实后端断言未闭环"的最大障碍不是能力，是**没有服务**。CI 有 services 容器，这件事就不再需要人肉找云实例。

| 组成 | 内容 |
|---|---|
| CI job | `e2e-backends`（`ci.yml`）：`postgres:17` / `mysql:8.0` / `redis:7` 三个 services（都带 healthcheck），依次跑三次脚本 |
| 脚本 | `scripts/acceptance-backend.sh postgres\|mysql\|redis`，DSN 走 `PG_DSN` / `MYSQL_DSN` / `REDIS_DSN` |
| 分工 | `acceptance-db.sh` = **完整客户端**验收（DDL/索引/触发器/多语句/事务，方言细节多）；本脚本 = **最小闭环**冒烟：连上、读、写（affected 真实计数）、错误原文、协议契约 |

冒烟断言（每个后端同一套口径）：

1. 读：SQL 后端 `SELECT 1` → `row_count:1`；空结果集 `rows:[]`（不是 null）；Redis `GET` 读回。
2. 写：`CREATE TABLE` / `INSERT` → `affected:1`，写后读回 `COUNT(*)=1`（证明真的落库）；Redis `SET` → `affected:1`，多命令批 → `affected:2`。
3. 错误原文：不存在的表 / 坏参数 → `ok:false` + 目标系统原文（含 `exist` / `wrong number of arguments`），且 message 不含插件名或 `GENERIC:` 前缀（N16）。
4. 协议：stdout 单行、首键 `envelope_version`、`exit_code` 恒等、成功与失败信封都带 `instance`/`plugin`。
5. 清理：`DROP TABLE` / `DEL`，重复跑幂等。

状态（诚实标注）：**本地无 Docker，未实跑**这三条 CI 冒烟；脚本与 job 的语法已校验（YAML 用 `gopkg.in/yaml.v3` 解析、`jobs` 含 `e2e-backends`，`services` 三个容器就位）。真实验证发生在 CI 上，结论以 CI 运行结果为准。

本机想跑（有可达实例时）：

```bash
PG_DSN='postgres://user:pass@host:5432/db?sslmode=require' bash scripts/acceptance-backend.sh postgres
MYSQL_DSN='user:pass@tcp(host:3306)/db?parseTime=true'   bash scripts/acceptance-backend.sh mysql
REDIS_DSN='redis://127.0.0.1:6379/0'                     bash scripts/acceptance-backend.sh redis
```


### 8.19 真实后端 E2E 首跑抓到的真缺陷：出参 gob 不可编码（db-redis）

CI 日志要登录才能读，所以先给两条失败路径都接上 annotation：单测走 `scripts/ci-go-test.sh`（失败用例名 + 断言位置），冒烟走 `scripts/acceptance-backend.sh` 的 `bad()`（断言描述 + 信封片段）。有了它，redis 冒烟的首个失败当场可读：

```
{"command":"db.query","instance":"app","plugin":"db-redis","error":{"code":"GENERIC","message":"reading body unexpected EOF"}}
```

`reading body unexpected EOF` 是 net/rpc 读响应体时的报错——**不是 Redis 的错**，是插件在编码结果时通道先断了。用 miniredis 在本机重放同一条命令（测试服务端，生产路径仍是官方 go-redis），插件侧 stderr 给出根因：

```
rpc: gob error encoding body: gob: type not registered for interface: [][]interface {}
```

即 `plugins/db-redis` 的 `db.query` 把 `rows` 作为 `[][]any`、`columns` 作为 `[]string` 直接塞进 `map[string]any`，而 `sdk/types` 只注册了 `map[string]any` / `[]any` 两种具体类型。其余 db / file / mq 插件用的都是 `[]any`，只有 redis 这一处形状不同——所以本地插件单测全绿（单测直接调 `Invoke`，不经过 gob），只有真实后端 E2E 才会炸。

| 处置 | 内容 |
|---|---|
| 修复 | `query` 返回前把列与行各转一层 `[]any`：不引入新的 wire 类型，SDK 零改动、宿主零改动（结果映射归插件，AGENTS §6.1.1） |
| 测试助手 | `rowsOf` 改为从 `[]any` 取视图（原来硬断言 `[][]any`，等于把不可编码的形状写进测试） |
| 新增门禁 | `TestResultWireEncodable`：对 `GET`（有值）/ 缺键（`null`）/ `KEYS *`（数组）三种结果各做一次 gob 编码 + 解码，把这条约束从 E2E 前移到插件单测 |
| 文档 | 04 §4.2 补写"容器只写 `[]any`，不要写别的具体切片"，并给出 `db.query` 的正确形状 |

结论：这正是真实后端 E2E 该有的收益——**能力对、通道对，却在编码层把结果与错误原文一起丢掉**（N16 的隐形失效），只有真连真跑才看得见。也暴露出以前没人写下来的一条出参约束：gob 只认注册过的具体类型。

后续（ADR-055）：这条约束已经从插件侧收回 SDK——`types.Canonical` 在写进 wire 前递归规整容器，所以"容器只写 `[]any`"不再是所有插件必须遵守的规则，只是本插件这一处的形状映射写法。本节的 `db-redis` 转换与 `TestResultWireEncodable` 保留：它们仍钉住"这个插件自己的出参形状没有退化"，只是不再是每个新插件的记忆负担。

### 8.20 生态工具自检：`plugin init` 生成的骨架真能走到"可安装"（CI `plugin-scaffold`）

`init` / `build` / `check` 三个命令此前只在手工验收里跑过；CI 里没有任何一条路径证明"新作者照骨架做出来的东西装得进去"。新增 job `plugin-scaffold`：仓库外建骨架 → `plugin build` → `plugin check --strict` → 骨架自带 `go test`。

实测（Linux 云主机，2026-11-30，`--kind db --driver smoke`）：

| 步骤 | 结果 |
|---|---|
| `plugin init` | 生成 `plugin.yaml` / `go.mod` / `main.go` / `main_test.go` / `plugin.example.yaml`；`next` 里给出 build → install 的下一步 |
| `plugin build` | `ok:true`，产物 `loom-plugin-db-smoke`，`duration_ms≈18723`（首次含依赖下载） |
| `plugin check --strict` | 8 项全 pass：`manifest-validate` / `sdk-version=0.2.0` / `yaml-manifest`（ADR-048 对账）/ `capabilities` / `input-schema` / `output-schema` / `boundary-param` / `write-audit` |
| 骨架 `go test` | `ok`（自带 `TestHostInvoke` + `TestOutputSchemasMatchInvoke`） |

边界（为什么 CI 里用 `go mod edit -replace`）：骨架的 `go.mod` 故意把 `loom-sdk` 写成 `v0.0.0` 占位——SDK 尚未发布成 Go module 前，`require` 真实版本号既解析不到也会让 `go mod tidy` 失败。CI job 只验证**工具链本身**（init/build/check），故把 replace 指向仓库内 `sdk/`；外部作者独立开发要么用 `replace` 指向本机 SDK 目录，要么等 `loom-sdk` module 发布后直接 `require`（04 §7）。这条差异写在这里，不假装"外部作者路径已验证"。

### 8.21 首发产物：宿主与插件同包（`release.yml` + `scripts/release-package.sh`）

首个 release 的判据不是"能构建"，而是"用户拿到一个包就能跑"。故打包把宿主与 10 个第一方插件放在同一归档里，并在发布前解包自检。

实测（Linux 云主机，2026-11-30，`bash scripts/release-package.sh 0.1.0 linux amd64`）：

| 检查点 | 结果 |
|---|---|
| 归档 | `loom-0.1.0-linux-amd64.tar.gz`，`sha256=0a486aed030887437a529cdb03006c2e2209bf010663295104f1dad41106797b` |
| 内容 | `loom`（6.9 MB）+ `plugins/` 10 个（`loom-plugin-echo-echo` / `cache-memory` / `db-file` / `db-redis` / `db-postgres` / `db-mysql` / `db-oracle` / `mq-kafka` / `mq-mqtt` / `file-sftp`）+ `INSTALL.txt` |
| 版本注入 | 解包后 `loom version` → `{"version":"0.1.0","go":"go1.26.11"}`（`-X internal/cli.version` 生效） |
| 真的能用 | 把 `plugins/*` 放进 `$LOOM_HOME/plugins`、config 声明 `db-file` 实例：`status` 报 `state:"ready"`；`CREATE TABLE`/`INSERT`/`SELECT COUNT(*)` → `affected:1` / `rows:[[1]]`；坏表 → `GENERIC:"SQL logic error: no such table: nope (1)"` exit 1（错误原文保真） |
| 交叉编译 | `windows/amd64` 同脚本出 `loom-0.1.0-windows-amd64.tar.gz`（`sha256=3b33b9f869e601f1abac084b2dddf6cfe0fc99610158829c1255ba53cfbde1a4`），插件均带 `.exe` |

CI 侧（`release.yml`，tag `v*` 触发）矩阵为 linux/amd64、linux/arm64、darwin/amd64、darwin/arm64、windows/amd64；本平台原生可执行的一档跑 `loom version` 断言版本等于 tag，`publish` 再用 linux/amd64 产物复核"能运行 + 插件数 ≥10"，最后汇总 `SHA256SUMS.txt` 并创建 Release。

### 8.22 空结果集出 `"rows": null`（db-postgres，CI 抓到的契约破坏）

现象：`e2e-backends` 的 postgres 步断言 `2.2 空结果集 rows 是 []` 失败，实际信封为
`{"columns":["?column?"],"row_count":0,"rows":null}` —— 数组字段成了 `null`。

根因：`plugins/db-postgres` 的 `db.query` 用 `var data []any` 累加行，零行时该切片为 nil，
序列化即 `null`。`columns` 同样用 `var cols []any`，只是本次恰好有列名才没暴露。
其余 db/mq/file 插件都写成 `[]any{}` / `make([]any, 0, n)`，所以只有 PG 这一处。

为什么不在 SDK 兜：ADR-055 的 `types.Canonical` 对 nil 切片刻意保持 `nil` —— `nil` 与"没有这个字段"
在语义上不是一回事，SDK 若统一改写成 `[]`，等于把"缺字段"和"空数组"抹平。所以修在插件侧：
`cols := make([]any, 0, len(...))`、`data := []any{}`，并在 04 §4.2 增一条"空结果集是 `[]` 不是 `null`"。

验证：`go vet` / `go test` 通过；CI postgres 步复跑转绿。这类"直调 `Invoke` 过不了、只有真连真跑才炸"
的缺陷，正是把真实后端 E2E 接进 CI（§8.18）换来的收益。

### 8.23 发布矩阵的两次"只有 macOS 才炸"

`release.yml` 第一次真跑（tag `v0.1.0`）时，linux/amd64、linux/arm64、windows/amd64 三档成功，两个 darwin 档失败。两次都是脚本层的平台差异，宿主与插件代码没有问题：

| 轮次 | 报错 | 根因 | 修法 |
|---|---|---|---|
| 1 | 打包步骤 exit 1，无更多信息 | 脚本用 `sha256sum`，macOS 只有 `shasum`；`cat` 读不到 `.sha256` 才把退出码带成 1（`set -uo pipefail` 没有 `-e`，前面失败一路滑过去） | 按平台选哈希工具（`sha256sum` / `shasum -a 256`，输出格式一致故 `SHA256SUMS.txt` 可直接汇总），并在 tar 后断言产物、断言哈希文件非空 |
| 2 | `scripts/release-package.sh: line 47: VERSION?: unbound variable` | macOS 自带 bash 3.2 在 C locale 下把字节 ≥0x80 认作变量名字符，`echo "（$VERSION）"` 里的全角括号被吃进变量名 | 紧邻非 ASCII 字符时一律写 `${VERSION}`（脚本第 47、67 行两处） |

第 1 轮暴露的另一个问题更值得记住：**打包脚本失败时 Actions 只给 "Process completed with exit code 1"**，job logs 需登录。故 `release.yml` 的打包步骤改为收 `pkg.log`、失败时把尾部 40 行逐条发成 `::error::` annotation——第 2 轮正是靠这条 annotation 一次拿到 `unbound variable` 原文，省掉一整轮猜测。

防复发：`TestShellScriptsBraceVarsBeforeMultibyte`（`internal/cli/release_script_test.go`）扫描 `scripts/*.sh`，任何 `$VAR` 紧跟非 ASCII 字节即失败。这条规矩之所以能进 CI 门禁，是因为它属于"契约（脚本必须能在三平台 bash 上跑）"，不是某次实现的临时补丁。

### 8.24 首发 Release 已上线（`v0.1.0`）

tag `v0.1.0`（提交 `fafe38c`）触发 `release.yml`，五档打包 + `publish` 全绿，Release 页已发布：

<https://github.com/waylondev/loom/releases/tag/v0.1.0>

| 资产 | 大小 | 原生自检 |
|---|---|---|
| `loom-0.1.0-linux-amd64.tar.gz` | 61,012,773 B | 解包后 `loom version` = 0.1.0（CI 与本机各验一次） |
| `loom-0.1.0-linux-arm64.tar.gz` | 55,179,835 B | 交叉编译（无原生执行） |
| `loom-0.1.0-darwin-arm64.tar.gz` | 57,485,631 B | CI 在 macOS ARM64 runner 上解包执行 `loom version` 通过 |
| `loom-0.1.0-darwin-amd64.tar.gz` | 62,070,514 B | 交叉编译（runner 为 ARM64，跑不了 x86 产物） |
| `loom-0.1.0-windows-amd64.tar.gz` | 62,512,401 B | CI 在 Windows runner 上解包执行 `loom version.exe` 通过 |
| `SHA256SUMS.txt` | 483 B | 五行、格式统一（`<hash>  <name>`，无 coreutils 的 `*` 标记） |

外部复核（不经 CI，直接从公开链接下载）：

- `loom-0.1.0-linux-amd64.tar.gz` 下载后 `sha256sum` = `668d32db9b75b865209de4c01b77a68e606ee9ed226435d69bc3f7a5cc01470a`，与 `SHA256SUMS.txt` 该行逐字一致
- 解包：`./loom` 为 7,217,314 B（≈6.88 MiB，<10MB 门禁），`plugins/` 下正好 10 个 `loom-plugin-*`
- `./loom version` → `{"envelope_version":1,"ok":true,...,"result":{"go":"go1.26.11","version":"0.1.0"},"exit_code":0}`：信封版本化（ADR-050）、版本注入（`-X internal/cli.version`）、单行信封三者同时成立
- `./loom init` 在全新 `$LOOM_HOME` 下生成 `config.yaml` + `plugins/`（空目录），安装路径闭环

已知遗留：`SHA256SUMS.txt` 的行序是 `sort` 的字典序（`windows` 排在最前），不是按平台名习惯排序——纯粹观感，校验不受影响；`sdk/v0.2.0` 已作废、改为 `sdk/v0.3.0` 且可 `go get`（§8.25）。

### 8.25 SDK 真能被外部 `go get`（ADR-056 验收）

改名后的验收不是"CI 还是绿的"——CI 用的是仓库内 `replace`，它证明不了外部作者的第一步。所以单独测了三件事：

| 检查 | 做法 | 结果 |
|---|---|---|
| module 路径与 tag 合法 | `go get github.com/waylondev/loom/sdk@v0.3.0`（`GOPROXY=direct`，直连 VCS） | 解析到 `v0.3.0`，返回的真实约束是 `requires go >= 1.26.11`——说明**仓库、tag、module 声明三者对齐**（改名前同一命令报的是 `git ls-remote ... Username`，即仓库不存在） |
| 真能编译、能用 | 全新空 module 里 `require github.com/waylondev/loom/sdk v0.3.0`，写一个 `main` 调 `types.Canonical([][]any{{"hello"}})` 与 `types.Canonical(nil)` | `go list -m` → `github.com/waylondev/loom/sdk v0.3.0`；`go build` 通过；运行输出 `sdk=0.2.0 canonical=[]interface{} <nil>`（协议版本仍是 `0.2.0`，`Canonical` 把二维切片规整成 `[]any`、`nil` 保持 `nil`） |
| 仓库内构建不依赖 tag | 宿主与全部插件 module、SDK 各自 `go test ./...` | 全绿（CI 六个 job 同源复跑亦全绿） |

**边界（不包装成"全绿"）**：

- 本次验证环境**无法直连 `proxy.golang.org`**（连接超时），`goproxy.cn` 的模块端点在本沙箱里会落回本机 `go`（`git ls-remote` 到 GitHub，而 GitHub 间歇不可连）。因此上面用的是 `GOPROXY=direct` / `GONOSUMDB` 两条路径；**默认 `GOSUMDB` 校验对刚发布的版本存在分钟级～小时级的收录延迟**（`sum.golang.org` 首次没有条目时会回 `not found: temporarily unavailable`）。这属于外部基础设施的时间窗，不是 module 声明问题——`v0.3.0` 的 `go.mod`/`module` 行已由上面的 direct 解析证实。
- 宿主与第一方插件**不承诺 `go install`**：对外分发是归档里的二进制（07 §3.2）。`go get` 只对 SDK 成立，这一条写进 CHANGELOG 的已知边界。

### 8.26 v0.1.1 重发：让归档里的骨架与文档一致（ADR-056 收尾）

v0.1.0 的归档二进制是**改名之前**构建的：`loom plugin init` 会生成 `github.com/loom-cli/...` 这套不存在的路径。功能没坏，但"用户拿到的包"和"文档写的 module 身份"不一致——所以按 07 §4 的补丁规则重发 v0.1.1（对外可见行为零变化，只换身份）。

<https://github.com/waylondev/loom/releases/tag/v0.1.1>

| 检查 | 结果 |
|---|---|
| 五档打包 + publish | 全绿（同一 `release.yml`，tag `v0.1.1`） |
| `loom-0.1.1-linux-amd64.tar.gz` 下载校验 | `sha256=eedad8bf15ed80dada44d8c424d22490f392ef00b0cd2efe9af27943e2d21c0f` |
| 解包 `loom version` | `{"version":"0.1.1"}`（版本注入生效） |
| 解包跑 `plugin init --kind db --driver demo` | 生成的 `go.mod` 是 `module example.com/loom-plugin-db-demo` + `require github.com/waylondev/loom/sdk v0.0.0` + 两条接法注释（已发布 `v0.3.0` / 本地 `replace`）；manifest `version: 0.1.0`（插件自己的版本，与宿主版本独立） |

v0.1.0 保留在 Releases 里作为历史版本，但**不建议再使用**：它的 `plugin init` 会产出不可用的 SDK 路径。

### 8.27 两条版本轴定稿 + 外部作者路径进 CI（ADR-057）

- **ADR-057**（`docs/02-architecture.md`）把 SDK 的两个"版本"彻底分开：`sdk/vX.Y.Z` 是 **module 版本**（只标识"`go get` 拿到哪份代码"），`types.SDKVersion`（现 `0.2.0`，写进 manifest `sdkVersion`）是 **协议版本**（宿主在握手时**精确比对**，不等即 `SDK_VERSION_MISMATCH` / exit 4）。协议版本只在 wire 可见面变化时 bump，且须宿主 + 全部第一方插件同批发布并先写 ADR；改注释、内部 helper 只动 module 版本。同步写进 04 §8、07 §3、CHANGELOG。
- **CI 新增 `plugin-scaffold-external`**：`fetch-depth: 0` 后取 `git tag --list 'sdk/v*' --sort=-v:refname | head -1` 作为 SDK module 版本，`plugin init` 生成骨架 → `go mod edit -require=...@<tag>` → `go mod tidy` → `plugin build` → `plugin check --strict` → 骨架 `go test`。**不 replace 本机 sdk**，走 `proxy.golang.org`。仓库里没有任何 `sdk/v*` tag 时该 job 直接失败并出 annotation（因为那意味着外部作者无处可 `go get`）。
- **实测（run `46372865807` 之后的 `c464440`，八 job 全绿）**：new job `plugin scaffold (external: published sdk tag) => success`。这条证据的意义：**外部作者路径不再靠手工验收**——之前 09 §8.25 的 `go get` 是 `GOPROXY=direct` 在本机做的，而本机与 VM 都连不上 `proxy.golang.org`；现在由 GitHub 的 runner 走默认代理取回已发布 `sdk/v0.3.0` 并完整构建，证明"tag + module 声明 + 代理收录"三者对齐。
- **`GOSUMDB=off` 的口径**：只在新 tag 收录延迟时避免抖动；该 job 验的是"取得到、编得过"，供应链校验不是它的职责（`lint` 的 `govulncheck` 与 go.sum 由其余 job 负责）。
- **踩坑记录（值得写下来）**：第一次提交的 job `name:` 写成 `plugin scaffold (external: published sdk tag)` —— 裸的 `": "` 让 YAML 把 `name` 当成 mapping，**整个 workflow 文件失效**。表现极具迷惑性：push 后 run 存在但 `conclusion=failure`、`jobs` 接口 `total_count=0`、没有任何 step 日志（日志本身也要 token 才读得到）。判断手势：**"run 失败但零 job" = 工作流文件解析失败，不是代码挂了**。修法是给 `name` 加引号；同批把 `ci.yml` 的行尾统一成 CRLF 并本地 `yaml.safe_load` 验证六个 job 键名。

### 8.28 能力面补宽 + Kafka/MQTT 真后端进 CI（2026-11-30）

09 §8.3 的"补充"原来列了四条"能力面窄于成熟客户端"。本轮把其中能由**纯插件增量**消掉的部分做掉，其余明确留白——按 §8.2 的口径，这些都不需要宿主改动，因此**不是契约变更**（信封字段、退出码、错误码集合均未变；新增的是 `capabilities` 集合里的能力名，ADR-057 已把"能力名集合"归为协议可见面，但**增加**能力不构成破坏性变化，故 `types.SDKVersion` 仍 `0.2.0`）。

| 插件 | 新增能力 | 语义要点 |
|---|---|---|
| `db-redis`（0.3.0） | `db.scan` | `SCAN` 游标分批，游标与 `count`（1..1000，默认 100）都由调用方控制；返回 `cursor`/`keys`/`count`/`done`——"遍历全库"靠循环调用完成，插件不做无界收集 |
| `db-redis` | `db.pipeline` | 多行命令一次往返（`pipe.Do` + `Exec`），逐条回 `index`/`command`/`ok`/`value`/`error` + `count`/`failed`；**单条命令的错误不上升为整批失败**，只有网络层错误才整批 `CONNECT_FAILED` |
| `mq-kafka`（0.2.0） | `mq.partitions` | `ReadPartitions` → `partition`/`leader`/`replicas` + `count` |
| `mq-kafka` | `mq.offsets` | 逐分区 `ReadFirstOffset`/`ReadLastOffset` → `first`/`last`/`available`（空分区 `available=0`，不把 `last-first` 当成条数） |
| `mq-mqtt`（0.2.0） | `mq.publish` 的 `retain`（布尔） | MQTT 没有历史回放，retained 是"先发布、后订阅"能读到消息的唯一手段；也让 e2e 能诚实地复用真实流程而不是给插件开测试口 |
| `file-sftp`（0.2.1） | `file.stat` / `file.rename` / `file.mkdir` / `file.chmod` | 全部走库原语（`Stat`/`Rename`/`MkdirAll`/`Chmod`）；`rename` 的 `from`/`to` **两侧都声明 root 边界**（ADR-045 的"一条能力多边界参数"），宿主仍先判越界（L2 先于 L3） |

**顺带修掉一个真 bug（I4 / N16）**：连接阶段的失败走的是 `session.go` 里 `failed(connectCode(err), err.Error())`——`types.PluginError.Error()` 是**线协议文本** `<CODE>: <message>`，于是信封 `error.message` 里带着 `CONNECT_FAILED: ` 前缀，而 `Invoke` 路径（`typesMsg`）是干净的。同一条命令"连不上"和"连上但语句错"两种失败的消息形态不一致，agent 侧会拿不到纯粹的驱动原文。改为 `typesMsg(err)`，并在 `hardening_test.go` 的 `TestPluginErrorCodeSurvivesRPC` 加断言：`message` 不得以 `CONNECT_FAILED: ` 开头。这条不是行为"新增"，是**实现向 03 §2 的既有条款收敛**，不需要 ADR。

同批订正 `mq-mqtt` 的 N16 违例：三处 `mqtt connect failed / publish failed / subscribe failed` 是"只有结论没有原因"的壳，改为原样转述客户端错误（`connErrText(token.Error())`）；只有客户端不给错误详情时，才输出明说"没有详情"的那一句。

**真后端 e2e**：新增 `scripts/acceptance-mq.sh <kafka|mqtt>` 与 CI job `e2e-mq`（Kafka 用 `apache/kafka:3.9.0` KRaft 单节点 services；Mosquitto 因 2.x 默认 `allow_anonymous false` 且 services 不能覆盖 entrypoint，改为 `docker run` + 容器内生成匿名配置（不挂载配置文件，避免 CRLF 被当成指令值的一部分），等端口就绪）。断言链与 DB 那条同形：发布 → 回环消费（base64 载荷逐字对账）→ Kafka 分区/首末 offset → 连不上 → exit 5 且原文含 `refused` → 协议契约（`exit_code` 恒等、首键 `envelope_version`、`instance`/`plugin` 定位、stdout 单行）。

**边界（不包装成"已全绿"）**：

- 本机是 Windows 且**没有 docker**，VM 也没有：`acceptance-mq.sh` 只能在 CI runner 上真跑。真跑证据是 run `46385461793`（commit `0cfce35`）：`e2e-mq` 的 7 个 step 全绿（Kafka 与 MQTT 各 9~10 条断言），整条 workflow 九 job 全绿。
- Oracle 的真实服务端仍缺（06 §4.6 已明说不引入 Oracle 驱动依赖之外的假设，e2e 需要授权镜像）；`db.pubsub`、Kafka 显式 `commit`、SFTP `readlink`/`symlink` 仍在留白清单里。
- 新增能力是"库原语直译"，没有一条越过 §6.1 薄包装的三类映射；`db.pipeline` 进 `write_capabilities`（审计保守分类，与"单条命令是否只读"无关）。
### 8.29 真后端 e2e 揪出的三个出参 bug（Kafka / MQTT）

`e2e-mq` 上线第一轮就红了，而且**红得有价值**：三个"单测永远抓不到"的缺陷同时暴露。它们共同的前提是"结果必须真的上 wire"——单测里 `map[string]any` 直接断言，不经过 gob 编码，所以一直绿。

| 现象（CI 里看到的） | 真实原因 | 修法 |
|---|---|---|
| `mq.publish` → `[6] Not Leader For Partition` | topic 不存在，靠 broker 自动创建，创建与 leader 选举和首次 produce 撞在一起（元数据是旧的） | CI 先用 `kafka-topics.sh --create --if-not-exists` 显式建 1 分区 topic，再跑验收 |
| `mq.consume` / `mq.partitions` → `reading body unexpected EOF`（GENERIC） | 出参里塞了结构体：`timestamp: m.Time`（`time.Time`）、`leader: p.Leader`（`kafka.Broker`）。gob **编码端**失败，插件进程的 RPC 连接被拆，宿主只看到 EOF——错误文本与真实原因**毫无关系** | 新增 `messageOut` / `partitionOut` 映射：时间戳给 `RFC3339Nano` 字符串，`leader` 取 `Leader.ID` |
| MQTT 侧同样会中的一枪（尚未跑到） | `mq-mqtt` 的 consume 出参也写了 `timestamp: time.Now().UTC()` | 同批改成 RFC3339Nano 字符串 |

**怎么读到这些证据的**：CI job 日志要 token（403 不可读），能读的只有 check-run annotations。第一轮 annotation 里只有"哪条断言失败 + 信封原文"，看不出 gob 原因；于是改了 `acceptance-mq.sh` 的 `assert`——**保留被测命令的 stderr，失败时一并写进 `::error::` annotation**。第二轮的 annotation 里就直接出现了 `rpc: gob error encoding body: gob: type not registered for interface: time.Time`。这条件值得记住：**在没有日志权限时，把 stderr 挤进 annotation 是唯一的取证通道。**

补的测试（钉住"结果是 JSON 友好值"，而不是等 CI 才发现）：`plugins/mq-kafka` 的 `TestMessageOutIsWireSafe` / `TestPartitionOutUsesBrokerID`，两者都过一遍 `assertWireSafe`（字段只允许标量/容器，出现结构体即失败）。之所以留在插件 module 而不是宿主：这是"映射到信封形状"的职责，落在插件层才符合 §6.1.1 的三层归属。


**闭环证据**：run `46385461793`（commit `0cfce35`）里 `e2e real brokers (kafka / mqtt)` 的两个验收 step 全绿——kafka: publish（partition 0 / 真实 offset）→ consume 的 base64 载荷逐字对上 → partitions `count=1` → offsets `available≥1` → 连不上 exit 5 且原文含 `refused`、message 无 code 前缀 → 信封三项契约；mqtt: retained publish → consume 回读 → 同样的错误原文与契约断言。同一条 run 的其余八个 job 也全绿。
**边界**：	ypes.Canonical 仍然**不翻译 struct**（这是刻意设计：翻译会掩盖插件一侧的类型错误，见 04 §4.2）。所以新增能力时，"库返回的结构体要自己拆成标量"是一条必须记住的规则，只能靠 04 的条款 + 插件测试守，SDK 不兜底。
### 8.30 v0.1.2 发布：把"能力面补宽 + 真后端 e2e"发出去

v0.1.1 之后的两批改动（09 §8.28 能力面、§8.29 出参 bug）都属于"用户拿到的二进制要变"的范畴，所以按 07 §3.2 发第二版。

| 项 | 结果 |
|---|---|
| 前置门禁 | commit `54aad70` 的 `ci.yml` 九 job 全绿（run `46388722596`，含 `e2e-backends` 与 `e2e-mq`） |
| tag | `v0.1.2`（注解 tag `ff633aa` → commit `54aad70`） |
| 发布流水线 | `release.yml` run `46389476710`：5 档 package + publish 全绿 |
| 产物 | <https://github.com/waylondev/loom/releases/tag/v0.1.2>：darwin/amd64 62,080,277 B、darwin/arm64 57,501,828 B、linux/amd64 61,034,648 B、linux/arm64 55,191,985 B、windows/amd64 62,522,245 B、`SHA256SUMS.txt` 483 B |
| 下载复核 | windows/amd64 实下载 → `sha256=e1bfca29577fdaf7fc97fdf3f09b76aaefbb27e3ba741eaf81fcd5b8c9a8e64e`，与 `SHA256SUMS.txt` 逐字一致 |
| 解包自检 | `loom version` → `{"version":"0.1.2"}`；`loom init` 正常建 home；包内 10 个插件齐全（`loom-plugin-db-redis` / `mq-kafka` / `mq-mqtt` / `file-sftp` …） |
| 新能力随包生效 | `loom schema`（带 `--plugin-dir`）里出现 `file.stat` / `file.mkdir` / `file.chmod` / `file.rename`，且 `file.rename` 的 `boundaries` 是 `from` 与 `to` **两条**——正是 §8.28 新增的那批 |
| 语义版本口径 | 只加能力与修复 ⇒ 次版本（07 §4）；SDK 导出面未变，`sdk/v0.3.0` 仍是当前可 `go get` 的 tag（ADR-057：不随宿主版本走） |

**下载侧的坑（值得记）**：`github.com:443` 在本环境持续抖动——windows 资产前三次 `curl` 分别 `Connection reset` 与超时，第 4 次才拿到完整的 62 MB；`Invoke-WebRequest` 更早就断在传输层。所以"release 发布成功"**不等于**"用户能下载到"，复核必须真下载 + 校验 sha256，别只信 API 里的资产列表。

### 8.31 SFTP 真服务端覆盖：`e2e-file` + `scripts/acceptance-file.sh`

v0.1.2 把 `file` 的能力面补宽（`file.stat` / `file.rename` / `file.mkdir` / `file.chmod`）时，这四条只有单测——
单测里的"真实 SSH 服务端"是**进程内**起的（`x/crypto/ssh` + `pkg/sftp` 的 server 端），它证明协议实现正确，
但证明不了"外来的真 sshd 也吃同一套参数"。缺口的形状与 §8.18 完全一样：不是能力不够，是没有服务。

| 项 | 内容 |
|---|---|
| CI job | `e2e-file`（`ci.yml`）：`docker run` 起 `atmoz/sftp:alpine`（真 sshd），端口 2222；不用 `services` 是因为该镜像靠 entrypoint 参数建账号（`loom:loompass:::upload`），`services` 不能覆盖 `command` |
| 脚本 | `scripts/acceptance-file.sh`：写 → 分块读（`max_bytes` / `offset`）→ `stat` → `mkdir` → `chmod` → `rename` → root 边界（含 `rename` 的 `to` 侧）→ 连不上 / 密码错原文 → 协议契约（`envelope_version` 首键、`exit_code` 恒等、instance/plugin 定位、stdout 单行） |
| 同批修复 | `file.list` / `file.stat` 的 `mod_time` 原为 `time.Time`，gob 编码端失败（宿主只见 `reading body unexpected EOF`），且与 `output_schemas` 声明的 `string` 不符；现为 RFC3339Nano 字符串，并补 `assertGobSafe`（gob 能编码 == 能跨 RPC）与进程内真 sshd 的 `TestStructureOpsOnRealServer`（`file-sftp` 0.2.1） |

**三次真跑（每次红都改掉了真问题，不是"写完就绿"）**

| run | 结果 | 揪出 |
|---|---|---|
| `46398649609` | 红（9/10 job 绿，`e2e-file` 红） | 插件**路径语义**：全部能力在真 sshd 上报 `file does not exist` / `permission denied` |
| `46399864706` | 红（同上） | 只剩两条**脚本自查错**：写的是 10 字节却断言 `affected:11`；把 `rename` 的 `{}` 出参当成 stat 结果来断言 |
| `46401497119` | **绿**（10 job 全绿，含 `e2e-file` 与 `e2e-backends`） | — |

**根因（真 bug，不是环境问题）**：SFTP 的请求路径由服务端按**会话初始目录**解释，`root` 只是我们对 instance 的边界声明。
插件原来只发 `root` 内相对路径，隐含假设"cwd 就是 root"——单测的进程内服务端恰好把 working dir 设成 root，所以这个假设从未被证伪。
`atmoz/sftp` 把用户 `chroot` 到 `/home/loom`，会话里 `cwd = "/"`，相对路径于是落到了 jail 根：写 `sub/hello.txt` 落在 `/`（`file does not exist`）、
`mkdir sub` 落在 `/`（`permission denied`）。这正是"只有真服务端才会炸"的那类缺口。

修法：`Connect` 用 `Getwd()` 取会话 cwd（取不到 fail-closed，不猜），`remotePrefix(cwd, root)` 算出"cwd → root"前缀
（root 在 cwd 之下 → 相对；恒等 → 空；不在其下 → 回退绝对路径），`rel()` 在边界校验之后 `path.Join(prefix, rel)`。
回归测试：`TestRemotePrefix`（四种关系）+ `TestSFTPRootIsSubdirOfSessionCwd`（root 是 cwd 子目录时的写/读落点与越界拒绝）。
验收侧相应把 `root` 改成 jail 内视角的 `/upload`。

**顺带被真后端验证的**：同一次绿 run 里 `e2e-backends` 的 redis 模式新增 section 5——`db.scan` 按 cursor 循环读满 100 键
（SCAN 允许重复返回，按唯一键计数）、`db.pipeline` 的 `count` / `failed` / 逐条 `index`、"单条坏命令不拖垮整批"。
这三条此前只有单测。

**诚实边界**：本机（Windows）与云主机均无 Docker，`acceptance-file.sh` **只在 CI runner 上真跑**；
脚本与 job 的语法已本地校验，结论以 CI 运行结果为准（与 §8.18 同一口径，不把"脚本写好了"当成"跑过了"）。

### 8.32 文档状态列机械化：`TestDocsBackendStatus`

**问题**：同一件事（"哪个后端有真实闭环"）在本仓出现过至少四处表达——README 能力表、README 里程碑、
09 §1 里程碑、09 §5 表、09 §7 缺口表。v0.1.2 把 Kafka / MQTT / MySQL 接进 CI 后，四处里有两处没跟上，
于是外部审计者按文档得出"可信任链路只有三条"的结论，而仓库里其实已有五条。这不是文案问题，是 DRY 失效。

**决策**：状态列降级为**指针**，事实源只有两处——09 的实跑记录（§5 / §8.x）与 `ci.yml` 的 job 存在性。
新增 `internal/cli` 的 `TestDocsBackendStatus`，只断言可按文件系统与 YAML 直接判定的四件事：

1. `ci.yml` 的每个 job 必须出现在 07 §3.1 的 job 表（新增 CI job 必须同时写进门禁文档）；
2. `e2e-backends` 存在 ⇒ README 与 09 §5 的 `db-mysql` / `db-redis` 行必须引用该 job，且不得再写"待服务环境"；
3. `e2e-mq` 存在 ⇒ `mq-kafka` / `mq-mqtt` 行同理；`e2e-file` 存在 ⇒ `file-sftp` 行必须引用 `e2e-file`，且 09 必须有 §8.31（禁止悬空引用）；`e2e-mq-security` 存在 ⇒ 09 必须有 §8.38（同理）；
4. 文档里"N 个插件 module"/"构建 N 个插件"的数字必须等于磁盘上 `plugins/*/go.mod` 的真实数量。

**边界**：只挡机械漂移（job 增删、计数、状态措辞），不判断文案好坏；能力面的语义判断仍由 09 §5 的口径说明承担。

### 8.33 Oracle 真服务端接入：`e2e-oracle`（真跑绿：`46425102003`）

**为什么以前没做**：Oracle 的免费路径都要授权（OCI Always Free 需账号与审批），而"不自研、不 mock"的原则
不允许用替身冒充真实服务端（04 §4.4）。解法是换供应商而不是降标准：`gvenzl/oracle-free:23-slim` 是
**真的 Oracle Database Free**，容器化后免账号、免审批，Docker Hub 公开镜像。

**接入方式**：`ci.yml` 的 `e2e-oracle` job 用 `docker run`（不是 `services`）——原因与 `e2e-file` 相同：
`services` 的健康检查只能看端口/TCP，而 Oracle 的"端口已开"早于"实例可查询"（listener 先起，PDB 还没 open）。
所以 job 只等 TCP，可由脚本自己判的就绪判断留给脚本：`acceptance-backend.sh` 的 1.x 循环用
`SELECT 1 AS one FROM DUAL` 探活，每 5s 一次、最多 60 次（≤300s），首个成功即判定就绪并打印第几次探测成功。
`timeout-minutes: 25` 是上限裁决（拉镜像 + 实例 bootstrap 通常 3–8 分钟），失败时打印 `docker logs loom-oracle`。

**脚本分支要点**（`scripts/acceptance-backend.sh oracle`，DSN 走 `ORA_DSN`）：

| 段 | Oracle 口径 | 与 PG/MySQL 的差异 |
|---|---|---|
| 2 读 | `SELECT 1 AS one FROM DUAL` → `row_count:1`；空结果集 → `"rows":[]` | 无 `FROM` 省略式，必须有 `DUAL` |
| 3 写 | `CREATE TABLE loom_ci (id NUMBER PRIMARY KEY, note VARCHAR2(50))` → `INSERT` → `COUNT(*)` 读回 | 类型名是 `NUMBER`/`VARCHAR2`，不是 `INT`/`VARCHAR` |
| 3 预处理 | 建表前 `DROP TABLE loom_ci`，**失败即忽略** | Oracle 无 `DROP TABLE IF EXISTS`，只能"清理失败当正常"（表本来就不存在） |
| 4 错误原文 | `SELECT * FROM loom_no_such_table` → 断言含 `exist` 且 `"ok":false` | 同口径：驱动原文不改写、错误由 `code` 分类 |
| 6 契约 | `PROBE_SQL` 同样用 `DUAL` 形式 | 探针必须真能跑通，否则 6.1 的 exit_code 恒等断言失去意义 |
| 7 清理 | `DROP TABLE loom_ci`（断言 `"ok":true`） | 有预处理兜底，这里要求真的成功 |

**首次真跑（`46417733583`，10/11 job 绿）**：Oracle 的读/写/错误原文/契约全部通过，只倒在 3.4——
断言写的是 `"rows":[[1]]`，实际是 `"rows":[["1"]]`：**go-ora 把 `NUMBER` 以字符串呈现**（保留 38 位精度，
不转 float 以免丢精度）。这不是缺陷，是"结果值保持驱动表示"的一致行为；错的是断言把验收绑在了数值类型上。
修法：3.4 改为按主键取回写入的字符串列（`SELECT note FROM loom_ci WHERE id = 1` → `[["hello"]]`），
PG/MySQL/Oracle 三后端同一口径——"数据真的落库"由**取回写入的那一列**证明，而不是由 `COUNT(*)` 的类型证明。

**复跑绿（`46425102003`，十一 job 全绿）**：修完后 Oracle 与 PG/MySQL 同口径通过，Oracle 由此**闭环**——
它是最后一个没有真实服务端背书的插件。这也回答了那个一直没有答案的问题："Oracle 要不要授权环境"：
不需要，`gvenzl/oracle-free` 是真 Oracle Database Free 的容器分发，比 OCI Always Free 少一层审批。

**取证备忘（下次 CI 红了先看这里）**：job 日志下载需要 token（匿名 API 403），但脚本的 `bad()` 在
`GITHUB_ACTIONS` 下会发 `::error title=…::…`，GitHub 把它落成 **check-run annotation**，
`GET /repos/{owner}/{repo}/check-runs/{id}/annotations` **匿名可读**——上一次就是靠它拿到
`missing '"rows":[[1]]' | {...}` 这行原文，才定位到 `NUMBER` 的表示问题。以后排查 CI 失败先走这条路。

**诚实边界**：与 §8.31 同一口径——本机与云主机均无 Docker，脚本**只在 CI runner 上真跑**；
job 与脚本的语法已在本地校验（`bash -n` 于云主机、`ci.yml` 由新增的 `TestCIWorkflowIsValidYAML` 用 yaml.v3 真解析）。
**在首次绿 run 出现之前，Oracle 一律按"未闭环"计**（§5 / §7 #1 的措辞即按此写），不把"接好了"当成"跑过了"。
真跑失败时按以下顺序取证：① `docker logs loom-oracle` 里是否 `Database is ready to use`；② 脚本 1.x 的探测输出
（区分"实例没起来"与"DSN 写错"）；③ 若 3.2 的 `CREATE TABLE` 失败，先看 `loom_ci` 是否残留自上一次失败的 run。

### 8.34 审计留存定案：`audit export` 逐字节副本 + 自证（ADR-058）

**问题**：05 §4.3 一直写"轮转未实现"，读起来像待办；但真做轮转要先发明"段锚点 / 重签名"协议，
否则删段即断链。审计的价值恰恰是"事后可检测"，把它做成一堆看起来像审计、其实验不了的 JSON 行，
比不做更糟。

**决策**（ADR-058）：把生命周期与权限分开——loom 只保证**完整导出 + 链尾可校验**，删除/轮转/汇聚归外部工具。

**实现**：`loom audit export --out <path>`（`internal/cli/auditcmd.go`）。

| 事项 | 口径 | 判据 |
|---|---|---|
| 副本内容 | **逐字节**复制，不裁剪/不过滤/不重排/不重签 | `TestAuditExportByteIdentical` 断言 `src == dst` 字节相等 |
| 可重放校验 | 副本脱离原路径仍可 `audit verify` | 同上：对副本新建 Store 后 `Verify()` → 2 条、无错 |
| 自证字段 | `records` / `bytes` / `sha256` / `first_hash` / `last_hash` / `chain_valid` / `chain_bad_line` | 信封断言 |
| 原子落盘 | 临时文件 + `rename`；`0600`（POSIX） | 权限断言只在非 Windows 生效（Windows 的 `os.Chmod` 只保证只读位） |
| 空链 | 无审计文件 → 导出 0 记录 0 字节的空副本，**不算错误** | `TestAuditExportMissingSource` |
| 自身覆盖 | `--out == 审计文件` → `USAGE` 退出，原件必须完好 | `TestAuditExportRejectsSelf` |
| 缺参 | 缺 `--out` → `USAGE` | `TestAuditExportRequiresOut` |

**没做什么（明确）**：不做 `--since/--until` 过滤（会让副本 `prev_hash` 断在窗口边界、从此无法自证；
要过滤用 `jq` 读副本）；不做保留上限（05 §4.3 已写明"磁盘管理是使用者责任"）；不内置 OTel 推送
（宿主不变成网络客户端，旁路由外部采集器读副本）。

**真跑**：本地 `go test ./internal/cli -run TestAuditExport` 全绿（Windows）。

### 8.35 v0.1.3 发布：`file` 修复 + 后端覆盖闭环

**顺序**（07 §3.2 的口径：先 main 绿，再打 tag，`release.yml` 由 tag 触发）：

| 步骤 | 事实 | 证据 |
|---|---|---|
| main 绿（含 `e2e-oracle`） | ci run `46425102003`（`6e49071`）：十一 job 全绿 | API `actions/runs/46425102003` |
| 发版提交（状态收口 + CHANGELOG 归并 + README 安装段切版本） | ci run `46428706806`（`cb56315`）：success | API `actions/runs/46428706806` |
| 打 tag 并推 | `v0.1.3` → `cb56315`（annotated） | `git tag --list 'v0.1.*'` = v0.1.0…v0.1.3 |
| release 产物 | run `46429719715`：success；Release `v0.1.3` 六件产物（linux/darwin × amd64/arm64、windows-amd64、`SHA256SUMS.txt`） | API `releases/latest` |

**内容边界**（读者视角）：这一版没有新增能力，只有三类东西——
① 一个**真 bug 修复**（`file` 的路径语义，v0.1.2 在真 sshd 上全部能力不可用）；
② **后端覆盖闭环**（Oracle 进 CI 并真跑绿，此前 "Oracle 需授权环境" 的结论作废）；
③ 契约补全（`audit export` + ADR-058、CI YAML 门禁、状态列机械化）。
`envelope_version` 未变（无破坏性形状变更，ADR-050 / 03 §6）。

**产物自检（实机，不是"打包成功"就算过）**：把 `loom-0.1.3-windows-amd64.tar.gz` 下下来解开，在干净 `LOOM_HOME` 里跑一遍——

| 断言 | 实测 |
|---|---|
| 包内容 = 宿主 + 10 个插件 | `loom.exe` 6.85 MB（I9 < 10 MB）、`plugins/loom-plugin-*.exe` 10 个 + `INSTALL.txt` |
| 版本口径 | `loom version` → `{"version":"0.1.3", "envelope_version":1}`，进程码 0 |
| 插件自述可读 | `loom status` → `app` 实例 `state=ready`、`sdk_compatible=true`、`capabilities=[db.query,db.write,db.schema]` |
| 漂移检测（手工拷入） | 10 个二进制全部被报为 `orphan`，`registry.consistent=false`，warning 明确指出"走 plugin install 让宿主登记哈希" |
| 真实执行 | 建表 → `affected:0`；两条 INSERT → `affected:2`；`SELECT * FROM t` → `columns=[id,v]`、`rows=[[1,"a"],[2,"b"]]` |
| 错误保真 | `SELEC 1` → `ok=false`、`code=GENERIC`、`message="SQL logic error: near \"SELEC\": syntax error (1)"`、退出码 1 |

说明：只覆盖 Windows 包；其余四个平台包是同一 `release.yml` 矩阵产物、同一脚本，但本机无对应平台，**未实跑**——不写成"全部平台已验证"。

**边界**：本机能验证的只有宿主侧（`gofmt` / `vet` / 单测 / golden）；产物由 CI 的 release 矩阵构建，
本地 `dist/` 与根目录旧二进制**不代表** v0.1.3。

### 8.36 redis 完整 acceptance 进 CI（顺带修两个真缺陷）

**起点**：`e2e-backends` 里只有 `acceptance-backend.sh redis`（最小闭环），完整客户端口径的
`acceptance-db.sh redis` 从未在 CI 跑过（09 §7 #5）。第一次接进 CI 就红（run `46546800122`）。

**根因（不是环境，是脚本自己）**：redis 模式在 A4 追加"不可达实例"时，把 `version: 1` / `instances:`
又写了一遍：

```bash
printf '%s\n' 'version: 1' 'instances:' '  bad:' ... >> "$WORK/config.yaml"   # ← 前两行是多余的
```

YAML 出现重复顶层键 → 配置解析失败 → **命令树整体退化成空** → 此后每条命令都是
`unknown command "db" for "loom"`、exit 2。观察到的现象（`command:"loom"`、`instance`/`plugin` 为空、
`BAD_ARGUMENT`）正是这个退化形态，而不是 redis 连接问题。

**怎么定位的**（这两条以后可以直接复用）：

1. job 日志下载要 token，但 **check-run annotation 匿名可读**——脚本的 `bad()` 在 `GITHUB_ACTIONS`
   下发 `::error`（`d26c213`），失败原句就出现在 annotation 里；annotation 每 check-run 只有 **10 条配额**，
   所以诊断时应当聚合成一条而不是逐条发。
2. 本机能跑脚本：Windows 上 Git 自带的 `bash.exe`（`d:\Program Files\Git\bin\bash.exe`）足以跑
   `scripts/acceptance-db.sh`，再用 `miniredis`（db-redis 已有的测试依赖，`StartAddr` 起在 127.0.0.1:6399）
   当真实服务端，**本地复现出同样的 11 条 FAIL**，改成 18 条 PASS。

**顺带抓到的两个真缺陷**：

| 缺陷 | 现象 | 处理 |
|---|---|---|
| 配置非法 → 命令树退化 | 重复键的 config 让所有命令变成 `unknown command "db"`，与"命令不存在"无法区分 | 见 §8.37（新增 `CONFIG_INVALID`） |
| stdout 污染判定竞态 | `TestEchoChaos` 在 macOS runner 偶发判成"成功"：RPC 已返回、yamux 流 0 上的污染字节还没被读走，`StdoutOK` 就下了结论（`46554799963` 的 mac job） | 首修 `726a9bf`（自研客户端的 `stdoutDone`/EOF 排空）随 ADR-085 换 go-plugin 失效；0.5.22 二次修见 §8.89 与 ADR-124（Kill 之前有界排空 + 三平台 `-count=10` 门禁） |

**闭环**：run `46556625973` 十一 job 全绿，`e2e-backends` 现在跑两步——真 `redis:7` 的最小闭环 +
完整 `acceptance-db.sh redis`（18 项断言）。

### 8.37 配置不可解析 → `CONFIG_INVALID`（§7 #13 闭环）

**起点**：§8.36 顺手发现的退化——两份 `version: 1` 的 config 让命令树为空，任何能力命令都被 cobra
判成 `unknown command`，宿主再把它包成 `BAD_ARGUMENT`。语义上这是把**后果**（命令不存在）说成
**原因**，agent 拿到后只会去改调用，而真正要修的是配置。

**定案**（契约变更只有两条）：

1. 新 `error.code = CONFIG_INVALID`，归 **exit 2**（退出码阶梯 0–6 不变：它仍属"输入/环境"那一层，
   不是 GENERIC）。agent 按 code 分流：`CONFIG_INVALID` → 修/看 config；`BAD_ARGUMENT` → 改调用。
2. **命令树在配置非法时仍然为空**（不造"半棵树"）——树由 config 驱动（ADR-041），配置读不出来就没有
   可信的能力目录。修的是**归因**，不是树。

**两条路径都改**（同一根因的两个入口）：

| 入口 | 修复前 | 修复后 |
|---|---|---|
| 建树期（`newRootCmd` 读 config 失败 → cobra 报 unknown command） | `BAD_ARGUMENT` + `unknown command "db" for "loom"` | `CONFIG_INVALID` + `配置文件无法解析（命令树为空，任何能力命令都会表现为未知命令）: <原始解析错误>` |
| 会话期（`newSession` L1 的 `config.Load`、`schema`、`status`） | `BAD_ARGUMENT` + 原始解析错误 | `CONFIG_INVALID` + 原始解析错误 |

元命令（`version` / `init` / `doctor`）不依赖命令树：配置坏掉时照常可用——否则用户连自诊断入口都没有。

**实测**（`internal/cli/config_invalid_test.go`，跑在隔离 `--home`）：

| 用例 | 期望 |
|---|---|
| 重复键 config + `loom db query --instance app --sql "select 1"` | exit 2、`error.code=CONFIG_INVALID`、message 点明配置根因、**不出现** `unknown command`、信封 `exit_code` 与进程码恒等 |
| 同一坏 config + `loom version` / `loom schema` | `version` exit 0 照常；`schema` exit 2 + `CONFIG_INVALID` |
| 正常 config + `loom db qery`（真拼错） | exit 2 + `BAD_ARGUMENT`（两件事不合并） |
| 坏 config + `--config` 显式指向坏文件 | 同上 `CONFIG_INVALID`（`envFromArgs` 同一路径） |

### 8.38 `SASL_SSL` 与 MQTT 凭据的真实验证：`e2e-mq-security`

**起点**：§7 #8 一直写着"SASL（PLAIN / SCRAM）+ TLS 已实现，托管实例（SASL_SSL）未接"。单测只证明
`buildDialer` 拼得对，不证明**真 broker 认这个拼法**——握手、机制协商、证书链校验都在服务端才见分晓。

**为什么不接厂商托管实例**：Aiven Free / Confluent / HiveMQ Cloud 都要账号与凭据，凭据进不了公开仓库的
CI（也不该进）。结论是**把 SASL_SSL 服务端自己起出来**：安全形态是可复现配置，不是某个厂商的特权。

**新 job**（`e2e-mq-security`，第十二个 job）：`docker run` 起 `apache/kafka:3.9.0`，同时开
`PLAINTEXT://127.0.0.1:9092` 与 `SASLSSL://127.0.0.1:9094`（`listener.security.protocol.map` 里
`SASLSSL:SASL_SSL`）；CA 与 broker 证书由 `openssl` 在 runner 上现生成（SAN 必须是 `IP:127.0.0.1`，
Go 客户端按 IP 校验主机名），`cat broker.crt broker.key > broker.pem` 直接给 `PEM` 型 keystore/truststore。
MQTT 侧起 `eclipse-mosquitto:2`，`password_file` + `allow_anonymous=false`。

**五个 Kafka 实例 = 五条结论**（`acceptance-mq.sh kafka-sasl`）：

| 实例 | 断言 |
|---|---|
| `app` | TLS 握手 + PLAIN 认证 → publish / consume 回环逐字对账 / partitions / 协议契约 |
| `scram` | 只存在于 broker SCRAM 存储、**不在** JAAS PLAIN 列表里的用户，走 `SCRAM-SHA-256` 完成同一套回环（独立 topic，从 offset 0 起） |
| `no-ca` | `tls: true` 但无 `tls_ca` → 必须 x509 失败（原文进信封） |
| `bad-pass` | 错密码 → 认证失败原文 |
| `plain-as-scram` | SCRAM 用户配成 `sasl_mechanism: plain` → 认证失败原文（机制串用不能被静默容忍） |

**三个 MQTT 实例**（`acceptance-mq.sh mqtt-auth`）：`app`（`username`/`password` 发布 → 回读）、
`bad-pass`（认证失败原文）、`anon`（不给凭据 → 被 `allow_anonymous=false` 拒）。

**这一轮踩到的四个坑**（都是真跑出来的，不是预判）：

1. `apache/kafka` 镜像自带的 `configure` 在 KRaft + SSL 下死 `!1: unbound variable` → 放弃 env 配置，
   改为挂完整 `server.properties` + `--entrypoint kafka-server-start.sh`，并先 `kafka-storage.sh format`。
2. `Could not find a 'KafkaServer' or 'saslssl.KafkaServer' entry in the JAAS configuration` → broker 要
   **listener 级** `listener.name.saslssl.*.sasl.jaas.config`（全局那份不满足），且监听器名只能是
   `SASLSSL`（`SASL_SSL` 里的下划线在 `listener.name.<name>.*` 里有歧义）。
3. SCRAM 回环断言错：配了组时入参 `--offset` 被组位置覆盖，读回的是别的消息 → SCRAM 用独立 topic。
4. MQTT 步 `chmod ... Operation not permitted`：`password_file` 是容器内 root 建的，runner 普通用户改不了
   → 生成与 `chmod 644` 一起放进容器内 `sh -c` 执行。

**结果**：run `46571633341`（`97402cd`）**十二 job 全绿**。取证手段同 §8.36：job 日志要 token，
check-run annotation 匿名可读（配额约 10 条/check-run，失败聚合成一条并附 setup log）。

**仍然没验的**：厂商托管实例本身（凭据问题，非工程缺口）；`mq-mqtt` 的 TLS——插件只认 `tcp://`/`ssl://`
且用系统根，**没有** `tls_ca` 参数，自签 CA 形态下只能验凭据。补 TLS/CA 属能力扩展，不在这轮做。

### 8.39 游标续读的真翻页：`kafka-paging`（§7 #2 闭环，顺带修一个真缺陷）

**起点**：§7 #2 一直写着"`next_offset` 的纯函数单测已绿，但没在真 broker 上把一批批翻页读全"。
游标是 Agent 唯一的长消费手段（一次性有界 + 续读），它只在单测里成立、不在真 broker 上成立，就等于
契约没有交付。要验它，需要一条**只有自己发的消息**的 topic，否则读回的第一批会混进别步的载荷。

**设计**（`acceptance-mq.sh kafka-paging`，CI 预建 `loom-ci-paging`）：

- 实例不带 `group`：位置完全由入参 `offset` 决定，才能验"`next_offset` 就是下一批的起点"；
- 顺序发 6 条 `paging-0 … paging-5`，再按 `next_offset` 续读 3 批（`--max-messages 2 --wait 5s`）。

| 断言 | 期望 |
|---|---|
| 3.2.0–3.2.2 每批载荷 | 第 N 批恰好是 `paging-2N`、`paging-2N+1`，顺序不乱 |
| 3.2.0–3.2.2 游标 | `next_offset` 恒等于本批最后一条 offset +1（0→2→4→6） |
| 3.2.5 总量 | 三轮合计 6 条，每条只出现一次（无重读、无漏读） |
| 3.2.6 空批 | `messages: []` + `next_offset` 原样回显起点（不倒退、不跳） |
| 3.2.7 起点语义 | 不给 `offset` 时起点是分区最早一条（`paging-0`） |

**踩到的两个坑（都是真跑出来的）**：

1. 首跑（`46577872456`）红在 3.2.0：复用通用的 `loom-ci-kafka-paging` topic，里面已有前一步发的
   `hello-kafka-paging`，`offset 0` 不是 `paging-0`——那条断言实际在验"别步有没有污染"。
   改为独立 topic，且翻页模式不再跑通用 publish。
2. 改完仍红（`46578487374`）：`--offset 2` 读回的仍是 offset 0、1。根因是 **kafka-go 的
   `ReaderConfig.StartOffset` 只对消费组生效**，无组的单分区直读完全忽略它——插件把 `--offset`
   传给了 `StartOffset`，于是游标"看起来生效、实际每批都从头读"。这是**能力契约被静默违背**：
   Agent 照 `next_offset` 续读会无限重复同一批。修法是建 Reader 后显式 `r.SetOffset(*offset)`
   （仅无组时；组消费仍归 broker 组位置），插件升 **0.2.1**。

**结果**：run `46579157688`（`e2218e9`）**十二 job 全绿**，翻页 5 条断言全过。

**仍然没验的**：组消费的翻页——位置归 broker 上的 committed offset，入参 `offset` 只是 fallback，
这是 kafka-go 既有语义，不在本轮改写（§7 #2 的剩余口径也按这个写）。

### 8.40 v0.1.4 发布：错误归因补齐 + 安全层与游标真验

**这一版的性质**：没有加任何新能力，三条主线都是把**已承诺的契约**从"单测成立"推到"真环境成立"——
① 配置不可解析时的归因（`CONFIG_INVALID`，§8.37）；② Kafka `SASL_SSL` 与 MQTT 凭据（`e2e-mq-security`，§8.38）；
③ 游标续读的真翻页（`kafka-paging`，§8.39，顺带修掉 `--offset` 被静默忽略，`mq-kafka` 0.2.1）。
之所以值得单独发一版：前两条改变的是 Agent 拿到的**错误语义**与**可用后端边界**，第三条是**真缺陷修复**，
三者都不该只活在 main 分支上。

| 项 | 值 |
|---|---|
| tag | `v0.1.4`（annotated `3c797c3` → commit `470da62`，2026-12-01） |
| 发布前 CI | run `46582841931`：十二 job 全绿（含 `e2e-mq-security`、`kafka-paging` 步） |
| release 产物 | run `46583248528`：五个 package job + publish 全 success |
| 资产 | linux/amd64 61,047,246 B、linux/arm64 55,196,306 B、darwin/amd64 62,085,821 B、darwin/arm64 57,508,484 B、windows/amd64 62,533,113 B、`SHA256SUMS.txt` 483 B |
| 完整性 | 下载的 `loom-0.1.4-windows-amd64.tar.gz` 的 SHA-256 = `a11119fa…f7665b`，与 `SHA256SUMS.txt` 逐字一致 |

**产物自检（实机，不只是"打包成功"）**：在干净 `--home` 里解开 windows 包跑一遍——

| 检查 | 结果 |
|---|---|
| 版本口径 | `loom version` → `{"version":"0.1.4"}`，进程码 0，信封首键 `envelope_version` |
| 初始化 | `loom init` 生成 home + `config.yaml` + `plugins/`（`created:true`，exit 0） |
| 包内插件 | `loom plugin list` = **10 个**：`cache-memory` 0.1.0、`db-file` 0.1.0、`db-mysql` 0.1.0、`db-oracle` 0.1.0、`db-postgres` 0.1.0、`db-redis` 0.3.0、`echo-echo` 0.1.0、`file-sftp` 0.2.1、**`mq-kafka` 0.2.1**、`mq-mqtt` 0.2.0 |
| 空 home 的 `status` | `ok:true`、`on_disk:10`、`consistent:false` + 全量 orphan（未在 config 注册时的应有形态，不是错误） |

**发布后仍留在 §7 的项**（这一版没有因此变"全绿"）：#7 单次调用延迟（db-file 冷启动 0.5–1.3s，**已在 §8.41 优化**，`v0.1.5` 起生效：信封 358→245ms）；
#9 审计轮转（ADR-058 已定案：归外部工具）；#11 / #12 能力级 `destructive` 与 `deprecated`（已定案不做）；
#8 的剩余只到"厂商托管实例未接"（需账号）；插件签名仍只到 SHA-256 基线。

### 8.41 §7 #7 单次调用延迟：manifest 两层缓存（实测口径 + A/B）

**为什么先把口径写死**：延迟数字最容易被"哪台机器、跑几次、比的是哪个量"糊弄过去。
本节的口径固定为：同一台机器（Windows 10.0.26200，i5-4210U/4 核，go1.26.11 windows/amd64）、
同一个 `--home`、同一份 config（2 个实例：`app` = `db:file`，`e` = `echo:echo`）、
同一条命令 `loom db query --instance app --sql "select 1 as n"`；
每组 **12 次**，取**中位数**，同时记录两个量：

- `wall`：PowerShell `Measure-Command` 包住整个进程（用户真正感知到的）；
- `envelope`：信封里 `metrics.duration_ms`（宿主自报的会话耗时）。

**先拆开成本**（否则不知道该改哪）：Go 原生计时（10 次均值）——执行一次插件 `validate`
约 **82ms**，对 16.2MB 的插件二进制做 SHA-256 约 **81ms**；`loom version`（只起宿主、不碰插件）
wall 中位数 **246ms**；单次 RPC 拉起插件进程本身约 **100ms**。

**问题定位**：一次 `loom db query` 里 manifest 被读**两次**——`buildCatalog` 聚合命令树一次、
`session.bind` 校验能力声明一次——加上配置里的多个实例，一次调用要为"读一段 JSON"付 2–3 次
进程启动。这与"插件不可信/必须校验"无关：manifest 只是声明数据，真正防篡改的是 spawn 前的
SHA-256（06 §3 / 05 §0 T7）。

**改法（不加能力、不动协议）**：`registry.ReadManifestCached` 加两层缓存，key = 二进制
绝对路径 + `size` + `mtime`：

1. 进程内（`sync.Map`）：同一次调用里 `buildCatalog` 的结果直接被 `bind` 复用；
2. 磁盘（`<home>/cache/manifests/<binary>.json`）：同 size+mtime 的上一次真实 `validate`，
   插件升级/重编译即失效；缓存文件损坏/缺失自动回落真实 `validate`。
   缓存是宿主私有派生数据（删掉只影响一次调用的延迟，不影响语义），**不承担完整性职责**——
   `VerifySHA256` 照旧每次 spawn 前独立执行。

**A/B（同一 home，同一命令，12 次取中位）**：

| 口径 | v0.1.4（改前） | 改后（缓存命中） | 变化 |
|---|---|---|---|
| `wall` 中位 | 723ms（p90 790ms） | 398ms（p90 445ms） | −45% |
| `envelope` 中位 | 358ms（max 447ms） | 245ms（max 284ms） | −32% |
| 改后首次调用（缓存为空，仍付 2 次 `validate`） | — | envelope 约 295ms | 一次性成本 |

**单测（不靠手测守缓存语义）**：`internal/registry/manifest_cache_test.go` 用本地工具链构建一个
只支持 `validate` 的 fake 插件，靠 sidecar 文件数真实进程启动次数：

| 用例 | 断言 |
|---|---|
| `TestReadManifestCached_OneSpawnPerIdentity` | 首次 = 1 次 spawn；进程内复用 = 仍 1 次；清空进程内缓存（磁盘命中）= 仍 1 次 |
| `TestReadManifestCached_InvalidatedByBinaryChange` | 触摸二进制（mtime 前进）= 必须重新 spawn（2 次），旧 manifest 不得顶替 |
| `TestLoadManifestDisk_CorruptFallsBack` | 缓存文件被写成 `{not json` → 回落真实 `validate` 并把缓存覆写为合法载荷 |

**没变的**：宿主启动、插件进程拉起、16MB 二进制 SHA-256 都还在——这三项加起来约 400ms 是
"一次性 CLI + 子进程插件"的结构性成本，不在这条优化项里；要再降就得改进程模型（常驻/复用），
那是 05/06 的边界问题，不在本项。
### 8.42 v0.1.5 发布：单次调用延迟（manifest 两层缓存）

**这一版的性质**：只做一件事——把 §7 #7 从"优化项"改成"已闭环"（实现与口径见 §8.41）。
没有新能力、没有协议变更、没有安全口径变更（`VerifySHA256` 仍每次 spawn 前独立执行）。
单独发一版是为了让"同一台机器上 db 调用的信封耗时"这个用户可感知的指标有可对照的基线。

| 项 | 值 |
|---|---|
| tag | `v0.1.5`（annotated `5811ea8` → commit `7e81381`，2026-12-01） |
| 发布前 CI | run `46609095877`：十二 job 全绿（首跑 `46607832600` 红在 `lint`：`manifest_cache.go` 结构体对齐没 gofmt，修后重跑全绿） |
| release 产物 | run `46610706160`：五个 package job + publish 全 success |
| 资产 | linux/amd64 61,041,511 B、linux/arm64 55,198,793 B、darwin/amd64 62,088,066 B、darwin/arm64 57,508,260 B、windows/amd64 62,537,616 B、`SHA256SUMS.txt` 483 B |
| 完整性 | `loom-0.1.5-windows-amd64.tar.gz` 实测 SHA-256 = `ec46908a…65b861`，与 `SHA256SUMS.txt` 该行逐字一致 |

**产物自检（实机，下载 + 解包 + 干净 home 跑）**：

| 检查 | 结果 |
|---|---|
| 版本口径 | `loom version` → `{"version":"0.1.5"}`，exit 0 |
| 初始化 | `loom init` → `created:true`，生成 home + `config.yaml` + `plugins/` |
| 包内插件 | `plugin list`（`--plugin-dir <包内 plugins>`）= **10 个**，含 `db-file` 0.1.0 / `db-redis` 0.3.0 / `file-sftp` 0.2.1 / `mq-kafka` 0.2.1 / `mq-mqtt` 0.2.0 |
| 登记 + 调用 | `plugin adopt --all` 登记 10 个；`db query --instance app --sql "select 1 as n"` → `{"columns":["n"],"rows":[[1]]}` |
| 新缓存生效 | 调用后 `<home>/cache/manifests/loom-plugin-db-file.exe.json` 出现；连续 5 次信封 303/277/330/282/286ms（首次含冷启动，中位 **286ms**；同机 `v0.1.4` 同命令中位 358ms） |

**发布后仍留在 §7 的项**：#9 审计轮转（ADR-058 定案归外部工具）；#11 / #12（定案不做）；
#8 只剩"厂商托管实例未接"（需账号，非工程缺口）；插件签名仍只到 SHA-256 基线。
#7 已按 §8.41 闭环，剩下的约 400ms 属"一次性 CLI + 子进程插件 + 二进制哈希"的结构性成本。
### 8.43 外部评审对账：进程池 / 帧格式 / 分页契约为什么现在不做

外部评审以"契约先于实现"为名，主张把**进程池 + 长度前缀帧 + `page.cursor`/`has_more`** 列为 P0。
结论：**现在不做**（§7 #14）。这里保留对账过程，是因为它比结论本身更值钱——六条论据里四条是硬事实错误（时间线、分页、帧格式归属、245ms 构成），
一条是把上游协议当宿主私有协议，只剩"审计是否阻塞"是真问题（实测不是）。

**事实层（逐条核过代码与提交历史）**

| 评审说法 | 实际 | 依据 |
|---|---|---|
| "v0.1.5 活跃点：runtime 修 StdoutOK 排空、audit 补读调用" | v0.1.5 只改 manifest 缓存（8 文件：`manifest_cache.go` + 两处调用点 + 文档/版本号）；`726a9bf`（StdoutOK）12-01 09:51、`e519260`（审计读调用）11-30，都早于 v0.1.5 | `git diff --stat ed05861..27fccb9`；`git log` 提交日期 |
| "分页字段不存在（`page.cursor`/`has_more`）" | mq 的 `offset`/`next_offset` 已在真 broker 上翻页验收（3 批 2 条 + 空批游标回显 + 起点语义）；结果体量分页是 `--max-bytes` + `--offset`（ADR-033，`file.open` 的 `offset` 回显） | §8.39（run `46579157688`）；02 §2.x ADR-033 |
| "帧格式缺失，宿主应重构 IPC" | wire 是上游 hashicorp go-plugin v1.7.0：`1|pid|...` 协议行 + net/rpc + yamux；插件侧用官方 `Serve`，宿主是自研客户端**复刻**同一协议，目标写明"插件零改动" | `internal/runtime/runtime.go` 文件头；`sdk/plugin` |
| "245ms 是数量级浪费，没碰 fork/exec" | 分解：宿主启动 246ms、插件进程 82–100ms、16.2MB SHA-256 81ms，其余 rpc/sqlite；哈希是 06 §3 的完整性门槛 | §8.41 成本拆解（Go 原生计时 10 次均值） |
| "StdoutOK 竞态说明必须帧化" | 该竞态是"RPC 先返回、stdout 仍在吐残留"的读取卫生问题；一次性进程模型下排空后判定即闭环（macOS chaos 测已稳定），帧化解决不了上游协议自己的边界 | `726a9bf` 提交说明 |
| "审计可能阻塞主路径" | 同步写但不 fsync、append 一行；`audit.New` 只读尾部 64KB；写失败降级不阻断（只置 `Healthy`） | `internal/audit/audit.go`（`lockedAppend` 无 fsync） |

**设计层：为什么即使事实都成立，也不该现在做**

1. **没有复用面**：`session.runInvoke` 是 `Spawn → InvokeOn → Close`，一条命令一个能力一次调用。
   `chan *worker` 池在这个模型下无处施力；池只对常驻/多调用模式有意义，而那个模式还不存在。
2. **帧化不是宿主内部重构，是兼容性交易**：长度前缀要同时改 SDK 与全部第一方插件，
   直接推翻"插件零改动"这条已承诺的边界（04/06）。任何这类改动必须先写 ADR 说明谁承担代价，
   而不是当成"宿主内部优化"。
3. **命名不是缺口**：把 `next_offset`/`--offset` 改成 `page.cursor`/`has_more` 属于重命名，
   与"只承诺最新版本、不留双形状过渡"（§7 #12）直接冲突——评审同时主张这两件事，是自相矛盾的。
4. **缓存与 wire 无耦合**：manifest 缓存走的是数据路径（命令树 + 能力声明），不碰 RPC；
   "缓存会让未来改帧更贵"不成立。

**触发条件（写死在这里，避免每次都重新辩论）**

- 引入常驻/serve 模式，或单会话真的出现多能力连续调用（复用面出现）；或
- 实测（Linux 与 Windows 各一组，≥50 次冷调用）进程启动 + 哈希占单次调用 **> 50%**。

任一成立，顺序是：先定帧与游标契约（ADR 记录破坏插件零改动的代价）→ 再实现池 →
最后才谈背压/熔断的统一状态机（BUSY / CIRCUIT_OPEN 收敛到 per-plugin 门控）。

**在这之前的 P0**：契约文档与实现的一致性。这一项才是"随每次提交收窄"的东西——
`TestDocsBackendStatus` 这类门禁存在的理由就是把漂移变成红灯，而不是靠人工评审追着版本号跑。

### 8.44 §7 #15 审计降级可观测：`doctor` 补 audit 检查（可测，非重构）

§8.43 的最后一句是"先做契约文档与实现的一致性"。这一节就是**第一处实际漂移的修复**：
`internal/cli/session.go` 的注释写着"打开失败 → 仅 `Healthy` 降级、doctor/审计自检可观测"，
但 `newDoctorCmd` 只查 config / plugin_dir / instance / plugin_files，**没有任何审计项**。
换句话说，"可观测"当时只是一句文档承诺，没有任何东西在验它。

**先复现，再修**

| 场景 | 修复前 | 修复后 |
|---|---|---|
| `audit.jsonl` 被目录占据（追加必失败） | `db query` exit 0、`{columns:["n"],rows:[[1]]}`（降级正确）；`doctor` 五项全 ok，**看不出审计缺记录** | 同上调用结果不变；`doctor` 的 `checks` 出现 `{name:"audit",ok:false,path:…,detail:"audit 存储不可写（调用仍可用，但审计缺记录）: …"}` |
| 审计正常 | — | `{name:"audit",ok:true,path:"<home>/audit.jsonl"}` |

**一个必须记住的坑：`audit.New` 不是可写性探针**

第一版实测就红了：`audit.New(<目录路径>)` 返回 `err=nil`、`Healthy()=true`。
原因是 `New` 只做三件事——`MkdirAll` 父目录、`Lstat` 拒符号链接、`tailHash` 读尾部 64KB；
路径被目录占据时 `os.Open` 打开目录是成功的，`Stat().Size()==0` 直接返回空链尾，于是"看起来健康"。
所以新增 `internal/audit/writable.go` 的 `Writable(path)`：

1. `MkdirAll` 父目录；2. `Lstat` 拒符号链接（与 `New` 同一条安全口径，05 §4.2）；
3. `OpenFile(path, O_CREATE|O_WRONLY|O_APPEND, 0o600)` 后立刻 `Close`。

**只打开不写**是关键：写一条探针记录会污染哈希链（`audit verify` 会把假事件当成真事件），
而打开/关闭足以证明"能创建、能追加"。

**测试（4 个，全绿）**

| 用例 | 断言 |
|---|---|
| `internal/audit` `TestWritable_DirOccupied` | 路径是目录 → `Writable` 必报错（`New` 看不出来的那种） |
| `internal/audit` `TestWritable_OK` | 正常路径 → nil，且落盘文件 `size==0`（探针不写记录） |
| `internal/cli` `TestAuditDegrade_InvokeSurvivesAndDoctorSeesIt` | 端到端：审计不可写时 `db query` exit 0 / `ok:true` / `row_count==1`；`doctor` 的 audit 项 `ok:false` 且 detail 含"不可写"；审计路径仍是目录未被替换 |
| `internal/cli` `TestDoctorAuditCheckOK` | 对照组：审计可写时 audit 项 `ok:true` 且回带 `path`——防止"永远 false"蒙混 |

口径说明：这是**测"路径不可写"，不是测"磁盘满"**。两者对宿主是同一路径（`lockedAppend` 返回错误 → 置 `Healthy=false` 不阻断），
但磁盘满需要真实写满卷，不纳入本机验收；`TestFailClosedOnWriteError`（Store 级，父路径被文件占据）与上表第 3 条共同覆盖"写失败不阻断"。

**边界**：本改动只加观测点，不动审计写入语义——仍然同步写、不 fsync、append 一行、失败降级。
`doctor` 只探测可追加性，不写记录，也不清理任何文件。
### 8.45 §7 #15 之后第二刀：单次调用延迟（`registry.Find` 的 LookPath 惰性化）

§8.41 把 manifest 解析的成本拿掉了（信封 358 → 245ms），但"245ms 里还剩什么"当时只有粗口径。
这一节先插桩分解（临时 patch，测完回退，代码里不保留 `LOOM_PHASES`），再做第二刀。

**分解（同一 home、同一命令 `db query --instance app --sql "select 1 as n"`，4 次）**

| 阶段 | 实测 | 说明 |
|---|---|---|
| `config_load` | 0–2ms | 配置解析本身不贵 |
| `build_catalog` | 47–63ms | **单实例、manifest 已命中缓存**，成本几乎全在 `registry.Find` |
| `bind` | 100–189ms | 其中 `find` 21–53ms、`verify_sha` 78–161ms、`manifest` 0ms |
| `spawn` | 89–174ms | 插件进程启动 + 握手（一次性进程模型，固有） |
| `connect` | 2–11ms | 一次 RPC |
| `kill_drain` | 17–58ms | `Kill` 后等进程退出 + 排空 stdout（ADR-006 的卫生成本） |

结论：**`registry.Find` 在每次调用里跑两次**（`buildCatalog` 一次、`session.bind` 一次），
每次 21–53ms，而它的 `exec.LookPath` 在 dir 命中时**结论必然被丢弃**——
旧代码先算 LookPath 再遍历 candidates，dir 候选本来排在第一位。

**改动（`internal/registry/registry.go`，一个函数）**

1. dir 有值 → 先判 `usableBinary(dir/<name>)`，命中直接返回；
2. 未命中/`dir` 为空 → 才 `exec.LookPath`，命中再 `usableBinary(p)` 归一化；
3. `usableBinary(path)` 抽出来：显式 `os.Stat`（存在、非目录）→ `filepath.Abs`，保留原来的"目录不算命中"口径。

语义完全不变（dir 优先、PATH 兜底、`PLUGIN_UNAVAILABLE` 语义由调用方转换），
改的只是"不再为必然被丢弃的结果付费"。

**A/B（同机、交错执行 16 轮，避免冷热段漂移；基线为同一 HEAD 的二进制）**

| 指标 | 改前 | 改后 | 变化 |
|---|---|---|---|
信封 `metrics.duration_ms` 中位 | 302ms | 247ms | **−55ms（−18%）** |
宿主前段（wall − 信封，即 catalog + 启动）中位 | 173ms | 110ms | **−63ms** |
wall 中位 | 475ms | 357ms | **−118ms（−25%）** |

信封降幅小于 wall 降幅是**符合预期**的：`metrics.duration_ms` 从 session 建立时才开始，
`buildCatalog` 的耗时落在它前面（这也解释了 §8.41 里"信封 245ms 但 wall 400ms"的那段差额）。

**测试（4 个，`internal/registry/find_test.go`）**

| 用例 | 断言 |
|---|---|
| `TestFind_DirHitIgnoresPath` | 把 PATH 指到不存在的目录，dir 命中照样返回正确绝对路径（锁住"PATH 不参与 dir 命中判定"） |
| `TestFind_PathFallback` | dir 里没有 → 仍从 PATH 命中（06 §3 兜底语义不变） |
| `TestFind_SkipsNonBinary` | dir 下同名项是**目录** → 不算命中，最终报错 |
| `TestFind_NotFound` | 两处都没有 → 返回错误 |

**剩下的预算（下一步该动哪里）**

改后单次调用大致是：catalog ≈ 25ms（Find 一次）+ bind（Find 3ms + SHA-256 78–160ms）
+ spawn ≈ 110ms + connect ≈ 3ms + drain ≈ 30ms。**SHA-256 是 06 §3 的完整性门槛、spawn 是一次性
进程模型的固有成本**，两者都不是"可删的重复功"（§7 #14 的结论对它同样适用）。
所以在现状设计前提下，已经没有两位数毫秒级的"白给"成本可捡；再往下走要么触发 §7 #14 的条件
（常驻/多调用），要么改安全口径——两者都要 ADR，不属于随手优化。

### 8.46 §7 #17 审计哈希链跨进程并发：锁追加句柄 + 持锁重读链尾

**先证伪自己，再改代码**

`internal/audit` 的 `lockedAppend` 原本只有进程内 `sync.Mutex` + `O_APPEND`：单进程多 goroutine
没问题（互斥在内存里），但 loom 的模型是**一次调用一个进程**，Agent 并发调用 = 多个进程同时追加
同一个 `audit.jsonl`。`New` 打开时读尾部 64KB 求 `lastHash`，两个进程同时打开就拿到同一个链尾，
于是写出相同 `prev_hash` → `verify` 报 `line N: prev_hash mismatch`。

关键：这个缺陷**能活到 v0.1.5 是因为它不稳定复现**。并发 4 时曾侥幸通过，并发 6 才现形。

实测取证：
- 进程内探针（两个 Store 交错写 4 条）→ 立即复现 `line 2`；
- 真进程（旧二进制 `loom-base2.exe`、6 个并发 `db query`）→ 10 条记录，`verify` 报 `line 3`。

**三版方案，前两版被证伪**

| 版本 | 做法 | 实测结果 |
|---|---|---|
| ① | 独立 `<audit.jsonl>.lock` + `O_CREATE\|O_EXCL` 轮询 + 陈旧锁回收 | 单/双写者绿；**8 写者 × 5 条断在 `line 8`**，探针 `unhealthy stores = 1/8`（一个写者 200ms 超时后仍追加）→ 轮询有饥饿，弃用 |
| ② | 独立锁文件 + OS 级锁（`unix.Flock` / `windows.LockFileEx`），锁句柄进程内复用 | 并发绿（8×5、10 真进程 20 条）；但 A/B **信封 258→272ms、wall 357→386ms（+14/+29ms）**——每次追加要 open 新路径；且句柄常驻使 Windows 上 `t.TempDir()` 清理失败（6 个既有用例报 `being used by another process`） |
| ③ | **不另建锁文件**，直接对追加句柄加锁，持锁后重读链尾 | 并发绿（3 用例 + 10 真进程 20 条 `valid:true`）；**信封与基线同量**（逐轮差值中位 0ms）；无额外 open、无句柄常驻、清理正常 |

**Windows 上的两个坑（都写进了注释与用例）**

1. `LockFileEx` 要求句柄**带读权限**。用 `os.OpenFile(s.path, O_CREATE|O_WRONLY|O_APPEND)` 打开再锁，
   返回 `Access is denied`；而"取不到锁就降级"的逻辑会把它吞掉，症状就退化成"锁形同虚设、链照断"
   （这正是第二版句柄方案看起来"互斥了"、第三版一开始却报 `line 2` 的原因）。追加句柄因此改为
   **`O_RDWR|O_APPEND`**：追加语义不变（Go 两侧都按 append 定位），锁才真正生效。`TestLockIsExclusive` 锁死这一点。
2. 锁区间放在**文件末尾之外**（Windows `OffsetHigh = 1<<8` → offset `1<<40`、长度 1 字节；Unix 是整文件
   advisory `flock`），所以锁不覆盖真实数据行，`audit verify` / `audit export` 这些只读方不被挡住。

**降级语义不变**：取不到锁 → `lockMiss = true`，记录**照写**、调用**照成功**、`Healthy()` 变 false
（`doctor` 第 5 项显示"降级中"）。审计是可观测记录，不是授权层，它的失败从不阻断业务路径（与 §8.44 同一条原则）。

**测试（3 个，`internal/audit/concurrency_test.go`）**

| 用例 | 断言 |
|---|---|
| `TestConcurrentStoresKeepChain` | 两 Store 交错写 4 条 → `verify` 必绿、4 条，且都不降级 |
| `TestConcurrentManyStoresKeepChain` | 8 写者 × 5 条 = 40 条 → 链连续（第一版在这里断） |
| `TestLockIsExclusive` | 8 句柄抢锁，任何时刻持锁者唯一（锁原语自身的互斥性，不靠"恰好没撞上"） |

真进程端到端：10 个并发 `db query`（`--home dist\perf\conc4`）→ `audit verify` 得 `records:20, valid:true, bad_line:0`。

**延迟**：逐轮（base → 新）差值中位 **0ms**，信封量级不变；`internal/audit` 1.2s 绿、`internal/cli` 184.2s 绿、`go vet ./...` 干净。
与第二版 `+14ms` 的差别来自"不再为每次追加开新句柄"。

**验收**：CI run `46654476969` 12/12 绿——ubuntu / windows / macos 三平台都跑了 `internal/audit` 的并发用例，
即 `flock` 与 `LockFileEx` 两条实现路径都被真实覆盖（macos job 首跑因 runner 供给被 `cancelled`，
`rerun-failed-jobs` 后 success，属平台供给问题不是代码问题）。发布：tag `v0.1.6`（annotated `19d9234` → commit `5064066`）
→ release run `46657963231` 五档 package + publish 全 success。

**诚实边界**：Unix 侧是 advisory `flock`，NFS 等网络文件系统上不可靠（本地盘可靠）；`lockedAppend` 仍**不 `fsync`**
（ADR-058 的口径不变：审计不为持久性付每记录一次磁盘同步的代价），所以断电仍可能丢尾部行——链的完整性只在
"进程崩溃 / 多进程并发"范围内被保证，不在"断电"范围内。

**为什么不算重构**：改动只在 `internal/audit` 一个包的追加路径（`lock.go` / `lock_unix.go` / `lock_windows.go` +
`lockedAppend`），信封、错误码、能力面与插件侧全未触碰；唯一新增依赖是 `golang.org/x/sys`（原为 indirect，现直接），
符合 AGENTS"组合优于自研：先用成熟库"。

### 8.47 §7 #18 路径边界：符号链接父目录 + 新文件不再逃逸

**复现（Linux，先证实再改）**

`Within` 的复核是 `EvalSymlinks(整个目标)`，只在**解析成功**时生效。写路径的常态恰恰是目标
**不存在**（新建文件），于是解析必然失败、复核被跳过，只剩语法前缀判定：

```
root = /tmp/x/001            inside 里建 link -> /tmp/x/002
Within(root, "link/new.txt") = "/tmp/x/001/link/new.txt"   ← 放行
真实写入落点               = "/tmp/x/002/new.txt"         ← 已出 root
```

这不是"理论可疑"，是构造用例直接跑出来的（旧的 `TestSymlinkEscape` 只测了"目标已存在"的读路径，
而且它在 Windows 上被 `Skip`，所以这条缝一直没被覆盖）。

**改法（一处，五行逻辑）**

本机存在 `root` 时，改为解析**最近的已存在祖先**再把剩余段拼回（`resolveExisting`）：
`root/link` 存在 → 解析出 `/tmp/x/002` → 与解析后的 root 比前缀 → 越界拒绝、内部放行并返回真实路径。
`root` 在本机不存在（远端 SFTP root）→ 不进这套逻辑，仍是纯语法判定（远端语义不变，05 §1.1 的已知边界保留）。

**测试（`internal/pathroot/pathroot_test.go`，3 个新增）**

| 用例 | 断言 |
|---|---|
| `TestSymlinkParentEscapeNewFile` | 符号链接指向 root 外 + 新文件 → `PATH_VIOLATION`（修复前放行） |
| `TestSymlinkInsideAllowed` | 符号链接指向 root 内 → 允许，且返回解析后的真实路径 |
| `TestRemoteRootStaysSyntactic` | 远端 root（本机不存在）→ 不误判越界，结论仍是 `/srv/uploads/sub/new.txt` |

`FuzzWithin` 的不变量随之加强：成功结论必须真在 root 内，且新增的解析路径也必须满足段边界前缀。

**边界面（诚实说明）**：这里保证的是"宿主语法层 + 本机符号链接层"不越界。远端 root 的符号链接仍由服务端
在 open 时解析，宿主无从得知——`file-sftp` 的正确性依赖服务端 jail/权限（05 §1.1 未变）；另外 TOCTOU
仍然存在（校验后、插件 open 前，别人可以把 `root/link` 换成另一个软链），单机单进程模型下这不是本次要解的
问题，写在这里是为了不让"已修"被读成"彻底安全"。

### 8.48 09 §7 #19 doctor 的两条空头承诺：插件可执行 + 凭据可解析

**问题（06 §3 写在文档里、代码里没有）**

`docs/06-platform.md` 说 `loom doctor` 列出"权限/路径/**插件可执行**/keyring 可用性"，
`status.go` 实际只做四件事：config、plugin_dir、`instance:<id>`（调 `registry.Find`）、audit。
其中 `Find` 内部的 `usableBinary` 只判断"存在 + 不是目录 + 绝对化"，**不看可执行位**；凭据（`env:/file:/keyring:`）
在 doctor 里一次都没被解析过。

两条都实测过（Linux）：

| 场景 | 修复前 | 修复后 |
|---|---|---|
| 插件二进制 `chmod 644` | `doctor` 的 `instance:a` `ok:true`；`status` 报 `fork/exec …: permission denied`，调用必失败 | `instance:a` `ok:false`，detail 含 `not executable (chmod +x): <path>` |
| 配置 `credentials: {dsn: "env:LOOM_DOCTOR_TEST_MISSING"}` | `doctor` 全绿；调用期才 `CREDENTIAL_NOT_FOUND` | 新增 `credentials:a` `ok:false`，detail 点出 `dsn` 与失败原因，**不含值** |

**改法（两处，都在 doctor 的检查列表里）**

1. `instance:<id>` 命中二进制后追加 `isExecutable(path)`：Unix 看 `mode&0o111`，Windows 直接 `true`（没有 +x 语义）。
2. 新增 `credentialCheck(id, refs)`：按 key 排序逐条 `credentials.Parse` + `Resolve`，只聚合"哪条取不到 + 为什么"；
   解析出的值不落任何输出（凭据值只可能在调用期进入插件进程，05 §3.1 的 fail-closed 语义不变）。

信封结构没变（`checks` 数组多一项名称而已），`doctor` 仍是豁免命令、退出码 0。

**测试（`internal/cli/doctor_checks_test.go`，2 个）**

| 用例 | 断言 |
|---|---|
| `TestDoctorPluginNotExecutable` | 0o644 → `ok:false` 且 detail 含 `not executable`；`chmod 0o755` 后回到 `ok:true`（防误伤正常安装） |
| `TestDoctorCredentialsUnresolved` | 缺失引用 → `ok:false`、detail 点出 `dsn` 且**不含值**；把引用指向已存在变量 → `ok:true` 且 detail 不含值 |

两条用例都在修复前先跑红（`不可执行的插件被判为 ok` / `doctor 缺 credentials:a 检查项`），修复后转绿。

**为什么不是"加策略"**：这两条都不是新规则，而是把文档已经承诺的**环境前置条件**变成可观测事实
（AGENTS §1.1 原则 3：loom 不判断"该不该做"，只保证"做完了结果能被稳定消费"）。不新增能力、不改 envelope、不动插件侧。

### 8.49 Ubuntu 平台全量能力验收（2026-12-02）：32 个能力实连真跑 + 两处命令面修

**为什么要做**：此前端到端只在 Windows 上有记录，`internal/cli` 的 22 条用例被 `GOOS=="windows"` 门控；CI 的 ubuntu job 跑的是验收脚本，缺一份"每个插件每个能力在 Linux 上真连真跑"的完整账。

**环境**：Ubuntu 22.04.5 LTS（内核 6.6.95，go1.26.11 linux/amd64）。本机实起 PostgreSQL 14.24、MariaDB 10.6.23、Redis 7、Mosquitto 2、Kafka 3.7.1（KRaft 单机：`kafka-storage.sh format` 后 `kafka-server-start.sh`）、OpenSSH（sftp 用户 `loomsftp`）。代码基线 `e87d2b2`（v0.1.7）。

**项目自带脚本（在 Ubuntu 上跑，不是只跑单测）**

| 脚本 | 模式 | 结果 |
|---|---|---|
| `acceptance-db.sh` | sqlite | 31 PASS / 0 FAIL |
| `acceptance-db.sh` | redis | 18 PASS / 0 FAIL |
| `acceptance-backend.sh` | postgres | 13 PASS / 0 FAIL |
| `acceptance-backend.sh` | mysql | 13 PASS / 0 FAIL |
| `acceptance-backend.sh` | redis | 16 PASS / 0 FAIL |
| `acceptance-file.sh` | 真实 sshd | 29 PASS / 0 FAIL |
| `acceptance-mq.sh` | kafka | 12 PASS / 0 FAIL |
| `acceptance-mq.sh` | kafka-paging | 16 PASS / 0 FAIL |
| `acceptance-mq.sh` | mqtt | 9 PASS / 0 FAIL |

**逐能力（宿主真实调用）**：9 个实例 / 32 个能力实例全部通过——`db.query/write/schema`（file / postgres / mysql）、`db.query/write/schema/scan/pipeline`（redis，pipeline 3 条命令 0 失败）、`cache.get/set/del`、`echo.echo`、`file.list/open/write/delete/stat/rename/mkdir/chmod`（真 sshd，含 `chmod 0640` 与 `../../etc/evil` → `PATH_VIOLATION`）、`mq.publish/consume/partitions/offsets`（Kafka 发 3 条得 offset 0/1/2，`--offset 2` 起只回 1 条、`next_offset:3`）、`mq.publish/consume`（MQTT：retained 发布后 consume 收到 1 条；非 retained 后订阅收不到，符合 MQTT 语义）。

宿主命令面同样在 Linux 过一遍：`init` / `version` / `config show` / `plugin init·build·check·install·list·adopt·uninstall` / `status`（9 实例全 ready）/ `schema` / `audit list·verify·export` / `doctor`。Linux 专属三条沿用 v0.1.7 的结论复核：跨进程并发写审计全链 `valid:true, bad_line:0`（`flock` 生效）、`chmod 644` 让 `instance:<id>` 变红、未解析凭据让 `credentials:<id>` 变红且调用期 fail-closed。

**发现并修的两处（都不是 Linux 兼容性问题）**

| # | 现象 | 改法 |
|---|---|---|
| 1 | `loom --help` 列出**两条 `echo`**：静态 M1 命令与动态能力树同名；`loom echo echo …` 被静态命令吃掉（`accepts 1 arg(s), received 2`），`echo.echo` 在 CLI 上不可达 | `dynamicKindCmds` 跳过 `echo` kind。`root.go` 的注释早就写着"echo 不并入动态命令树"，实现却建了子树——本次把实现改回与注释一致（一个 kind 一种命令面） |
| 2 | `plugin init` 骨架开箱 `plugin build` 只会得到裸 `missing go.sum entry`，不说下一步（`plugin-guide §6` 才写了要 `go mod tidy`） | `buildFailHint`：构建失败输出命中 `missing go.sum entry` 时追加一句"先在插件目录执行 go mod tidy…"。**不替用户跑 tidy**——构建命令不改工程文件 |

顺带把两处口径补进用户可见文档（不新增行为）：README 插件表注明 `cache-memory` 每次调用独立进程、`set`/`get` 不跨调用（扩展模型实证件，不是可用缓存客户端）；README 配置段注明 `config` 的键**原样平铺**成 `ConnConfig.Params`（不要嵌套 `params:`），`root` 写在实例级。

**测试与门禁**

| 项 | 结果 |
|---|---|
| `TestDynamicTreeSkipsEchoKind` | 构造 `kinds=[db,echo]` 的目录，断言只生成 `db` 一棵子树 |
| `TestBuildFailHint` | `missing go.sum entry` → 提示含 `go mod tidy`；`undefined: foo` → 无提示（不硬塞无关文案） |
| 实机复核 | 新二进制 `loom --help` 中 `echo` 仅 1 条；`loom echo --instance ec "hi"` 仍 `{"message":"echo: hi-linux"}`；新骨架 build 失败信封带提示 |
| 全量 | `gofmt -l .` 空、`go vet ./...` 通过、`go test ./...` 全绿、11 个模块单测全绿 |

**未覆盖（如实记录）**：Oracle（本机无容器、无实例，CI `e2e-oracle` 承担）；`kafka-sasl` 与 `mqtt-auth`（需自签 CA 与带认证 broker，CI `e2e-mq-security` 承担）；`internal/cli` 的平台门控用例（当时 22 条 `GOOS != "windows"` 跳过，卡点是用例里写死 `.exe` 文件名 + 每条各自 `go build`）——**已在 §8.51 摘除，三平台同跑**。

### 8.50 v0.1.7 的 pathroot 修在 Windows / macOS 上误报（CI 47123049157）

**现象**：v0.1.7 的 §8.47 修法在 Linux 全绿，但推上 tag 后 CI 的 `build/vet/test (windows-latest)` 与 `(macos-latest)` 双双红在 `unit tests (mac/windows)`：`TestWithinLocal`、`TestSymlinkInsideAllowed`、`TestNormalizeBoundaryArray` 全部 `PATH_VIOLATION`，而路径其实是 root 内部。

**原因**：`Within` 复核通过后把 `target` 换成了 `resolveExisting` 的**真实路径**，却仍拿**原始** `root` 做最终前缀判定。两处写法在 Windows / macOS 上本来就不等：

| 平台 | root 原文 | EvalSymlinks(root) 之后 |
|---|---|---|
| windows-latest | `C:/Users/RUNNER~1/AppData/Local/Temp/.../001` | `C:/Users/runneradmin/AppData/Local/Temp/.../001`（8.3 短名被展开） |
| macos-latest | `/var/folders/...` | `/private/var/folders/...`（`/var` 是软链） |

日志原文（windows job `144311872726`）：`local join: PATH_VIOLATION: path 越界（root=C:/Users/RUNNER~1/... target=C:/Users/runneradmin/...）`——越界的不是路径，是**同一目录的两种写法**。

**改法（一行语义）**：符号链接复核通过后，**两侧都换成真实形态**再比（`rootNorm, target = rtRoot, rt`），最终前缀判定不再混用原 root。`hasPrefixPath` 本就大小写不敏感（`strings.ToLower`），无需再动。

**测试**：新增 `TestRootSymlinkResolvedForInsidePath`——root 自身是软链时，`root/new.txt` 必须放行且返回真实目录下的路径。Linux 上等价于 `root` 指向另一目录；Windows/macOS 上即 8.3 短名与 `/var` 的情形。

**复验**：本机 Windows（go1.26.11 amd64）`go test ./...` 全绿（cli 214.3s）、11 个模块单测全绿；CI run `47128404024` 12/12 全 success（含 windows / macOS 的 build·vet·test·size·golden）。

**教训**：§8.47 只在 Linux 上验过就上了 tag。跨平台修（路径、大小写、软链、短名）必须在三平台都跑一遍再打 tag——这次是 CI 挡住的，不是本地门禁。
**测试侧的第二处**（CI 47127116416）：`Within` 返回真实路径后，用例里 `want` 仍按未解析的
`filepath.Join` 拼（`C:/Users/RUNNER~1/...`），字符串比较同样假红。加 `wantReal` 把期望路径的
父目录也 `EvalSymlinks` 一次再比。本机 Windows（普通用户）建符号链接会 `SKIP`，所以这一层
只能在有权限的 CI runner 上验证——本地跳过掩盖了它。

### 8.51 `internal/cli` 平台门控摘除：22 条端到端用例改为三平台同跑

**为什么**：v0.1.7 的 §8.49 记着"22 条用例被 `GOOS=="windows"` 门控、是否跨平台化未拍板"。这不是平台差异，
是"只在我机器上跑"：`internal/cli` 的 schema 声明、审计链、信封/错误码、db-file/db-redis 端到端在
Linux / macOS 上**从未执行**，CI 的 12/12 全绿里 ubuntu 那一档实际跳过了这一整片。用例要么跨平台，
要么"绿"只是本机绿。

**归类（只留真差异，摘掉假判定）**

| 类别 | 位置 | 处理 |
|---|---|---|
| 真平台语义：无 `+x` 权限位 | `TestDoctorPluginNotExecutable`（`GOOS=="windows"` 跳过）、`status.isExecutable` | 保留 |
| 真平台语义：chmod 只有只读位 | `audit_export_test.go` 的 `0600` 断言 | 保留 |
| 真平台语义：二进制扩展名 | `pluginBin()` 一处（Windows `.exe`，其余不带） | 收口为单点 |
| 假判定：每条用例各自 `go build` 太重 | 22 处 `t.Skip("…本测试默认 Windows 跑")` | **摘除** |

**改法**

1. 新增 `internal/cli/pluginbin_test.go`：`buildPluginShared` 按模块**进程内只构建一次**（`sync.Mutex` +
   `pluginBuildDone` 表），`installPlugin` 把结果硬链（跨盘则复制 + `0755`）进 `<home>/plugins`；`TestMain`
   收尾删共享构建目录。22 条用例从"各自编译"变成"各自安装"，跨平台不再有成本借口。
2. 二进制名不再由用例拼 `.exe`：`firstPartyPlugins` 一张表给模块 → `kind-driver`（`plugins/echo` 的产物是
   `loom-plugin-echo-echo`，与 06 §3 完整性校验、`release-package.sh` 同一规则），文件名由 `pluginBin` 按平台生成。
3. `buildPlugin` 不再硬塞 `GOPROXY=https://goproxy.cn,direct`：只在调用方没给 `GOPROXY` 时顶替——CI runner 有自己的
   proxy 与模块缓存，硬塞境外代理只会让三平台构建更慢、更易超时。

**验证**

| 项 | 结果 |
|---|---|
| 本机 Windows（go1.26.11 amd64） | `go test ./internal/cli` 全绿 80.2s（改前 214.3s：省掉重复编译） |
| 本机 Ubuntu 22.04（go1.26.11，clone `0789a38`） | `go test ./internal/cli` 全绿 134.6s（冷模块缓存，含 5 个插件模块构建） |
| 摘除后仍被跳过 | 只剩 3 处真语义门控：`GOOS=="windows"`（无 `+x`）、`GOOS!="windows"`（0600）、`pluginBin`（扩展名） |
| CI `47233382772`（`0789a38`） | 12/12 success，含三平台 `build/vet/test/size/golden` |
| 门控效果（对照 CI `47128404024` → `47233382772`） | `internal/cli` 用时 ubuntu `7.8s → 27.1s`、macOS `2.5s → 17.6s`（从"跳过一片"变成真跑）；Windows `29.0s → 8.2s`（共享构建省掉重复编译） |

**教训**：跳过原因写"构建太重"时，先问它是平台事实还是成本问题。成本该用缓存解决，平台事实才配门控；
把成本写成门控，等于让 CI 的绿失去覆盖含义。

### 8.52 发版记录：`v0.4.7` / `v0.4.8`（2026-12-06）

两版此前都只合了 main、没打 tag（`v0.4.7` 是能力覆盖门禁 + `http.send`/`mq groups`；`v0.4.8` 是
`max_rows` 断言 + `e2e-windows` + Kafka `1` 进 CI）。本轮补发，并把"发布产物对不对"重新核一遍。

| 项 | 结果 |
|---|---|
| 触发 | push tag（annotated，tag 对象分别指向 `fee22f9` / `a01ff14`）→ `release` |
| run | `v0.4.7` = `47604704019`、`v0.4.8` = `47604708521`，两轮 `package ×5 + publish` 全 success。**两个 tag 后来又被重推一次，各多跑了一轮**（线上字节归属后一轮，见 §8.53） |
| 资产 | 各 5 个 tar.gz + `SHA256SUMS.txt`（linux amd64/arm64、darwin amd64/arm64、windows amd64） |
| 版本注入 | `release.yml` 在原生可执行的三档上解包跑 `loom version` 断言等于 tag；`publish` 再验 linux/amd64 与插件数 ≥10 |

**过程中的一次真实事故（记下来，因为它是一次"看起来成功了"的错误）**：本机 `git push` 到 github.com 反复 `Connection was reset`，
改用 GitHub API 建 tag 对象 + ref 时，**API 建 ref 不触发 `push` workflow**——release 没有跑。删掉 ref 重推后又出现
`action-gh-release` 把 tag 重置成 `target_commitish`（`main`）的轻量 tag，使 `v0.4.7` 一度指向 `v0.4.8` 的提交。
修法是把两个 tag ref 用 API `PATCH` 回各自的 annotated 对象，并用 `GET /git/ref/tags/<t>` → `GET /git/tags/<sha>`
两级解引用核对"tag → commit"。**教训**：判"发版成功"不能只看 Release 页存在，要看 tag 解引用到哪个 commit。

### 8.53 `v0.4.9` 发版，与"同一 tag 二次 push 会二次发布"（2026-12-06）

| 项 | 值 |
|---|---|
| tag | `v0.4.9`（annotated）→ commit `64357e7`；`GET /git/ref/tags/v0.4.9` → `GET /git/tags/<sha>` 两级解引用核对过，**不是**被 `action-gh-release` 重置的轻量 tag |
| 发布前 CI | run `47608266870`：十四 job 全绿（含 `e2e-mq-security` 的 `[E7:kafka] 2.4`、`e2e real brokers` 的 `4.4b`、四个 fuzz 目标各 45s） |
| release 流水线 | run `47608802071`：`package ×5 + publish` 全 success |
| 资产 | 5 个 tar.gz + `SHA256SUMS.txt`（483 B），与 v0.4.7/v0.4.8 同形 |

**新发现（这一轮核对才撞出来的）**：`v0.4.7` / `v0.4.8` 的 tag 因为上一节那次事故被删过又重推，release 实际各跑了
**两次**——`v0.4.7` = `47604704019` → `47605136119`、`v0.4.8` = `47604708521` → `47605140295`，两次都 success。
`action-gh-release` 用**同名资产覆盖**上传，所以线上 tar.gz 的字节来自后一次，前一次的 SHA256 已作废。
拿第一次的日志去比现在的文件，会得到"五个资产全部不符"——本轮第一遍就是这么误报的，看起来像"发布产物被换掉了"。
**判据要写成"最后一次 publish run"**，否则这条核对本身会制造假警报。

**核对产物不必下载 60MB**：GitHub 对每个 asset 返回服务端算的 `digest`，把它和 publish job 日志里 `sha256sum`
打出的行逐条对账，就等于核了"上传没被截断、没被换掉"：

| tag | 对账用的 publish run | 结论 |
|---|---|---|
| `v0.4.7` | `47605136119` | 5/5 一致 |
| `v0.4.8` | `47605140295` | 5/5 一致 |
| `v0.4.9` | `47608802071` | 5/5 一致 |
| `v0.5.0` | `47617609985` | 5/5 一致（`SHA256SUMS.txt` 另核：publish job 里 `loom version` → `"version":"0.5.0"` 与 tag 相等） |
| `v0.5.1` | `47634028157`（首发 `47633491936` 因 publish 缺 checkout 失败，见 §8.55） | 5/5 一致；publish 里 `release-smoke ok: loom-0.5.1-linux-amd64.tar.gz（linux/amd64, 版本 0.5.1, 宿主 7270562 B, 插件 12 个）` |
| `v0.5.2` | `47651952678`（6/6：五个 `package` + `publish`） | 5/5 一致；`release-smoke ok: loom-0.5.2-linux-amd64.tar.gz（linux/amd64, 版本 0.5.2, 宿主 7270562 B, 插件 12 个）`；`SHA256SUMS.txt` 五行逐条对上 asset `digest` |

这条只管"字节对不对"；"解包能不能跑、版本号是不是 tag"由 `release.yml` 自己在原生三档上做（`loom version` == tag）。
两条加起来才是完整口径：一条证明流水线自洽，一条证明产物可用。

### 8.54 `db:mongo` 的真服务端闭环，与它揪出的一个宿主 bug（2026-12-06）

**为什么是独立脚本**：`acceptance-backend.sh` 通篇围绕 `--sql` 与 `columns+rows` 断言，Mongo 没有 SQL，
塞进去会把每条断言变成 if 分支。`scripts/acceptance-mongo.sh` 沿用同一套 `ok`/`bad`/`skip`、同一套
`# matrix-backends: mongo` 自述、同一套 `[E<码>:mongo]` 标签，跑在 CI 的同一个 `e2e-backends` job 里
（`mongo:7`，M7 起为 `docker run` 而非 service，见 §8.56，`loom` = readWrite、`loom_low` = read，权限仍由 Mongo 角色判定）。

| 项 | 值 |
|---|---|
| 本机服务端 | `mongod 7.0.14`（Windows x86_64，`fastdl.mongodb.org` 官方 zip，非安装包、非容器），`--auth` 起在 `127.0.0.1:27077`，`--dbpath` 在临时目录 |
| 账号 | 建在 `loom_ci` 库上（所以 DSN 的 `authSource` 默认就是它）：`loom` = `readWrite`、`loom_low` = `read` |
| 结果 | **31 PASS / 0 FAIL / 0 SKIP**（先跑出过 30/0/1，超时那格在 §8.56 补上后清零） |
| 覆盖 | 读（filter / 空集 `[]` / `--max-rows` 的 `truncated` / projection / sort / 整数保真）、写（insert 1 与多、update one 与 many 的 `affected` = 命中数、命中 0 不为错、delete）、聚合（`$match`+`$group` 求和、`$sort` 生效）、错误原文（`unknown top level operator`）、错误分类（1 / 5 / 7）、`db.schema`（集合 + `_id_` 索引）、协议契约（`exit_code` 恒等、首键、定位字段、失败信封同样带定位） |

**本轮撞出的宿主 bug（真机才暴露）**：`array` 入参一律绑成 pflag 的 `StringSlice`，而它按逗号做 CSV 解析。
Mongo 是第一个声明"**元素是 JSON 对象**"的数组入参（`--documents '{"_id":1,"n":1}'`），逗号是数据的一部分，
于是被切成 `{"_id":1` 并直接 `BAD_ARGUMENT`（`bare " in non-quoted-field`）——声明了却传不进去，
属于"能力天花板"，不是用法问题。修法：`items.type == "object"` 走 `StringArray`（不切分），
字符串数组保持 `--k a,b` 的既有约定；判据只看 manifest 自述 shape，不认驱动名。回归由
`TestArrayFlagJSONElementsSurviveCommas` 钉住（修前必红）。

**CI 侧（run `47616062694`，14 job 全绿）**：`e2e-backends` 里的 `mongo e2e` 步骤日志是 30 PASS / 0 FAIL / 1 SKIP，
`2.0` 种子、`4.5.1`（E1）、`4.5.3`（E7）、`4.5.4`（E5）逐条 PASS —— 不是"job 绿"就算过。
（超时那格在 §8.56 补齐后为 31 / 0 / 0，run `47629409972`。）

**CI 首次跑挂在哪（值得记下来）**：run `47615571723` 的 `mongo e2e` 26 FAIL，全部报
`unknown command "db" for "loom"`。原因不在插件语义，在脚本的构建名：脚本当时写的是
"先 build 成 `loom-plugin-db-mongo.exe`，失败再退到无后缀名"，而 `go build -o` 在 Linux 上给
`.exe` 一样成功（它不在乎扩展名），于是只留下 `.exe`，宿主 `registry.BinaryName` 在 Linux 找的却是
无后缀名 —— 插件目录里"有文件但不是它要找的那个名字"。本机 Windows 恰好命中 `.exe` 分支，
所以 30 PASS 把这个缺陷盖住了：**本机真机绿 ≠ 跨平台绿**。修法（`48ec798`）：按 `uname` 决定名字，
并在构建后断言该文件存在，名不对立刻失败，不再拖到命令树里表现为"插件不认识"。

**一处如实收窄**：`_id_` 索引在 `listIndexes` 的返回里**不带** `unique` 字段，所以 `db.schema` 对它报
`unique:false`——这是"服务端没给"，不是"插件猜错了"。脚本因此断言 `_id_` 的 `name` + `keys`，
并在 manifest 的字段描述里写明"_id_ 的唯一性由集合保证"。

**`6`（TIMEOUT）这格当初为什么空着**：Mongo 没有 `pg_sleep` / `SLEEP` / `BLPOP` 那样文档里就有的慢语句，
`$where` / `$function` 要服务端开 JS 且耗时不确定。当时如实标"未做断言"。**这格已在 §8.56 补成真断言**
（用服务端 `failCommand` failpoint，不是拿不确定性当证据）。

### 8.55 发版路径进 CI：`release-dryrun`（2026-12-06）

**问题**：`release.yml` 是 tag 触发，于是它里面那几行"解包 + `loom version` + 插件数量"的断言，
**只在打 tag 那天第一次执行**。这不是假想的风险：同一轮的 `v0.5.0` 里，CI 首跑挂在验收脚本的
`.exe` 命名（§8.54），而发布侧的断言当时还是 `-ge 10` —— 当时仓库里的插件 module 已有 12 个（现为 13 个）时，
它连"少打一个插件"都放行。两处都属于"写错也发现不了，直到发布"。

**改法**：断言从 YAML 抽成 `scripts/release-smoke.sh`，`release.yml` 与新的 `ci.yml` job
`release-dryrun` 调**同一个文件**（一份事实一处表达）：

| 断言 | 判据 |
|---|---|
| 文件名可解析 | `loom-<version>-<goos>-<goarch>.tar.gz`，从右往左剥（版本号带点/横线也不会被贪婪吞掉） |
| 版本注入 | 包内 `loom version` 的 `result.version` == 文件名里的版本 |
| 信封纪律 | stdout **单行**且 `ok:true`（I1） |
| 体积 | 只记录实测字节数（ADR-085 撤销阈值） |
| 插件齐不齐 | 产物 `plugins/` 个数 == 仓库 `plugins/*/` 目录数（不用魔法数字），且每个文件名都是 `loom-plugin-*` |
| 哈希自身 | 同目录 `.sha256` 的第一列 == 实测 sha256（"清单与产物对不上"同样要拦） |

**覆盖边界（如实写）**：`release-dryrun` 按 goos **原生两档**跑——`linux/amd64 @ ubuntu`、`windows/amd64 @ windows`，
因为 smoke 会**执行**包内宿主，交叉编译的产物在别的 runner 上跑不了；windows 那档走的是 `.exe` + Git-bash 分支，
与 linux 的 tar 路径不是同一条（`v0.5.0` 那次就是本地重打 windows 包才发现差异）。
**darwin 两档仍只在 tag 流程的原生 macos runner 上验**：它们是交叉编译 + 原生执行，dryrun 里没有 macos 这一档。
所以它拦得住"断言写错/脚本坏了/linux 与 windows 的打包路径坏了"，拦不住"darwin 产物跑不起来"——后者只有 tag 才能证。

**负例已验**：把 `loom-0.5.0-windows-amd64.tar.gz` 复制成 `loom-9.9.9-…` 再跑，
脚本以 `版本注入失败：期望 9.9.9，实际 …0.5.0` 退出 1；正常产物则输出
`release-smoke ok: …（windows/amd64, 版本 0.5.0, 宿主 7226880 B, 插件 12 个）`。

**这条覆盖边界当场就被证伪了一次（v0.5.1 首发，run `47633491936`）**：`package` 五个平台全绿，
`publish` 却在 `bash scripts/release-smoke.sh` 上 `exit 127 / No such file or directory`——
`publish` job **没有 checkout**，它只有 `download-artifact`，仓库里那个脚本根本不在工作区；
同一处 `v="${TAG#v}"` 也少了 `env: TAG`。dryrun 验的是"脚本本身对不对"，验不了"`release.yml`
的 job 装配能不能把脚本拿到手"——这是它结构上照不到的地方，只能如实写在边界里，不能假装覆盖。
修法：`publish` 第一步加 `actions/checkout@v4`、冒烟步骤补 `env: TAG: ${{ github.ref_name }}`；
该 tag 未产出 release（`GET /releases/tags/v0.5.1` → 404），故删掉该 tag，在加上修复的提交上重打。

**补上能照到装配的那一层：`TestWorkflowJobWiring`**（`internal/cli/workflow_wiring_test.go`，跑在 `build-vet-test`）。
它把 `.github/workflows/*.yml` 按 YAML 解析后钉两条不变量，都是"只有打 tag 才暴露、而打 tag 本身就是发布"的那种：

| 不变量 | 判据 | 这次的真身 |
|---|---|---|
| 引用仓库内脚本 ⇒ 本 job 先 checkout | `run:` 含 `scripts/` 的步骤，所在 job 必须有前置 `actions/checkout` 步骤 | publish 只有 `download-artifact`，`exit 127` |
| 用 `$TAG` ⇒ 有 TAG 来源 | `run:` 命中 `\$\{?TAG\b` 时，步骤 env 或 job env 必须有 `TAG` | `v="${TAG#v}"` 静默空串 → `loom--linux-amd64.tar.gz` |

**负例逐条验过**（不是"写了就算"）：删掉 publish 的 checkout → 报 `run 引用了仓库内脚本，但 job 里没有 actions/checkout（会 127）`；
只删 `env: TAG` → 报 `run 用了 $TAG，但步骤与 job 都没有 env.TAG（会静默为空串）`。第一版判据写成字面量 `${TAG}` 时对
`${TAG#v}` 不命中、负例仍绿——被负例抓出来后改成正则，这条也照实记下：**断言自己也要有负例**。

边界仍如实收窄：这只覆盖"脚本拿不拿得到、变量有没有来源"两类静态装配错误；
"某个平台跑不起来""release 上传失败"仍只有 tag 流程能证。

### 8.56 关闭矩阵最后一格：Mongo 的 `6`（TIMEOUT），用服务端 failpoint（2026-12-06）

§8.54 当时把这一格标成"未做断言"，理由是 Mongo 没有 `pg_sleep` / `BLPOP` 那样文档里就有的慢语句，
而 `$where` / `$function` 要服务端开 JS、耗时不确定。那句话没错，但**结论下早了**：MongoDB 自己有
`failCommand` failpoint（它自家测试就用这个模拟慢命令），`enableTestCommands=1` 下可以精确指定
"接下来 1 次 `find` 阻塞 8000ms"。这是**服务端真实行为**，不是伪造的等待。

| 项 | 值 |
|---|---|
| 控制通道 | `plugins/db-mongo/cmd/mongofail`（官方驱动跑一条 `configureFailPoint` adminCommand） |
| 为什么不进能力面 | `configureFailPoint` 是管理命令、要 cluster 权限；把它做成 `db.*` 能力等于把测试后门写进产品面（AGENTS §1.1 的反面：这不是"能力"，是测试工具） |
| 为什么不进独立 module | 驱动依赖已在 `plugins/db-mongo/go.mod`；再开一个 module 只会让同一份依赖出现两次 |
| 为什么不在脚本里手搓 wire | 那是协议实现（AGENTS §4 Library-First 明令禁止），用驱动跑 adminCommand 即可 |
| 服务端前提 | `mongod --setParameter enableTestCommands=1`。CI 上这条是**容器命令**，所以 mongo 不能用 `services`：services 的 `options` 会被拼进 `docker create` 的参数位，`--setParameter` 被 docker 当自己的 flag 拒掉（exit 125，run `47627981300` 就是这么红的），M7 起改成 `docker run … mongo:7 --setParameter enableTestCommands=1` + 自等就绪 |
| 账号前提 | `MONGO_ADMIN_DSN`（cluster 权限）。**它不参与任何授权判定**——权限仍在 Mongo 的 role 里，这个账号只用来开 failpoint |
| 断言 | `db query … --timeout 2s` → `exit 6` + `code:"TIMEOUT"`，且**耗时 ≤ 6s**（既判类别，也判"按契约到点返回"而不是等服务端那 8s） |
| 本机实测 | `mongod 7.0.14`（`--dbpath` 临时目录、`--auth` + `enableTestCommands=1`）：`PASS [E6:mongo] 4.5.2 超时 → exit 6 TIMEOUT（3s 返回，服务端被拖 8s）`；全套 **31 PASS / 0 FAIL / 0 SKIP** |
| CI 实测 | run `47629409972`（15 job 全绿）的 `mongo e2e` 日志：`PASS [E6:mongo] 4.5.2 超时 → exit 6 TIMEOUT（2s 返回，服务端被拖 8s）`，汇总 `PASS: 31 / FAIL: 0 / SKIP: 0`。CI 比本机早 1s 返回，是同一条路的抖动（到点 soft cancel），不是两条路 |
| 实测信封 | `{"ok":false,…,"error":{"code":"TIMEOUT","message":"rpc call Invoke cancelled (soft cancel honoured)"},"metrics":{"duration_ms":2004},"exit_code":6}` —— 走的是**插件侧 soft cancel**（驱动吃 ctx），不是宿主宽限期抢杀；两条路都归 6，但这里如实记是哪条 |

**缺条件不冒充**：没有 `MONGO_ADMIN_DSN`、或服务端没开 `enableTestCommands`（`configureFailPoint` 被拒），
脚本输出 `SKIP` 并写明是哪一条缺，不会因为"跑不出超时"就记 PASS。

### 8.57 `SKIP` 本身也要被验：四类结果 + `STRICT=1` + 缺条件反向跑（2026-12-06）

**问题**：验收脚本里 `SKIP` 是"环境没给"和"能力有缺口"的混口——不打 SKIP 就 PASS 不了，但
**SKIP 分支本身从没被执行过**。一个拼错的环境变量（`MONGO_ADMIN_DSN` 写成 `MONGO_ADMIN`）会让某格
永远 SKIP，而汇总照样打印"验收通过"，报告里再被抄成"已验证"。这类错误骗不了 CI，但骗得过读日志的人。

**四类结果必须分开计数**（`PASS` / `FAIL` / `SKIP` / `N/A`）：

| 结果 | 含义 | `STRICT=1` 下 |
|---|---|---|
| `PASS` | 真跑过且断言成立 | 不变 |
| `FAIL` | 跑过但不成立 | 不变 |
| `SKIP` | **条件没到**（少一个环境变量 / 少一个低权限账号 / 缺 python3） | **改判 FAIL**，并写明缺哪一条 |
| `N/A` | **设计上不存在这一格**（矩阵里对应 `—`） | 不变 |

为什么非要有 `N/A`：http 没有"命令语义错 → `GENERIC`"这一格——403/404/500 都是 `status` 字段里的
数据（§8.23，AGENTS §1.1）。它原先记 `SKIP`，于是给 http 一开 STRICT 就必然红：**把"设计性空缺"
和"条件没给"混进一个类，两边都验不成**。分开之后，`SKIP: 0` 才能真正当作"一格没漏"的门禁。

**一处实现，六处共用**：`PASS / FAIL / SKIP / N/A / section / assert / summary` 收进
`scripts/lib-assert.sh`，`acceptance-mongo.sh`、`acceptance-backend.sh`、`acceptance-db.sh`、
`acceptance-file.sh`、`acceptance-http.sh`、`acceptance-mq.sh` 各自 `source` 它。此前六个脚本各有
一份几乎相同的 `ok/bad/assert`（`skip()` 更只有部分脚本才有、且都没有 STRICT），而 `STRICT` 只写在
其中一个里——改一处另几处不跟。`assert` 的三条语义也一并收口：`!子串` 否定、stderr 进失败诊断
（**不参与匹配**：目标系统原文必须在信封里）、stdout 必须单行。汇总恒打印四个数字，读日志的人
不必猜这次有几种结果。

**http 的 5.1 从 `SKIP` 改成重试**：SIGINT 有可能早于宿主装好 handler 到达（进程按默认动作退出、
没有信封）。那是竞态，不是分类错误，所以重试最多 3 次；3 次仍早到才 `FAIL`——"重试里稳定复现的
断言"才配在 STRICT 下当门禁，而"永远 SKIP"等于这条用例永远不算验过。

**两个方向由 `scripts/acceptance-selfcheck.sh` 跑，缺一条等于没验**：

| 方向 | 做法 | 断言 |
|---|---|---|
| 正向 | `STRICT=1 bash <脚本>` | 条件齐备时 `SKIP: 0`；`skip()` 在 STRICT 下改为 **FAIL**（并写明缺哪一条），所以"该跑的被跳过"必然红 |
| 反向 | `env -u <VAR>... bash <脚本>` | 缺条件时退出码仍是 0（SKIP 不是失败）、`FAIL: 0`，且 `SKIP: N`（N == 缺的条件数） |

反向那条不靠"SKIP 数字对得上"就算完，还核一条**结构不变量**：

> 反向 PASS 数 + SKIP 数 == 正向 PASS 数

即"全部断言都还在，只是该跳的那几格从 PASS 挪到了 SKIP"。少一条断言、或多出一处静默跳过，这个等式都会破——
比逐个 grep 标签更难过期，也不用把"PASS 应等于 31"这种魔法数写进 CI（那是同一事实两处表达，加一条断言就得改 CI）。

**CI 覆盖**（都在现成 job 里，没有新增 job）：

| 步骤 | 正向 | 反向 unset |
|---|---|---|
| `postgres e2e` | `acceptance-backend.sh postgres` | `PG_LOW_DSN PG_BADAUTH_DSN` |
| `mysql e2e` / `redis e2e` | 同上 | `MYSQL_*` / `REDIS_*` 同名两个 |
| `mongo e2e` | `acceptance-mongo.sh` | `MONGO_ADMIN_DSN` |
| `oracle` | `acceptance-backend.sh oracle` | `ORA_LOW_DSN ORA_BADAUTH_DSN` |
| `e2e-file` | `acceptance-file.sh` | `SFTP_DENIED_DIR`（5.3 目录无权） |
| `e2e-http` | `acceptance-http.sh`，**只有正向** | 无（见下） |
| `e2e-mq` / `e2e-mq-security` | `acceptance-mq.sh` 五个 MODE，**只有正向** | 无（见下） |

三条"只有正向"的理由各不同，都不假装它们有反向：

- **http**：Linux 上它没有"条件没给"的格子——唯一固定空缺是 `N/A`（5.2），5.1 由重试兜住。没有可缺的条件，
  反向那一趟无从构造（硬造一个假开关等于给脚本加测试后门）。
- **mq**：缺凭据走 `${KAFKA_BROKERS:?}` / `${KAFKA_CA:?}` **硬失败**（退出 2），不是 SKIP——它没有 SKIP 分支。
  加 `STRICT=1` 不是为了当下有格子被跳，而是防止以后有人补一个 `skip()` 就静默变成"验过"。
- **`acceptance-db.sh`**：没有 SKIP 分支（`SKIP` 恒为 0，靠结构而不是靠断言保证），不套自检。

**本机实测**（Windows + 本地 `mongod 7.0.14`；`acceptance-db.sh sqlite` 与 `acceptance-http.sh` 零依赖可跑）：

- `acceptance-selfcheck ok: scripts/acceptance-mongo.sh｜正向 31 PASS / 0 SKIP；反向 30 PASS + 1 SKIP = 31`
- `acceptance-db.sh sqlite`：`PASS: 34 / FAIL: 0 / SKIP: 0 / N/A: 0`（重构前后一致）
- `acceptance-http.sh`（Windows）：`PASS: 13 / FAIL: 0 / SKIP: 1 / N/A: 1`——SKIP 是 5.1 的平台分支（Windows 无
  `CTRL_C_EVENT` 可达路径），`N/A: 1` 是 5.2
- 负例三条都红得住：`STRICT=1` 但缺 `MONGO_LOW_DSN` → 正向直接 `FAIL`（证明 STRICT 不是摆设）；
  `STRICT=1 bash scripts/acceptance-http.sh` 在 Windows 上把平台 SKIP 判成 `FAIL: 1 / SKIP: 0` 并退出 1；
  `--unset` 一个不触发 SKIP 的变量 → `反向 SKIP 数 0 ≠ 缺的条件数 1`；反向把 SKIP 当失败写错 → 退出码非 0 被抓。

**CI 实测**：run `47646012950`（五后端：pg 19/0、mysql 19/0、redis 20/0、mongo 31/0、oracle 21/0，反向各少 1~2 格
且等式全成立）。file / http / mq 三处接入后的 run 号见 §8.58。
**边界**：pg / mysql / redis / oracle / file 五条反向跑要真后端（本机没有 docker、也没有可控 sshd），所以那五条是
"CI 纪元"下的证据——自检包装本身的逻辑由 mongo 一例在本机逐条验过。

### 8.58 断言原语收口到六个脚本（2026-12-06）

§8.57 只把 `lib-assert.sh` 接进了三个 DB 脚本；`acceptance-file.sh` / `acceptance-http.sh` /
`acceptance-mq.sh` 仍各自带一份实现，**file 与 http 的 `skip()` 连 STRICT 都没有**，也就是说那两条的
SKIP 分支既没被执行过、也无法被判红。本轮补齐：

| 脚本 | 改了什么 | 本机证据 | CI 证据（run `47650942898`，16 job 全绿） |
|---|---|---|---|
| `acceptance-file.sh` | 删本地 5 个原语，`source` lib；汇总改 `lib_summary` | 语法检查 / 结构不变（本机无 sshd 不跑） | `e2e-file`：正向 `PASS: 33 / SKIP: 0`，反向 `PASS: 32 + SKIP: 1 = 33`，`acceptance-selfcheck ok` |
| `acceptance-http.sh` | 同上；5.2 由 `skip` 改 `na`；5.1 由 `skip` 改重试 3 次 | `PASS 13 / SKIP 1 / N/A 1`；`STRICT=1` 下平台 SKIP → `FAIL` 且退出 1 | `e2e-http`（直接 `STRICT=1`）：`PASS: 14 / SKIP: 0 / N/A: 1`，SIGINT 那条 `第 1 次` 即中 |
| `acceptance-mq.sh` | 删本地 4 个原语，`source` lib；汇总补 SKIP / N/A 两列 | 语法检查（本机无 broker 不跑） | `e2e-mq`：kafka 16、kafka-paging 19、mqtt 10，均 `SKIP: 0 / N/A: 0`；`e2e-mq-security`：kafka-sasl 18、mqtt-auth 10，同 |

http 的 `PASS` 从本机 13 涨到 CI 14，是因为本机那格（Windows 平台分支）在 ubuntu 上真跑了。

**为什么 file 能自检、http 与 mq 只有正向**：见 §8.57 的覆盖表及其后三条理由——"没有可缺的条件"和
"缺条件走硬失败"都不是"验过了"，写清楚比补一个假开关诚实。

**顺带修掉的一处失真**：`acceptance-mq.sh` 的汇总此前只打印 `PASS / FAIL` 两个数，SKIP 无处可看；
现在六个脚本的汇总形状一致（`PASS / FAIL / SKIP / N/A`），任何一份日志都能用同一条 grep 对账。

### 8.59 参数绑定：`db.query` / `db.write` 的 `params`（ADR-082，2026-12-07）

**缺口是什么**：四个 SQL 驱动的 `--sql` 一直"原样下发"，但**从不传 args**——`database/sql` 的绑定通道在
loom 里没有入口。agent 要传一个值只能拼进 SQL 文本，值里带单引号或换行，拼出来的语句就不再是它想要的语句。
这是 F7「驱动支持的一切语法通过」缺的那一半：语法过了，参数没过。

**改了什么**（纯插件增量，宿主一行没动）：

| 位置 | 改动 |
|---|---|
| `sdk/types/bind.go` | `BindArgs`：JSON 数组文本 → `[]any`（`json.Number` 区分 int64/float64；嵌套值与尾部多余内容 `BAD_ARGUMENT`） |
| `plugins/db-file` | `query` / `write` 传 `args...`；manifest 两个能力各加 `params` |
| `plugins/db-postgres` | `Query` 传 args；`write` 带 params 时走 extended（服务端拒绝多语句，原文透传）；manifest 同 |
| `plugins/db-mysql` | `QueryContext` / `ExecContext` 传 args；带 params 时**跳过** Raw 通道（否则参数被静默丢掉）；manifest 同 |
| `plugins/db-oracle` | `QueryContext` / `ExecContext` 传 args；manifest 同 |

**本机实测（`acceptance-db.sh sqlite`，一次跑完）**：

| 断言 | 结果 |
|---|---|
| G1 四类标量各自保型（`[1,"it's",null,true]`） | PASS `rows:[[1,"it's",null,1]]` |
| G2/G3 写入含引号+换行的值并读回 | PASS 逐字一致 |
| G4 占位符 2 个、参数 1 个 | PASS exit 1 + 驱动原文 `missing argument with index 2`（不预检） |
| G5 嵌套值 `[[1]]` | PASS `BAD_ARGUMENT(2)` + 给出做法 |
| G6 坏 JSON `[1,` | PASS `BAD_ARGUMENT(2)` |
| G7 `9223372036854775807` | PASS 精确（没有变成 9.223372036854776e+18） |
| G8 不带 `--params` 的老用法 | PASS 不变 |

**汇总**：`PASS: 42 / FAIL: 0 / SKIP: 0 / N/A: 0`（原 34 + 新增 8）。

**pg / mysql / oracle 的 7.1–7.6**（带引号的值往返、参数个数不符的驱动原文、嵌套拒绝、写路径绑定）在
`acceptance-backend.sh` 里，本机无这三个服务端，由 CI `e2e-backends` / `e2e-oracle` 跑——**未跑过的不算验过**，
CI 数字见下方；`db:redis` 那一支加的是负向断言（未声明 `params` → 宿主 fail-closed `BAD_ARGUMENT`）。

### 8.60 `db.schema` 的声明精确到列（2026-12-07）

**缺口**：`output_schemas["db.schema"]` 只到 `tables: {type: array}`（sqlite）或 `columns: {type: object}`
（pg/mysql/oracle）就断了。agent 读 `loom schema db.schema` 只能知道"有一个 tables 数组"，
要解析 `tables[].columns[].name` 得先跑一次看返回——自省面比实现面薄。

**为什么运行期对账救不了**：ADR-044 的 `schemacheck` 只比顶层键与顶层类型，
`type: array` 对任何数组都成立、`type: object` 对任何对象都成立，**opaque 声明永远匹配**，
所以漂移只能靠"声明本身被断言"来防。

**改法**：四个 SQL 驱动统一声明 `tables[].{name,kind,columns[].{name,type}}`（PG 多 `schema`），
`required` 只锁必有项（`tables[].name`/`kind`、`columns[].name`/`type`），`columns` 保持可选
（虚拟表可能拿不到列，db-file 的 schema 实现就是这样降级的）。

**断言**：`acceptance-db.sh sqlite` 新增 `C4c`——`loom schema db.schema` 的输出里必须出现
`"required":["name","type"]`（宿主把 manifest 的 JSON 重新 marshal，数组顺序保留，可作稳定锚点）。

**实测**：`acceptance-db.sh sqlite` `PASS: 43 / FAIL: 0 / SKIP: 0 / N/A: 0`；四个插件 module
`go test ./...` 全绿（含出参契约测试）。

### 8.61 `db.query` 的 `column_types` 与真实列类型逐字一致（2026-12-07）

**缺口**：`rows` 的值在插件层被 `norm()` 归一化成 JSON 形状（时间→RFC3339 字符串、JSONB→
字符串、BLOB→字符串），`columns` 只有名字。agent 拿到 `"2026-12-07T00:00:00Z"` 分不清
它是时间列、JSON 列还是普通文本列——类型信息在出参里没有位置（ADR-083）。

**改法**：`db.query` 出参增加 `column_types`，与 `columns` 同序等长，内容是驱动自述类型名：
- db-file / db-mysql / db-oracle：`Rows.ColumnTypes()` → `DatabaseTypeName()`；
- db-postgres：pgx 原生 `pgx.Rows` 没有 `ColumnTypes`，走 `rows.FieldDescriptions()` 的
  `DataTypeOID`，用 `c.c.TypeMap().TypeForOID(oid)` 反查服务端类型名（`int4`/`text`/`jsonb`…）。
  未注册的 OID 得到 `""`（"驱动没说"），不阻断结果返回。

**断言**（`acceptance-db.sh`，四个 SQL 分支共用）：

| 用例 | 断言内容 | 为什么这么断 |
|---|---|---|
| `C8` | 出参含 `"column_types":["` | 类型名非空（空数组渲染成 `[]`，不会命中 `["`） |
| `C8b`（sqlite） | 精确 `"column_types":["INTEGER","TEXT"]` | 证明**同序且是驱动原文**，不是我们造的统一名 |
| `C8c` | 同一查询 `row_count:1` 不变 | 证明加这个键没有动结果集本身 |

pg/mysql/oracle 的类型名口径随方言（`int4` / `INT` / `NUMBER`），故通用断言只要求非空，
具体取值在 `acceptance-backend.sh` 的真实后端步骤上核对——**不把方言名写死进通用断言**。

**实测**：`acceptance-db.sh sqlite` `PASS: 46 / FAIL: 0 / SKIP: 0 / N/A: 0`（43 → 46，新增
C8/C8b/C8c）；四个插件 module `go test ./...` 全绿。

### 8.62 二进制列无损出 JSON：`00 FF 80 FE` 不再残成三个 U+FFFD（2026-12-07）

**缺口（真机取证）**：`SELECT x'00FF80FE'` 经 `db.query` 出来是
`"rows":[["\u0000\ufffd\ufffd\ufffd"]]`。四个字节里有一个 NUL 和三个非法 UTF-8 字节，
旧 `norm` 把 `[]byte` 直接 `string()` 交给 JSON 编码器，编码器按规范替换成 U+FFFD——
原始字节永久丢失。这一条不是"显示难看"，是**读操作改写了数据**。

**改法**（ADR-084）：二进制值出成 `{"$b64":"..."}`（与入参同构，值自带标签），判据是
`column_types` 的驱动类型名而不是 Go 类型（go-sql-driver 对文本列也返 `[]byte`，按 Go 类型判
会把整表文本都编码掉）；类型名缺失且字节不是合法 UTF-8 时也按字节出。判定与编码只在
`sdk/types`（`IsBinaryColumnType` / `IsBinaryValue` / `BinaryValue` / `DecodeBinaryValue`）。

**断言**：

| 用例 | 断言 | 说明 |
|---|---|---|
| `C9` | 出参含 `"$b64":"AP+A/g=="` | `x'00FF80FE'` 的字节无损进 JSON，且形态自述 |
| `C9b` | 同一行 TEXT 列仍是 `plain` | 证明没有被"整表当二进制"的粗暴实现波及 |
| `C9c` | `"column_types":["BLOB","TEXT"]` | 证明判定来源是驱动原文类型名 |
| `C9d` | 表达式列 `SELECT x'00FF80FE'` 同样是无损对象 | 无类型名的列也不能退回 string()（那必然损坏） |
| 单测 | `TestQueryBinaryColumnBase64`（db-file） | 插件层直接钉住三件事，不依赖 CLI |
| `7.8`（backend） | pg `'\x00ff80fe'::bytea` / mysql `UNHEX` / oracle `HEXTORAW` | 四个驱动各自的造字节表达式，出口同一个 `{"$b64":...}` |
| `G9`/`G9b` | 入参 `[{"$b64":"AP+A/g=="}]` 写入 → 读回同一对象 | 读写同构：字节经驱动绑定进库，不被当成字面字符串 |
| `G9c`/`G9d` | 坏 base64 / 多带一个键 → `BAD_ARGUMENT(2)` | 二进制形态是显式契约，不能泛化成"传个对象也行" |

**实测**：`acceptance-db.sh sqlite` `PASS: 54 / FAIL: 0 / SKIP: 0 / N/A: 0`（46 → 49 → 53 → 54）；
`sdk/types` 与四个 db 插件 module `go test ./...` 全绿。

## Kafka 安全层（TLS + SASL）真实验证（2026-12-04）


能力早就实现了（`plugins/mq-kafka` 的 `buildDialer`），但一直没有**真实 broker** 作证——`audit/audit-v0.2.1` 把"SASL/TLS 需目标集群"写成了缺口，那是**验证缺口**，不是实现缺口。本轮在本机起了第二个 KRaft broker，只开 `SASL_SSL` 监听器：

| 项 | 配置 | 结果 |
|---|---|---|
| TLS 校验（自签 CA） | `tls: "true"` + `tls_ca: server.crt` | `mq.publish` → `{partition:0, offset:0}`；`mq.consume` 取回 base64 `hello-sasl-ssl`；`mq.partitions` → 3 分区 |
| TLS 跳过校验（联调） | `tls: "skip-verify"` | `mq.publish` → `offset:1`（同一 topic） |
| SASL/PLAIN + TLS | `sasl_mechanism: plain` + `sasl_user/app` | 发布/消费/自省三条全通 |
| SCRAM-SHA-256 + TLS | `sasl_mechanism: scram-sha-256` + 服务端 `SCRAM-SHA-256=[password=…]` 凭据 | `mq.publish` → `offset:2`；`mq.consume` 取回 2 条；`mq.partitions` 全通 |
| 凭据错误 | 同一 broker，错误 `sasl_password` | `CONNECT_FAILED` exit 5，message 为驱动原文 `could not successfully authenticate … with SASL: [58] SASL Authentication Failed` |

**broker 侧要点**（本机 Git-bash + JDK 21，踩过的坑按序记下，换机器重现时能省一轮）：
- `sasl.mechanism.inter.broker.protocol=PLAIN` 必须显式给，否则 `storage format` 直接 `requirement failed`。
- 单节点 `SASL_SSL` 且 `ssl.client.auth=none` 时，broker **自己**也要连自己，必须配 `ssl.truststore.*`，否则自签证书导致 `PKIX path building failed`，启动即退。
- 启用 SCRAM 需要 `listener.name.sasl_ssl.scram-sha-256.sasl.jaas.config=…ScramLoginModule`，缺了报 `Could not find a 'KafkaServer' or 'sasl_ssl.KafkaServer' entry in the JAAS configuration`。
- 凭据用 `kafka-configs.sh --alter --add-config 'SCRAM-SHA-256=[password=…]'` 写进元数据（要走 SASL_SSL 的 admin client 配置）。
- Windows 上 `kafka-storage.sh -c` 传绝对 `D:/…` 路径会让 log4j 认为 URL 缺 scheme；改用 `KAFKA_LOG4J_OPTS=file:///D:/…` 或传相对路径。

## Redis 安全层（TLS + ACL）真实验证（2026-12-04）

Windows 宿主上只有 Redis 5.0 移植版（无 ACL、无 TLS），验证改在 Linux 云主机上做：`redis-server 6.0.16`，只开 `tls-port 6390`（`port 0`），自签 CA + 服务端证书（SAN `IP:127.0.0.1`），`aclfile` 定义 `default >adminpass`（全权）、`app >apppass ~loom:* +@read +@write +ping`。loom 侧在同机 `make build` 后跑 `db.query/write`：

| 项 | 命令 | 结果 |
|---|---|---|
| TLS 建连（系统 CA 校验通过） | `db query -i redis-tls-admin --sql "PING"` | `rows [["PONG"]]`，`row_count 1` |
| ACL 用户 + 命名空间内写 | `db write -i redis-tls-acl --sql "SET loom:greet hi-from-loom"` | `affected 1` |
| 同实例读回 | `db query … "GET loom:greet"` | `rows [["hi-from-loom"]]` |
| ACL 键越界 | 同实例 `"SET other:k 1"` | `GENERIC` / exit 1，`NOPERM this user has no permissions to access one of the keys` |
| 密码错误 | `rediss://app:wrong@…/0` | `CONNECT_FAILED` / exit 5，`WRONGPASS invalid username-password pair` |
| 明文 DSN 打到 TLS-only 端口 | `redis://127.0.0.1:6390/0` | `CONNECT_FAILED` / exit 5，`EOF` |
| 客户端不信任该 CA | 临时移出系统信任库后重跑 | `CONNECT_FAILED` / exit 5，`x509: certificate signed by unknown authority` |

结论：`rediss://` 的 TLS 校验与 URL 内 `user:pass` 的 ACL 认证在真实 Redis 6 上行为符合预期。

## Redis 自定义 CA 与 Cluster 真实验证（ADR-062，2026-12-04）

同一台 Linux 云主机上补的第二轮：**测试 CA 不装入系统信任库**（`grep loom-test-ca /etc/ssl/certs/ca-certificates.crt` 为 0），另起三主分片 TLS 集群（`7000/7001/7002`，`cluster-enabled yes` + `tls-cluster yes`，`redis-cli --cluster create` 建簇，16384 槽全覆盖），插件侧用 `db:redis` 0.4.0。

| 项 | 配置 | 结果 |
|---|---|---|
| `tls_ca`（系统不信任该 CA） | `tls: true` + `tls_ca: …/ca.crt` | `PING` → `PONG`：**CA 只从参数生效**，不依赖操作系统信任库 |
| `tls: skip-verify` | 同一自签证书，不给 CA | `PING` → `PONG` |
| 不给 CA 也不跳过校验 | 仅 `rediss://` | `CONNECT_FAILED` exit 5，`x509: certificate signed by unknown authority`（证明前两条不是"碰巧通了"） |
| Cluster 建连 | `cluster: true` + `rediss://app:apppass@127.0.0.1:7000,127.0.0.1:7001,127.0.0.1:7002/0` + `tls_ca` | `PING` → `PONG`；6 个键跨分片批量写 → `affected: 6`；`GET loom:d` → `4` |
| 集群 ACL | 同一 `app` 用户（`~loom:*`） | 写 `other:z` → `NOPERM`；`MGET loom:a loom:b`（跨槽）→ `CROSSSLOT Keys in request don't hash to the same slot`（驱动原文） |
| 集群 `db.scan` | `--node 0/1/2` | 3+2+1 = **6 个键全取到**；`node=2` 时 `done:true`；`--node 9` → `BAD_ARGUMENT`「集群有 3 个分片（0..2）」
| 多地址但不加 `cluster` | 同一 DSN，省略 `cluster` | `GENERIC`，`MOVED 15012 127.0.0.1:7002`——显式开关不做自动探测 |
| 集群 `db.pipeline` | `SET loom:p1 x` + `GET loom:p1` | `count:2 failed:0` |

**踩到的两个真实约束（已写入 ADR-062）**：
1. **集群客户端需要 `CLUSTER` 权限**。`app` 用户没有 `+cluster` 时，`Connect` 阶段直接 `NOPERM … to run the 'cluster' command`（go-redis 建拓扑要读 `CLUSTER SLOTS`），表象是"连不上集群"。ACL 里必须给 `+cluster`（Redis 7 可细到 `+cluster|slots`）。
2. **`db.scan` 在集群上原本只扫一个分片**。`go-redis` 的 `ClusterClient` 没有集群级 SCAN，`Cmdable.Scan` 落到随机节点：实测 6 个键只回 3 个且 `done:true`——静默少给结果，比报错更糟。改为 `ForEachMaster` 逐分片扫描、分片按地址排序、`done` 仅最后一个分片归零时为真；单机 `node` 恒 0、传非 0 报错。

## Kafka 消费组与 broker 级 ACL 真实验证（ADR-063/064，2026-12-04）

环境：Kafka 4.4.0（KRaft，单节点 `node.id=2`），`SASL_SSL://127.0.0.1:59192`，PLAIN 用户 `app` / SCRAM 用户 `app`，插件 `mq:kafka` 0.3.0（新增 `mq.groups`、修 `available`）。

### A. 消费组语义（无 ACL，`kafka-tls` 实例）

| 项 | 操作 | 结果 |
|---|---|---|
| 新组首次消费 | `mq consume --group loom-audit-group --max-messages 3 --wait 5s` | **空批**（`messages:[]`，`next_offset:-1`）：broker `group.initial.rebalance.delay.ms=3000` 吃掉等待窗 |
| 同时限加长 | 同一命令 `--wait 20s` | 读到 `k2,k3,k4`，`next_offset:3`，`duration_ms:4026`——**首次入组约 4s**，与上一条互为对照 |
| 位点续读 | 换 `loom-live-group` 再消费 | 新组无 committed → 按 `StartOffset` fallback 从 0 起，重读全部 5 条；`loom-audit-group` 则从 3 起 |
| 组清单 | `mq groups` | `count:1`、`group:loom-audit-group`、`protocol_type:consumer`、`coordinator:2` |
| 组详情（已退出） | `mq groups --group loom-audit-group` | `state:Empty`、`member_count:0`、`offsets:[{topic,partition:0,committed:3,last:5,lag:2}]`、`total_lag:2` |
| 组详情（消费中） | 后台 `consume --wait 18s`，第 9 秒查组 | `state:Stable`、`member_count:1`、`assignments:[{topic:loom-grp-test,partitions:[0,1,2]}]`、`client_host:/127.0.0.1`、`client_id` 含 `github.com/segmentio/kafka-go` |
| `topic` 过滤 | `--group … --topic loom-grp-test`（该组只消费过另一 topic） | `offsets:[]`、`total_lag:0`、`count:0` |
| `available` 语义修正 | `mq offsets` | 5 条消息的分区：`first:0,last:5,available:5`（修正前 **6**）；两个空分区 `0/0/0`（修正前 **1**） |

### B. broker 级 ACL（`StandardAuthorizer`，`allow.everyone.if.no.acl.found=false`）

broker 增配 `authorizer.class.name=org.apache.kafka.metadata.authorizer.StandardAuthorizer`、`super.users=User:admin;User:ANONYMOUS`（后者是 KRaft **controller listener 自身注册**所需——不加会 `CLUSTER_AUTHORIZATION_FAILED` 卡在启动，实测日志见 `kafka-authorizer.log`）。ACL：`User:app` 对 topic `loom-acl-allowed` 与 group `loom-acl-group` 全操作；`loom-acl-denied` 与 `loom-acl-nogroup` 不给。

| 项 | 操作 | 结果 |
|---|---|---|
| 有权限写 | `mq publish --topic loom-acl-allowed` | `ok:true`，`partition:0,offset:0` |
| 无权限写 | `mq publish --topic loom-acl-denied` | **`CONNECT_FAILED` exit 5**，`[29] Topic Authorization Failed: the client is not authorized to access the requested topic` |
| 有权限读 | `mq consume --topic loom-acl-allowed --group loom-acl-group` | 读到消息，`next_offset:1`（`duration_ms:4118`，同上入组延迟） |
| 组无权限 | 同 topic，`--group loom-acl-nogroup` | **`GENERIC` exit 1**，`fetching message: [30] Group Authorization Failed: the client is not authorized to access a particular group id`（kafka-go 重试到等待窗结束才抛出，实测 10.3s） |
| 建连与元数据 | `mq partitions --topic loom-acl-allowed` | `count:3` 正常；同命令打 `loom-acl-denied` → `GENERIC` + 同一句 `[29]` 原文 |
| 组清单 | `mq groups`（`app` 无 cluster 级 ACL） | `count:1` 正常返回——4.4 的 `group.version` 路径下 ListGroups 未要求 cluster DESCRIBE |
| 组详情越权 | `mq groups --group loom-acl-nogroup` | `GENERIC` + `[30] Group Authorization Failed…` 原文 |
| 位点查询越权 | `mq offsets --topic loom-acl-denied` | `GENERIC` + `[29]` 原文 |
| lag 在 ACL 下仍正确 | 追加 3 条后 `mq groups --group loom-acl-group` | `committed:1,last:4,lag:3,total_lag:3` |

**结论**：`mq.groups` 的组状态/成员分配/lag 三项在真实 broker 上语义正确（含"消费中"这一动态态）；broker 级 ACL 的允许与拒绝两条路径都通，拒绝时 `error.message` 是 Kafka 原文、不发散。ACL 打开后**同一类授权失败在不同能力路径上落到了不同错误码**（写 `CONNECT_FAILED` / 读 `GENERIC`），已在 ADR-064 记为已知缺口（不加专用码的理由与后续方案都在那里）。

复现资产（`dist/` 已 gitignore）：`kafka-acl.properties`、`kafka-acl-start.sh`、`kafka-acl-setup.sh`、`admin-client.properties`。验证完成后 broker 已恢复原 `kafka-sasl.properties`（无 ACL），并复查 `mq publish` 正常。

## Kafka 分区语义与消费组可观测（ADR-069/070，2026-12-05，v0.2.8）

环境：本机 Kafka **4.4.0 KRaft**（单节点双角色），`SASL_SSL + PLAIN`（`app/app-secret`），broker 级 `StandardAuthorizer` + `allow.everyone.if.no.acl.found=false`，topic `loom-lag` 3 分区 / `loom-one` 1 分区。全部经 `loom` 真实调用，不是单测替身。

### A. 分区选择（修掉"全落 0 号分区"）

| 操作 | 结果 |
|---|---|
| 9 条带不同 key 的 `mq publish` | 落在 **p0=2 / p1=5 / p2=2**（修前 8 条全落 p0） |
| 同 key `order-1` 连发 3 次 | 三次都是 **p1**（同一 key 稳定落同一分区） |
| 8 条无 key 的 `mq publish` | 分区集合 **{0,1,2}**（`nil` key 走随机，不是固定哈希） |
| ACL 拒绝的 topic（带 key / 无 key） | `AUTHORIZATION_FAILED`，原文 `[29] Topic Authorization Failed…`，exit 7 |

### B. 无组消费：不再静默只读一个分区

| 操作 | 结果 |
|---|---|
| `mq consume --topic loom-lag`（3 分区，无组、无 partition） | `BAD_ARGUMENT`，exit 2，message 点名"给 --group 或配置 partition" |
| `mq consume --topic loom-one`（1 分区，无组） | `ok:true`，取回 1 条，exit 0（常见用法不变） |
| `mq consume --group loom-g-2`（已授权组） | `ok:true`，取回 4 条，exit 0 |

### C. 组授权拒绝必须报错，不许伪装成空批

| 操作 | 修前 | 修后 |
|---|---|---|
| `mq consume --group loom-g-noacl`（无 group READ 权限，窗口 5s） | `ok:true` + `count:0`（看起来"没积压"） | `AUTHORIZATION_FAILED`，exit 7，原文 `[30] Group Authorization Failed…` |
| `mq groups --group loom-g-noacl` | 已是 exit 7（对照项） | 不变 |

### D. `mq.groups` 逐分区 lag（含 `lag:null` 可达性）

| 场景 | `offsets` 行 | `total_lag` |
|---|---|---|
| 部分提交（`loom-g-2`，只在 p1 提交到 9） | p0 `committed:-1, lag:null, last:14`；p1 `committed:9, lag:3, last:12`；p2 `committed:-1, lag:null, last:7` | `3`（只累加已知） |
| 从未提交（`loom-lag-group --topic loom-lag`） | 3 行全部 `committed:-1, lag:null` | `0` |
| 单分区 topic（`--topic loom-one`） | 1 行 `committed:-1, lag:null, last:1` | `0` |

修前第 1 行只输出 p1 单独一行（行集取自 `OffsetFetch`），`lag:null` 在真实 broker 上不可达；修后行集以 `ReadPartitions` 的真实分区为准，三种情形都出满行。

## HTTP OAuth2 真实验证（ADR-065，2026-12-04）

两侧都用**公网真实服务**：令牌端点是 Duende IdentityServer 演示实例（`https://demo.duendesoftware.com/connect/token`，公开的 `client_credentials` 客户端 `m2m`/`secret`），业务端点用 `https://httpbingo.org`（回显请求头）与 `https://demo.duendesoftware.com`（自带 401/403 语义）。插件 `http:raw` 0.2.0。

| 项 | 配置 / 操作 | 结果 |
|---|---|---|
| 令牌派生 + 注入 | `auth: oauth2`，`GET /headers` | `status:200`；httpbingo 回显里 **`Authorization: Bearer eyJ…`** 就是刚换到的 access_token（RS256 JWT，`aud:api`、`client_id:m2m`） |
| 缓存生效（进程内） | 同一次插件进程内连打两次 | 单测断言"取令牌 1 次、业务端点 2 次"；**跨 CLI 调用不复用**（一次调用一个进程，实测每次都各取一次令牌，约 +2.3s） |
| 错误凭据 | `client_secret: definitely-wrong` | `CONNECT_FAILED` / exit 5，`token_url 返回 400: {"error":"invalid_client"}`——端点原文 + 状态码，无友好化包装 |
| 401 有界重试 | `GET /status/401`（恒 401） | `ok:true` + `status:401`（4xx 是数据）；`duration_ms:5964` vs 同实例 `GET /status/200` 的 `2457`——**恰好两倍**，即"重取令牌 + 重发一次"后停手，不是循环 |
| 配置越界 | `auth: oauth2` 同时给 `token` / 缺 `token_url` / `token_url` 非绝对 URL | 连接期 `BAD_ARGUMENT`（单测覆盖 4 组 + 叠加认证 1 组） |

**一个必须讲清的代价**（已写进 ADR-065 与 README）：令牌缓存的作用域是**一个插件进程**。loom 的"一次调用一个进程、无隐藏状态"决定了两次 `loom http get` 之间不共享令牌，因此每次调用都各取一次。要在多次调用间摊薄，需要长驻会话能力（尚未提供）。

## 授权失败（`AUTHORIZATION_FAILED`，exit 7）真实验证（ADR-066）

**目的**：证明"连上了、认证过了、只是这个身份不许"能被单独判出来（exit 7），并且**认证失败仍然是 5**——两类不能混。
所有用例都是"允许"与"拒绝"两侧对照，不是只测拒绝。

准备：PG 17.2（`127.0.0.1:55432`）建表 `authz_probe` 与仅 LOGIN 的 `limited` 角色；MySQL 8.0.28（`127.0.0.1:53306`）建库 `authzdb`、用户 `limited` 只 `GRANT SELECT ON authzdb.t`；Kafka 4.4.0 KRaft 开 `StandardAuthorizer`（`allow.everyone.if.no.acl.found=false`，`User:app` 仅对 topic `loom-acl-allowed` 与 group `loom-acl-group` 有 `All`）；SFTP 用公网 `test.rebex.net`（demo 账号，只读）。

| 系统 | 操作 | 结果 | 退出码 |
|---|---|---|---|
| PostgreSQL | 超级用户 `pg` 读 `authz_probe` | `ok:true`，1 行 | 0 |
| PostgreSQL | `limited` 读 / 写 `authz_probe` | `AUTHORIZATION_FAILED` + `错误: 对表 authz_probe 权限不够 (SQLSTATE 42501)` | **7** |
| MySQL | `limited` 读被授权的 `t` | `ok:true`，1 行 | 0 |
| MySQL | `limited` `INSERT INTO t` / 读未授权的 `secret` | `AUTHORIZATION_FAILED` + `Error 1142 (42000): INSERT command denied…` / `SELECT command denied…` | **7** |
| MySQL | 口令错误（`limited:wrong`） | `CONNECT_FAILED` + `Error 1045 (28000): Access denied…` | 5 |
| Kafka | `app` 向 `loom-acl-allowed` 生产 | `ok:true`，`offset:0`（再发 `offset:1`） | 0 |
| Kafka | `app` 向无 ACL 的 `loom-acl-denied` 生产 | `AUTHORIZATION_FAILED` + `[29] Topic Authorization Failed…` | **7** |
| Kafka | `mq groups --group loom-acl-group` | `ok:true`，`state:Dead`→消费后 `Empty`、`offsets:[{committed:2,last:2,lag:0}]` | 0 |
| Kafka | `mq groups --group other-group`（无组 ACL） | `AUTHORIZATION_FAILED` + `[30] Group Authorization Failed…` | **7** |
| SFTP | `demo` 向 `/loom-probe.txt` 写入（服务端只读） | `AUTHORIZATION_FAILED` + `permission denied` | **7** |
| SFTP | 口令错误实例 `rebex-bad` | `CONNECT_FAILED` + `ssh: handshake failed: ssh: unable to authenticate…` | 5 |

**两个由真机暴露、并已修掉的实现缺陷**（不是重构，是错）：

1. **`mq groups` 没找协调者**：kafka-go 的 `Client.DescribeGroups`/`OffsetFetch` 只发到调用方给的地址。单 broker 侥幸通过，ACL 测试里第一次就撞上 `[16] Not Coordinator For Group`。改为先 `FindCoordinator` 再请求（`coordAddr`）。这条对**多 broker 集群**是必然故障，不是边角。之后又暴露出同一位置的**时序**问题：查一个从未提交过的组，第一轮仍是 16、第二轮才正常（broker 尚未为该组加载协调者）——`describeGroups` 改为最多 3 轮有界重试（300ms，重试前重新找协调者）。修完复测：`--group never-existed-group` 返回 `state:Dead`（不再是 16），已有组照常。
2. **`fsErr` 只认 `*sftp.StatusError`**：`pkg/sftp` 的 `normaliseError` 会把 `SSH_FX_PERMISSION_DENIED` **转换成 `os.ErrPermission`**，于是真实服务器上的权限拒绝一直落在 `GENERIC`（实测 exit 1）。改为先 `errors.Is(err, os.ErrPermission)`，再兜 `StatusError`。单测同步加了 `os.ErrPermission` 用例——**原先的用例只构造 StatusError，正是因为只测自己以为的形状才没抓到**。
3. 附带：`mq groups` 里 `ListGroups/DescribeGroups/OffsetFetch` 的响应级错误（`resp.Error`/`g.Error`/`p.Error`）原本直接写 `GENERIC`，绕过统一映射；已全部改走 `fail()`。

**一个 broker 侧时序（记录，不是缺陷）**：全新清盘的 KRaft broker 起来后，`__consumer_offsets` 尚未创建，此时查组会返回 `[15] Group Coordinator Not Available`；等约十秒（offsets topic 自动创建）后同一命令正常。这是 broker 自身的初始化窗口，loom 原样透传、不隐藏。

**Redis `NOPERM`**（云主机 Ubuntu，Redis 6.0.16，`127.0.0.1:56379`）：用 `ACL SETUSER limited on >limited-pw ~allow:* +@read +ping` 造出"能读 `allow:*`、不能写"的身份。

| 操作 | 结果 | 退出码 |
|---|---|---|
| `limited` `GET allow:greeting`（默认用户已写入 `hello`） | `ok:true`，1 行 `hello` | 0 |
| `limited` `SET allow:greeting hacked`（无写权限） | `AUTHORIZATION_FAILED` + `NOPERM this user has no permissions to run the 'set' command…` | **7** |
| `limited` `GET other:key`（不在 `~allow:*` 内） | `AUTHORIZATION_FAILED` + `NOPERM this user has no permissions to access one of the keys…` | **7** |
| `limited` 错口令 | `CONNECT_FAILED` + `WRONGPASS invalid username-password pair` | 5 |
| 默认用户 `GET allow:greeting` | `ok:true` | 0 |

**第三个真机缺陷（同一类）**：`db.query` 的 `engine.do()` 有自己的一段错误分支（`net.Error`→5、其余→`GENERIC`），**没有走 `classify()`**。于是 `NOPERM` 在 `db.query` 上仍是 `GENERIC`，只有 `db.pipeline`/`db.scan` 才对——**同一个插件里三条命令给两种答案**。已改为 `do()` 一律走 `classify()`。这条与 Kafka 的响应级错误、SFTP 的 `os.ErrPermission` 是同一个病根：**映射函数存在，但某条路径绕过了它**。

## HTTP 真实系统验证：Jenkins / Nexus / Jira / Confluence（2026-12-05）

**为什么这一轮才有**：ADR-059 的 `http:raw` 之前只用 httpbingo 回显、GitHub API、Duende 的 OAuth2 验证过"能不能发请求"。这几家够验传输与认证，但验不出**只属于具体产品的协议怪癖**——比如 Jenkins 的 crumb、Nexus 的 EULA 前置、Jira 的 401 语义。它们的服务端软件本身免费可分發，所以不需要任何账号就能搭出"真系统"：搭起来的是真协议实现，不是 mock。

### A. Jenkins（自建真实实例）

环境：Jenkins LTS（`get.jenkins.io/war-stable/latest`）+ JDK 21，`--httpPort=18080`；`init.groovy.d` 建真实安全域（`HudsonPrivateSecurityRealm`，用户 `admin`，`FullControlOnceLoggedIn`，匿名无读权限）；**CSRF 保护保持默认开启**（不为了迁就客户端去削弱目标系统）。

| 操作 | 结果 | 退出码 |
|---|---|---|
| `http get --path /api/json`（basic） | `200`，`jobs:[]` | 0 |
| `http send POST /createItem?name=loom-probe&mode=…`（**无** preflight） | `403` + `No valid crumb was included in the request` | 0（status 是数据） |
| 同上，**带** `preflight: jenkins-crumb` | `200`，任务创建成功 | 0 |
| `http get --path /job/loom-probe/api/json` | `200`，`description` 与发送的 XML 一致 | 0 |
| `http send POST /job/loom-probe/build` | `201` + `Location: /queue/item/1/` | 0 |
| 15s 后 `GET /job/loom-probe/lastBuild/api/json` | `200`，`number:1`、`result:SUCCESS` | 0 |
| `GET /job/loom-probe/doDelete` 后再 GET | `404` | 0 |
| 错口令实例 `jenkins-badauth` | `401`（`ok:true`） | 0 |

**真机暴露并修掉的两个缺陷**：

1. **crumb 与会话必须同行（ADR-067）**。`DefaultCrumbIssuer` 的令牌绑 `JSESSIONID`；插件"无 cookie jar"的设计把取令牌时的 `Set-Cookie` 丢了，于是真机稳定 403。原来的单测只比对请求头里有没有 `c1`，假服务器不绑会话，**测试全绿而功能全废**。修法：只在 `preflight: jenkins-crumb` 时挂一个纯内存 `cookiejar`（进程内、不落盘、不跨实例）；默认面仍无 jar。新增 `TestJenkinsCrumbSessionBound`（把"绑定"建进假服务器）与 `TestNoJarWithoutPreflight`（守住默认面）。
2. **`path` 里的 `?` 被编码进路径（ADR-068）**。按 curl 习惯写 `--path "/createItem?name=x"` 时 `?` 变成 `%3F`，请求打到 `/createItem%3Fname=...`，Jenkins 回 404 而信封 `ok:true`——**客户端静默改写了 URL**，agent 会误判成"资源不存在"。修法：在第一个 `?` 处切开、解析进 query；`#` 显式拒绝；同一个键同时出现在 `path` 与 `--query` 时点名报 `BAD_ARGUMENT`（不静默择一）。

### B. Nexus Repository Community Edition 3.99.0-15（自建真实实例）

环境：官方 `nexus-3.99.0-15-win-x86_64.zip`，JDK 25（3.99 的 class file 是 69，JDK 21 起不来），`127.0.0.1:8081`，`admin` + 首启生成的 `admin.password`。

| 操作 | 结果 | 退出码 |
|---|---|---|
| `GET /service/rest/v1/status` | `200` | 0 |
| 错口令实例 `nexus-badauth` | `401` | 0 |
| `GET /service/rest/v1/repositories` | `200`，7 个仓库（maven2/nuget，hosted/proxy/group） | 0 |
| `GET /service/rest/v1/system/eula` → `POST` 同端点（回填 `disclaimer` + `accepted:true`） | `200` → **`204`**（空 body）→ 复查 `accepted:true` | 0 |
| `PUT /repository/maven-releases/com/example/loom-probe/1.0/…txt` | `201` | 0 |
| `GET` 同一路径 | `200`，body 与写入内容**逐字节一致** | 0 |
| `DELETE` 同一路径 → 再 `GET` | `204` → `404` | 0 |
| `POST /service/rest/v1/repositories/raw/hosted` 建仓库 | `201` | 0 |
| `DELETE /service/rest/v1/repositories/loom-probe-raw` | `204` | 0 |

这一组同时验了三件容易出错的事：**204 空 body 不崩**、**201/404/401 都是数据不是错误**、**写 → 读 → 删的闭环**（不是"发出一发就以为成功"）。

### C. Jira（Atlassian 公开实例 `jira.atlassian.com`，Server/DC 10.3.29）

| 操作 | 结果 | 退出码 |
|---|---|---|
| `GET /rest/api/2/serverInfo`（匿名） | `200`，`baseUrl`/`version` 正确 | 0 |
| `GET /rest/api/2/myself`（匿名） | `401`（`ok:true`，status 是数据） | 0 |

### D. Confluence（Atlassian 公开实例 `confluence.atlassian.com`）

| 操作 | 结果 | 退出码 |
|---|---|---|
| `GET /rest/api/content?limit=1` | `200`，`size:1`、取回真实标题 | 0 |
| `GET /rest/api/content/search?cql=type=page&limit=2` | `200`，`size:2` | 0 |

### E. Jenkins 带参构建与 Nexus 组件分页（2026-12-05，v0.2.8）

| 操作 | 结果 | 退出码 |
|---|---|---|
| Jenkins `POST /job/loom-param/buildWithParameters`（`--content-type application/x-www-form-urlencoded`，body `MSG=hello-from-loom&FLAG=true`） | `201` + `Location: /queue/item/2/` | 0 |
| Jenkins `POST .../buildWithParameters --query '{"MSG":"via-query","FLAG":"false"}'`（参数走查询串） | `201` + `Location: /queue/item/3/` | 0 |
| Jenkins `GET /queue/item/2/api/json?tree=...executable` 轮询 | 解析到 build `#1` | 0 |
| Jenkins `GET /job/loom-param/1/api/json?tree=actions[parameters[name,value]]` | `SUCCESS`，参数逐字回读 `MSG=hello-from-loom; FLAG=True`（#2 为 `MSG=via-query; FLAG=False`） | 0 |
| Nexus `GET /service/rest/v1/components?repository=loom-page`（100 组件/页） | `200`，`items:100` + `continuationToken:e6d5c654` | 0 |
| Nexus 上一页带 `&continuationToken=` 续读 | `200`，`items:20`，token 空 → 共 120 条、**无重复无遗漏** | 0 |
| Nexus 伪造 token | `400`（`ok:true`，HTTP 状态就是数据） | 0 |

结论：两条真实客户端的"常用动作"（带参触发构建 + 队列轮询、大仓库翻页）已闭环，`--body` 的表单编码路径与 `path` 查询串解析在两处独立真机上都对得上。分页由调用方按 `continuationToken` 逐页取用，loom 单次调用只发一个请求，不做隐式翻页（无状态）。

### F. 仍然没测的（如实留着）

- **Jira / Confluence 的写路径与凭据形态**：`POST /rest/api/2/issue`、附件上传（Jira 要 `X-Atlassian-Token: no-check`）、Confluence 建页，都需要一个可写站点 + API token；Atlassian Cloud 免费站点要账号，Server 版要 license。属于"需要真实系统接入但无法接入"，按用户口径保持现状。**认证头拼装本身已被覆盖**：`basic`（email:token 只是 basic 的一种取值）、`bearer`（PAT）、`header`（`X-Atlassian-Token`）三条路径在 httpbingo 回显与 Jenkins/Nexus 真机上均已验证生效。
- Nexus 的 Docker/NPM/NuGet 专用客户端语义（本插件是通用 REST 传输，不做格式专有协议）。

## Redis Cluster 第二轮：全量遍历与分片枚举竞态（2026-12-05，v0.2.9）

**起点**：上一轮（2026-12-04「Redis 自定义 CA 与 Cluster」）已经把 cluster 分支在 **TLS + ACL** 的三主集群上跑通了建连、跨分片批量写、`db.scan --node`、`MOVED` 原文。这一轮换**明文 TCP** 重起一套三主集群，专门验两件上一轮没查的事：① **全量遍历的完整性**（按 `node`/`cursor` 把三片扫完，与 `dbsize` 之和逐一对账，查重查漏）；② `db.scan` / `db.schema` 在集群上的**分片覆盖是否稳定**（多次重复，不是跑一次就算）。

**环境**：Ubuntu 云主机上 `download.redis.io` 源码编译 **Redis 7.2.5**（该机无 docker、无 apt 包），`cluster-enabled yes` 起 7000/7001/7002，`redis-cli --cluster create --cluster-replicas 0` 组成 **3 主 0 从**，`cluster_state:ok`、16384 槽全分配。

**实例**（`~/loom-home-redis/config.yaml`）：

| 实例 | 配置 | 用途 |
|---|---|---|
| `rc` | `dsn: redis://127.0.0.1:7000,127.0.0.1:7001,127.0.0.1:7002/0` + `cluster: "true"` | 正确的集群客户端 |
| `rc_single_bad` | 同上但只有一个地址 | cluster=true 的入参校验 |
| `rn` | `dsn: redis://127.0.0.1:7000/0`（单机客户端指向集群节点） | 漏配 cluster 时的行为 |

**结果**：

| # | 操作 | 结果 | 退出码 |
|---|---|---|---|
| 1 | `db.query SET k1 v1`（key 落在别的分片） | `ok:true` + `OK`——go-redis `ClusterClient` 内部跟随 `MOVED`，调用方零感知 | 0 |
| 2 | `db.query MSET {u1}a 1 {u1}b 2`（hash tag 同 slot） | `ok:true` | 0 |
| 3 | `db.query MGET {a}1 k1`（跨 slot） | `CROSSSLOT Keys in request don't hash to the same slot`（原文，`GENERIC`） | 1 |
| 4 | `db.write SET w1 v1` | `affected:1` | 0 |
| 5 | `db.pipeline` 4 行（两个 hash tag 分属不同分片 + 1 行跨 slot） | 前 3 行逐条 `ok:true`（`INCR` 回 `2`），第 4 行 `ok:false` + `CROSSSLOT` 原文，`count:4 failed:1`，整体 `ok:true` | 0 |
| 6 | `db.scan` 按 `node`/`cursor` 全量遍历（`count=2`） | 3 分片共 5 次调用取到 **7 个键，无重复无遗漏**，与三节点 `dbsize` 之和（2+1+4=7）一致 | 0 |
| 7 | `db.schema` | **7 个键、按名字有序**（修前只回 1 个——`KEYS` 只落一个分片，ADR-072） | 0 |
| 8 | `cluster: "true"` 但 DSN 只有一个地址 | `BAD_ARGUMENT`：`cluster=true 需要 DSN 给出多个地址…` | 2 |
| 9 | 未配 `cluster`、单机客户端指向集群节点（`rn`） | `MOVED 12706 127.0.0.1:7002` **原文透出**（`GENERIC`） | 1 |

**结论 1（`MOVED` 不需要特判）**：正确配置下 `MOVED` 由 go-redis 在客户端内部跟随，插件与宿主都不参与；只有**实例配错**（把集群当单机连）时才会看到 `MOVED` 原文——那正是 I4 要的形态：原文给 agent，不装饰、不猜、不自动改写 DSN。上一轮已记录同一现象（`MOVED 15012`），这一轮独立复现。因此**不为 cluster 加「重定向感知」分支**。

**结论 2（真集群上抓到一个静默漏数据的缺陷）**：`db.scan` 间歇回报 `nodes:2`——3 分片里少一个，末片还可能提前 `done:true`。根因是 `ClusterClient.ForEachMaster` **并发**回调（每主节点一个 goroutine），插件在回调里无锁 `append`；`go test -race` 直接命中 DATA RACE（`masters=2` 与 `for=3` 同时出现），修前 60 次扫描 **4 次**只拿到 2 个分片（≈7%）。同一轮还发现 `db.schema` 在集群上只回 1 个键（`KEYS` 只落一个分片）。两处一并修（ADR-072），修后 60/60 次 `nodes:3`、`db.schema` 稳定 7 键、`-race` 干净。

### D. 拓扑会变的那一半：主从切换、`ASK`、迁移后的全量一致性（同日补测）

环境换成 **3 主 3 从**（`--cluster-replicas 1`），控制面用 `redis-cli` 直接操纵集群，loom 只当被测客户端（每次调用都是新进程，不缓存任何拓扑）。脚本化在 `scripts/redis-cluster-lab.sh` + `scripts/acceptance-redis-topology.py`，从干净 checkout 跑一遍 **29 项断言 0 失败**（本轮另用非默认端口 7100-7105 重跑，证明脚本不绑死 7000）：

```bash
REDIS_SRC=~/redissrc/redis-7.2.5/src CLUSTER_DIR=~/rediscluster-lab \
  PORTS="7000 7001 7002 7003 7004 7005" bash scripts/redis-cluster-lab.sh
REDIS_CLI=~/redissrc/redis-7.2.5/src/redis-cli LOOM_BIN=./dist/loom \
  LOOM_HOME=~/loom-home-redis REDIS_PID_DIR=~/rediscluster-lab \
  python3 scripts/acceptance-redis-topology.py
```

| 场景 | 操作 | 结果 |
|---|---|---|
| 优雅切换 | `CLUSTER FAILOVER`（对 `7000` 的从节点） | 从节点升主、原主降从；loom 读 `GET base`、写 `SET after-failover` 全部照常 |
| 切换后枚举 | `db.scan --node 0` | 仍报 `nodes:3`（主节点集合变了，分片数没变，排序按地址仍稳定） |
| 切换后直连旧主 | 单机实例 `rc_old` → `GET base` | `GENERIC` / `MOVED 14824 127.0.0.1:7002` 原文 |
| 硬故障（脚本化） | `kill -9` 一个带从节点的主（`cluster-node-timeout 5000`） | 实测 **9s / 12s** 内其从节点升主；`db.write`、`db.query`、`db.scan --node 0`（仍 `nodes:3`）、全量扫描与三主 `dbsize` 对账全部照常 |
| 槽迁移 | `SETSLOT IMPORTING/MIGRATING` + `MIGRATE` 掉 `{mig}a`（`{mig}b` 故意留在源上） | 源节点回 `ASK 13513 127.0.0.1:7001`；loom 读 `{mig}a` **自动 `ASKING` 后读到值**，读 `{mig}b` 仍由源节点服务 |
| 迁移窗口内多键 | `MGET {mig}a {mig}b`（同槽） | `TRYAGAIN Multiple keys request during rehashing of slot`——服务端原文透出（`GENERIC`），没有被包装成「键不存在」 |
| 迁移收尾 | 先搬完槽内所有键，再 `SETSLOT NODE` 到所有主节点 | 槽归属切换、两个键都可读；`db.scan` 扫到的键数 == 三主 `dbsize` 之和；`db.schema` 与 `db.scan` 键集合一致 |

**一条操作红线（不是 loom 的缺陷，但会让人以为「数据丢了」）**：先 `SETSLOT NODE` 再搬键（顺序反了），未搬走的键会**物理留在原节点、但谁也读不到**——原节点已经不再拥有该槽，回 `MOVED`，新主上又没有这个键，于是 `GET` 返回 `nil`，看起来和「键不存在」一模一样。Redis 官方流程要求先把槽内键搬空再改归属（脚本里 `countkeysinslot == 0` 就是这一步的断言）。loom 在这里没有可做的事：它按拓扑走，拓扑本身错了它不该猜。

### E. 规模与全集群不可用（同日补测，关闭上一轮遗留的两项）

数据用 `scripts/redis-cluster-load.py` 灌：**`redis-cli --pipe` 和 `redis-benchmark` 都不跟随 `MOVED`**，300k 条里 199,963 条报错、只写进入口节点负责的槽；所以脚本自己按 CRC16 算槽、按 `CLUSTER NODES` 分组，每个主节点走一条 pipeline。

| 项 | 实测（3 主各 10 万键） |
|---|---|
| `db.schema`（集群） | 插件内 **1.65s** / 墙钟 2.13s，stdout **9.3MB**，行数 == 三主 `dbsize` 之和 |
| `db.schema`（单机对照） | 1.71s / 2.20s，行数 == `dbsize` —— 逐分片 `KEYS` 的合并成本与单机同量级 |
| `db.scan` 全量（`--count 1000`） | 300 次调用、28.2s、平均 **0.094s/次**（其中 ≈0.08s 是进程启动 + 插件握手，与库大小无关） |
| 全集群 `kill` | exit **5** / `CONNECT_FAILED`，原文 `dial tcp 127.0.0.1:7100: connect: connection refused`，2.5s 放弃，`result` 为 `null` |

**结论**：`db.schema` 的 O(全库键数) 在 30 万键上是秒级，真正的约束不是耗时而是**单次调用的产出体积**（9.3MB 一坨 JSON）。是否分页属于「agent 一次能拿多少」的契约问题，不是目标系统的能力边界；按 §1.1 不替 agent 截断，写进文档让人自己选：结构盘点用 `db.schema`，大库取键用 `db.scan`（`--count` 自己定）。

全集群不可用时 `exit_code=5` + `CONNECT_FAILED` + 驱动原文 + `result:null`，符合 I3/I4，没有把「连不上」伪装成空结果。

### F. 传输加密与账号授权：TLS + ACL（同日补测）

这条补的是之前明确缺的「TLS / ACL」。前提先说清楚：**默认 `make` 出来的 Redis 不带 TLS**（`--tls-port` 直接报 `Missing implement of connection type tls`），本机 `make BUILD_TLS=yes` 重编后才有 `redis-cli --tls`。集群用 `scripts/redis-cluster-tls-lab.sh`：3 主 TLS-only（7300-7302，`tls-cluster yes` + `tls-replication yes`），证书由脚本用 openssl 现生成（CA + `SAN=DNS:localhost,IP:127.0.0.1`）。14 项断言全过：

| 场景 | 结果 |
|---|---|
| `rediss://` 三地址 + `cluster: "true"` + `tls_ca` | 读写正常，`db.scan` 仍 `nodes:3` |
| 不给 `tls_ca`（自签证书） | exit 5 / `CONNECT_FAILED`，原文 `tls: failed to verify certificate: x509: certificate signed by unknown authority` |
| `tls: "skip-verify"` | 能连上（只在校验明确关掉时） |
| ACL 只读账号 `+@read +cluster +ping` | `GET`/`db.scan`/`db.schema` 可用；`SET` → exit **7** / `AUTHORIZATION_FAILED`，原文 `NOPERM User loomro has no permissions to run the 'set' command`，且数据未被改动 |
| ACL 账号只给 `+@read` | 连不上：exit 5 / `CONNECT_FAILED`，原文 `NOPERM User loomro-min has no permissions to run the 'cluster|shards' command` |

**两条操作事实（不是 loom 的规则，是 Redis 与客户端的约束）**：

1. **ACL 是 per-node 配置，不随集群传播**。只在入口节点 `ACL SETUSER`，其余节点不认这个账号，表现为随机的 `WRONGPASS invalid username-password pair`。每个节点都要建。
2. **集群客户端的 ACL 最小集是 `+@read +cluster +ping`**，只给 `+@read` 会被 `CLUSTER SHARDS` 或 `PING` 卡住。loom 不替用户放宽权限、也不把 `NOPERM` 改写成「请检查 ACL」——原文给 agent，退出码区分「授权失败(7)」与「连不上(5)」。

### G. 双向 TLS（客户端证书）、TLS 下的故障转移、翻页游标（2026-12-05，同日第三轮）

上一节 F 留了两条「没测」：mTLS 与 TLS 下的故障转移。查下来第一条其实**不是没测，是没有这个能力**——插件只映射 `tls`/`tls_ca`，没有客户端证书这条路径。按 ADR-073 补了 `tls_cert`/`tls_key`（成对、fail-closed），实验室与验收一并脚本化：`scripts/redis-cluster-tls-lab.sh` 新增 `MTLS=1`（服务端 `tls-auth-clients yes` + 用同一个 CA 签发 `certs/client.crt|key`）与 `REPLICAS=1`（3 主 3 从），断言写在 `scripts/acceptance-redis-mtls.py`，**23 项 0 失败**：

```bash
REDIS_SRC=~/redissrc/redis-7.2.5/src CLUSTER_DIR=~/rctls-mtls \
  PORTS="7600 7601 7602 7603 7604 7605" REPLICAS=1 MTLS=1 \
  bash scripts/redis-cluster-tls-lab.sh
REDIS_CLI=~/redissrc/redis-7.2.5/src/redis-cli LOOM_BIN=./dist/loom \
  LOOM_HOME=~/loom-home-mtls TLS_DIR=~/rctls-mtls/certs REDIS_SEED_PORT=7600 \
  REDIS_PID_DIR=~/rctls-mtls python3 scripts/acceptance-redis-mtls.py
```

| 场景 | 结果 |
|---|---|
| `tls_ca` + `tls_cert` + `tls_key`（服务端要求客户端证书） | `PING`/`SET`/`GET` 正常；同一命令连跑两次都成功（每次都是新进程、新建连接，无隐藏状态） |
| 只有 `tls_ca`、不带客户端证书 | exit **5** / `CONNECT_FAILED`，原文 `remote error: tls: certificate required`，`result:null` |
| 只给 `tls_cert`、不给 `tls_key` | exit **2** / `BAD_ARGUMENT`，报错点名缺 `tls_key`（不猜另一半、不静默退化成不认证） |
| 有客户端证书但不给 `tls_ca` | exit **5** / `CONNECT_FAILED`，原文 `tls: failed to verify certificate: x509: certificate signed by unknown authority` |
| TLS 集群 `db.schema` / `db.scan` | 逐分片照旧：`db.schema` 14 键 == `db.scan` 翻页键集（14） |
| **TLS 下的故障转移**：`kill -9` 该键所属主节点 | 窗口期内每次调用都是 exit 5 / `CONNECT_FAILED` + 原文 `dial tcp 127.0.0.1:7600: connect: connection refused`；**6.8s** 后同一条命令读到原值（从节点升主，`go-redis` 在一次调用内重取拓扑）；另一轮实测 **8.4s** |

**顺带修掉一个「翻页要靠调用方自己推」的坑**：`db.scan` 原来只回 `node`/`cursor`，换分片这件事得由调用方自己判断「cursor 归零 ⇒ node+1」。本轮验收脚本第一版就写错了——51 次调用、每次返回同一批键、`done` 永远 `false`（不是插件算错，是契约要求调用方推导两维游标）。改成出参加 `next_node`/`next_cursor`（插件算好，调用方原样回填），`nextPage` 抽成纯函数 + `TestNextPage` 钉住；真集群上翻完全库 **3 次调用**、键无重复、与 `db.schema` 键集一致。

**结论**：mTLS 不再是能力缺口，两条遗留的「没测」都关掉了。TLS 与明文在**故障转移语义上没有差异**——拓扑重取发生在客户端连接层，加密与否不影响。

## HTTP 大响应：`max_bytes` 截断的真实对账（2026-12-05，本机）

`max_bytes`/`truncated` 早就写在契约里，但一直没有对着**真实大对象**验过。本机 Nexus（8081，`loom-page` raw 仓库）现传一个 3 MiB 随机二进制文件（`trunc/big.bin`，`Content-Length: 3145728`），用 `nexus` 实例（basic auth）读回：

| 操作 | 结果 |
|---|---|
| `http.get --path /repository/loom-page/trunc/big.bin`（默认 `max_bytes=1MiB`） | `status:200`、`size:1048576`、`truncated:true`、`encoding:base64`（二进制走 base64）；解码后**逐字节等于原文件前 1 MiB**（是前缀，不是拼出来的） |
| `--max-bytes 4194304` | `size:3145728`、`truncated:false`、`encoding:base64`；解码 **3,145,728 字节与原文件逐字节一致** |

**结论**：截断是**读多少给多少**，不报错、不丢信号（`truncated:true` 明说）；`size` 是返回字节数，与 `body` 解码后长度一致。要完整大文件由 agent 自己抬 `max_bytes`——按 §1.1，上限是「一次能给 agent 多少」的契约参数，不是目标的限制。

## Kafka 同组并发消费：两个进程、一个组（2026-12-05，本机）

用户明确要求 CLI 无状态（"常驻会话不是 loom 的职责"），因此这里要回答的是：**两个 `loom mq consume` 进程用同一个 group 同时跑，会不会重复投递、会不会互相干扰**。本机 SASL_SSL broker（59192，`StandardAuthorizer`）上对 3 分区 topic `loom-lag`、已授权组 `loom-g-2` 做两进程同时消费（各 `--max-messages 6 --wait 12s`）：

| 观察 | 实测 |
|---|---|
| 两个进程都正常结束 | A `ok:true` exit 0、取 6 条；B 同 |
| 分区互斥 | A 只拿到 partition 1、B 只拿到 partition 0（组成员各自持有不相交的分区） |
| 重复投递 | **0 条**（两份结果按 `topic/partition/offset` 合并后无重复） |
| 提交情况（`mq groups --group loom-g-2`） | `state:Empty`、`member_count:0`、`p0:committed=6 lag=12`、`p1:committed=15 lag=0`、`p2:committed=-1 lag=null` |

**这条要如实说的语义**：无状态 CLI 每次调用都是**新成员入组 → 拿到自己那份分区 → 读满 `max_messages` 或等窗到期 → 提交并退出**。所以：

1. **一次调用只覆盖被分给它的分区**。`p2` 这一轮两条进程都读满了 `max_messages` 就退出，`p2` 根本没被读——这不是漏数据，是"这一条命令只做这么多"，下一次调用（或调大 `--max-messages`）继续。
2. **入组要等 broker 的 rebalance 延迟**（本机 `group.initial.rebalance.delay.ms=3000`），所以等待窗短于它时会拿到空批，属正常现象，已记在 §「Kafka 消费组与 broker 级 ACL」。
3. **不能指望「并发即提速」**：每次调用都是短暂成员，成员进出本身触发 rebalance。要并行吞吐就多开几个 `--group` 不同的调用，或接受每条命令各自入组的开销。

## 本机回归：PG / MySQL 重启后复跑（2026-12-05）

把本机停掉的两套服务端按原数据目录重启（PG：`dist\pkgs\pg\bin\postgres.exe -D dist\pgdata -p 55432`；MySQL：`dist\pkgs\mysql\...\mysqld.exe --datadir=dist\mysqldata --port=53306`），复跑既有能力：

| 服务 | 结果 |
|---|---|
| PostgreSQL | `scripts/acceptance-pg.ps1`（实例 `neon` 指向本机 55432）：**PASS=49 / FAIL=0 / WARN=1**，覆盖类型往返、多语句、DDL/DML 事务、自省、错误保真、信封契约、3 进程并发、每请求独立会话 |
| MySQL | `db.query`/`db.write`（建表 + `REPLACE`）/读回/`db.schema` 全部 ok；受限账号 `mysql-limited` 读正常、写 → exit **7** / `AUTHORIZATION_FAILED` + `Error 1142 (42000): INSERT command denied to user 'limited'@'localhost' for table 'smoke_t'`（MySQL 原文） |

**顺带修一处脚本误报（不是 loom 缺陷）**：`acceptance-pg.ps1` 的 E6 只认英文 `syntax error`，而本机 PG 的 `lc_messages` 是中文，服务端回的是 `语法错误 在 "SELEC" 或附近的 (SQLSTATE 42601)`——**原文保真（I4）是对的，是断言偏英文**。断言改为同时接受 `syntax error` / `42601` / `语法错误`，并写明理由：I4 要的是"原文不被改写"，不是"原文必须是英文"。

**一条观察（不改）**：MySQL 的 `db.schema` 会把 `mysql`/`sys` 等系统库的表一并列出（`information_schema` 视角下的可见范围）。这是"这个实例里有什么"的如实回答，不是缺陷；要只看业务库由库账号权限或调用方过滤决定（§1.1：不替调用方裁剪）。

## 误用即报错：五类"看起来成功"的调用被拦下（ADR-074，2026-12-05，本机）

**修复前实测（都是 `exit 0`）**：`loom db frobnicate` → 0 字节 stdout + 用法进 stderr；`--sql "select 1"` 后面再跟一个位置参数 → 被丢弃；`--output yaml` → 给 json；`--timeout 999s` → 静默 300s、`--timeout abc` → 静默 30s；`mq consume --max-messages 5000`（声明 `[1,1000]`）→ 插件静默换成 10 条。

**修复后真机口径**（`dist\audit-home`，宿主 0.4.0，全部为**一次命令一个进程**）：

| 调用 | exit | error.code | message |
|---|---|---|---|
| `db frobnicate -i sqlite` | 2 | `BAD_ARGUMENT` | `unknown command "frobnicate" for "loom db"（可用: pipeline query scan schema write）` |
| `db query -i sqlite -i … "select 1"`（位置参数） | 2 | `BAD_ARGUMENT` | `unknown command "select 1" for "loom db query"` |
| `db query -i sqlite --sql "select 1" --output yaml` | 2 | `BAD_ARGUMENT` | `--output 本版本仅支持 json，收到 "yaml"` |
| `db query … --timeout 999s` | 2 | `BAD_ARGUMENT` | `--timeout 上限 5m0s（03 §5），收到 999s` |
| `db query … --timeout abc` | 2 | `BAD_ARGUMENT` | `--timeout 不是合法的 Go duration（如 30s/500ms）：time: invalid duration "abc"` |
| `db query … --max-rows -1`（声明 `minimum: 0`） | 2 | `BAD_ARGUMENT` | `--max-rows 取值 -1 超出声明范围 [0,+∞]` |
| `db scan -i redis --count 5000`（声明 `[1,1000]`） | 2 | `BAD_ARGUMENT` | `--count 取值 5000 超出声明范围 [1,1000]`（1 ms，**未建连**） |
| `mq consume -i kafka --topic loom-lag --max-messages 0` | 2 | `BAD_ARGUMENT` | `--max-messages 取值 0 超出声明范围 [1,1000]`（1 ms，**未建连**） |
| `loom db`（无子命令） | 0 | — | stdout 0 字节，用法走 stderr（合法请求，不是误用） |

**正常路径未回归**（同一次会话、同一 home）：

| 能力 | 结果 |
|---|---|
| `db.query`（sqlite） | `ok:true`，`select 1` |
| `db.schema` / `db.scan` / `db.query`（redis，本机 56379） | `schema` 3 键；`scan --count 10` 回 `keys`+`next_node:0`+`next_cursor:0`+`done:true`；`GET probe:a` → `"1"` |
| `cache.get`（cache-memory） | `ok:true`（键不存在 → `value:null`，不是错误） |
| `http.get`（Nexus 8081） | `ok:true`，`status:200` |
| `mq partitions` / `mq publish` / `mq consume --group`（本机 59092） | 3 分区；publish 回 `partition:2,offset:0`；组消费回 2 条消息 + `next_offset:1` |
| `echo hello`（静态命令面） | `ok:true`，`echo: hello` |

**环境记录（不是缺陷，但会骗人）**：`loom plugin install --dir X` 是**复制** `X/loom-plugin-<kind>-<driver>[.exe]` 到插件目录并登记 SHA-256，它**不会替你编译**；`X` 里放的若是旧二进制，装进去的就是旧代码（本次 `db scan --help` 一度显示旧的 `node` 描述就是这么来的）。正确顺序是 `loom plugin build --dir X` → `loom plugin install --dir X`（`plugins/*/plugin.yaml` 的 `version` 与二进制内 manifest 一致也拦不住这种情况——版本相同、内容不同）。

**顺带观察（已由 ADR-075 处理）**：本机新建的 KRaft broker 首次组消费会碰 `Group Coordinator Not Available`（`__consumer_offsets` 尚未就绪），等约 15 s 后成功；这是 broker 启动期状态，原文透传不变，但**错误类别**已在 v0.4.1 归到 `CONNECT_FAILED`——见下一节。

## Kafka 错误类别：组协调器未就绪（15/16）→ `CONNECT_FAILED`（ADR-075，2026-12-05，本机）

**验证条件（可复现）**：单节点 KRaft 全新数据目录（`dist\kafka-retry-data`，格式化后启动，broker 59292 / controller 59293，`group.initial.rebalance.delay.ms=0`），`LOOM_HOME=dist\retry-home`（只装 `mq:kafka`），插件 `0.4.1`。端口一开就立刻发起组消费——`__consumer_offsets` 尚未就绪的窗口只有几秒。

| 调用 | v0.4.0（旧） | v0.4.1（现） |
|---|---|---|
| `mq consume --topic loom-retry --group retry2-G1 --wait 2s`（首窗） | exit 1 `GENERIC`，message `[15] Group Coordinator Not Available: …` | **exit 5 `CONNECT_FAILED`**，message 与上面逐字相同 |
| 同窗口随后几次（`retry2-G2..G5`） | exit 1 `GENERIC`，`[16] Not Coordinator For Group: …`（**由路径推定**：旧版 `fail` 只认授权，其余一律默认码） | **exit 5 `CONNECT_FAILED`**，原文不变 |

**中途踩到并修掉的真机缺陷**：`probeGroupAccess` 首版把 `describeGroups` 已分类的错误又包了一层 `fail`，实测 `[15]` 变成 `exit 1` + message `CONNECT_FAILED: [15] …`（类别降级 + 前缀污染，违反 I4）。现由 `fail` 的 `PluginError` 透传守卫兜住，`retriable_test.go` 的 `TestFailDoesNotRewrap` 钉死。

**边界：语义错不进这个集合**（同一 broker，窗口过后）：

| 调用 | exit | error.code | message |
|---|---|---|---|
| `mq partitions --topic loom-no-such` | 1 | `GENERIC` | `[3] Unknown Topic Or Partition: the request is for a topic or partition that does not exist on this broker` |
| `mq publish --topic loom-retry`（全新 broker 上第一次写，topic 自动创建未完成） | 1 | `GENERIC` | `[3] Unknown Topic Or Partition: …` |

即"你要的东西不存在"仍是 `GENERIC`（重试确实可能变好，但那是 broker 自动建 topic 的副作用，不是 loom 该替 agent 判断的事；见 ADR-075「为什么不用 `Temporary()`」）。

**正常路径未回归**：`mq publish` 两次 → `offset:0`；`mq consume --group retry3-ok --wait 3s` → 2 条消息；`mq groups` → 1 个组。

**环境记录**：`kafka-storage` 的类名是 `kafka.tools.StorageTool`（`org.apache.kafka.tools.*` 不存在）；`controller.quorum.voters` 与 `--standalone` 互斥，同时给会直接报 `You cannot specify controller.quorum.voters and format the node with --initial-controllers or --standalone`；`.bat` 启动器在本 shell 仍不可用，一律 `java -cp "libs\*" <MainClass>` 直起。

## 错误分类审计：删除文本启发式（ADR-076，2026-12-05）

**审计范围**：11 个插件的全部 `types.E(...)` 与分类函数（`queryErr` / `classify` / `fail` / `fsErr`）。

| 插件 | 审计前 | 现在 | 依据 |
|---|---|---|---|
| `db:postgres` | `strings.Contains(lower,"connection")` 猜连接失败 | `*pgconn.PgError` 42501→7、28xxx→5；`pgconn.SafeToRetry` + `net.Error`→5；其余 GENERIC | ADR-076 |
| `db:mysql` | `"connection"/"dial tcp"/"refused"` 三串子句 | `*mysql.MySQLError` 号：1044/1142/1143/1227→7，1045/1698→5；`driver.ErrBadConn`/`net.Error`→5；其余 GENERIC | ADR-076 |
| `db:oracle` | 7 条子串规则（含 `"tns:"`、`"unable to connect"`） | 按 `ORA-\d{5}` 错误号：01031→7，01017/28000/28001/12154/12514/12541/12545/12560/12571→5；`net.Error`→5；其余 GENERIC | ADR-076 |
| `db:redis` | 任意 error 上 `HasPrefix("NOPERM")` | `redis.HasErrorPrefix`（库自带：只认服务端错误类型 + 前缀）NOPERM→7、NOAUTH/WRONGPASS→5；`net.Error`→5；其余 GENERIC | ADR-076 |
| `db:file` / `db:redis` 其余路径 | 已是"驱动原文 + 少量类型判定" | 未改 | — |
| `file:sftp` | `os.ErrPermission` / `*sftp.StatusError` | 未改（本来就是类型判定） | ADR-066 |
| `mq:kafka` | 文本无判定；`fail` 只认授权 | 上一轮已加可重试集合 + `PluginError` 透传 | ADR-075 |
| `mq:mqtt` / `http` / `cache:memory` / `echo` | 无文本启发式 | 未改 | — |

**真机验证（Redis 7.2.5，VM 上的 ACL 实验：用户 `loomro` 只有 `+get`/`+ping`）**：

| 动作 | 服务端原文 | `errors.As(redis.Error)` | `HasErrorPrefix("NOPERM")` | classify 结果 |
|---|---|---|---|---|
| `SET loom:probe 1` | `NOPERM User loomro has no permissions to run the 'set' command` | true | true | `AUTHORIZATION_FAILED`(7) |
| 错误口令连接 | `WRONGPASS invalid username-password pair or user is disabled.` | true | false（命中的是 `WRONGPASS`） | `CONNECT_FAILED`(5) |

**本机补充（Windows Redis 5.0.14，无 ACL）**：`requirepass s3cret` 下用错误口令 → `exit 5 CONNECT_FAILED`，message `ERR invalid password`（驱动原文，未改写）；正确口令 `GET loom:x` → `ok:true`、`rows:["1"]`。

**未真机回归的部分（诚实标注）**：`db:oracle` 的分类改写只有单测（本机无 Oracle，按既定口径不做本机实测）。MySQL / PG 已在同日补齐真机三连，见下表。

**PG 17.2（`127.0.0.1:55432`）三连（插件 0.1.2）**：

| 场景 | 服务端原文 | exit | error.code |
|---|---|---|---|
| `pg-limited` 读无授权的 `secret_table` | `错误: 对表 secret_table 权限不够 (SQLSTATE 42501)` | 7 | `AUTHORIZATION_FAILED` |
| `pg-badauth2` 口令错（hba 强制 scram） | `failed to connect to \`user=badpw database=postgres\`: 127.0.0.1:55432 … failed SASL auth: … (SQLSTATE 28P01)` | 5 | `CONNECT_FAILED` |
| `pg` 写错关键字 `slect 1` | `错误: 语法错误 在 "slect" 或附近的 (SQLSTATE 42601)` | 1 | `GENERIC` |
| `pg` 正常 `select 1 as n` | — | 0 | —（`rows:[1]`） |

**MySQL 8.0.28（`127.0.0.1:53306`）三连（插件 0.1.2）**：

| 场景 | 服务端原文 | exit | error.code |
|---|---|---|---|
| `mysql-limited` 读未授权的 `authzdb.secret_table` | `Error 1142 (42000): SELECT command denied to user 'limited'@'localhost' for table 'secret_table'` | 7 | `AUTHORIZATION_FAILED` |
| `mysql-badauth` 口令错 | `Error 1045 (28000): Access denied for user 'limited'@'localhost' (using password: YES)` | 5 | `CONNECT_FAILED` |
| `mysql` 写错关键字 `slect 1` | `Error 1064 (42000): You have an error in your SQL syntax; … near 'slect 1' at line 1` | 1 | `GENERIC` |
| `mysql` 查不存在的表 | `Error 1146 (42S02): Table 'mysql.no_such_table' doesn't exist` | 1 | `GENERIC` |
| `mysql-limited` 正常 `select 1 as n` | — | 0 | —（`rows:[1]`） |

**环境记录**：`mysqld --skip-name-resolve` 会让 `127.0.0.1` 不再映射到 `root@localhost`，本机 root 免密登录随之变成 `1045`；要让 `mysql` 实例可用，起动时**不能**带该参数。PG 侧这台机器的 `pg_hba` 首行是 `trust`，口令错也连得上（`exit 0`）——要复现 28P01 必须给目标角色单独加一条 `scram-sha-256` 规则并 `pg_reload_conf()`。

**超时（exit 6）真机**：本机 PG 17.2，`db query -i pg --sql "select pg_sleep(8)" --timeout 2s` → **2.2s 返回 `exit 6 TIMEOUT`**，message `rpc call Invoke cancelled (soft cancel honoured)`（超时没有"目标系统原文"可透传，这条文本由宿主 SDK 产生，属 §5.5 的既定语义）；对照 `select pg_sleep(0.2) --timeout 5s` → `exit 0`、`rows:[""]`，证明 6 不是"慢"而是"到点"。未落的类别：`exit 6` **不会**被降级成 1（GENERIC）或 5（CONNECT_FAILED）——`queryErr` 只在拿到驱动错误时参与分类，取消路径根本走不到那里。

**证据矩阵（每个错误码 × 每个后端；"真机"=打过真实服务端，"单测"=只有类型正反例，"CI"=由 acceptance 脚本在 CI 里真跑，"—"=该插件不产生这个码）**：

| 错误码 | PG | MySQL | Oracle | Redis | Kafka | MQTT | SFTP | HTTP | Mongo |
|---|---|---|---|---|---|---|---|---|---|
| 0 OK | CI + 真机 | CI + 真机 | CI | CI + 真机 | CI | CI | CI | CI（`acceptance-http.sh` 本地服务端 `/ok`） | CI（`acceptance-mongo.sh`：读 / 写 / 聚合 / 索引自省） |
| 1 GENERIC | CI（语法错）+ 真机（42601/1146） | CI（语法错）+ 真机（1064/1146） | CI | CI（语法错）+ 真机（WRONGTYPE） | CI（broker 关掉 `auto.create.topics.enable`，`partitions` 查未知 topic → `[3]` 原文）+ 真机 | CI（发布主题带通配符 → broker 断连） | CI（`file list` 不存在的目录 → `no such file`） | CI（信号测试：请求飞行中 `SIGINT` → `CANCELLED`；不稳时 SKIP） | CI（`filter {"$bogus":1}` → 服务端 `unknown top level operator`） |
| 5 CONNECT_FAILED | CI + 真机（28P01） | CI + 真机（1045） | CI（01017） | CI + 真机（WRONGPASS/NOAUTH） | CI（连不上 / SASL / TLS） | CI（错口令 / 匿名被拒） | CI（闭端口 → `refused`；错口令 → `unable to authenticate`）+ 真机（rebex） | CI + 真机（闭端口 → `dial tcp … actively refused it`；httpbingo 对照 0） | CI（错口令 → 服务端 18 `Authentication failed`） |
| 6 TIMEOUT | CI（`pg_sleep(5)` + `--timeout 1s`；本机真机 2.2s 返回） | CI（`SLEEP(5)` + `--timeout 1s`） | CI（`DBMS_SESSION.SLEEP(5)`） | CI（`BLPOP` 阻塞 5s） | CI（`consume --wait 5s --timeout 1s`） | CI（同上） | CI（stalling 端口：只 accept 不发 SSH banner + `--timeout 2s` → `did not return in grace window`） | CI（`/slow` 睡 5s，1s 处返回，实测 1041ms） | CI（`failCommand` failpoint 让 `find` 阻塞 8s + `--timeout 2s` → 3s 返回；服务端需 `--setParameter enableTestCommands=1`，09 §8.56） |
| 7 AUTHORIZATION_FAILED | CI（42501）+ 真机 | CI（1142）+ 真机 | CI（01031） | CI（NOPERM）+ 真机 | CI（`StandardAuthorizer` + 无 ACL 用户 → `[29] TOPIC_AUTHORIZATION_FAILED`）+ 真机 | —（只归 5） | CI（目录 `mode 000` → STATUS permission denied） | —（403/401 都是 `status`，exit 0） | CI（只读角色写集合 → 服务端 13 `not authorized`） |

**这张表被机器盯着**：`internal/cli` 的 `TestErrorCodeMatrix` 按**后端粒度**双向对账。

标记写在 acceptance 脚本的断言描述里，形如 `[E<码>:<后端>]`：

- `assert "[E7:pg] 4.5.3 授权拒绝 → exit 7"` —— 只对 `pg` 这一格作证；
- `assert "[E6:$BACKEND] 4.5.2 慢语句 … → exit 6"` —— 这一行是按驱动参数化跑的，`$BACKEND` 由脚本头部
  的 `# matrix-backends: pg mysql oracle redis` 自述展开成四个后端，四格一起作证。

为什么不用脚本级标签：`acceptance-backend.sh` 一个脚本服务四个后端，"这个脚本里有这条断言"并不等于
"postgres 那一格真的跑过"。对账规则两条：矩阵标 `CI` 的格 → 该后端脚本里必须有 `[E<码>:<该后端>]`；
脚本里出现 `[E<码>:<后端>]` → 矩阵该格必须以 `CI` 起头。标签里的后端名还必须在脚本自述里出现过，
写错名字（`[E7:postgres]`）直接报错，不会静默失效。

两个方向都做过变异验证：把 `[E6:$BACKEND]` 改成 `[E6]` → 方向一红（`pg`/`oracle`/`redis` 三格同时报）；
把 MQTT 的 `5` 从 `CI` 降级成 `真机` → 方向二红。`真机` / `单测` / `未做断言` / `—` 不参与对账：
真机是本地记录，CI 无法核实。

`db:file` / `cache:memory` / `echo` 不涉及目标系统错误分类，不在表内。表里 `CI` 项由 `e2e-backends` /
`e2e-oracle` / `e2e-mq` / `e2e-file` / `e2e-http` 每次 push 重跑。**Mongo 列由另一个脚本承载**：
`acceptance-backend.sh` 通篇是 `--sql` / `columns+rows` 的断言，Mongo 没有 SQL，套进去只会把每条断言变成
if 分支；`scripts/acceptance-mongo.sh` 用同一套 PASS/FAIL/SKIP 与同一套 `[E<码>:<后端>]` 标签，在同一个
`e2e-backends` job 内跑（`mongo:7` service）——所以这列同样每次 push 重跑，不靠本地记录。

**能力覆盖是另一张表，同样被机器盯着**：`TestCapabilityCoverage` 遍历每个第一方插件的 `plugin.yaml`，要求声明的**每个能力**都在某个 `scripts/acceptance-*.sh` 里真被调用过一次（形如 `L http send --instance …`），否则红。确实不该出现在脚本里的进豁免表并**写明理由**——目前只有 `cache.get/set/del`（进程内实现，无目标系统，由插件单测覆盖回环与 TTL）与 `echo.echo`（协议骨架，模板产物）。豁免项若不再被任何插件声明（改名/删除后的僵尸豁免）也报错，理由是：没有理由的豁免，半年后没人分得清它是"设计如此"还是"忘了做"。

这张表与错误码矩阵分工不同：这里问"这个能力有没有被调用过"，矩阵问"这个后端的这个错误码有没有证据"。粒度只到 kind + 能力名——同一脚本服务多个 DSN 驱动时（`db query` 跑四次），文本命中分不清是哪个驱动，那件事由后端级标签负责。

本轮据此补了两条真缺口：`http.send`（POST / PUT 原样发出、body 逐字、写方向的 404 仍是数据）与 `mq:groups` 的 `ListGroups`（不带 `--group`，不碰协调者；带 `--group` 的 lag 路径仍只有真机记录）。

**CI 已固化**：`scripts/acceptance-backend.sh` 新增 4.5 节（语义错→1、超时→6、授权拒绝→7、口令错→5），`e2e-backends` 为 PG/MySQL/Redis 各建一个"只有登录权"的账号并导出 `*_LOW_DSN` / `*_BADAUTH_DSN`，`e2e-oracle` 在容器里建 `ora_probe`（只有 `CREATE SESSION`）。没给对应 DSN 的项打印 **SKIP**（与 PASS/FAIL 分开计数），所以"没验"永远不会显示成"验过"。首跑绿：run `47512591512`，12 个 job 全 success（含 `e2e-oracle` 的 01031→7 / 01017→5）。首次真跑还逼出一个真缺陷：MySQL 的超时被报成 `5`，修完（ADR-077）后 run `47514932954` 12 job 全 success，`docs/09` 上表里 `mqtt 1` / `sftp 7` / `mysql 6` 三格即由该 run 提供证据。

两条**踩过一次才知道**的 fixture 事实（不是产品缺陷，是"要让被测代码撞到对的那道墙"）：

- MySQL 的低权限账号只给 `USAGE` 时，DSN 带库名连上去就先被 **1044**（`Access denied for user … to database`）挡住——那属于"连不上"（5），根本走不到表级检查。必须给一个与 SELECT 无关的库级权限（本次 `CREATE TEMPORARY TABLES ON loom.*`），才会得到 1142 → 7。
- Redis 的低权限账号用 `ACL SETUSER … +get +ping` 建；`SET` 才会命中 `NOPERM`。若给了 `+@all` 就退化成"什么都通过"，测不到 7。

**HTTP / SFTP 的错误分类补充（本机真机，2026-12-05）**：

| 动作 | 结果 | message |
|---|---|---|
| `http get -i bin --path /status/200`（httpbingo） | 0，`status:200` | — |
| `http get` 指向闭端口 `127.0.0.1:9` | 5 `CONNECT_FAILED` | `Get "http://127.0.0.1:9/": dial tcp 127.0.0.1:9: connectex: No connection could be made because the target machine actively refused it.`（`net/http` 原文，Windows 措辞） |
| `http get --path /delay/6 --timeout 2s` | 6 `TIMEOUT`（2.2s 返回） | `rpc call Invoke cancelled (soft cancel honoured)` |
| `file list -i rebex-bad`（`test.rebex.net` 错口令） | 5 `CONNECT_FAILED` | `ssh: handshake failed: ssh: unable to authenticate, attempted methods [none password], no supported methods remain` |
| `file list -i rebex`（正确口令） | 0，2 个条目 | — |

**http 为什么没有 `GENERIC` 格**：http 插件只有三个出口——`0`（含一切 HTTP 状态码，403/401/404/500 都是 `status` 字段里的数据）、`6`（我方 deadline）、`5`（传输层失败；`context.Canceled` 归 1）。它没有"命令语义"可以错，所以"语义错 → 1"这条用例在 http 上不存在。这是设计，不是漏测：把状态码变成错误码等于替对端解释业务语义（AGENTS §1.1）。

`scripts/acceptance-http.sh`（CI job `e2e-http`）用 python3 标准库起一个真实 HTTP 服务端来钉住这条契约，CI run `47516657635` 实测 9 PASS / 0 FAIL：

| 断言 | 结果 | 说明 |
|---|---|---|
| `GET /ok` | exit 0、`status:200` | body 原文可读 |
| `GET /forbidden`（服务端回 403） | exit 0、`status:403` | 状态码是数据 |
| `GET /missing`（404） | exit 0、`status:404` | 同上 |
| 闭端口（`127.0.0.1:1`） | exit 5、message 含 `refused` | 原文透传 |
| `GET /slow`（服务端睡 5s）+ `--timeout 1s` | exit 6、**1041ms** 返回 | 断言耗时 < 3s：证明是"我方时钟到了"而不是"答完了" |

服务端只是"对端"，不是被测对象——所以用标准库而不是引第三方包。

**`db-oracle` 与 `db-redis` 的 `6` 从"未验"变成 CI**：慢的动作必须由服务端自己产生，不能拿网络延迟凑。Oracle 用 `BEGIN DBMS_SESSION.SLEEP(5); END;`（`DBMS_SESSION` 执行权默认给 PUBLIC，不需要 `DBMS_LOCK` 那种额外授权，走 `db write` 因为它是匿名块）；Redis 用 `BLPOP loom:never-exists 5`（键不存在就一直阻塞）。两者都在 `acceptance-backend.sh` 4.5.2，有 DSN 就走断言，没有就 SKIP。

`exit 6` 这一行现在**没有空格了**：`file-sftp` 的 `6` 由 `acceptance-file.sh` 5.5 补上（v0.4.10）。做法是起一个
"只 `accept`、一个字节都不发"的 TCP 端口（python 几行 socket），SSH banner 永远不到来，握手就一直停在等，
`--timeout 2s` 到点后拿到 `exit 6` + `rpc call Connect timed out; plugin did not return in grace window`。

**这条断言证的是哪一半，必须写清楚**：`pkg/sftp` / `x/crypto/ssh` 的握手不吃 `ctx`，插件收到软取消也打断不了它——
所以这格证的是"**宿主契约**（`--timeout` 到点给 6）在一条真正卡死的通道上成立"，**不是**"插件能被打断"。
信封上那句 `did not return in grace window` 正好把出处写在了明处，5.5b 专门断言它，防止以后有人看到
`exit 6` 就以为插件配合了取消。原来那句"插件侧没有可断言的插件行为"没说错，但它的结论下早了：
**断言的对象是 agent 契约，不是插件实现**——3 §5 承诺的是命令到点给 6，这条路归宿主，也就归验收。

`http` 的 `1` 与 `file-sftp` 的 `1` 已在 v0.4.6 补上：前者用真信号（请求飞行中 `SIGINT` → `CANCELLED`，信号先到则 SKIP 不 FAIL），后者用服务端自己的 `no such file`。

**MQ 的两个 `6` 与 ADR-078**：`--wait`（能力语义）与 `--timeout`（宿主契约）都会让 `ctx` 到期，旧代码只看"到期"就返回已取到的批次——CLI 层看到的仍是 6（软取消路径），但**插件在撒谎**（声称窗口里没有消息）。现在插件看父 ctx 区分两者，单测 `TestParentCtxErrIsNotEmptyBatch` 盯插件侧、`acceptance-mq.sh` 5.3 盯 CLI 侧（run `47520933649` 全绿）。两者缺一就会出现"测试绿但插件在撒谎"。

**第三条 fixture 事实**：给 kafka 的消费断言**随手加一个新组名**，首跑会撞 `[15] Group Coordinator Not Available`——新组第一次用时 `__consumer_offsets` 还没建好（与 ADR-075 同一现场），那是 5 不是 6。本 topic 单分区无组消费合法，所以 5.3 直接不给 `--group`。

**这一格是"测试逼出来的真缺陷"（ADR-077）**：把"慢语句 + `--timeout 1s`"变成断言后，CI 的 MySQL 分支报 `exit 5 CONNECT_FAILED` / `context deadline exceeded`——因为 `context.DeadlineExceeded` 实现了 `net.Error`，被"`net.Error` → 连接失败"先命中。修法是在 `db-mysql` / `db-postgres` / `db-oracle` / `db-redis`（含 pipeline）的分类里先判 `errors.Is(err, context.DeadlineExceeded)` → `TIMEOUT`(6)。PG 分支当时没暴露，只是因为宿主先软取消、没走到驱动错误——**同一个 bug 在两个后端表现不同，是 fixture 的偶然，不是产品的差异**。

## v0.4.3 发布（2026-12-05）

| 项 | 值 |
|---|---|
| tag | `v0.4.3`（annotated `ac267e2` → commit `cc8be3f`） |
| 发布前 CI | run `47517183331`：十三 job 全绿（含新增 `e2e-http`） |
| release 流水线 | run `47517667475`：五个 package job + publish 全 success |
| 资产 | linux/amd64 66,236,456 B、linux/arm64 59,888,012 B、darwin/amd64 67,397,673 B、darwin/arm64 62,418,174 B、windows/amd64 67,874,576 B、`SHA256SUMS.txt` 483 B |
| 版本注入 | 每个 package job 里都跑 `loom version` 并 grep `"version":"0.4.3"`（注入失败即 fail） |
| 本次未做的自检 | 本机到 `objects.githubusercontent.com` 的连接被重置，**没有**重新下载资产做 sha256 与解包核对（以往几轮做过）。这一点如实记下，不用"release 绿了"冒充"资产下载验过" |
| 内容口径 | 宿主变化只有版本常量；`db-mysql` / `db-postgres` / `db-oracle` 0.1.3、`db-redis` 0.5.2 携带 ADR-077 的分类修复 |

## v0.4.4 发布（2026-12-05）

| 项 | 值 |
|---|---|
| tag | `v0.4.4` → commit `9b68d64` |
| 发布前 CI | run `47521466448`：十三 job 全绿 |
| ADR-078 的 CI 证据 | run `47520933649`：`e2e-mq` 的 5.3（`consume --wait 5s --timeout 1s` → 6）+ 两个插件的 `TestParentCtxErrIsNotEmptyBatch` 全绿 |
| release 流水线 | run `47521938317`：五个 package job + publish 全 success |
| 资产 | linux/amd64 66,241,504 B、linux/arm64 59,882,424 B、darwin/amd64 67,397,996 B、darwin/arm64 62,417,858 B、windows/amd64 67,876,725 B、`SHA256SUMS.txt` 483 B |
| 版本注入 | 每个 package job 里 `loom version` grep `"version":"0.4.4"`；注入失败即 fail |
| 本次未做的自检 | 同 v0.4.3：`objects.githubusercontent.com` 仍被重置，**没有**下载资产做 sha256 与解包核对 |
| 内容口径 | 宿主变化只有版本常量；`mq-kafka` 0.4.2、`mq-mqtt` 0.2.1 携带 ADR-078（"没跑完"不再报成功） |

## v0.4.5 发布（2026-12-05）

| 项 | 值 |
|---|---|
| tag | `v0.4.5` → commit `6da06af`（同批还有 `61d3107` 宣传落地页、`504e464` ADR-079、`04484f4` 插件修复） |
| 发布前 CI | run `47525854774`：十三 job 全绿（含 `e2e-backends` / `e2e-mq` / `e2e-http` / `e2e-file` 跑的是带 `[E<码>]` 标记的新脚本） |
| release 流水线 | run `47526402769`：五个 package job + publish 全 success |
| 资产 | linux/amd64 66,242,865 B、linux/arm64 59,884,078 B、darwin/amd64 67,400,695 B、darwin/arm64 62,418,774 B、windows/amd64 67,880,485 B、`SHA256SUMS.txt` 483 B |
| 版本注入 | 每个 package job 里 `loom version` grep `"version":"0.4.5"`；注入失败即 fail |
| 本次未做的自检 | 同前两轮：`objects.githubusercontent.com` 仍被重置，**没有**下载资产做 sha256 与解包核对 |
| 内容口径 | 宿主变化只有版本常量；`mq-kafka` 0.4.3 / `mq-mqtt` 0.2.2 / `db-{mysql,postgres,oracle}` 0.1.4 / `db-redis` 0.5.3 携带 ADR-079 |
## v0.4.6 发布（2026-12-06）

| 项 | 值 |
|---|---|
| tag | `v0.4.6` → commit `8dc67b2` |
| 发布前 CI | run `47587744060`：十三 job 全绿。两个新断言**首跑即 PASS**：`PASS [E1:http] 5.1 请求飞行中 SIGINT → exit 1 CANCELLED`、`PASS [E1:sftp] 5.4 服务端报 no such file → exit 1 GENERIC`。http job 里唯一的 `SKIP: 1` 是 5.2「语义错」这个**设计性空缺**（无标签、不进对账）；sftp job `SKIP: 0` |
| release 流水线 | run `47588348415`：五个 package job + publish release 全 success |
| 资产 | linux/amd64 66,242,518 B、linux/arm64 59,884,550 B、darwin/amd64 67,400,679 B、darwin/arm64 62,418,762 B、windows/amd64 67,880,743 B、`SHA256SUMS.txt` 483 B |
| 资产核对（**首次做成**） | 前三轮 `objects.githubusercontent.com` 连接被重置，每轮只能记"未做"。本轮通了：五个 tar.gz 逐个下载后与 `SHA256SUMS.txt` 比对，**五条全 OK**；`windows/amd64` 解包执行 `loom version` → `{"go":"go1.26.11","version":"0.4.6"}`、exit 0，包内 `plugins/`（十个第一方插件）与 `INSTALL.txt` 齐全。此后发版按此口径执行，"release 绿"不再当作"资产验过" |
| 内容口径 | 只有宿主版本常量变化（`0.4.5` → `0.4.6`）；插件包与 v0.4.5 完全相同。改动是**证据本身**：acceptance 标签细化到后端、`TestErrorCodeMatrix` 按后端双向对账、补上 `http` 与 `file-sftp` 的 `1` |
| 当时仍留着的一格 | `file-sftp` 的 `6`：`pkg/sftp` 无 ctx 语义，插件打断不了在途读写，6 完全由宿主 2s 宽限期兜底 → **v0.4.10 已补**（`acceptance-file.sh` 5.5，见上节；证的是宿主契约那一半） |
## v0.4.7 验证记录（**未发版**，2026-12-06）

| 项 | 值 |
|---|---|
| commit | `7e08b9e`（`main`，parent `78b660f`）；**没有**打 tag、**没有**发 release——本轮除宿主版本常量外无二进制行为变化；后以 tag `v0.4.7` 正式发布，该问已闭 |
| CI | run `47594191675`：十三 job 全绿 |
| 新断言首次进 CI | `PASS [E0:http] 2.5 http.send POST → exit 0 / 服务端收到 POST`，以及 2.6（body 逐字）/ 2.7（PUT 不被改写）/ 2.8（写方向 404 是数据）；http job 仍是 `PASS 14 / FAIL 0 / SKIP 1`（SKIP 是 5.2 的设计性空缺） |
| `mq groups` 首次进 CI | `PASS [E0:kafka] 4.4 groups 列组可达（ListGroups）`，在 `e2e real brokers` 与 `e2e mq security`（sasl_ssl）两个 job 里各跑一次都 PASS |
| 本机补跑 | Ubuntu 上 `acceptance-http.sh` = 14 PASS / 0 FAIL / 1 SKIP；Windows 上 `KAFKA_BROKERS=127.0.0.1:59092 acceptance-mq.sh kafka` = 12 PASS / 2 FAIL，两条 FAIL 是本机 topic 三分区导致的 fixture 差异（4.1 断言 `count:1`、4.3 断言无 `available:0`），CI 的单分区 topic 上是绿的，**不是缺陷** |
| 新增门禁 | `TestCapabilityCoverage`：`plugin.yaml` 的每个能力必须在 `scripts/acceptance-*.sh` 里真被调用；豁免项须写理由（`cache.*` 进程内实现、`echo.echo` 协议骨架），僵尸豁免报错 |
| 当时仍然留着的格 | 与 v0.4.6 相同且缩小到三格：Kafka `1`（`[3]` 未知 topic）、Kafka `7`（ACL）、SFTP `6`（`pkg/sftp` 无 ctx）。`groups` 的 `--group` 分支（members/lag）仍只有真机记录——CI 里新组名的协调者状态不稳，故只断言不带 `--group` 的 `ListGroups`。**此后 v0.4.8/9/10 三格逐一补齐** |

## v0.4.10 `exit 6` 一行补齐（2026-12-06，**已发版**）

只有一件事：错误码矩阵里 `file-sftp` 的 `6` 从"未做断言"变成 CI。宿主二进制除版本常量外无变化。

| 项 | 值 |
|---|---|
| 原来是什么 | 矩阵里唯一剩下的空格，理由是"`pkg/sftp`/`x/crypto/ssh` 握手不吃 ctx，插件侧没有可断言的行为" |
| 现在是什么 | `acceptance-file.sh` 5.5：起一个只 `accept`、永不发 SSH banner 的 TCP 端口（python 十几行），`--timeout 2s` → `exit 6` + `code:"TIMEOUT"` + `rpc call Connect timed out; plugin did not return in grace window`；5.5b 单独断言那句出处 |
| 口径更正 | 原来那句话没错，但结论下早了：**断言的对象是 agent 契约，不是插件实现**——3 §5 承诺"到点给 6"，这条路归宿主（2s 宽限期兜底），也就归验收。信封上的 `grace window` 把出处写在明处，所以这条断言不会被读成"插件能被打断" |
| 本机验证 | 用独立性最强的姿势验了脚本逻辑：`SFTP_PORT=2299`（没有 sshd）跑全脚本，依赖真服务端的项如实 FAIL，`PASS [E6:sftp] 5.5` 与 `PASS 5.5b` 通过——证明这一节不依赖 sshd 也能成立 |
| CI | run `47610636889`：十四 job 全绿。`e2e sftp file backend` 真 sshd 上 **33 PASS / 0 FAIL / 0 SKIP**，日志里 `PASS [E6:sftp] 5.5 握手不到点 + --timeout 2s → exit 6`、`PASS 5.5b 6 的出处写在信封上`——不是"job 绿所以算验过" |
| 发版 | tag `v0.4.10`（annotated，两级解引用 → `c00f8f1`）；release run `47611094986` success，5 tar.gz + `SHA256SUMS.txt`（488 B），SHA256 5/5 与 GitHub 侧 digest 一致（§8.53 的方法） |
| 无 python3 时 | SKIP 并写原因（`没有 python3（需要起 stalling TCP 端口）`），不冒充 PASS。CI 的 `e2e-file` 在 ubuntu 上自带 python3 |

## v0.4.9 把清单里"能推进的"推完了（2026-12-06，**已发版**）

v0.4.8 之后剩下的清单里，四件不用拍板、也不用账号就能做的，本轮全部落地；只有"永久留着"那几条没动。

| # | 原来是什么 | 现在是什么 | 证据 |
|---|---|---|---|
| 1 | `mq groups --group` 的成员 / 逐分区 lag 只有真机记录，脚本里明写"新组名在 CI 里不稳定" | `acceptance-mq.sh` 加 `[E0:kafka] 4.4b`：先用固定组名真消费一批（JoinGroup + 提交位点），再 `groups --group` 断言 `member_count`/`offsets`/`lag`/`total_lag` 四个字段都在 | 本机 Kafka 4.4：16 PASS / 0 FAIL（含 4.4b） |
| 2 | Kafka 的 `7` 只有真机（本机 StandardAuthorizer 手搓） | `e2e-mq-security` 的 broker 打开 `StandardAuthorizer` + `allow.everyone.if.no.acl.found=false`，`super.users` 只放基础设施（`ANONYMOUS` 管管理口、`loom` 管正常读写），SCRAM 用户显式灌 ACL，另加一个"凭据对、ACL 没有"的 PLAIN 用户；`acceptance-mq.sh` 加 `[E7:kafka] 2.4` | CI `47608266870` 的 `e2e-mq-security`：2.4 PASS（exit 7 + `[29] Topic Authorization Failed` 原文），18 PASS / 0 FAIL |
| 3 | 插件 module 内没有出参 golden（`docs/10` 自认"部分完成"） | `plugins/db-file/golden_test.go`：`buildManifest()` 抽成唯一构造点，测试对每个能力真 Invoke，**双向**断言 required 键齐全、result 无未声明键、声明件无死成员（`limit` 那类死参数的形状） | 本机 `go test ./plugins/db-file` 绿；变异验证：给 `db.schema` 的 schema 加一个 `views` → 红（"声明了 views，但没有任何用例产出过它"） |
| 4 | fuzz 只有 `pathroot` 一个目标 60s | 四个纯函数不变量：`pathroot.Within` / `types.Canonical` / `config.ParsePluginRef` / `registry.Manifest.Validate`，各 45s | 本机各跑 10–15s 无失败：Canonical 399k execs、ParsePluginRef 146k、ManifestValidate 277k |

`rowsToResult` 四份重复没有归并，理由是依赖方向（`sdk/types` 不引入 `database/sql`），记在 `docs/02` ADR-080。

**4.4b 的时序真相（值得记，因为它差点被写成"偶发红"）**：全新 broker 上第一次组操作会碰 `__consumer_offsets` 的懒创建，
在此之前 broker 回 `[16] Not Coordinator For Group` —— 插件如实映射成 `CONNECT_FAILED(5)`（分类正确）。本机实测：
3 次×2s 的重试窗口**不够**，broker 热了之后一次就过。所以脚本改成 8 次×5s，并在每次失败时打印失败码，
而不是把断言放松成"允许失败"。这条和 4.5 一样：**断言依赖的环境前提也要写下来，否则下一个红会看起来像随机。**

CI 上它真的发挥作用了：`47608266870` 的日志里第一行就是
`（4.4b 预热第 1 次：exit=5 "[15] Group Coordinator Not Available"）`，第 2 次起 PASS。
没有这段重试，同一条断言会在 CI 上随机红，而"随机红"最后一定会被改成"允许失败"——那就等于没有这条断言。
同 run：`e2e real brokers` 的 kafka 段 16 PASS、kafka-paging 19 PASS，`e2e-mq-security` 18 + 10 PASS，
`fuzz smoke` 四个目标各 45s 全 ok。

## v0.4.8 补掉的三格（2026-12-06，已发版 `v0.4.8`）

上一轮留下的清单里，"能修"的三条本轮到齐；发版已在 v0.4.9 之前完成（改的只有脚本、CI 与文档，宿主二进制里唯一变化是版本常量）。

| # | 原来是什么 | 现在是什么 | 证据 |
|---|---|---|---|
| 1 | `max_rows` 全链路零验收断言：四个驱动都实现了 `--max-rows`，只有 `db-file` 有一个单测，任何 acceptance 脚本里一次没出现过 | `acceptance-db.sh sqlite` 加 `C6/C6b/C7`（`--max-rows 2` → `truncated=true` 且 `row_count=2`；不给上限 → `truncated=false`）；`acceptance-backend.sh` 给 pg/mysql/oracle 各加 `2.3/2.4`（Oracle 用 `CONNECT BY level <= 3`，PG/MySQL 用 `UNION ALL`） | 本机 Windows：`acceptance-db.sh sqlite` **34 PASS / 0 FAIL**，三条新断言全 PASS。PG/MySQL/Oracle 由 CI 的 `e2e-backends` / `e2e-oracle` 跑（本机无这三个服务端） |
| 2 | windows/macos 在 CI 里只跑 build/vet/单测，acceptance 一条都不跑；`.exe` 插件发现、Git-Bash 改写 `--path /slow` 这类问题只能靠人肉身撞 | 新增 job `e2e-windows`（`windows-latest`）：`acceptance-db.sh sqlite` + `acceptance-http.sh`；脚本侧补三处平台差异——插件产物 `$PLUG_EXT`、`WORK` 走 `cygpath -m`、`PY` 由 `PYTHON`/`python3`/`python` 解析 | 本机 Windows 预演：sqlite **34/0**；http **13 PASS / 0 FAIL / 2 SKIP**（SKIP 是 5.1 SIGINT 与 5.2 设计性空缺，见下） |
| 3 | Kafka 的 `1` 只有"真机"记录（`[3]` 未知 topic） | `acceptance-mq.sh` 加 `[E1:kafka] 4.5`：`partitions` 查未知 topic → exit 1 + `Unknown Topic Or Partition`。前提是 broker 关掉 `auto.create.topics.enable`——**开着的话元数据请求会把 topic 顺手建出来，这条路径永远走不到**（实测 `consume` 退回"窗口内没有消息"、`ok:true`），故 CI 的两个 kafka 服务端都加了这条配置 | 本机 Kafka 4.4（单分区、auto-create 关）：`acceptance-mq.sh kafka` **15 PASS / 0 FAIL**；`kafka-paging` **19 PASS / 0 FAIL** |

**CI 记录（一次红、一次绿，都留着）**：首跑 `47601411683` 十四 job 十三绿，红的正是 `e2e real brokers`——4.5 拿到的信封是 `count:1`、exit 0，说明**CI 上的 broker 还开着自动建 topic**：本机 fixture 改了，CI 的 services 定义和 `e2e-mq-security` 手写的 `server.properties` 都漏了。补 `KAFKA_AUTO_CREATE_TOPICS_ENABLE: "false"` 与 `auto.create.topics.enable=false` 后 `9625f52` 跑到 `47602135298`，**十四 job 全绿**，其中 `e2e real brokers` 的 kafka 段 19 PASS、`[E1:kafka] 4.5` 拿到 `ok:false` + `Unknown Topic Or Partition` 原文，mqtt 段 10 PASS；`e2e-windows` 34 + 13 PASS / 2 SKIP；`e2e-backends` 的 pg/mysql 与 `e2e-oracle` 的 `2.3/2.4` 全 PASS。
这条红本身就是证据链的一部分：**断言没被真跑过一次的配置，等于没配**。
**两点平台差异，记 SKIP 而不是 FAIL**（判的是"平台没有这条语义"，不是"分类错了"）：

- `acceptance-http.sh` 的 `5.1 请求飞行中 SIGINT`：Windows 上 MSYS 的 `kill -INT` 打到原生进程不是控制台 `CTRL_C_EVENT`，进程直接终止（exit 130、没有信封），宿主装没装 `signal.NotifyContext` 都一样。ubuntu job 覆盖这条。
- 本机 fixture 同步成 CI 的形状（`num.partitions=1` + `auto.create.topics.enable=false` + 显式建 `loom-ci-kafka`）：v0.4.7 记录里的"本机 2 条 FAIL 是 topic 三分区导致的 fixture 差异"从此不再出现，本机跑出来的数字与 CI 可比。

**当时仍然留着的（v0.4.9 / v0.4.10 陆续补掉）**：Kafka 的 `7`（ACL 拒绝）与 `mq groups --group` 的 members/lag 已在 v0.4.9 进 CI；SFTP 的 `6` 在 v0.4.10 补上。剩下"永久留着"的只有 `mq-mqtt` 无 `tls_ca`（ADR 已定案：paho 的 CA 池与"单文件 PEM"承诺对不上，硬塞会把一个配置项变成半个实现）。
## 8.63 撤销宿主体积门禁，宿主改用官方 go-plugin 客户端（ADR-085，2026-12-08）

**起因**：用户否掉「空载宿主 < 10MB」这条硬要求——它导致宿主自研 go-plugin wire 客户端，
违背 §4 `Library-First` / "组合优于自研"。

**改动面**：

| 位置 | 改动 |
|---|---|
| `internal/runtime/runtime.go` | 自研握手/流序/broker 整层删除（531 行 → 约 350 行）；改 `hplugin.NewClient`：`HandshakeConfig` 取自 `sdk/types` 常量、`AllowedProtocols=[netrpc]`、`SkipHostEnv=true`、`SyncStdout` = stdout 校验器。命令 `--timeout` 仍可打断启动（握手在 goroutine 里，`select` ctx） |
| `go.mod` / `go.sum` | `hashicorp/go-plugin v1.7.0` 为直接依赖；`grpc`/`protobuf`/`genproto` 全是 indirect；`yamux` 由直接降为间接；新增 `go-hclog`（go-plugin 的日志接口，只用于关掉库的默认日志） |
| `AGENTS.md` | I9 去掉"<10MB"；§4.3「唯一例外」改写为"已撤销"；§7 体积行删除，改依赖审查（宿主直接依赖白名单）；§2.4 参考表同步 |
| `ci.yml` / `Taskfile.yml` / `Makefile` | 体积断言 → `scripts/check-host-deps.sh`；`size` 任务改名 `deps` |
| `scripts/release-smoke.sh` | 体积只打印，不再 `die` |
| `scripts/acceptance-db.sh` | `0.1` 由「空载体积 <10MB」改为「宿主依赖方向（无业务驱动）」——编号与断言总数不变 |
| `docs/00/01/02/06/07/08/README` | N3 由"空载体积"改为"默认极简（无外置运行时）"；ADR-011 标注被取代；新增 ADR-085 |

**实测（本机 linux/amd64，Go 1.26.11）**：

| 项 | 结果 |
|---|---|
| 宿主体积 | **15,245,474 B ≈ 14.54 MiB**（`CGO_ENABLED=0 -s -w`）——ADR-011 时期 Windows 为 7,232,000 B；**涨约 2 倍是撤销门禁的确定成本** |
| 依赖方向 | `scripts/check-host-deps.sh` 通过，8 项直接依赖：sdk / go-plugin / go-hclog / cobra / yaml.v3 / go-keyring / x/sys / 自身模块 |
| 宿主单测 | 8 包全绿（`internal/cli` 43.5s、`internal/registry` 3.95s、`internal/runtime` 0.04s） |
| stdout 混沌 | `TestEchoGoldenE2E` PASS、`TestEchoChaos` PASS |
| 验收 | `acceptance-db.sh sqlite` **53 PASS / 0 FAIL / 0 SKIP / 0 N/A** |

**保留的语义（没有随自研层一起丢）**：环境白名单（I7）、stdout 纪律（ADR-006）、SDK 版本握手（04 §3.3）——
三者都挂在库的回调点上（`SkipHostEnv` + 白名单 env、`SyncStdout`、`Dispense` 后的首个 RPC），不碰 wire。

**一处行为差异（如实写）**：旧实现还监视"进程 fd1 管道尾部"，现在 stdout 管道由官方客户端自己吞掉，
宿主只能看到 `SyncStdout` 一路。混沌测试走 `fmt.Println` → 被 swap 的 mux 流 → `SyncStdout`，仍判污染；
失去覆盖的只有"绕过 go-plugin 直写 fd1"这条理论路径——它在 Windows 上本来就写不进去（见 `plugins/echo`
注释），属于旧实现多出的一道保险，不是契约要求。

**未做**：不为缩体积裁剪 go-plugin 依赖树；不把自研客户端留成可切换后端（§6 禁止无删除计划的双路径）。

### 8.64 路径边界交给标准库 `os.Root`，自研解析链删除（ADR-086，2026-12-08）

- **为什么记这一条**：`internal/pathroot` 的真实层复核此前是自研的（`EvalSymlinks` + "最近已存在祖先"回退 + 双形态前缀比对），且已真实漏判过一次（§7 #18）。这次把整段解析交给 `os.Root`，并顺带修掉 POSIX 上的大小写边界放宽。
- **实测（linux/amd64, go1.26.11）**：
  - `go test ./internal/pathroot -v`：`TestWithinRemote` / `TestEscapeRejected` / `TestArgErrors` / `TestWithinLocal` / `TestSymlinkEscape` / `TestSymlinkParentEscapeNewFile` / `TestSymlinkInsideAllowed` / `TestAbsoluteSymlinkRejected` / `TestCaseSensitivePrefix` / `TestRemoteRootStaysSyntactic` / `TestRootSymlinkAccepted` / `FuzzWithin`(6 seeds) 全 PASS。
  - `GOWORK=off go test ./...`：宿主 8 包全绿（`internal/cli` 18.8s、`internal/pathroot` 0.02s）。
  - `bash scripts/acceptance-db.sh sqlite`：**53 PASS / 0 FAIL / 0 SKIP / 0 N/A**。
  - `bash scripts/check-host-deps.sh`：通过（8 项直接依赖，未新增依赖）。
- **逃逸实测（探针 `/tmp/pj3`）**：`os.Root.Lstat` 对 `rel-out/new.txt`（相对软链指向 root 外）返回 `path escapes from parent`（未导出哨兵，`errors.Is` 到 `fs.ErrInvalid` 为 false）→ 按 fail-closed 判 `PATH_VIOLATION`；对 `sub/new.txt`（新文件）返回 `fs.ErrNotExist` → 判在 root 内。**`abs-in/new.txt`（绝对软链指向 root 内部）同样报逃逸**——这是 ADR-086 记录的行为收紧，`TestAbsoluteSymlinkRejected` 固化。
- **剩下的自研判定（不改）**：`hasPrefixPath` / `isAbs` / `normalizeSlash` 是 15 行的纯字符串规则，用于**远端 root**（本机看不到的目录树，任何库都无法复核）；远端真实安全由服务端 chroot/jail 负责，宿主语法层只做"别把明显越界的路径发出去"。

### 8.65 宿主依赖漏洞归零（grpc / x/net 升级，2026-12-08）

- **触发**：ADR-085 让宿主直接依赖 `hashicorp/go-plugin v1.7.0`，其传递依赖 `google.golang.org/grpc@v1.61.0` 与 `golang.org/x/net@v0.38.0` 带 6 个**可达**漏洞，CI `lint` 的 `govulncheck ./...` 步骤报红（run 48046868788）。这不是"体积"问题，是真实的依赖债。
- **处置**：`go get google.golang.org/grpc@v1.83.1 golang.org/x/net@v0.60.0` + `go mod tidy`；宿主源码未改。连带升级 `x/sys v0.48.0`、`x/text v0.42.0`、`genproto`、`protobuf v1.36.11`（均 indirect）。
- **实测（linux/amd64, go1.26.11）**：`govulncheck ./...` → **0 vulnerabilities**（此前 6 个可达；另有 1 个不可达包 / 2 个不可达模块漏洞，无调用路径）；`GOWORK=off go test ./...` 宿主 8 包全绿（`internal/cli` 119.5s）；`bash scripts/check-host-deps.sh` 通过（直接依赖清单未变，仍 8 项）；`GOWORK=off go build ./...` 干净。
- **未变**：插件 12 个 module 的 `go.mod` 不动（`govulncheck ./...` 只覆盖宿主；各驱动已是官方客户端）。

## 未实测能力清单（声明 vs 验证状态）

契约要求"声明即承诺"，但验证状态必须可查——否则读者会把"能自省"误读成"跑通过"。

| 能力 | 状态 | 原因 | 现有覆盖 |
|---|---|---|---|
| `db:oracle`（`db.query`/`db.write`/`db.schema`） | **仅 CI 容器实测**（2026-12-04 记录，2026-12-05 更正） | 本机无 Oracle（无免费可分发的桌面二进制、也无公网可写实例），按用户口径不再推进本机实测；用内存替身冒充真实客户端违反 04 §4.4 | CI `e2e-oracle` 用真 `gvenzl/oracle-free:23-slim` 跑通读写闭环（run `46425102003`，见 §8.33）；插件单测 + `loom schema` 自省 |
| `mq:kafka` `mq.groups` 的 `lag:null` 分支 | **已触发**（2026-12-05，v0.2.8） | 见 §「Kafka 分区语义与消费组可观测（v0.2.8）」：部分提交的组 `loom-g-2` 在 3 分区 topic 上给出 `p1:lag=3`、`p0/p2:lag=null`；从未提交的组给满 3 行 null。原先"不可达"的根因是行集取自 `OffsetFetch`（只含有提交的分区），已由 ADR-070 改为以真实分区为准 | 真实 broker 上的逐行对账（含 `total_lag` 只累加已知部分） |

其余全部驱动均有真实后端实测记录（见 `audit/audit-v0.2.1.md` §2 与 ADR-061 实测段）。
新增驱动时请在此表补一行，并写清"为什么测不了"，而不是把该驱动悄悄留在"已实现"里。

### ADR-101 结构体判死 + 错误 JSON 化：真机复跑

- **出参类型**：`types.Canonical` 改严格后，未登记结构体在**编码前**报错并带路径与类型名
  （`$.doc 是 myDoc：结构体不能上 wire…`），单测 `TestCanonicalRejectsUnknownStruct`；
  `OrderedObject` 仍可过并保序。
- **错误通道**：`Wire()` 把 `PluginError` 编成单行 JSON。取证用的是**真实** MySQL 死端口：
  旧前缀解析会把 `dial tcp 127.0.0.1` 当 code → 退化成 GENERIC；现在
  `CONNECT_FAILED` + message 逐字保留（`dial tcp 127.0.0.1:3310: connect: connection refused`）。
- **声明边界**：`scripts/check-plugin-versions.sh` 同时对账 `version` 与 `sdkVersion`
  （后者以 `types.SDKVersion` 为唯一事实源），进 CI lint job。
- **回归**（全部真机）：四后端 36/36、extra 14/14、Kafka 12/12、http 验收 14 PASS + 1 N/A、
  业务场景 15 PASS / 0 FAIL / 0 SKIP。
- **顺手修**：`Makefile build-plugins` 漏了 `plugins/db-mongo` —— 打成发布包会带旧 mongo
  二进制（install 时 MANIFEST_MISMATCH）。已补。

### 8.66 ADR-102 的取证从"手工"变成"可复现"（2026-12-12）

`db.schema` 的 1 MiB 上限当初在云端 PG 上手工造 250 表 × 101 列验完即 DROP，下一次只能靠叙述。
新增 `scripts/acceptance-schema-cap.sh`（纯 Go、零外部依赖，用 `db:file`/SQLite 复现同一件事）并进 CI
（job `e2e-schema-cap`，`STRICT=1`）。口径是**上限逻辑**而非某个后端的元数据形状：五个驱动各有一份同构实现。

- 造数：300 张表 × 100 列 + `id`（列名 30+ 字符，逼到 MB 级信封）；批次 20 表一次 `db.write`。
- 断言（16 PASS / 0 FAIL / 0 SKIP）：`truncated:true`、信封 1,045,432 B（≤1.15 MB）、
  保留 161 张（落在 50–250）、告警同时给"字节上限 / 保留数与总数 / 改用 `db.query`"；
  对照组 2 张表 `truncated:false` 且无告警；`db.query` 无回归。
- 与手册取证的差：PG 上保留 134 张（列对象字段更多），本夹具 161 张——同一 1 MiB 预算，不同元数据体积，
  这正是"按字节不按表数"的必然结果。

### 8.67 MQTT TLS：自签 CA 与双向 TLS 的真机取证（ADR-103，2026-12-12）

**夹具**：mochi-mqtt v2.7.9（明文 `:18830`、双向 TLS `:18883`，`ClientAuth: RequireAndVerifyClientCert`），
证书用 openssl 自签（CA + 服务端 SAN `IP:127.0.0.1,DNS:localhost` + 客户端）。

| 用例 | 结果 |
|---|---|
| `tls_ca` + `tls_cert` + `tls_key` publish/consume | `ok`；consume 收到 `qos:1 / retain:true / dup:false / value`（base64 `hello-tls`） |
| 缺 CA（自签链） | `CONNECT_FAILED`(5) `tls: failed to verify certificate: x509: certificate signed by unknown authority` |
| 缺客户端证书（服务端强制） | `CONNECT_FAILED`(5) `remote error: tls: certificate required` |
| 只给 `tls_cert` | `BAD_ARGUMENT`(2)「tls_cert 与 tls_key 必须成对给出」 |
| `tcp://` + `tls_ca` | `BAD_ARGUMENT`(2)「要求 broker 使用加密 scheme…当前为 tcp://…」 |
| 明文实例回归 | `ok`（行为与 0.2.5 一致） |

失败面的分类边界很清楚：**我方契约错**（配置自相矛盾、文件不可用）在连 broker 之前就 `BAD_ARGUMENT`；
**对端的 TLS 判断**（链不过、要证书）才落到 `CONNECT_FAILED` 并透出 driver 原文。

### 8.68 自省延迟、doctor 射程、cache 不谎报（ADR-104，2026-12-12，未发版）

**夹具**：`dist2/home`（11 个插件二进制 + 25 个实例的 config），Windows 本机，冷/热各测三轮取中位。

| 用例 | 改前 | 改后 |
|---|---|---|
| `plugin list` 命令体耗时（信封 `metrics.duration_ms`） | 3.9s / 3.4s / 2.6s | **0–4ms** |
| `plugin list` 整条命令墙钟 | 3.4s | **256–258ms**（其中约 200ms 是 Windows 进程启动地板：同时测 `loom version` 为 171–224ms） |
| 缓存为空时（`rm -rf home/cache`）首次 `plugin list` | — | 1.76s（11 个插件并行 validate，上限 8 并发） |
| 热路径是否启动插件进程（20ms 轮询采样） | 11 个插件都起一次 | **0 个** |

**根因两层，第二层是改完才发现的主因**：

1. `plugin list` 没走 `registry.ReadManifestCached`，逐个调 `ReadManifest`（每个插件一次 `validate` 进程）。
2. 即使改走缓存，**缓存键是路径原文**：`buildCatalog` 经 `registry.Find` 拿到 `…\plugins\x.exe`，`plugin list` 自己拼
   `pluginDir + "/" + x.exe` 得到 `…\plugins/x.exe` —— Windows 上同一个文件，两个字符串，于是缓存永不命中，
   每条命令的命令树构建仍要为 11 个插件各起一次 `validate`。修法是**在 `ReadManifestCached` 入口归一化**
   （`filepath.Abs` + `Clean`），缓存身份与调用点写法解耦；同时 `buildCatalog` 的 manifest 读取改为并行（上限 8），
   聚合仍串行（`specs`/`capInstances` 是共享 map，顺序决定命令树输出顺序）。

**其余两处（同一 ADR）的验收**：

| 用例 | 结果 |
|---|---|
| `doctor` 实例检查名 | `instance_binary:<id>`，`verifies:"binary_present_and_executable"`，信封含 `scope:"host-only"`，成功项 detail 明写 `connectivity NOT verified` —— 未启动的 PG、`192.0.2.99` 上的 MQTT 不再呈现为"绿=连得上" |
| `cache set` / `cache del`（cache-memory 0.1.2） | 一律 `SERVICE_NOT_AVAILABLE`(4)，message 为 `cache.set is not supported: loom starts one plugin process per call, so a write cannot survive to the next call`；`plugin show cache:memory` 不再声明 `write_capabilities` |
| `cache get` | 仍为 `found:false`（"这里没有东西"是事实，不是失败） |
| `loom schema --capability db.query` | 与位置参数同结果；两者同时给 → `BAD_ARGUMENT`(2) |
| `http get` 出参 | 无 `json` 键（ADR-088 早已改），body 为原文；旧观测来自 `dist/loom.exe` 旧构建 |

门禁：`go test ./...` 全绿（`internal/cli` 284.8s）、`go test -C plugins/cache-memory ./...` 绿、`gofmt -l` 对本次改动文件为空、`go vet ./...` 通过。

### 8.69 复测剩余四处：不造库、失败说清改了几条、命令面跟插件走、引号不吞字符（ADR-105，0.5.5，2026-12-12）

**被测对象**：`dist2\loom.exe`（0.5.5，`go build -ldflags="-s -w"`），夹具 `%TEMP%\loom-rpt`（`biz-only.yaml` 只有 db:file 实例）
与 `%TEMP%\loom-envcwd2`（专门验证"不再造 `${}` 文件"的工作目录）。

| 用例 | 结果 |
|---|---|
| `config.yaml` 里 `dsn: "${LOOM_PROBE_DSN}"`，变量未定义 → `db query "SELECT 1"` | `ok:false` / `CONFIG_INVALID` / exit 2，message 点名 `LOOM_PROBE_DSN`；**CWD 里不再出现名为 `${LOOM_PROBE_DSN}` 的文件**（改前曾造出 0 字节库并返回 `ok:true`） |
| 同上，变量已定义（`LOOM_PROBE_DSN=C:/…/env.db`） | `ok:true`、`rows:[[1]]` |
| `${VAR}` 语法边界 | `$1` / `$$` / 裸 `$` 不展开；`${}` → 报"空的"；`${X` → 报"未闭合"（单测 `TestExpandEnvRefs` 9 例） |
| `db.write` 多语句中途撞唯一约束（db:file 0.1.4） | `{"ok":false,"code":"GENERIC","message":"constraint failed: UNIQUE constraint failed: t.id (1555)","partial":{"applied":1,"rolled_back":false,"unit":"rows"},"exit_code":1}`；`SELECT count(*)` = `[1]`，与 `partial.applied` 一致 |
| 单语句写失败 | 不带 `partial`（没有"已应用"的事实就不给） |
| `partial` 跨进程保真 | `TestWireErrorKeepsPartial`：兼容 `<CODE>: <message>` 旧前缀之外，线协议 JSON 里 `partial` 原样到达宿主（改前 `DecodeWireError` 重建对象会丢字段） |
| 配置里没有且插件也未安装的 kind | 仍 `BAD_ARGUMENT: unknown command`（命令不存在） |
| 插件已安装、config 无实例（cache / mq） | 命令与能力和 `schema` 都在（`TestCatalogAddsInstalledPlugins`），执行给 `UNKNOWN_INSTANCE`(2)：`{"ok":false,"command":"cache.get","code":"UNKNOWN_INSTANCE","message":"instance \"mem\" not configured","exit_code":2}`；`capInstances` 不含凭空实例 |
| Redis 嵌套引号（db:redis 0.6.4） | `SET k "{"uid":1}"` → 报错并提示两种合法写法；`SET k '{"uid":1}'` 与 `SET k "{\"uid\":1}"` 正常写成 `{"uid":1}`；未闭合引号仍报错（`TestTokenizeRejectsNestedQuotes`） |

**缺口如实记录**：`db:mysql` / `db:oracle` 的失败信封**没有** `partial`——驱动在失败语句上不暴露"已应用条数"，
按"取不到就不填"处理，不用 `RowsAffected()` 猜测。要原子性仍由调用方显式 `BEGIN … COMMIT`（ADR-029，不代包事务）。

**门禁**：`go test ./...` 全绿、四个改动插件 `go test -C plugins/<name> ./...` 全绿、`gofmt -l` 对改动文件为空、`go vet ./...` 通过。

### 8.70 复测第二轮六处：事务结局、affected/commands、SCAN 游标、doctor 的 ok、超时 URL、cache 警告（ADR-106，0.5.6，2026-12-12）

**被测对象**：`dist2\loom.exe`（0.5.6）+ `dist2\home`（12 个插件全部按本轮源码重建：cache-memory 0.1.3 / db-file 0.1.5 / db-postgres 0.1.9 / db-redis 0.6.5 / http-raw 0.3.3 / file-sftp 0.3.2 / mq-kafka 0.4.6 / mq-mqtt 0.2.6 / db-mysql 0.1.8 / db-oracle 0.1.6 / db-mongo 0.1.5 / echo 0.1.0）。
夹具 `%TEMP%\loom-056-*`：`biz`(db:file) / `mem`(cache:memory) / `r`(db:redis → 本机 `127.0.0.1:6379/9`) / `h`(http:raw → `https://httpbin.org`)。

| 用例 | 结果 |
|---|---|
| `BEGIN; INSERT 9400; INSERT 9400; COMMIT;`（自开事务、第二条撞唯一约束） | `{"code":"GENERIC","message":"constraint failed: UNIQUE constraint failed: t.id (1555)","partial":{"applied":1,"rolled_back":true,"unit":"rows"},"exit_code":1}`；随后 `SELECT count(*) WHERE id=9400` = `[[0]]` —— **信封与库的结局一致**（0.5.5 时这里谎报 `rolled_back:false`） |
| `INSERT 1; INSERT 1;`（隐式多语句，无 BEGIN） | `partial":{"applied":1,"rolled_back":false,...}`；`count(*) WHERE id=1` = `[[1]]` —— 自动提交下已完成的那条确实留下了 |
| Redis `SET k1 v1`（单条） | `{"affected":0,"commands":1}`（SET 回 `OK`，没有计数） |
| Redis 三行 `SET` | `{"affected":0,"commands":3}` |
| Redis `DEL k1 k2 k3` | `{"affected":3,"commands":1}` —— 删的是 3 个键，不再报 1 条命令；`DBSIZE` 事后 = 0 |
| `db.query "SCAN 0"` | 信封附 warning：`SCAN 的回复是 [游标, 成员列表]：rows[0][0]=0 是游标（"0" 表示本轮扫完），不是键名；…用 db scan（ADR-106）`；`rows` 形状未改 |
| `doctor` | 每个检查项都有显式 `ok`：`{"name":"instance_binary:biz","ok":true,"verifies":"binary_present_and_executable","detail":"binary present; connectivity NOT verified …"}`，信封 `scope:"host-only"` |
| `cache get --key nokey`（cache-memory 0.1.3） | `found:false` + warnings `cache:memory 是进程内演示驱动…本次看不到任何此前写入的值` |
| `http get --path /delay/10 --timeout 2s`（httpbin） | `{"code":"TIMEOUT","message":"Get \"https://httpbin.org/delay/10\": context deadline exceeded","exit_code":6}`，**URL 回到 message 里**（0.5.5 只说 `rpc call Invoke cancelled`） |

**still 不做（口径不变）**：db 业务错误不细分类。`sqlite UNIQUE constraint failed` / redis `WRONGTYPE` / `wrong number of arguments`
一律 `GENERIC`(1) + 驱动原文——分类归目标系统（AGENTS §1.1 / I5 / ADR-064/079 / ADR-106「被否决的方案」）。
传输层（`CONNECT_FAILED`/`5`、`TIMEOUT`/`6`）仍由宿主按 ctx 与 net 错误精确给出。

**门禁**：`go test ./...` 全绿（`internal/cli` 133s）、`go test -C sdk ./...` 全绿、受影响插件（db-file / db-postgres / db-redis / cache-memory）单测全绿、`go vet ./...` 通过。

## 8.71 真后端验证轮（云主机，0.5.7，2026-12-12）

- 平台：云主机 Ubuntu（Linux amd64）· Go 1.26.12 · 被测 `dist2/loom` 0.5.7 + 12 个插件同源构建
- 后端（全部真实进程，非替身）：PostgreSQL 16.4 `:5433`、MySQL 8.0.40 `:3310`、Redis 7.2.5 `:6390`（db9）、
  MongoDB `:27018`、Kafka 3.7 KRaft `:9092`、mosquitto `:1883`、OpenSSH sshd `:2222`（`internal-sftp`）、httpbin.org
- 目的：前两轮的成功路径只在 Windows 本机（SQLite / 本机 Redis / httpbin）有证据；这一轮把 PG / MySQL /
  Mongo / Kafka / MQTT / SFTP 的成功路径补上，**只修真后端暴露的问题**（ADR-107）。

| 用例 | 结果 |
|---|---|
| PG `select 1` / `db.schema` | `rows:[[1]]`；`tables:[{name:"t",schema:"public",columns:[{name:"id",type:"integer"}]}]` |
| PG 显式事务半批 `BEGIN; INSERT 9400; INSERT 9400; COMMIT;` | `partial:{"applied":1,"rolled_back":true,"unit":"statements","rows":1}`，`count(*)=0` ✅ 一致 |
| PG 隐式多语句 `INSERT 1; INSERT 1;` | `rolled_back:true`，`count(*)=0` —— **修前报 `false`**（ADR-106 用 `TxStatus()`，真 PG 隐式事务回滚后状态回到 `'I'`） |
| PG `INSERT 2; COMMIT; INSERT 2;`（COMMIT 已执行） | `rolled_back:false`，`count(*)=1` ✅ 与服务端一致 |
| PG `db.query` 截断 | `SELECT generate_series(1,2000)` + `--max-rows 5` → `row_count:5 truncated:true`，不静默截断 |
| MySQL 多语句写 | `INSERT 3; INSERT 4` → `affected:2`（`AllRowsAffected` 逐句累加） |
| MySQL 显式事务失败 `BEGIN; INSERT 2; INSERT 2; COMMIT;` | `GENERIC/1` + `Error 1062 (23000): Duplicate entry '2'`，`count(*)=0`（失败后同连接已 `ROLLBACK`） |
| MySQL 失败批重复执行 | `INSERT 8001; INSERT 8001` 失败后 `count(*)=1`（**修前是 2**——失败时降级 `ExecContext` 把前一条又写了一遍，ADR-107 D2） |
| MySQL 错误码 | `ALTER TABLE nope …` → `GENERIC/1` + `Error 1146 (42S02): Table 'loom106.nope' doesn't exist`（原文透传） |
| Redis 跨进程 `SET k106 v1` → `GET k106` | 两个独立进程，读到 `v1` |
| Redis `MSET a b c` → `DEL a b c` | `{"affected":3,"commands":1}` |
| MongoDB `db.write --op insert` / `db.query` / `db.schema` | `affected:1`；`documents:[{"_id":1,"n":"a"}]`；`collections:[{name:"c1",indexes:[_id_]}]` |
| Kafka `mq publish` → `mq consume --offset 0` | `offset:0/1 partition:1`；消费到两条，`value` 为 base64（`aGVsbG8=` / `d29ybGQ=`），`next_offset:2` |
| MQTT `mq publish --retain` → `mq consume` | 收到 `qos:1 retain:true value:cmV0YWluZWQtaGVsbG8=` |
| SFTP `file write/read` | `affected:12`；`{"bytes_total":12,"encoding":"base64","data":"aGVsbG8g5LiW55WM"}` |
| SFTP `--offset 6 --max-bytes 6` | 只回后 6 字节 `5LiW55WM`（UTF-8 边界按字节，不切字符） |
| SFTP `list / mkdir / rename / delete / chmod 384 / stat` | 全部成功；`stat` 回 `mode:384`（=0600） |
| SFTP 边界（`root=/home/sftpuser`） | `/etc/passwd` 与 `../etc/passwd` 均 `PATH_VIOLATION/3`；root 内正常 |
| HTTP 真对端 | `http get /get` → `body` 为 httpbin 原文（不解析、不改写）；`/delay/3 --timeout 1s` → `TIMEOUT/6`，message 带完整 URL |
| `doctor` | 每项 `ok:true` + `verifies:"binary_present_and_executable"` + `detail:"connectivity NOT verified"` |
| `audit verify`（8 路并发后） | `records:163 valid:true bad_line:0` |

**环境前提（写进使用口径，不是缺陷）**

- MySQL 的多语句需要实例 DSN 自带 `multiStatements=true`（插件不替用户追加，ADR-099）；不写就按服务端原文失败。
- SFTP 实例 `root=/home/<user>` 时，列根目录要写 `--path /home/<user>`：`/` 在 root 之外，按声明式边界回
  `PATH_VIOLATION`（root 的语义仍是"绝对路径必须落在 root 内"，本轮不改）。
- Oracle 依然无真实实例（需 license），仍是标注缺口。

**门禁**：`go test ./...`、`go test -C sdk ./...`、`go test -C plugins/db-postgres ./...`（含新增
`TestSummarizeCompleted`）、`go test -C plugins/db-mysql ./...`、`go vet ./...`、`gofmt -l` 全绿。

### 8.72 复测第三轮：partial 单位、MySQL 多语句假警告、两类 hint、chmod 八进制（ADR-108，0.5.8）

- 平台：云主机 Ubuntu（Linux amd64）· Go 1.26.12 · 被测 `dist2/loom` 0.5.8 + 插件同源构建
  （db-postgres 0.1.11 / db-mysql 0.1.10 / file-sftp 0.3.3）
- 后端：PostgreSQL 16.4 `:5433`、MySQL 8.0.40 `:3310`、Redis 7.2.5 `:6390`、MongoDB `:27018`、
  Kafka 3.7 KRaft `:9092`（本轮全部重新起；MySQL/Mongo/Kafka 换了新数据目录，见"环境前提"）
- 目的：0.5.7 复测报出的六条里，五条在本轮修掉并逐条验，第六条（MySQL `partial`）是驱动边界，
  按"取不到就不填"留在契约里（ADR-108「被否决的方案」）。

| 用例 | 结果 |
|---|---|
| PG 显式事务半批 `BEGIN; INSERT 9400; INSERT 9400; COMMIT;` | `partial:{"applied":1,"unit":"rows","statements":1,"rolled_back":true}`；`count(*)=0` ✅ |
| PG 隐式多语句 `INSERT 9500; INSERT 9500` | 同上 `applied:1 / rolled_back:true`；`count(*)=0` ✅ |
| PG 4 语句批（第 3 条撞主键） | `applied:2 / statements:2 / rolled_back:true`；库里一行没剩 ✅ |
| SQLite 显式事务失败 | `partial:{"applied":1,"unit":"rows","rolled_back":true}`；`count(*)=0` ✅ |
| SQLite 隐式批失败 | `applied:1 / rolled_back:false`；`count(*)=1` ✅（单位与 PG 一致，改成 rows 后无回归） |
| MySQL 多语句查询 `select 1 a; select 2 b` | `warnings:[]`、`result_set_count:2`、`result_sets:[{columns:["b"],rows:[[2]]}]`——**修前每次成功都自带两条"未声明键"假警告** |
| MySQL 失败批 `INSERT 8001; INSERT 8001` | `GENERIC/1` + `Error 1062 (23000)`，**无 `partial`**（驱动不回中途计数，ADR-108 已写进契约）；`count(*)=1`（未二次写入） |
| `loom db qery --max-rows 3` | `BAD_ARGUMENT/2`，hint `qery 不是 db 下的子命令；最接近的是 query`，`expected.command:"query"`——**修前 hint 指向 `--max-rows`** |
| 配置坏掉 `--config bad.yaml db query` | `CONFIG_INVALID/2`，无 `hint`（不再把根因降级成"子命令不存在"） |
| `file chmod --mode 600` | 入参校验通过（直接进连接层；本轮无 sshd，见缺口）|
| `chmod` 真协议（进程内 SFTP 服务器） | `mode=600` 与 `mode=384` 两种入参都把权限位改成 `0o600`，`stat` 回 `mode:384` ✅ |

**缺口（如实标注，不伪造）**

- Oracle 仍无真实实例。
- 本轮云主机的 sshd（`:2222`）与 `/tmp` 夹具在环境重置后不在了，`file.chmod` 的真线协议证据来自
  插件单测里的进程内 SFTP 服务器（`TestStructureOpsOnRealServer`，两种入参各跑一遍）；
  宿主二进制层面的 `--mode 600` 只验到"通过入参校验"，未跑真 sshd。

**环境前提（不是缺陷）**

- 本轮 MySQL / MongoDB / Kafka 的旧数据目录被残留锁占用（`ibdata1` error 11 / `mongod.lock` /
  KRaft 未格式化），改用新数据目录 + 重新 `kafka-storage format` 后正常；这是测试环境状态，不是 loom 行为。

**门禁**：`go test ./...`（`internal/cli` 135.9s，含新增 `TestHintUnknownVerbWinsOverUnknownFlag` /
`TestNoVerbHintWhenConfigBroken` / `TestFileModeParam`）、`go test -C sdk ./...`、三个插件各自
`go test ./...`、`go vet ./...` 全绿。

### 8.73 复测第四轮：`-i` 的值不再被当成动词、message 与 hint 同源（ADR-109，0.5.9）

- 平台：Windows 本地（amd64）· Go 1.26.12 · 被测 `dist2\loom.exe` 0.5.9 + `--home .\dist2\home`
- 目的：0.5.8 的 D2 修出两处新问题（D-09 假 hint、D-10 message 与 hint 打架），本轮只动宿主。

| 命令 | 0.5.8 | 0.5.9 |
|---|---|---|
| `db query -i pg --sql "select 1" --output yaml` | 附带 `hint:"pg 不是 db.query 下的子命令"`、`expected.commands:null` | 仅 `BAD_ARGUMENT/2` + `--output 本版本仅支持 json，收到 "yaml"`，无 hint/expected ✅ |
| `db query -i pg --nope 1` | 同上假 hint | `unknown flag: --nope` + 指向 flag 的 hint（`expected.flags` 21 项）✅ |
| `db query -i pg --sql "select 1" --max-rows abc` | 同上假 hint | 仅 `invalid argument "abc" for "--max-rows"`，无 hint/expected ✅ |
| `db query --sql "select 1" --output yaml -i pg`（`-i` 换位） | 同上假 hint | 同第一条，无 hint/expected ✅ |
| `db qery --max-rows 3` | `message:"unknown flag: --max-rows"` + hint 指向 query | `message:"unknown command \"qery\" for \"loom db\"（可用: aggregate pipeline query scan schema write）"` + 同向 hint/`expected.command:"query"` ✅ |

**判定口径**：根因是动词时 message 与 hint 同源；根因不是动词时 message 保持原文（I4）。
已识别的 flag 值（含 `-i pg` 短 flag 形态）不进动词判定，`--name=value` / `-i=pg` 自带值。

**缺口**：本轮未在云主机真后端重跑；改动限于宿主参数解析，四类错误信封与后端无关。
**门禁**：`go vet ./...`、`go test ./...`（`internal/cli` 128.8s，含新增
`TestInstanceValueNotTreatedAsVerb` / `TestVerbMessageMatchesHint`）全绿；`gofmt` 无新增。

### 8.74 复测第四轮（续）：宿主元命令静默成功、位置参数、schema 归因、配置未知键（ADR-110，0.5.10）

- 平台：Windows 本地（amd64）· Go 1.26.12 · 宿主 `dist2\loom.exe` 0.5.10 + `--home .\dist2\home`
- 目的：复测把矛头转向宿主自带命令，报出 D-14（P1）/ D-11 / D-15（P2）与四条 P3。
- 范围：仅宿主参数解析、分组语义、schema 归因与配置解析；插件仅 db-postgres 的描述文案（0.1.12）。

| 用例 | 0.5.9 | 0.5.10 |
|---|---|---|
| `plugin zzz` / `audit zzz` / `config zzz` | stdout 0 B、stderr 用法、**exit 0** | `BAD_ARGUMENT/2` 信封 + `expected.commands`（8 / 3 / 1 项）✅ |
| `echo -i mem hello --bogus` | `unknown command hello`，`commands:null` | `unknown flag: --bogus` + `expected.flags`（含 `--message`），不再提 hello ✅ |
| `status zzz` / `doctor zzz` / `version zzz` | 位置参数被丢弃，`ok:true` | `BAD_ARGUMENT/2`：`unexpected argument "zzz" for "loom status"：本命令只接受 flag，不接受位置参数` ✅ |
| `plugin list extra` | 返回 12 个插件、exit 0 | 同上口径，`BAD_ARGUMENT/2` ✅ |
| `db query -i pg --sql "select 1" extra` | `unknown command "extra"`，hint 为空清单 | `unexpected argument "extra"`，无假 hint ✅ |
| `db qery -i pg` / `db qery --max-rows 3` | 两套文案（能力 / 子命令） | 一致：`qery 不是 db 下的子命令；最接近的是 query`，`expected.command:"query"` ✅ |
| `schema zzz` | `SERVICE_NOT_AVAILABLE/4` | `BAD_ARGUMENT/2` + `hint` + `expected.commands`（25 项可用能力）✅ |
| `schema db.query`（插件缺） | `SERVICE_NOT_AVAILABLE/4` | 保持 `SERVICE_NOT_AVAILABLE/4`（"名字存在但没声明"与"名字写错"分开）✅ |
| 配置 `path:`（应为 `root:`） | 静默忽略，调用时报"dsn 必须提供" | `CONFIG_INVALID/2`：`instance "p": 未知键 "path"（只认 id / plugin / config / credentials / root）；拼错的键不会被静默忽略` ✅ |
| `db-postgres` `params` 描述 | `语句须单条（多语句请不带 params）` | 协议事实表述（extended 只装一条语句；多语句由服务端原文报错；插件不预判）✅ |

**判定口径**：静态分组与动态分组同语义；位置参数显式拒绝；`expected.commands` 不得为 null；
`schema` 的"写错"（`BAD_ARGUMENT/2`）与"没装/没声明"（`SERVICE_NOT_AVAILABLE/4`）分开；
配置未知键解析期 fail-closed。

**缺口**：本轮仍在 Windows 本地，未在云主机真后端重跑；上述用例全部是宿主参数/配置面，
与后端无关。`schema db.query` 的 SERVICE 分支由单测 `TestSchemaMissingPlugin` 锁住。
**门禁**：`go vet ./...`、`go test ./...`（`internal/cli` 133.1s）全绿；新增
`TestStaticGroupUnknownSubcommandEmitsEnvelope` / `TestLeafPositionalIsNotVerb` /
`TestExtraPositionalRejected` / `TestSchemaUnknownCapabilityIsBadArgument` /
`TestVerbHintWordingUnified` / `TestUnknownKeysRejected` / `TestDriverConfigKeysNotPoliced`。

### 8.75 复测第五轮：TIMEOUT 生效超时、坏配置口径统一、USAGE 码入契约（ADR-111，0.5.11）

- 平台：Windows 本地（amd64）· Go 1.26.12 · 宿主 `dist2\loom.exe` 0.5.11 + `--home .\dist2\home`
- 目的：收掉剩余 P3 中属宿主层的 R-4 / R-5 与一处文档漂移；R-1 / R-2 / R-3 判定属插件层，本轮不动。
- 范围：仅宿主信封（错误码、hint、`expected`、`warnings`）。

| 用例 | 0.5.10 | 0.5.11 |
|---|---|---|
| `mq publish -i mqtt-dead --topic t --value x --timeout 600ms`（黑洞地址） | `TIMEOUT/6`，`message` 只有 `plugin handshake timed out (ctx deadline)`，`duration_ms:1131`，无窗口长度 | `TIMEOUT/6`，message 原文不变 + `hint:"本次生效超时 600ms（--timeout）；这是宿主窗口到期…"` + `expected.timeout:"600ms"`，`duration_ms:2608` ✅ |
| `--config broken.yaml config show`（`plugn:` 拼错） | `BAD_ARGUMENT/2`（与 status/db 口径不一） | `CONFIG_INVALID/2`，message 点名 `instance "echo": 未知键 "plugn"` ✅ |
| `--config broken.yaml plugin list` | `ok:true`，`warnings:[]` | `ok:true`、12 个插件，`warnings:["config not parseable: …未知键 \"plugn\"…"]` ✅ |
| 配置**文件不存在** 时 `plugin list` | — | 不加 warning（首启正常状态），`warnings:[]` |
| `docs/03` §3.1 码表 | 缺 `USAGE`（只在 02/05 出现） | 已补：`USAGE`（命令自身声明的必需输入缺失，如 `audit export` 缺 `--out`，exit 2，05 §4.3）✅ |

**判定口径**：`TIMEOUT` 的 message 保持底层原文（I4），窗口长度只从 `expected.timeout` 取，
不从 `metrics.duration_ms` 反推；同一坏配置 home 上"读配置的命令一律 `CONFIG_INVALID/2`、
不读配置的命令正常输出但必须带 warning"。

**缺口**：R-1（截断 warning 只有 db-file）、R-2（单行超 `--max-bytes` 的 `row_count:0` 文案）、
R-3（`config:` 内未知键）属插件层，未在 0.5.11 内改动；Oracle 无实例、长稳压测与 kill 后清理
仍未覆盖（与 0.5.10 同）。

**门禁**：`go vet ./...`、`go test ./...`（`internal/cli` 148.8s）全绿；新增
`TestConfigShowParseErrorIsConfigInvalid` / `TestPluginListWarnsOnBrokenConfig` /
`TestTimeoutCarriesEffectiveTimeout` / `TestTimeoutFactOnlyForTimeout`。

### 8.76 复测第六轮：审计锁上限、跳过可见、审计不占超时预算（ADR-112，0.5.12）

- 平台：Windows 本地（amd64）· Go 1.26.12 · 宿主 `dist2\loom.exe` 0.5.12
- 目的：复测报告的第一/第二条（审计锁无限期阻塞 → 并发台阶 + 假 handshake 超时）。
- 范围：宿主审计写入路径与操作 ctx 起点；插件未改动。

| 用例 | 0.5.12 本机读数 |
|---|---|
| 10 并发 `echo -i echo hi`（新 home，含审计） | 单条 948–1317ms，wall 2.7s，`warnings:[]` |
| 20 并发 `echo` | — | min 314 / max 950 / avg 639ms，wall 5.2s，`warnings:[]` |
| 12 并发 SQLite 查询 | — | min 260 / max 788ms，wall 3.2s |
| `mq publish -i mqtt-dead --timeout 2s` | `duration_ms:2608`（600ms 档） | `duration_ms:4007` = 2s 窗口 + 2s 回收；hint 已写明"含回收，不等于窗口" ✅ |
| 持锁时 `Store.Log` | 无限期阻塞 | 60ms 上限内返回 `ErrLockTimeout`，**不写文件**，`Healthy()=false`（`TestLockWaitTimeoutSkipsRecord`） |
| 跳过后续写 | — | `prev_hash` 接真实链尾，`Verify()` 通过（`TestSkippedRecordKeepsChainValid`） |

**云主机 hpvs_fs 复测（2026-12-13，`/home/user` = hpvs_fs，宿主 0.5.12 Linux 构建，home `/home/user/loom-conc112`）**：

| 用例 | 复测前（报告口径） | 0.5.12 |
|---|---|---|
| 10 并发 `echo` | 出现 1048 / 1074 / 3089 / 7138ms 台阶 | wall 1563ms，单条 40–599ms，`warnings:[]` |
| 20 并发 `echo` | — | wall 576ms，min 36 / max 290 / avg 130ms，审计跳过 0 条 |
| 20 并发 SQLite `select count(*)` | wall 123s，单条最慢 123s | wall 986ms，min 235 / max 784 / avg 445ms |
| 并发后 `audit verify` | — | 100 条记录，`valid:true`，`bad_line:0`（零跳过、零断链） |

**判定口径**：锁等待有上限且跳过可见（`warnings` + `doctor`）；捞不到锁时不写 → 不分支；
`--timeout` 只覆盖目标系统调用，审计等待在窗口之外；`duration_ms` 如实含 ≤2s 回收窗口，
不截断到 timeout。

**缺口**：NTFS 本地复现不出 hpvs_fs 的慢锁（已由上面的云主机读数补齐）；stdout 为空那两例
仍未复现，本轮把它归入"长时间阻塞被 harness 掐断"的候选解释，不是已确认根因。

**门禁**：`go vet ./...`、`go test ./...`（`internal/cli` 145.3s）全绿；新增
`TestLockWaitTimeoutSkipsRecord` / `TestSkippedRecordKeepsChainValid`。

### 8.77 复测第七轮：握手超时拿回 TIMEOUT、审计配对成为可观测不变式（ADR-113，0.5.13，2026-12-13）

复测环境：云主机 hpvs_fs（`/home/user/loom-056` + `loom-vm-056/plugins`，0.5.12 复验后升 0.5.13）；
本地 Windows 补小窗口抖动与配对读数。

| 用例 | 0.5.12 读数 | 0.5.13 读数 |
| --- | --- | --- |
| `echo -i ec hi --timeout 20ms` 15 次（hpvs_fs） | 1 次 `SDK_VERSION_MISMATCH/4`，message 里写着 `TIMEOUT` | 0 次；失败一律 `TIMEOUT/6` + hint + `expected.timeout` |
| 100 并发默认超时（hpvs_fs） | 1/100 假版本不匹配 | 未再现（本地 40 次 20ms + 90 次 100–400ms 全部 `TIMEOUT/6` 或 ok） |
| 100 并发后审计配对 | invoke 284 / result 299，15 条孤儿，`verify` 仍 `valid:true` | 新记录不再产生孤儿；历史孤儿由 `pairing.unpaired` 报出 |
| `audit verify`（本地 225 对） | 只有 `records`/`valid` | 追加 `pairing{attempt:225,result:225,unpaired:0,balanced:true}` |
| `doctor` 的 audit 检查 | 只读进程内 `Healthy()` | 加 `attempt`/`result`/`unpaired` 三个读数；`unpaired>0` 时 `ok:false` |

**判定口径**：`SDK_VERSION_MISMATCH/4` 只表示"版本真的不一致"；ctx 结局一律原样透传。
审计两条不变式分开报告——`valid` = 链未被改，`balanced` = 一次调用一对记录；跳过 attempt 时
result 一起跳过，新记录自洽，历史孤儿可查。`--timeout` 是操作时限（墙钟最多多超约 8s）。
stderr 可能含 go-plugin/yamux 噪声，stdout 才是信封契约。

**缺口**：Oracle 无实例；PG/MySQL/Mongo/Kafka/MQTT 仍只在云主机验；长稳压测、进程被 kill 后的
清理、SFTP 配 root 的越界保护本轮未覆盖。R-1/R-2/R-3（六驱动截断自述、`config:` 自检）与
`--max-bytes` 默认不限本轮未动；其中 `--max-bytes` 默认 0（不限）**已决维持现状**（§1.1 零号原则，
见 §8.90 → D4）。

**门禁**：`go vet ./...`、`go test ./...`（`internal/cli` 159.2s）全绿；新增
`TestSdkVersionErrPassesTimeoutThrough`、`TestPairingBalancedAndOrphan`、`TestPairingMissingFileIsZero`。

**补充读数（同日，150 并发）**：hpvs_fs 上 150 并发 `echo`，85 个信封带跳过告警；
`audit verify` 报 `pairing{attempt:190,result:165,unpaired:25,missing:"result",balanced:false}`，
说明"逐条跳过"会留下有尝试无结果的缺口——这是本轮把 `missing` 方向做实的原因。100 并发时
配对完整（100/100），跳过 0 条。

### 8.78 复测第八轮：配对逐条算、doctor 分窗口、审计是采样（ADR-114，0.5.14，2026-12-13）

复测环境：hpvs_fs（`/home/user/loom-056`，130 万级审计文件）+ Windows 本地。

| 用例 | 0.5.13 | 0.5.14 |
| --- | --- | --- |
| 叠加历史欠账后的配对读数 | 净差：`unpaired 57 → 32`，`missing` 仍报 `attempt`（方向指反） | 逐条配对：`attempt_only` / `result_only` 各自累加，旧账不抵消新账 |
| `audit verify --since 2h` | 无此参数 | `pairing.since` 生效，窗口内 `attempt 207 / result 207 / balanced` |
| `audit verify --since 昨天` | — | `BAD_ARGUMENT/2` + 说明（不猜自然语言） |
| `doctor` 在含历史缺口的文件上 | 永久 `ok:false`（57 条旧账） | `audit.pairing`（24h）判 ok，`audit.pairing_all` 只报历史总量 |
| `--timeout` 墙钟上界文案 | 帮助写"6s=2×3s+2s"（自相矛盾） | 帮助与 docs/03 统一为 8s |

**判定口径**：配对读数必须能回答"新欠了多少、缺在哪个方向"，不能被历史净差吃掉；
`doctor` 的红只代表最近 24h 的当前健康，历史缺口降级为读数；审计在极端并发下是采样
（150 并发约 48% 覆盖率），不能当账本用。

**缺口**：Oracle 无实例；PG/MySQL/Mongo/Kafka/MQTT 仍只在云主机验；长稳压测、进程被 kill 后的
清理、SFTP 配 root 的越界保护本轮未覆盖。R-1/R-2/R-3 与 `--max-bytes` 默认不限仍未动。

**门禁**：`go vet ./...`、`go test ./...` 全绿；新增 `TestPairingIsPerRecordNotNetDifference`、
`TestPairingSeparatesWriteAndRead`、`TestPairingSinceWindow`、`TestParseSince`。

### 8.79 复测第九轮：读写混跑配对、空审计口径、--since 边界（ADR-115，0.5.15，2026-12-14）

复测环境：Windows 本地（隔离 home + `db-file` 夹具，写/读真实并发）+ 云主机 hpvs_fs。

| 用例 | 0.5.14 | 0.5.15 |
| --- | --- | --- |
| 10 写 + 10 读并发（全部 ok） | `attempt_only:5 / result_only:5 / balanced:false` | `attempt_only:0 / result_only:0 / balanced:true`（21 对，含建表那一次） |
| 40 写 + 40 读并发 | `55 / 55 / false` | `0 / 0 / true`（81 对，`doctor` 亦 `ok:true`） |
| 纯读 40 / 纯写 40 / 顺序交替 | balanced | balanced（不回归） |
| 无 `audit.jsonl` 的 `audit verify` | `GENERIC/1`「chain broken」 | `records:0 / valid:true / pairing 全 0`，与 `doctor`/`audit list`/0 字节一致 |
| `--since ""` | 静默返回全量 | `BAD_ARGUMENT/2`（与 `0s`/`-1h`/自然语言同码） |
| 非法 `--since` 文案 | 两套模板（`2H` vs `-1h`） | 一条：`--since 需要一个正值：…` |
| 带 `--since` 的记录数 | 只有 `records`（全文件） | 额外 `records_in_window`（窗口内 attempt+result） |

**判定口径**：读写两条独立序列，混跑不得产生假缺口；空审计 = 空链 valid（不是断链）；
`--since` 的"没给值"与"给了非法值"同码同文案；同信封里两个记录数各有名字。

**缺口**：150 并发约 44–48% 的审计缺失仍是已声明的采样特性（ADR-114/115），不是新缺陷。
Oracle 无实例；PG/MySQL/Mongo/Kafka/MQTT 仍只在云主机验；长稳压测、进程被 kill 后的清理、
SFTP 配 root 的越界保护未覆盖。R-1/R-2/R-3、`--max-bytes` 默认不限、Oracle `db.query` 缺
`max_bytes` 且 main.go:280 注释文不对码仍未动。

**门禁**：`go vet ./...`、`go test ./...` 全绿；新增 `TestPairingInterleavedWriteReadIsBalanced`、
`TestVerifyMissingFileIsEmptyChain`、`TestAuditVerifyEmptyHomeAndEmptySince`，`TestParseSince`
补 `2H` 与统一文案断言。

### 8.80 六个 db 驱动的截断自述（ADR-116，0.5.16，2026-12-14）

复测环境：Windows 本地（sqlite 夹具）+ 云主机 hpvs_fs（PG 16.4 :5433 / MySQL 8.0.40 :3310 /
Mongo :27018 / Redis 7.2.5 :6390，均为真实实例）。

判定口径：`db.query` 的 `truncated=true` 必须伴随非空 `warnings`，文案里带上限值、还有更多未返回、
下一步（`--max-rows 0` 不限 / 调大 `--max-bytes` 或分页取）；`truncated=false` 不得有这条闲话。

| 驱动 · 用例 | 读数（0.5.16） |
| --- | --- |
| db-file（Windows sqlite）`--max-rows 2` | `row_count:2 / truncated:true` + 「只返回前 2 行（max_rows=2），还有更多行未返回；…--max-rows 0 表示不限」 |
| db-file `--max-bytes 10` | `row_count:3 / truncated:true` + 「--max-bytes=10，已返回 3 行 / 约 9 字节；下一条放不下就停了…分页取」 |
| db-postgres `--max-rows 5`（1200 行表） | 5 行 + 行数截断文案；`--max-rows 0` → 1200 行、`truncated:false`、`warnings:[]` |
| db-postgres `--max-bytes 100` | 4 行 / 约 96 字节 + 字节截断文案 |
| db-mysql `--max-rows 5` | 5 行 + 行数截断文案 |
| db-mysql `--max-bytes 100` | 4 行 / 约 77 字节 + 字节截断文案 |
| db-mongo `--max-rows 3`（10 文档） | 3 文档 + 「只返回前 3 文档…还有更多文档未返回」；`--max-rows 0` → 10 文档、无 warnings |
| db-mongo `--max-bytes 40` | 1 文档 / 约 40 字节 + 字节截断文案（单位"文档"） |
| db-redis `--max-rows 3`（10 元素 list） | 3 行 + 行数截断文案；`--max-rows 0` → 10 行、无 warnings |
| db-redis `--max-bytes 60` | 2 行 / 约 44 字节 + 字节截断文案 |
| `loom schema db.query` | 出参声明 `warnings`（array/string），描述"仅 truncated=true 时出现" |

**修前对照**：0.5.15 上同样的 PG/MySQL 用例只有 `truncated:true`，信封 `warnings:[]`——agent 拿不到
"还有没有、怎么多取"；db-file 的行数截断是当时唯一会说话的。

**缺口**：Oracle 仍无实例（本机与云主机都没有 23ai），只能确认插件可加载、`db.query` 出参 schema
不含 `max_bytes`、行数截断走同一 helper；真机读数未取。db-file 的 sqlite 在云主机那侧是空库，
只验到"0 行无 warnings"。

**门禁**：`go vet ./...`、`go test ./...` 全绿；`sdk/types` 新增 `TestTruncWarnings`，db-file 新增
`TestQueryMaxBytes` 与 `TestQueryMaxRows` 里的"截断必须自述"断言；六个插件模块各自 `go test` 全绿。

### 8.81 0.5.17：命令面 flag 归属与对象数组入参（ADR-117，2026-12-14）

**Windows（dist2，sqlite 夹具 `%TEMP%\loom117`）**

| 用例 | 读数 |
|---|---|
| `db query --help` | `--max-bytes`、`--params` 行尾带 `仅 db:file/db:mongo/db:mysql/db:postgres/db:redis 声明；其他驱动会 BAD_ARGUMENT` |
| `db query --help` 的 `--max-rows` | 无归属提示（六个驱动全体声明） |
| `schema db.write`（mongo） | `documents` 描述含"两种写法等价"与“整段 JSON 数组文本（ADR-117）” |
| 单测 | `TestExpandJSONArrayFlag`、`TestSiblingFlagHelpSaysWhoOwnsIt` 绿 |
| 全量门禁 | `go vet ./...` 空、`go test ./...` 全绿（internal/cli 159s）、`plugins/db-mongo` 与 `plugins/db-file` 各自绿 |

**云主机（`/home/user/loom-056`，真后端）**：待本轮复验后补读数（mongo 两种写法、help 归属）。

**云主机（`/home/user/loom-056`，0.5.17 linux，真后端）**

| 用例 | 读数 |
|---|---|
| `db query --help` | `--sql`/`--params`/`--database`/`--max-bytes` 行尾带归属；`--max-rows` 不带 |
| `db -i mg query ... --sql 'select 1'` | `BAD_ARGUMENT/2`：`--sql 未由插件 db:mongo 声明（该参数属于同一能力的兄弟插件）`——help 现在先说了这件事 |
| `db -i mg write --documents '[{"x":1},{"x":2}]'` | `affected:2`（此前会报 "documents[0] 不是 JSON 对象"），读回 4 条文档齐 |
| 同集合重复 flag 写 `{"x":3}`/`{"x":4}` | `affected:2`，旧写法不变 |
| `--documents '[{"x":1}'` | `BAD_ARGUMENT/2`：`数组文本不是合法 JSON: unexpected end of JSON input` |
| `--documents '[]'` | `BAD_ARGUMENT/2`：`数组文本为空；要清空请别传这个 flag` |
| `db -i mg aggregate --pipeline '[{...},{...}]'` | `document_count:3`，两种写法等价成立 |
| `db -i pg write --sql 'select 1' --documents '{...}'` | `BAD_ARGUMENT/2`：兄弟参数仍 fail-closed |
| `db -i pg query --sql 'select 1 as a'` | `ok`（正常路径未受影响） |

### 8.82 0.5.18：混用报错、兄弟 flag hint、空数组还语义给插件、归属记号压缩（ADR-118，2026-12-14）

**复验路径口径（写死）**：一律 `--home /home/user/loom-vm-056 --plugin-dir /home/user/loom-vm-056/plugins`；
`/home/user/loom-056/dist2`（0.5.8 快照）已删除，避免"两条路径都能跑"。

**Windows（dist2 + `%TEMP%\loom118`，mongo 后端不可达）**

| 用例 | 读数 |
|---|---|
| `db query --help` | 归属记号已压短：`--collection ([仅 mongo])`、`--max-bytes ([仅 file/mongo/mysql/postgres/redis])` |
| 混用 `'[{"x":1}]'` + `'{"x":2}'` | `BAD_ARGUMENT/2`「不要混用数组文本与逐元素写法：要么一次传整段 JSON 数组文本，要么每个元素一个 flag」，0ms 报出（不落到插件） |
| mongo 上给 `--sql` | `BAD_ARGUMENT/2`，带 `hint`（指向 `--help` 的归属标记）+ `expected.flags:["collection","database","filter","max-bytes","max-rows","projection","sort"]` |
| 单测 | `TestExpandJSONArrayFlag`（含空数组→零元素、混用→报错）、`TestSiblingFlagHelpSaysWhoOwnsIt`（短记号）绿 |
| 全量门禁 | `go vet ./...` 空、`go test ./...` 全绿、`plugins/db-mongo`/`db-file` 各自绿 |

**云主机（0.5.18 linux，mongo 真库 `:27018`）**：待本轮重建后补读数（空管道全表、空 documents 被拒、混用、hint）。
**云主机（`/home/user/loom-056` 0.5.18 linux + `--plugin-dir /home/user/loom-vm-056/plugins`，mongo 真库 `:27018`）**

| 用例 | 读数 |
|---|---|
| `db aggregate --pipeline '[]'` | `ok`、`document_count:4`——空管道在 MongoDB 里就是全表，此前被插件当成"必须非空"拒掉 |
| `--documents '[]'` | `BAD_ARGUMENT/2`：`documents 必须提供非空数组`（无可写由插件说） |
| 完全不给 `--pipeline` | `BAD_ARGUMENT/2`：`pipeline 必须提供（空管道表示全表，要全表请显式写 []）` |
| 混用 `'[{"y":1}]'` + `'{"y":2}'` | `BAD_ARGUMENT/2`「不要混用数组文本与逐元素写法」，1ms 报出、不连库 |
| mongo 上给 `--sql` | `BAD_ARGUMENT/2` + `hint` + `expected.flags`（7 张本实例 flag） |
| 单元素 `'[{"y":9}]'` | `affected:1` |
| `db query --help` | 8 条短记号：`([仅 mongo])`、`([仅 file/mongo/mysql/postgres/redis])` 等，单行不再折行 |
| `plugin list` | db-mongo 0.1.8 |

### 8.83 0.5.19：参数错的类别与后端脱钩、`expected.flags` 统一、显式空值拒绝（ADR-119，2026-12-14）

**复验路径口径（写死）**：`--home /home/user/loom-vm-056 --plugin-dir /home/user/loom-vm-056/plugins`；
`/home/user/loom-056` 的工作树由本机构建（`./loom` + `plugins/`）。**另有一条同类地雷已排掉**：
`/home/user/loom-056` 的 `origin` 曾指向 `/home/user/loom-056.bundle`（0.5.6 时代的旧 bundle），
`git ls-remote origin` 会把 main 读成 `e4d25fb`（"0.5.6"）而不是 GitHub 上真实的 HEAD——已改回
指向 GitHub 的 token URL；核对发布事实请直接 `git ls-remote <token-url> refs/heads/main`。

**Windows（dist2 0.5.19 + `%TEMP%\loom119`，mongo dsn 写死 `127.0.0.1:1` 即后端不可达）**

| 用例 | 读数 |
|---|---|
| `db write --op insert --documents '[]'`（死库，`--timeout 2s`） | `BAD_ARGUMENT/2`「--documents 至少要 1 个元素（minItems 声明），收到 0 个」，0ms；带 `hint` + `expected.flags`(16 项) |
| `db write --op insert` 不给 `--documents`（死库） | `BAD_ARGUMENT/2`「--documents 必须提供非空数组」，251ms（插件进程启动，**不再拨号**）；文案已带 `--` 前缀 |
| `db aggregate` 不给 `--pipeline`（死库） | `BAD_ARGUMENT/2`「--pipeline 必须提供（插件声明为 required）」，0ms + `hint` + `expected.flags`(12 项) |
| `--documents ''` / `--documents=` | `BAD_ARGUMENT/2`「--documents: 数组元素不能为空；要表达空数组请显式写 []」，0ms |
| `--pipeline ''` / `--pipeline=` | `BAD_ARGUMENT/2`，「--pipeline: 数组元素不能为空…」，0ms（此前静默当 `[]` 去跑全表） |
| `--pipeline '[]'`（死库） | 参数通过，落到连接阶段报 `TIMEOUT/6`——**合法路径没被误拦** |
| mongo 上给 `--sql` | `BAD_ARGUMENT/2`，`expected.flags` 16 项、带 `--`、含 `--config`/`--timeout`/`--output`（与 unknown flag **同一张表**） |
| `--limit`（unknown flag） | `BAD_ARGUMENT/2`，`expected.flags` 同样是那 16 项 |
| 单测 | `TestMissingRequired`、`TestArrayMinItems`、`TestExplicitEmptyValue`（`--f=`/`--f ''` 视为空值，`'[]'` 不算）绿 |
| 全量门禁 | `go vet ./...` 空、`go test ./...` 全绿（cli 164s）、`plugins/db-mongo` 绿 |

**云主机（0.5.19 linux + mongo 0.1.9；`/home/user/loom-056/loom`，真库 `:27018` 与死角本 `:1` 对照）**

活库（`--home /home/user/loom-vm-056`，adr117 集合）

| 用例 | 读数 |
|---|---|
| `db write --op insert --documents '[]'` | `BAD_ARGUMENT/2`「--documents 至少要 1 个元素（minItems 声明），收到 0 个」，`duration_ms:0`——参数错在宿主判掉，没建连 |
| `db aggregate --pipeline '[]'` | `ok:true`、`document_count:5`，`57ms`——空管道仍是全表，合法路径未误拦 |
| `db write --op insert --documents '[{"y":1},{"y":2}]'` | `affected:2` |

死角本（临时 home `/tmp/loom119home` 追加 `mgdead` → `mongodb://127.0.0.1:1`，`--timeout 2s`）

| 用例 | 0.5.18 | 0.5.19 |
|---|---|---|
| `--documents '[]'` | `TIMEOUT/6`、2002ms | `BAD_ARGUMENT/2`、**0ms** |
| 不给 `--documents` | `TIMEOUT/6`、2002ms | `BAD_ARGUMENT/2`「--documents 必须提供非空数组」、**24ms**（只起插件、不拨号） |
| 不给 `--pipeline` | `TIMEOUT/6`、2002ms | `BAD_ARGUMENT/2`「--pipeline 必须提供（插件声明为 required）」、**0ms** |

空值与 `expected.flags`（活库）

| 用例 | 读数 |
|---|---|
| `--pipeline ''` / `--pipeline=` | `BAD_ARGUMENT/2`「--pipeline: 数组元素不能为空；要表达空数组请显式写 []」，1ms（此前静默当 `[]` 跑全表） |
| `--documents ''` | 同上句式，`--documents:`，1ms |
| mongo 上给 `--sql` | `BAD_ARGUMENT/2`，`expected.flags` **16 项带 `--`**（`--collection`/`--config`/`--database`/`--filter`…含 `--timeout`/`--output`），hint 已改口"完整 flag 表" |
| `--limit`（unknown flag） | `BAD_ARGUMENT/2`，`expected.flags` 与上同一张 16 项表 |
| `db -i pg query` 不给 `--sql`（PG 后端当时已停） | `BAD_ARGUMENT/2`「--sql 必须提供（插件声明为 required）」、1ms——不是 `CONNECT_FAILED` |

回归（同版本真机）

| 用例 | 读数 |
|---|---|
| mongo `--max-rows 2` | `truncated:true` + `warnings`「只返回前 2 文档…--max-rows 0 表示不限」 |
| PG `generate_series(1,6)` + `--max-rows 3` | `row_count:3`、`truncated:true` + `warnings`「只返回前 3 行…」 |
| PG `select 1 as a` | `ok`、`truncated:false` |
| 100 并发 `echo -i ec hi`（`/tmp/conc119` 全新 home） | `attempt:101 / result:101 / attempt_only:0 / result_only:0 / balanced:true`，0 跳过 |
| `plugin list` | db-mongo 0.1.9 |

已知缺口（本轮未动、如实记录）：插件侧语义必填（如"`op=insert` 才要 documents"）仍由插件判，
文案已带 `--` 前缀但**没有 `hint`**——flag 表对"这条数据哪里不对"没有帮助；字符串数组"不展开"
仍只有单测覆盖（见 docs/03）；Oracle 无实例、`--max-bytes` 默认 0、审计采样 44–48% 维持原判。
### 8.84 0.5.20：入参顶层类型、`params` 个数与内容、flag 解析错的信封、两张 flag 表（ADR-120，2026-12-14）

**Windows（0.5.20 宿主 + dist2\home\plugins；`lite`=db:file，`mgdead`=`mongodb://127.0.0.1:1`）**

入参顶层类型（宿主按 `config_schemas` 的 `type` 判，起插件前）

| 用例 | 读数 |
|---|---|
| `mgdead query --filter '[]'` | `BAD_ARGUMENT/2`「--filter 必须是 JSON 对象（schema 声明 type=object）；无条件时请显式写 {}」，`duration_ms:1` |
| `mgdead query --filter 'null'` | 同上，`0ms` |
| `mgdead query --filter '5'` | 同上，`0ms`（此前漏出 BSON 类型名并落 `GENERIC/1`） |
| `mgdead query --sort '[]'` | `BAD_ARGUMENT/2`「--sort 必须是 JSON 对象…」，`1ms`（此前排序静默失效） |
| 信封 | 四条都带 `hint` + `expected.flags`(16 项，带 `--`) + `expected.instance_flags`(7 项：`--collection --database --filter --max-bytes --max-rows --projection --sort`) + `expected.given "--filter"` |

flag 取值解析失败

| 用例 | 读数 |
|---|---|
| `mgdead query --max-rows abc` | `BAD_ARGUMENT/2`，message 为 pflag 原文 `invalid argument "abc" for "--max-rows" flag: strconv.ParseInt…`，`hint`（按声明类型改值）+ `expected.flags`(16 项) + `expected.given "--max-rows"`，`0ms` |

`--params`（SQLite，`lite`，`select ? as a`）

| 用例 | 0.5.19 | 0.5.20 |
|---|---|---|
| `--params notjson` | `BAD_ARGUMENT`，**233ms**（等建连） | `BAD_ARGUMENT`，**0ms**（宿主按 `contentMediaType: application/json` 预校验，message 为 Go 解码器原文 `invalid character 'o' in literal null (expecting 'u')`，带 `hint` + `expected.flags` + `instance_flags`(4 项)） |
| `--params '[]'`（少给） | `GENERIC/1`「missing argument with index 1」 | `BAD_ARGUMENT/2`「missing argument with index 1」（`BindCountViolation`，message 仍是驱动原文） |
| `--params '[1]'` | `ok`、`rows:[[1]]` | `ok`、`rows:[[1]]`（合法路径不变） |
| `--params '[1,2]'`（多给） | `ok`、`rows:[[1]]`（静默） | **仍 `ok`、`rows:[[1]]`** —— SQLite 驱动只绑前 n 个，`database/sql` 不暴露 bind 个数、modernc `driver.Stmt.NumInput()` 恒 `-1`；已在 docs/03 与 ADR-120 记为缺口，不假称已修 |

单测与门禁

| 用例 | 读数 |
|---|---|
| 新增单测 | `TestEffFlagListHasPrefix`（本实例表带 `--`、按名排序）、`TestInvalidFlagValue`（两种 pflag 形态摘 flag 名、unknown flag 不吞）、`plugins/db-mongo` 的 `TestDocParamRequiresObject`（`[]`/`null`/`5`/`"str"`/`[1,2]` 拒，`{}`/`{"a":1}` 放行，缺省与空串仍为"不限"）全绿 |
| 全量门禁 | `go vet ./...` 空；`go test ./...` 全绿（cli 152s）；`db-mongo`/`db-file`/`db-postgres`/`db-mysql`/`db-oracle` 各自 `go test` 全绿；`gofmt -l` 只剩四份历史遗留文件 |

**云主机（0.5.20 linux，`/home/user/loom-056/loom` + `--home /home/user/loom-vm-056 --plugin-dir /home/user/loom-vm-056/plugins`，真后端 :27018 / :5433 / :3310）**

活库（mongo `adr117` 集合 8 文档）

| 用例 | 读数 |
|---|---|
| `--filter '[]'` / `'null'` / `'5'` | `BAD_ARGUMENT/2`「--filter 必须是 JSON 对象（schema 声明 type=object）；无条件时请显式写 {}」，`duration_ms:1`——此前三条在活库上分别**读到全表**、**读到全表**、漏 BSON 类型名落 `GENERIC/1` |
| `--sort '[]'` | `BAD_ARGUMENT/2`「--sort 必须是 JSON 对象…」，`1ms`（此前排序静默失效） |
| `--filter '{}' --max-rows 2` | `ok`、`document_count:2`、`truncated:true` + 截断 warning（合法路径未误拦） |
| `--sort '{"n":-1}' --max-rows 1` | `ok`、1 文档、`truncated:true` |
| `aggregate --pipeline '[]'` | `ok`、`document_count:8`——空管道仍是全表 |
| `write --documents '[{"y":1},{"y":2}]'` | `affected:2`（0.5.19 回归未破） |
| `lite query --sql 'select ? as a' --params notjson` | `BAD_ARGUMENT/2`，`1ms`——宿主按 `contentMediaType` 预校验（此前 233ms） |
| `lite ... --params '[]'`（少给） | `BAD_ARGUMENT/2`「missing argument with index 1」（此前 `GENERIC/1`） |
| PG `select $1 as a --params '[1,2]'` | `BAD_ARGUMENT/2`「unused argument: 1」、123ms（此前 `GENERIC/1`） |
| PG 同上 `--params '[]'` | `BAD_ARGUMENT/2`「insufficient arguments」、79ms |
| PG `--params '[7]'` | `ok`、`rows:[["7"]]`（合法路径不变） |
| MySQL `--params '[1,2]'` | `BAD_ARGUMENT/2`「sql: expected 1 arguments, got 2」（此前 `GENERIC/1`） |
| MySQL `--params '[]'`（少给） | **`GENERIC/1`、服务端原文 `Error 1064 (42000): You have an error in your SQL syntax…`**——`go-sql-driver` 在 0 个参数时不走预处理，`?` 直接交给服务端解析；这条归"服务端说的"，不硬译成 `BAD_ARGUMENT`（1064 也可能是真写错了 SQL） |
| `audit verify` | `bad_line:0`、`balanced:false`（`attempt:489`/`result:474`、`attempt_only:15`）——历史被杀进程的未闭合账，非本轮引入 |
| `lite/db-file` 多给 `--params '[1,2]'` | **仍 `ok`**（同 Windows 读数，缺口一致） |

死角本（`/tmp/loom120home` 追加 `mgdead` → `mongodb://127.0.0.1:1`，`--timeout 2s`）

| 用例 | 读数 |
|---|---|
| `--filter '[]'` | `BAD_ARGUMENT/2`、**0ms**（宿主判，未拨号） |
| `--filter '5'` | `BAD_ARGUMENT/2`、0ms |
| `--sort '[]'` | `BAD_ARGUMENT/2`、0ms |
| `--max-rows abc` | `BAD_ARGUMENT/2`、0ms，pflag 原文 + `hint` + `expected.flags`（`instance` 为空——flag 解析阶段还没有实例，与文档口径一致） |
| `--filter '{}'` | `TIMEOUT/6`——参数合法，落到连接阶段（合法路径没被参数校验误拦） |

**本轮部署事实**：云主机 `/home/user/loom-056` 已快进到 `a6c5814`，`./loom` 重建为 0.5.20 linux；`/home/user/loom-vm-056/plugins` 重建 `db-mongo 0.1.10`、`db-file 0.1.7`、`db-postgres 0.1.14`、`db-mysql 0.1.12`、`db-oracle 0.1.8`（`./loom version` 确认 `0.5.20`）。复验统一用 `--home /home/user/loom-vm-056 --plugin-dir /home/user/loom-vm-056/plugins`，不靠 `origin`（其指向曾错过，见 §8.83）。

### 8.85 0.5.21：审计链中文截断自毁、doctor 纳入链校验、显式空值、JSON 文本顶层（ADR-121/122，2026-12-14）

**Windows（0.5.21 宿主 + dist2\home\plugins；`lite`=db:file 真库，`dead`=打不开的 DSN，`mg`=`mongodb://127.0.0.1:1`）**

审计链（P0，本轮根因修复）

| 用例 | 读数 |
|---|---|
| 旧二进制 `%TEMP%\hC`：`db query --sql ('一'*64)` → `audit verify` | **`GENERIC/1`「audit chain broken: line 1: hash mismatch」**（坏行 `lenDetail=202`、尾部 `"一\ufffd"`）——复现成立，第 1 行就断 |
| 新二进制 `%TEMP%\hC2`（干净 home）：同一条 64 汉字 SQL → `audit verify` | **`valid:true`、`records:2`、`balanced:true`**、`bad_line:0` |
| 同一 home：`doctor` 的 audit 项 | `ok:true`、`chain{valid:true,records:2,bad_line:0}`、`pairing.balanced:true` |
| 断链 home `%TEMP%\hC`：`audit verify` | `GENERIC/1`「audit chain broken: line 1: hash mismatch」（对照） |
| 同一 home：`doctor` 的 audit 项 | **`ok:false`**、`detail`「审计链损坏：line 1: hash mismatch（`loom audit verify` 会整份失败…）」、`chain{valid:false,records:1,bad_line:1}`——此前这条是 `ok:true`（只算配对） |
| 审计目录不可写（`TestAuditDegrade…` 真机等价：audit.jsonl 为目录） | `doctor` audit `ok:false`，`detail` 仍是"存储不可写/曾降级"那一句——链校验的失败**不覆盖**更具体的根因 |

参数先行（ADR-122）

| 用例 | 读数 |
|---|---|
| `lite query --sql 'select ? as a' --params '{}'` | `BAD_ARGUMENT/2`、**0ms**「--params 必须是 JSON 数组（插件声明 x-loom-json-top=array）：收到的顶层是对象」+ `hint` + `expected.flags`(16) + `expected.instance_flags`(4) + `given`（此前活库 184ms 且无前缀/无 hint） |
| `dead query … --params '{}'`（DSN 打不开） | **同样的 `BAD_ARGUMENT/2`、0ms**（此前 `CONNECT_FAILED`，agent 会去查库） |
| `dead query … --params '[1]'`（合法） | `CONNECT_FAILED/5`——宿主没误拦，连接错仍来自真正执行那一次 |
| `lite query --sql 'select ? as a' --params '[1]'` | `ok`、`rows:[[1]]`（合法路径不变） |
| `mg query --filter ''` | `BAD_ARGUMENT/2`、1ms「--filter: 不能为空；无条件请显式写 {}」+ `hint` + 两张表 + `given`（此前读路径等于无条件 → 全表） |
| `mg query --filter ' '` | 与 `''` **同一句文案**（此前 `' '` 被拒、`''` 放行） |
| `mg query --filter '[]'` | `BAD_ARGUMENT/2`「--filter 必须是 JSON 对象（schema 声明 type=object）…」（0.5.20 判定未破） |

单测与门禁

| 用例 | 读数 |
|---|---|
| 新增单测 | `internal/audit`：`TestLongChineseDetailKeepsChainValid`（64 汉字 → 重新打开 → `Verify()` 过、盘上 `utf8.Valid`、detail ≤200 字节）、`TestTruncBytesRuneBoundary`（6 组边界含 `{"中",1,0}`）；`internal/cli`：`TestDoctorAuditChainInvalid`（伪坏行 → audit `ok:false`、`chain.valid=false`）、`TestBadJSONTopLevelRejectedBeforeConnect`（死 DSN 上 `--params '{}'` 仍是 `BAD_ARGUMENT`、`given=--params`、合法 `[1]` 落到 `CONNECT_FAILED`）；`plugins/db-mongo`：`TestDocParamRequiresObject` 改为"缺省为不限、显式空串报空值"；`plugins/db-file`：`TestWildcardInstance` 断言"Connect 之后仍未建连、`handle()` 才建" |
| 全量门禁 | `go vet ./...` 空；`go test ./...` 全绿（cli 148s）；`db-file`/`db-mongo`/`db-postgres`/`db-mysql`/`db-oracle` 各自 `go test` 全绿；`gofmt -l` 仍是 `internal/cli/plugintool_build.go`、`internal/registry/registry.go` 两份**历史遗留**（CRLF 文件，非本轮引入） |

**本轮部署事实**：Windows `dist2\loom.exe` = 0.5.21；五个插件重建为 `db-mongo 0.1.11`、`db-file 0.1.8`、`db-postgres 0.1.15`、`db-mysql 0.1.13`、`db-oracle 0.1.9`。云主机读数见 §8.86（0.5.21 同步后补）。

**开着的账（如实记为缺口）**：字符串数组"不展开"仍只有单测（全库无入参字符串数组，端到端造不出）——已在 docs/03 的覆盖缺口里留条；SQLite 多给 `--params` 仍静默；MySQL 0 参数交服务端 1064；插件侧语义 `BAD_ARGUMENT` 无 hint；Oracle 无实例；`--max-bytes` 默认 0；审计采样 44–48%；R-3。

### 8.86 0.5.21 云主机读数：审计链并发不破、doctor 判红、参数先行（ADR-121/122，2026-12-14）

**云主机（0.5.21 linux，`/home/user/loom-056/loom` + `--home /tmp/hC121 --plugin-dir /home/user/loom-vm-056/plugins`；干净 home，实例 `lite`=db:file、`pg`/`pgdead`(127.0.0.1:1)、`mg`=:27018、`fdead`=打不开的 DSN）**

审计链（P0）

| 用例 | 读数 |
|---|---|
| 64 汉字 SQL → `audit verify` | `valid:true`、`records:2`、`balanced:true`、`bad_line:0` |
| 再跑 60 并发（每次 detail 含 120 汉字）→ `audit verify` | **`valid:true`、`records:122`、`attempt:61/result:61`、`attempt_only:0`、`balanced:true`** |
| 全部读数之后 `audit verify` | `valid:true`、`records:136`（链一路没断） |
| 同一 home `doctor` | audit `ok:true`、`chain{valid:true,records:122,bad_line:0}` |
| 旧坏链 home `/home/user/loom-vm-056`（第 1022 行）`audit verify` | `GENERIC/1`「audit chain broken: line 1022: hash mismatch」 |
| 同一 home `doctor` | **`ok:false`**、`detail`「审计链损坏：line 1022: hash mismatch…」、`chain{valid:false,records:1022,bad_line:1022}` |

参数先行

| 用例 | 读数 |
|---|---|
| `lite query --sql 'select ? as a' --params '{}'` | `BAD_ARGUMENT/2`、**2ms**，`--params 必须是 JSON 数组（插件声明 x-loom-json-top=array）：收到的顶层是对象`，`hint` 有，`flags` 16、`instance_flags` 4、`given=--params` |
| `pg query --sql 'select $1 as a' --params '{}'`（活库） | `BAD_ARGUMENT/2`、**0ms**（同一句） |
| `pgdead` 同一条 | `BAD_ARGUMENT/2`、3ms（后端不可达不影响类别） |
| `fdead`（db:file 死 DSN）`--params '{}'` | `BAD_ARGUMENT/2`、0ms；`--params '[1]'` → `CONNECT_FAILED/5`、35ms（合法参数没被误拦，连接错来自真正执行那次） |
| `pg` 合法 `--params '[7]'` | `ok`、`rows:[["7"]]` |
| `lite --params notjson` | `BAD_ARGUMENT/2`、1ms、`--params 不是合法 JSON：…`（0.5.20 判定未破） |
| `mg query --filter ''` / `' '` | `BAD_ARGUMENT/2`、0ms「--filter: 不能为空；无条件请显式写 {}」（两条同一句） |
| `mg query --sort ''` / `--projection ''` | 同句、0–2ms |
| `mg write --documents ''` | `BAD_ARGUMENT/2`、0ms（数组元素不能为空，0.5.18 判定未破） |
| `mg query --filter '{}' --max-rows 2` | `ok`、`document_count:2` |
| `mg write --documents '[{"y":1},{"y":2}]'` | `affected:2` |
| `pgdead query --sql 'select 1' --timeout 2s` | `CONNECT_FAILED/5`、35ms（PG 快速失败，不是超时；0.5.20 的"合法参数不误拦"仍成立） |

**部署事实**：云主机 `/home/user/loom-056` 快进到 `7c12d03`，`./loom` 重建为 0.5.21 linux；`/home/user/loom-vm-056/plugins` 重建 `db-mongo 0.1.11`、`db-file 0.1.8`、`db-postgres 0.1.15`、`db-mysql 0.1.13`、`db-oracle 0.1.9`。PG 本轮重新拉起（`postgres -D /home/user/backends/data/pg -p 5433 -k /tmp`，需 `LD_LIBRARY_PATH=/home/user/backends/lib`）。

### 8.87 0.5.21 复测确认 + 审计覆盖率的真实归因：是文件系统，不是宿主（2026-12-14）

**复测读数为用户提供、本轮在 VM 侧复核（0.5.21 linux / Windows）**

| 项 | 读数 |
|---|---|
| 截断边界扫描（62/63/64/65/66/67/68/100 个汉字，各一个干净 home） | **8/8 `valid:true`**；短中文、长 ASCII、含 `<>&` 的 detail 同样 `valid:true` |
| 64 汉字最小复现 | 0.5.20 `line 1/3 hash mismatch`；0.5.21 `valid:true`、`records:2`、detail **199 字节**且合法 UTF-8 |
| 并发（60 × 120 汉字 detail） | `records:120`、`attempt:60`/`result:60`、`bad_line:0`、`valid:true` |
| 并发（100 × 短 detail） | `records:200`、`balanced:true`、0 跳过 |
| doctor 链校验 | 带坏行 home（line 1022）：`ok:false`、`chain{valid:false,records:1022,bad_line:1022}`，detail 含"换干净 home"建议 |
| 残留三条 | `--params '{}'` 死 DSN 0ms `BAD_ARGUMENT`（前缀 + hint + flags16 + instance_flags4 + given）、`--params '[1]'` 死 DSN → `CONNECT_FAILED/5`（惰性连接成立）、`--filter ''`/`' '`/`--sort ''`/`--projection ''` 同一句（活 mongo 1–3ms / 死 0ms）、`--params ''` 例外放行、`--max-rows abc` 的 `instance:""` 实测确认 |
| 回归 | 类型错 1ms、`--pipeline ''` 0ms、`minItems` 0ms、`--documents '[{…},{…}]'` → `affected:2`、`--pipeline '[]'` 全表、mongo/PG 截断 warning 全在 |

**新读数：审计覆盖率是文件系统属性（本机独立复现，同一批 100 并发、同一份 config、同一插件目录）**

| home 所在 | `audit verify` | 结论 |
|---|---|---|
| `/tmp/hTmpC`（`overlay`，本地盘） | `records:200`、`attempt:100`/`result:100`、`balanced:true`、`valid:true` | **0 跳过** |
| `/home/user/hNetC`（`fs-…` 型网络挂载） | `records:177`、`attempt:89`/`result:88`、`balanced:false`、`valid:true` | 约 **11 条整对没落**（≈88.5% 覆盖） |

解读：审计锁等待有 3s 上限，超时即"跳过本条"（ADR-112，且 `warnings`/`audit.healthy` 可见）。网络挂载上的 `flock`+追加延迟远高于本地盘，所以**同一套宿主逻辑**在网络盘上丢记录、在本地盘上一条不丢。早期"150 并发约 48%"是在网络盘上测的，不能读成"loom 自身丢账"——docs/03 已按此改写，两处数字分开标注。

**结论**：0.5.21 的 P0 与三条残留全部通过复测；第 1022 行那条坏行修不回历史，复验始终用干净 home。
### 8.88 0.5.22：空数组提示跟声明走 + `--params` 元素错带前缀（2026-12-14，Windows + VM）

**改动**：宿主 `emptyArrayMsg` 让"空数组"文案按该参数自己的 `minItems` 分岔（ADR-123）；
`sdk/types/bind.go` 元素级 5 处 message 加 `--params ` 前缀；`sdk/types/bind_test.go` 的
bad 用例循环新增 `HasPrefix(pe.Message, "--params ")` 断言；`internal/cli/cli_test.go`
新增 `TestEmptyArrayAdviceMatchesSchema`（`minItems≥1` 不许出现"写 []"，无 `minItems` 必须保留）。

**Windows 读数**（`%TEMP%\hC2`，`dist2\loom.exe` 0.5.22，`dist2\home\plugins`；`metrics.duration_ms`）：

| 用例 | 读数 |
|---|---|
| `--documents ''` | `BAD_ARGUMENT/2` **0ms**，「--documents: 不能为空，也不接受空数组（minItems 1）；至少给 1 个元素」，hint + `flags`16 + `instance_flags`7 + `given` |
| `--documents '   '` | 同上，0ms（两处触发点共用 `emptyArrayMsg`） |
| `--documents '[]'` | `BAD_ARGUMENT/2` **1ms**，「--documents 至少要 1 个元素（minItems 声明），收到 0 个」——**两条不再互相打脸**：`''` 不再劝人写 `[]` |
| `--pipeline ''` / `'   '` | `BAD_ARGUMENT/2` 0ms，「--pipeline: 数组元素不能为空；要表达空数组请显式写 []」，hint + `flags`12 + `instance_flags`5（`pipeline` 无 `minItems`，`[]` 确实合法，建议保留） |
| `--params '[{"a":1}]'` | `BAD_ARGUMENT/2`（插件侧，1.3s 墙钟）「--params 的 params[0] 是嵌套对象：只绑定标量…；二进制用 {"$b64":"<base64>"}；需要传文档字面量时，请自行序列化成字符串…」——前缀到位，**无 hint**（见下"缺口"） |
| 回归 | mongo/PG 截断 warning、`--filter ''` 同文案、`--pipeline '[]'` 全表、`minItems`/`required` 0ms 拒，均未回退 |

**VM 读数**（干净 home `/tmp/hC121`，linux `./loom` 0.5.22，`--plugin-dir /home/user/loom-vm-056/plugins`，真后端 mongo 27018 / PG 5433 在线）：

| 用例 | 读数 |
|---|---|
| `--documents ''` | `BAD_ARGUMENT/2` **0ms**，同一句「不能为空，也不接受空数组（minItems 1）」，hint + `flags`16 + `instance_flags`7 + `given` |
| `--documents '   '` | 同上 0ms |
| `--documents '[]'` | `BAD_ARGUMENT/2` 0ms，minItems 文案（`given` 为空，已知不对称） |
| `--pipeline ''` | `BAD_ARGUMENT/2` 0ms，「要表达空数组请显式写 []」，hint + `flags`12 + `instance_flags`5 |
| `--params '[{"a":1}]'`（活 sqlite） | `BAD_ARGUMENT/2` 插件侧 29ms，`--params 的 params[0] 是嵌套对象…`，**无 hint**（缺口见下） |
| `--params '{}'`（死 DSN `fdead`） | `BAD_ARGUMENT/2` 0ms，「--params 必须是 JSON 数组（插件声明 x-loom-json-top=array）…」，前缀 + hint + `given`（ADR-122 未回退） |
| 回归：`--filter ''` | 0ms，同一句「不能为空；无条件请显式写 {}」 |
| 回归：`--max-rows abc` | 0ms，pflag 原文 + hint + `flags`16 + `given`（`instance` 仍空，见 ADR-123 记录） |
| 回归：`--pipeline '[]'`（活 mongo） | `exit 0`，78ms，全表（未被宿主拦） |
| 回归：mongo 单/双文档写 | `exit 0`，128ms / 40ms |
| 回归：PG `--params '[7,8]'` / `'[7]'` | `BAD_ARGUMENT/2` `unused argument: 1` 92ms / `exit 0` 70ms（个数判定仍在插件侧，ADR-120 口径未变） |

**缺口（如实标注，不假称已修）**：
- 插件侧元素级错**仍无 hint / `expected`**——`types.PluginError` 没有 `Hint` 字段，加字段＝改
  传输契约；本轮只补 message 前缀，修法写在 message 里（ADR-123 否决方案一节）。
- `--documents '[]'` 的 minItems 文案不带 `expected.given`（handler 只回文案），与 `''` 那条
  的 `given` 不完全对称，属已知不对称，未改。
- 两条产品取舍**已决**（2026-12-15）：detail 200 字节（=66 汉字）截断单位、网络盘审计 30–45%
  采样是否加锁等待退避重试——**两条都维持现状**，裁定与退出条件见 §8.90。

### 8.89 0.5.22 复验：stdout 污染判定的时序漏判（ADR-124）+ 发版脚本盘符路径（2026-12-14，Windows + VM + CI 三平台）

**起点**：`main` 的 run `49290299663`（commit `95b6152`）在 macos-latest 的
`go test ./internal/cli` 里判红一次，`TestEchoChaos` 拿到的是**正常信封**
（`ok:true exit_code:0 duration_ms:42 result:map[message:echo: hello]`），而同一次
用例在 Linux/Windows 上稳定判红（`PLUGIN_CRASHED`）。同一 commit、同一条断言两种结论。

**根因（不是新 bug，是 ADR-071 被 ADR-085 悄悄撤销）**：ADR-071 的修复是「`Control.Quit`
之后、`mux.Close()` 之前等 `c.stdoutDone`（`io.Copy` 的 EOF）」——那套 `stdoutDone` 属于
**自研客户端**。ADR-085 换成官方 go-plugin 后，这段连同 `io.Copy` 一起删掉，`StdoutOK`
退化成「`Count()>0` 才等 80ms 静默」。而丢字节的场景恰好是 `Count()==0`：字节还在
**两段异步 `io.Copy`** 里（插件侧 `copyStream(mux流, os.Stdout管道)`、宿主侧
`copyStream(SyncStdout, mux流)`），一 `Kill` 就把 mux 关了、插件进程也退了，两段一起丢。

**处置（ADR-124，宿主）**：`runInvoke` 的顺序改成 `DrainStdout → Kill → StdoutOK`。
`DrainStdout` 有界：等第一字节 10ms → 出现字节后连续 2ms 无新字节即排空 → 上限 300ms。
代价是**每次成功调用多付一个 10ms 常量**（污染/错误路径不多付），实测读数见下。

**为什么不做「改测试/记缺口」**：I1 是硬不变量（信封纯净是 Agent-First 的前提）。
插件在请求末尾 `fmt.Println` 一行调试输出而被判成成功，等价于给 agent 一个**偶发说谎的契约**；
竞态不能靠「这次没中」结案。

**机器读数**

| 环境 | 用例 | 读数 |
|---|---|---|
| Windows 本机 | `TestEchoChaos -count=10` | 10/10 PASS，46.4s（≈4.6s/次，Windows 逐进程回收慢，已知） |
| Windows 本机 | 门禁等价跑（HEAD `4211c48`） | gofmt/vet（宿主+sdk+12 插件）/依赖方向/版本单一源/SDK 外部/examples/scaffold/release dryrun/sqlite 54 PASS/http 13 PASS 全过；被跟踪文件零改动 |
| Windows 本机 | `echo hello` ×10（信封 `metrics.duration_ms`） | 均值 **332.5ms**，min 268 / max 491（该机整体慢，固定 +10ms 落在噪声内） |
| 云主机 Linux | `ci-go-test.sh -race ./...` | 10 个 internal 包全 ok，无 DATA RACE |
| 云主机 Linux | `TestEchoChaos -count=30` | **30/30 PASS**，稳态 0.15–0.17s/次（首跑 5.42s 为编译预热） |
| 云主机 Linux | `echo hello` ×12 | 均值 **40.9ms**，min 39 / max 43（抖动 <5ms，排空窗口是常量） |
| 云主机 Linux | 真后端 e2e | PG 25/0/2 SKIP、MySQL 25/0/2 SKIP、Mongo 28/0/3 SKIP（首跑 22 条 FAIL 是我方 DSN 漏写库名，插件判错正确；补库名后全绿）、http 14/0/0、schema-cap 16/0/0（信封 1,045,432 B / 保留 161 表）、`acceptance-db.sh sqlite` 54/0/0 |
| 云主机 Linux | 干净 home `/tmp/acc-6f55a794` | `loom doctor` + `loom audit verify`：`valid:true`，12 次调用 48 条记录 balanced |
| CI run `49300642489`（commit `4211c48`） | **17/17 job** | 全 success；三平台 build/test job 的第 25 步 `stdout chaos stress (ADR-006 / ADR-124)`（`TestEchoChaos -count=10`）在 **ubuntu / macos / windows 各 10/10** |
| CI macos job 重跑 `151716299745` | 同一 job 第二次 | success（macOS 累计 10+10） |
| CI run `49315547023`（commit `e6360a9`，含脚本补丁） | **17/17 job** | 全 success；第 25 步 chaos stress 三平台各 success（macOS 累计 **30/30**）；`release dryrun (linux/windows)` 在改动脚本后仍 success（相对路径行为不变） |

**第三轮：同一条修复的对抗调度复验 + 跨插件信封纯净扫描（commit `e6360a9`）**

| 项 | 读法 | 读数 |
|---|---|---|
| 长跑 | 云主机 `TestEchoChaos -count=100` | **100/100**，稳态 0.150–0.190s/次 |
| 对抗调度 | `GOMAXPROCS=1` / `GOMAXPROCS=2` 各 `-count=30` | **30/30 · 30/30**，稳态 0.150–0.180s（单 P 上两段 `io.Copy` 更难抢时间片，仍无丢字节） |
| `-race` 交叉 | `go test -race ./internal/cli -run TestEchoChaos -count=5` | **5/5**，无 DATA RACE |
| 脚本补丁在 Linux 侧 | 相对 `dist3/rel` 与 POSIX 绝对 `/tmp/loomrel` 各打包 + smoke | 四次全 exit 0；宿主 15,618,210 B、12 插件、哈希逐字相符（两包 sha256 不同=二进制不可复现，非行为差） |
| 跨插件信封纯净（I1） | 云主机：12 插件 **42 个能力**各调一次 | **42/42 合规**：stdout 恰一行、合法 JSON、`exit_code`==进程码、`error.code` 在枚举内；无第二行 |
| 同上（Windows 本机） | 干净 home 装 12 插件（sdk 0.3.0 握手）；无参 `loom schema` 的 `result.services` = **25 个不同能力名**（同能力多插件按字典序取主来源、其余进 `plugins` 变体）；逐插件 `schema plugin <ref>` 与磁盘 manifest 对账 **42 = 42**；真实目标调用 10 次 + 无服务端插件的宿主侧拒绝 8 次 | **0 违规**：成功 7 / `SERVICE_NOT_AVAILABLE` 2（cache 演示驱动按设计）/ `UNKNOWN_INSTANCE` 8；stderr 全 0 字节；`schema` 单次 253–833ms、单行、exit 0 |
| 透传保真 | Windows：sqlite 写入 `你好🔥\` 后取回 | 逐字相等，反斜杠 1 个未丢失未翻倍，stdout 一行 |
| 未知命令/实例/能力 | Windows：`nosuchcmd` / `db qery` / `echo`（缺参）/ `db query --instance nope` | 单行信封；`BAD_ARGUMENT`×3 + `UNKNOWN_INSTANCE`×1，无新造类目；绑定前的 `instance` 为空串、未知实例带尝试名（与 docs/03 一致） |
| 审计链串行使用 | Windows 干净 home：20 次混合调用（13 成 / 7 败）后 `audit verify` | `valid:true`，records 72、配对 36/36、`balanced:true`、bad_line 0 |
| echo 耗时（第三轮） | 云主机 ×20 | 稳态 51–55ms（对第一轮 40.9ms 小幅上移，无数量级漂移；同机两轮之间波动，不归因排空） |

**同轮抓到的第二个真缺陷（工具链，非产品）**：`scripts/release-package.sh` 的 `OUT` 与
`scripts/release-smoke.sh` 的入参只认相对/POSIX 路径——Git-bash 下传 `D:\…` 时 `mkdir -p`
建出一个叫 `D:\…` 的字面目录，GNU tar 把 `D:` 读成**远程主机**（`Cannot connect to D:`）。两处
入口各加一层归一（`D:\x` → `/d/x`），**相对路径与 Git-bash 路径行为不变**（CI 走相对路径）。
本机实测：`release-package.sh … windows amd64 'D:\…\dist3\pkgtest'` → 产物 + sha256 正常；
`release-smoke.sh` 同一产物先用 `D:\…` 跑通（`release-smoke ok: … 插件 12 个`），再用相对
路径复跑一遍同样 ok。

**缺口（如实标注，不假称已修）**：
- 云主机无 sftp/sshd、无 redis-server、无 Kafka/MQTT、无 Oracle 镜像：`acceptance-file.sh`、
  `acceptance-db.sh redis`、mq、oracle 这几档**未在本轮本机验**（CI 侧由 `e2e sftp`、
  `e2e real brokers`、`e2e mq security`、`e2e oracle`、`e2e real backends` 覆盖且全绿）。
- 云主机缺「低权限/错口令第二账号」与 Mongo failpoint 管理账号：`AUTHORIZATION_FAILED(7)`、
  认证失败 `(5)`、`TIMEOUT(6)` 这三类格子在 VM 上无证据（CI 里由临时容器建账号后覆盖）。
- 本机未跑 `govulncheck` 与 fuzz smoke（CI 的 lint / fuzz-smoke job 覆盖且全绿）。
- 本机 `proxy.golang.org` 不可达（`goproxy.cn` 可达）：`check-sdk-external.sh local`、
  scaffold 的 `go mod tidy` 在默认代理下受阻，换镜像后全过；CI 不受影响。
- 本机 `C:\Program Files\Go` 是 1.26.4，低于 sdk 的 1.26.11，靠 toolchain 自动切换（需联网取
  `1.26.11/1.26.12`）；CI 按 `go.mod` 装工具链，不受影响。


### 8.90 三条口径取舍的裁定：维持现状（2026-12-15，无对外可见行为改变）

此前这几条以"待拍板/待裁定"记在 §8.88 尾部、`docs/02` 的 ADR-113 后果段与 CHANGELOG 0.5.22 段。
现在**全部裁定不改**：
没有任何对外可见行为改变，按 §8 变更治理**不需要 ADR**，本节即决策记录。三条的共同点——
都不是缺陷，而是**有界采样副本 / 声明行为 / 目标系统语义**；改动它们等于换一条规格，
不是修一个 bug。第三条（`db-mongo` DSN）是本轮复核插件时的顺手发现，一并在此定案。

**D1 审计 `detail` 上限维持 200 字节（单位就是字节，不分档）**

- **结论**：不改。200 **字节**上限不变，不换成 200 rune，也不做 ASCII/CJK 分档。
- **依据**：这条规则的唯一目的是给单条记录一个**尺寸**上界（审计文件增长、`audit verify` /
  `doctor` 的解析开销）——尺寸的天然单位就是字节，与"信息量对齐"无关；单位属规格，改它＝改规格
  （§2.3 规格先于实现）。0.5.21 已把它修到"合法 UTF-8 + 回退到 rune 边界"（ADR-121），
  **正确性问题（链自证损坏）已经消除**，剩下的是纯容量取舍。I4 的"原样保真"约束的是信封里
  给 agent 的 `error.message`（那里是全量原文）；审计 `detail` 是**有界采样副本**，两者不是同一
  对象（§6.1.1：一次能给 agent 多少属宿主契约，错误原文多长属目标系统）。
- **如实记的代价**：CJK 情形下 200 B ≈ 66 汉字，中文错误原文被切得比 ASCII 更狠。
- **退出条件**：当审计 `detail` 被当作取证主渠道、需要完整错误原文时，改为**分档**
  （ASCII 200 B、CJK 至少 300 B），**并同时**给审计记录加 `detail_truncated:true`，
  让截断可判而不是静默（截断可以存在，但必须可观测）。

**D2 网络盘上审计丢 30–45%：不加锁等待 / 不加退避重试**

- **结论**：不改。采样保持"尽力而为、且缺口可见"，不引入任何静默重试。
- **依据**：丢行是**文件系统属性**，不是宿主逻辑损耗（ADR-121 补充实测：同一 home、同一批调用，
  `/tmp` 的 overlay 上 200/200 记录、网络型挂载 177/200）。项目口径是"不静默重试、不静默降级、
  不替 agent 把失败改成看起来成功"（§2.1 六条与 I8 的 fail-closed 精神）。用退避重试去掩盖
  文件系统属性，等于把一条**已经声明**的采样行为伪装成"不丢"，比现状更难判断。而且这个丢是
  可观测的：`audit verify` 的 warnings、`doctor` 的 attempt/result 配对计数都能看出账不平。
- **退出条件**：若审计被要求作为**合规凭据、必须零丢失**，改为"写失败即失败"的**显式模式**
  （由配置开关选择，失败进信封），而不是默认偷偷重试。

**D3 `db-mongo` DSN 缺库名：不在 `config_schemas` 里标 required / 加 pattern**

- **结论**：不改。维持运行时 fail-closed（`BAD_ARGUMENT/2`）+ 驱动原文。
- **依据**：现状行为正确、agent 可判（I3 类别可判 + I4 原文保真）。要"提前在声明层拦住"，
  唯一实现手段是给自由文本 DSN 加 `required` 或正则 `pattern`——而 `mongodb://` 允许 SRV、
  多主机、query 参数、百分号编码等合法变体，自写正则表达"必须带库名"正是 **§1.1 第 3 条**
  明令禁止的自造分类器：拦不住有心人，却误伤合法 DSN。声明式边界（I10）表达的是**可达范围**
  （root / DSN），不是替目标系统重写它的连接串语法；缺什么参数由驱动判定（§6.1.1 三方库一层）。
- **退出条件**：只有在**驱动库本身提供 DSN 结构化解析器、能由它给出"缺库名"这一结构化判定**时，
  才允许把该判定前移到声明层（那属"读驱动的判定"，不是"自己写正则"）。

**D4 `db.query --max-bytes` 默认 0（不限）：维持 0，不设默认上限**

- **结论**：不改。默认仍是 `0` = 不限；传了就按 agent 给的字节数截断并给 `warnings`（ADR-116 的
  `TruncBytesWarning`），不传就全量。
- **依据**：**§1.1 零号原则「不制造能力天花板」**——给默认上限等于由 loom 替 agent 决定"一次
  能拿多少"，而真实约束在目标系统（数据库结果集大小、驱动的分页能力）。§6.1.1 的第三问同一侧：
  "这个上限来自目标系统允许什么"→ 归目标系统与驱动；"agent 一次能拿多少"应由 agent 显式提，
  不是我们猜一个数。现状已是 fail-closed 之外的正确形态：省略 = 全量、显式给数 = 按数截断且
  截断可观测（`truncated` 必伴随 `warnings`，ADR-116），没有静默截断。
- **退出条件**：当默认全量导致**可复现的宿主内存/信封体积事故**（例如超大结果集把宿主 OOM，
  或信封超出 agent 的读取上限）时，才考虑设默认值，且**必须同时**提供 `--max-bytes 0` 显式不限
  的逃生口，并按 §8 写一条 ADR——否则就是拿一个猜出来的数换成能力天花板。

**同时被这四条否掉的做法**：把"已知取舍"继续写成"待定"挂着。悬案会被下一轮当成新缺陷重开；
一旦裁定，就必须带**退出条件**落纸，否则下一个人只能凭直觉再拍一次。

### 8.91 0.5.24：一份 spec 长出一棵命令树（ADR-125，2026-12-17，云主机 + 真 HTTP 对端）

**验的是什么**：这条链路跨三层（spec 文本 → 插件生成的声明 → 宿主命令树 → 真实请求字节），
单测各自只能证一段，所以既有单测（22 条）也有端到端脚本（`scripts/acceptance-http-openapi.sh`，23 条断言，ADR-126 扩到 32 条，
已进 CI 的 `e2e-http-openapi` job）。

**夹具**：`plugins/http/testdata/petstore.yaml`（OpenAPI 3.0.3，刻意覆盖 `$ref` 参数、路径/查询/头/cookie
四种 `in`、双 content-type 的 requestBody、无 `operationId` 的 operation），
对端是脚本内起的 python 回显服务端——它把收到的 `method/path/headers/body` 原样回写，
断言据此核对"发出去的到底是什么"，而不是只看 200。

| 用例 | 读数 |
|---|---|
| `spec --file petstore.yaml` | 4 个能力：`http.list_pets`(读)、`http.create_pet`(写)、`http.get_pets_by_pet_id`(读, required=`pet_id`)、`http.delete_pet`(写, required=`pet_id`)；两次输出**逐字节相同** |
| 声明形状 | `required` 恒为数组（空也是 `[]`）；`GET` 无 `body`/`content_type`；出参与 `http.get` 的 `httpOutputSchema` **逐字节一致** |
| `loom http list-pets --help` | `--limit` / `--x-trace` 由 spec 派生（宿主零改动） |
| `loom schema http.list_pets` | `instances: [{id: pets, plugin: http:raw}]`——自省与命令树同源 |
| `list-pets --limit 3` | 服务端收到 `path=/pets?limit=3` |
| `list-pets --x-trace T1` | 服务端收到 `X-Trace: T1` |
| `get-pets-by-pet-id --pet-id 7` | `path=/pets/7`（占位符被替换，不是字面量 `{petId}`） |
| `delete-pet --pet-id 7 --session S1` | `method=DELETE`、`Cookie: session=S1` |
| `create-pet --body '{"name":"milo"}'` | `payload` 逐字一致（未重新编码）、`Content-Type: application/json`（缺省按 spec） |
| 缺 `--pet-id` | `BAD_ARGUMENT/2` 0ms，`--pet-id 必须提供`（宿主在起插件之前判） |
| `--limit 1 --query '{"limit":2}'` | `BAD_ARGUMENT/2`「查询参数 limit 同时出现在具名参数与 --query 里（请只写一处）」 |
| `list-pets --body x` | `BAD_ARGUMENT/2` `unknown flag: --body`（读 operation 的入参声明里没有 body，宿主连 flag 都不生成） |
| `loom http nope` | `BAD_ARGUMENT/2` `unknown command "nope"`（未声明的能力不虚增命令） |
| spec 追加一行后重跑 | `CONNECT_FAILED/5`「spec 与能力声明不是同一份…」，message 给出重新生成的命令 |

**配置面反例（`internal/config` 8 条）**：`capabilities` 与 `capabilities_file` 同时给 → 解析期
「二选一」；声明文件缺失 → 点名 `capabilities_file`；能力名前缀与实例 kind 不一致 → 报错；
`http.ListPets` / `http.list pets` / `http.` → 字符集拒绝；`input.type: string` → 报错（入参必须是 object）；
声明了未实现的能力 → **不**报错（I6：声明 vs 实现由调用结果说话）。

**已知缺口（如实标注，不假称已修）**：

- **宿主侧 stderr 偶发一行 yamux 噪音**：go-plugin 用 `yamux.Client(conn, nil)`，配置为 nil 时 yamux
  自己 `log.New(os.Stderr, …)`，于是收尾期的 `Failed to write header` 直接打到**宿主** stderr。
  实测 **60 次调用中 1 次**（约 1.7%），不影响 stdout 信封、不影响退出码。要修必须在宿主进程里换掉
  `os.Stderr`（会连带吞掉别的真实 stderr），代价大于收益，故记录不改（ADR-125 被否决方案末条）。
- **出参 schema 不按 spec 的 `responses` 收窄**：这是设计（ADR-088 原文透传），不是缺口，列在这里是
  为了区分"没做"与"故意不做"。
- ~~**gRPC 派生的能力面未做**~~：0.6.0 已兑现（ADR-128、§8.93）——事实源取反射/`FileDescriptorSet`，
  形状与 http 插件逐字相同，宿主零改动。
- **`--yaml` 的落盘文件名由用户决定**：脚本建议 `<spec 同名>.capabilities.yaml` 但只写 stderr，
  不自作主张写文件（生成物落在哪属于用户的地盘）。

### 8.92 0.5.25：声明面的五处边界（ADR-126，2026-12-18，云主机 + 真 HTTP 对端）

**验的是什么**：ADR-125 的能力面在"敌对 spec"下是否仍然只表达事实。五处边界都不是解析失败，
而是解析成功但结果与调用方想的不一样——命令能跑、响应 200，唯独打到了另一个资源、或少了一个参数。
这类缺陷靠"能跑通"的验收永远抓不到，必须按"我发出去的到底是什么"来断言。

| # | 边界 | 修前实测 | 修后 | 断言 |
|---|---|---|---|---|
| 1 | 路径参数 `a b` | request-target `/labels/a%2520b`（双重编码，服务端解码得 `a%20b`） | `/labels/a%20b` | 4.8 |
| 2 | 路径参数 `100%` | `/labels/100%2525` | `/labels/100%25` | 4.9 |
| 3 | 路径参数 `a/b`、`x?y=1` | 分别发成 `%2F` 与 `%3F`（指向别的资源/退化成查询串） | `BAD_ARGUMENT` 点名字符 | 5.5 / 5.6 |
| 4 | `operationId: get` | 宿主当成 `http.get` 的变体，`loom http get --path` 失效并报"属于兄弟插件" | 生成期即拒（`spec` exit 2） | 5b.1 |
| 5 | query `id` + header `id` | 后者静默覆盖前者，命令面少一个 flag | 生成期即拒 | 5b.2 |
| 6 | Swagger 2.0 `basePath: /api/v1` | 请求少一层前缀（404 是数据，看起来"正常空响应"） | `/api/v1/things/7` | 5b.3 |
| 7 | cookie 值含 `;` | 会切开另一条 cookie | `BAD_ARGUMENT` | 5.7 |

**读数（云主机，`STRICT=1 bash scripts/acceptance-http-openapi.sh`）**：**PASS 32 / FAIL 0 / SKIP 0 / N/A 0**，
末行"验收通过：一份 spec → 命令树 → 真实请求闭环"。对端回显的是**原始 request-target**
（`self.path` 不解码），所以 4.8/4.9 断的是线上形态：只编码一次时是 `%20`/`%25`，双重编码才会出现
`%2520`/`%2525`——这条断言是本次回归的直接探针。

**单测增量**：`plugins/http` +8（不双重编码、结构字符拒绝、顶替内建名、同名参数、通用修饰名、
basePath、path item `$ref`、spec 绝对路径），`internal/cli` +2（声明与 manifest 撞名 →
`CONFIG_INVALID`、`list_pets` 与 `list-pets` 归一撞车）。宿主"配置与声明面冲突"的失败形态另有一条
行为约定：命令树照建（元命令仍可用），**能力命令一律不执行**——实测 `loom version` 正常、
`loom http get` 报 `CONFIG_INVALID` 并给出"改名或删掉这条声明"。

**已知缺口（不假称已修）**：

- 宿主侧 `PreRun` 守卫只作用于带 `loom.kind` annotation 的能力子树；若将来有第三方在根上注册
  自己的 kind 子树而没带这个 annotation，冲突对它无效——目前只有 `dynamicKindCmds` 造 kind 子树，
  这一条由代码结构而不是测试保证。
- OAS3 的 `servers` 仍然完全忽略（`base_url` 归实例配置，ADR-125 已定），所以"spec 自带的 host"
  与实例配置不一致时，只有摘要一致、host 不一致这类组合不会被发现。
- `--body ""`（显式空 body）与"没给 body"在 flag 层不可区分，仍按"不发 body"处理。

### 8.93 0.6.0：gRPC 反射长出同一套命令面（ADR-128，2026-12-18，云主机 + 仓库内 testserver）

**验的是什么**：ADR-128 声称"同一套声明面能撑起第二个协议、宿主零改动"。这不能只靠"命令能跑"来证，
因为失败形态是**发出去的是另一种消息**（字段没填、嵌套丢了、metadata 没到、状态码被当成错误），
对端仍可能回 200。所以断言全部落在对端回显的**消息内容**与信封字段上。

**验证面**：仓库内 `plugins/grpc/testserver`（手搓 `FileDescriptorProto`：`echo.v1.Echo` 的一元
`Say`/`Fail` 与 server-streaming `Watch`，`reflection.Register`，随机端口，不依赖 docker 与外网）。

| # | 断言 | 读数 |
|---|---|---|
| 1 | 反射 → 描述符集，`spec_file` 绝对路径、摘要 64 位 | `1c08d046224b…` |
| 2 | 反射与 `--file` 生成的声明**逐字相同** | 一致（摘要即幂等判据） |
| 3 | 能力面 = 两个一元方法；`Watch` 进 `skipped` | `say`/`fail` + `skipped:[Watch]` |
| 4 | 标量展开成 flag，repeated/嵌套只走 `--request` | `--name/--count/--ratio/--debug` |
| 5 | `--yaml` 出可直接落盘的 `capabilities:` 段 | 9 行 |
| 6 | 声明进命令树 + `schema` 自省同源 | `echo-v1-echo-say` / `grpc.echo_v1_echo_say` |
| 7 | 标量 flag 真发：`hi 王怡彤\|\|\|0.5\|true` | 中文、浮点、bool 逐项对 |
| 8 | `--request` 还原 repeated 与嵌套：`hi n\|a,b\|t\|0\|false` | 逐项对 |
| 9 | `--metadata` 真的到了线上（服务端读 incoming md 回显） | `…\|cli-1` |
| 10 | `NOT_FOUND` 走 `result`（`ok=true`/exit 0），`status_message` 原文 | `status_code=5` / `no such echo: x` |
| 11 | `--request` 与字段 flag 互斥 / 坏 JSON / 未知方法 / 未声明命令 | 2 / 2 / 4 / 2 |
| 12 | 描述符集换了、声明没换 → 连接期 fail-closed | `CONNECT_FAILED` + "不是同一份" |
| 13 | 服务停掉 → `CONNECT_FAILED`（不是空 result） | exit 5 |
| 14 | 服务端不回应（`Slow` 睡 5 s）+ `--timeout 1s` → `TIMEOUT`(6)，不重试 | exit 6 |
| 15 | 反射连不上时 message 同时带 v1 与 v1alpha 两条错误（不误报"只支持老协议"） | 2.8 |

**读数（云主机，`STRICT=1 bash scripts/acceptance-grpc-declarative.sh`）**：**PASS 26 / FAIL 0 / SKIP 0 / N/A 0**（ADR-129 复核后再加 6 条类型边界断言与 1 条超时归因，现为 **33 条**，见 §8.95）。

**本轮的实测缺陷（已修，留档）**：`--request` 单独使用时被误报"与字段 flag（`--debug`）不能同时给"。
根因不在冲突判定，而在**参数保真**：宿主对 bool flag 不判 `Changed`、总是下发（这不是 bug——"没写
`--x`"与"`--x=false`"在语义上就是同一件事），于是插件把默认 `false` 读成了"给过"。修法取在插件侧
（`false` 按"没给"处理），并写进 ADR-128 的边界段与单测；宿主侧口径不动，因为改它会波及所有依赖
"bool 总下发"的既有插件（`--insecure` 一类）。

**已知缺口（不假称已修）**：

- 流式方法（unary 之外）**不提供**能力，只进 `skipped`；要调流式只能等 ADR-128 的退出条件被触发
  （有人真的需要一边推一边读）。
- 显式 `--debug=false` 与"没给 `--debug`"在 flag 层不可区分（同上，proto 默认值恰好也是 false），
  `--request` 里写 `"debug": false` 才是唯一精确表达。
- `Any` / 扩展字段 / proto2 group 未做专门投影（按 protojson 原样走，不做解码）；`--file` 只认
  `FileDescriptorSet`，不认单个 `FileDescriptorProto`。
- 审计分类对 gRPC 保守取 `write`：gRPC 没有读写动词，按方法名猜是"自造分类器"（§1.1 第 3 条），
  要精确分类得在实例声明里覆盖。
- 反射降级路径（v1 不可用 → v1alpha）只有单测覆盖：仓库内 testserver 用的是 v1，真实老服务端
  （只讲 v1alpha）没有稳定外部对端可长期依赖。

### 8.94 0.6.0：宿主 stderr 噪音过滤（ADR-127，2026-12-18，云主机）

**验的是什么**：ADR-125 记下的"yamux 日志漏到宿主 stderr"是否真的消掉了，且**没有顺带吞掉真诊断**。
这两个方向必须同时断言，否则"过滤"很容易退化成"关掉 stderr"。

**读数**：`go test ./internal/runtime -race` 绿（5 条：噪音丢弃、跨块切分、部分行 flush、超大无换行、
行内标记）；真实 CLI 80 次 `loop echo ping` 抓 stderr，`yamux:` 行数 **0**；同一 stderr 里手写的
`B: keep me` / `C: 末行中文摘要` 原样到达（末行不失，说明 Flush 握手有效，实测 235 µs）；
`loom --help` 仍经 stderr 正常输出（帮助是人读的旁白，本来就走 stderr）。

**已知缺口**：直接 `write(2)` 的裸写者与 SIGKILL 无法拦截（管道里未读字节会随进程消失）；
过滤只作用于宿主进程，插件子进程的 stderr 不受影响。

### 8.95 0.6.0：gRPC 类型边界的保真（ADR-129，2026-12-18，云主机 + 仓库内 testserver）

**验的是什么**：`grpc:raw` 的具名 flag 在"值超出字段类型范围"时会不会**静默改值**。四处反例
（int32 环绕、uint64 变负数、float32 变 `+Inf`、JSON 大整数经 float64 进位）的共同特征是：
命令成功、对端回话正常，只有发出去的那个数不是调用方写的那个。所以断言必须落在**对端回显的数字**上。

| # | 输入 | 修前（实测） | 修后 | 断言 |
|---|---|---|---|---|
| 1 | `--small 5000000000` | 发成 `705032704` | `BAD_ARGUMENT`：超出 int32 范围 | 5.5 |
| 2 | `--big -1` | 发成 `18446744073709551615` | `BAD_ARGUMENT`：不能为负 | 5.6 |
| 3 | `--small-ratio 1e300` | 发成 `+Inf` | `BAD_ARGUMENT`：超出 float32 范围 | 5.7 |
| 4 | `--state NOPE` | 报错（本来就有） | 同 | 5.8 |
| 5 | `--blob '!!'` | 报错（本来就有） | 同 | 5.9 |
| 6 | `--state PAUSED --blob AAEC --small 2147483647 --big 9223372036854775807` | — | 回显 `2147483647\|9223372036854775807\|2\|000102\|` | 4.6 |

**读数（云主机，`STRICT=1 bash scripts/acceptance-grpc-declarative.sh`）**：**PASS 33 / FAIL 0 / SKIP 0 / N/A 0**
（原 26 条 + 6 条类型边界 + 1 条超时归因）。testserver 的描述符同时扩了 `int32 small` / `uint64 big` / `enum State` /
`bytes blob` / `float small_ratio` 五个字段——它们只为"类型边界"存在，回显里能看到每一位。

**单测增量**：`TestScalarRangeFailClosed`（4 个越界用例，逐个断言错误码与 message 片段，
不只看"有没有报错"）、`TestEnumAndBytesFlags`（枚举名 → 数字 2、base64 → `0x000102`、两个边界值真发，
外加非法枚举名/非法 base64 各一条）。

**已知缺口**：`uint64` 字段超过 `2^63-1` 的值仍只能走 `--request`（宿主 flag 是 int64，
这一点是宿主参数模型的性质，不是本插件的选择）；`bytes` 的 base64 只接受标准字母表（URL-safe 拒绝）。

### 8.96 0.6.0：声明面只有一份（ADR-130，2026-12-18，云主机）

**验的是什么**：`http:raw` 与 `grpc:raw` 的 `spec --yaml` 产物是否**已经是同一种字节形态**。
此前一个走 `yaml.v3` 编块状、一个手写内联 JSON：两份文件都合法、都能被宿主读进去，但 diff 起来
全不一样——"两个协议共用一套声明面"这句话当时只能靠读代码相信。

**读数**：

| 断言 | 结果 |
|---|---|
| `sdk/declare` 单测 5 组（含 `TestYAMLDeterministic`、`SHA256File` 已知值、`Abs` 三态、`Name`/`Kebab`） | 全绿 |
| http `spec --yaml` | `capabilities:` → `  <name>:` → `    input: {…}` / `    output: {…}` / `    write: <bool>` |
| grpc `spec --yaml` | 同上逐字同形（同一份 `Declaration.YAML()`） |
| http 端到端 `STRICT=1 bash scripts/acceptance-http-openapi.sh` | **PASS 32 / FAIL 0 / SKIP 0 / N/A 0** |
| grpc 端到端 `STRICT=1 bash scripts/acceptance-grpc-declarative.sh` | **PASS 33 / FAIL 0 / SKIP 0 / N/A 0** |
| 两个插件的单测 | 全绿，断言未改（形状未变，只有产物的字节形态统一） |

**已知缺口**：`sdk/declare` 要等下一次 `sdk/vX.Y.Z` tag 才对**外部**插件作者可用（本仓库靠
`replace ../sdk` 立即生效）；本条没有为"第三个协议"做任何预留——真到那时只需实现投影，形状与字节
已经是共享的。

### 8.97 0.6.0：实例配置拼写错误 fail-closed（ADR-131，2026-12-18，云主机）

**验的是什么**：`config:` 下面拼错的键会不会被静默忽略。最要命的一格是 `spec_sha_256`：拼错即
"漂移检测没开"，而用户以为自己开着——这正是 ADR-126/128 花力气做的 fail-closed 被一行拼写关掉。

| # | 场景 | 读数 |
|---|---|---|
| 1 | `plugins/grpc` 单测 `TestInstanceConfigTypoFailClosed` | `max_recv_byte` → `BAD_ARGUMENT`，message 同时含拼错键与 `max_recv_bytes`；正确拼写通过 |
| 2 | `plugins/http` 单测 `TestInstanceConfigTypoFailClosed` | `spec_sha_256` → `BAD_ARGUMENT`，message 同时含 `spec_sha_256` 与 `spec_sha256`；正确拼写通过 |
| 3 | 三份端到端脚本（http 14 / http-openapi 32 / grpc 33） | 全绿，示例配置未使用表外键 |

**已知缺口**：键表手工枚举，新增配置项需同时改 `instanceKeys` 与 `docs/12` 示例——没有自动对账
（"读到的键"无法在 Go 里反射出来）。

### 8.98 0.6.0：服务端流能力化（有界采集，ADR-132，2026-12-18，云主机）

**验的是什么**：服务端流能不能在"一次调用一个进程"里给出**确定的**结果——既不挂死，也不丢已经到过的数据。

| # | 场景 | 读数 |
|---|---|---|
| 1 | `echo-v1-echo-watch --count 3`（服务端发 3 条后 EOF） | `count:3`、`complete:true`、`truncated:false`，`messages` 原文 `tick 1/3 w` |
| 2 | `--count 10 --max-messages 2` | `count:2`、`truncated:true`、`complete:false`（收满即关流，进程退出） |
| 3 | `--max-messages 0` | `BAD_ARGUMENT` exit 2（"必须 >= 1"），碰网络之前就拒 |
| 4 | 声明面 | `grpc.echo_v1_echo_watch` 进 capabilities 且入参含 `max_messages`（默认 100）；一元方法**没有**该旋钮 |
| 5 | `skipped` | 本 testserver 无客户端流 → 空（有则必须出现在这里，不静默消失） |

**口径**（写进 ADR-132）：客户端流/双向流**不给能力**（"一次调用一个进程"没有"分多次发"的位置，进 `skipped`
并写明理由）；服务端流的"半途断"按数据优先处理——已收到的 `messages` 照返、`complete:false`、
错误码进 `result.error_status_code`/`error_message`，只有**一条都没收到**时才按传输层错误升级成 `error`。

**已知缺口**：`max_messages` 之外的背压没有（收满就 `CloseSend`+`Conn` 复用，靠 gRPC 自身流控）；
客户端流式在 CLI 形态下无解，维持 `skipped`。

### 8.99 v0.6.0 发布：第二个协议 + 服务端流（2026-12-18，云主机）

| 项 | 读数 |
|---|---|
| tag | `v0.6.0`（annotated → commit `81df8ec`） |
| CI（tag 前） | run `50204949816`，**19/19 job success** |
| release | run `50206347433` success，5 档产物 + `SHA256SUMS.txt` 全 `uploaded`，非 draft 非 prerelease |
| 完整性 | 下载 `loom-0.6.0-linux-amd64.tar.gz` 实测 SHA-256 = `2438ec2c0f0e…0139e1`，与 `SHA256SUMS.txt` 逐字一致 |
| 版本口径 | 解包后 `loom version` → `{"version":"0.6.0"}`，exit 0；包内 `plugins/` 与 `INSTALL.txt` 齐 |
| 插件版本 | `http:raw` 0.5.0 / `grpc:raw` 0.2.0（`check-plugin-versions.sh`：13 个模块一致） |
| 验收读数 | http 14 PASS / 1 N-A、http-openapi 32 PASS、grpc **37 PASS**（`STRICT=1`，零 SKIP） |
| 本版 ADR | 127（宿主 stderr 过滤）· 128（gRPC 声明式接入）· 129（类型边界）· 130（sdk/declare）· 131（config 拼写 fail-closed）· 132（服务端流有界采集） |

### 8.100 0.6.0：真实厂商官方 spec 直接生成命令树（ADR-133，2026-12-18，云主机）

**验的是什么**：`spec --file` 面对**厂商官方文档**（而不是自己写的玩具 spec）能不能真的长出命令树，
以及撞名后还能不能跑通。这一节是"一份 spec 接入业务系统"这个说法的取证。

| # | 输入（官方文档） | 读数 |
|---|---|---|
| 1 | Jira Cloud 官方 OpenAPI `swagger-v3.v3.json`（2,543,291 B，HTTP 200） | 生成 **631** 个能力，exit 0；`http --help` 653 行命令树 |
| 2 | 同上一份在修复前的表现 | `BAD_ARGUMENT: 参数名 "query" 与通用请求修饰 --query 冲突`，**整份文档 0 个命令**（ADR-133 的起因） |
| 3 | 修复后 `p_query` | 声明里 `p_query` 存在、`Wire` 仍是 `query`、description 含"原参数名 query"；通用 `--query` 未被顶掉 |
| 4 | 真调 Apache Jira（`issues.apache.org/jira`，匿名） | `http search-for-issues-using-jql --jql "project=INFRA"` → `ok:true`、`status=302`、`location` 指向 `login.jsp?permissionViolation=…`（**302 是数据不是异常**），jql/maxResults 在 location 里正确编码 |
| 5 | Confluence Cloud 官方 OpenAPI `swagger.v3.json`（423,648 B） | 生成 **130** 个能力，exit 0 |
| 6 | 回归 | `acceptance-http-openapi.sh` 32 PASS、`acceptance-http.sh` 14 PASS/1 N-A、`go test ./plugins/http` 全绿 |

**Jenkins / Nexus 为什么不在上表**：两者**都没有官方 OpenAPI**（Jenkins 只有 `/api/json` 自描述 +
社区维护的 spec；Nexus 是 Sonatype 手写 REST 文档 + 社区 spec），所以它们走的是
`http.get` / `http.send` 的通用能力面——已在真产品上验过：自建 Jenkins 2.580.3 全链（§「真实 Jenkins 闭环」，
含 `preflight: jenkins-crumb` 与会话绑定、403 走 meta refresh、404 原文 85 KB）与 Nexus（EULA 前置）。

**已知缺口**：三份官方文档的**写操作**没有凭据可打（Jira/Confluence 需 Cloud 站点 + API token，
本机没有），因此第 1/5 行只证"生成与挂载"，真实读写闭环仍是 §「HTTP 真实系统验证」里
Apache 公共实例 + 自建 Jenkins/Nexus 的路径；另外大文档（631 能力）的命令树在 `--help` 上
已有 653 行，agent 逐条读的成本偏高——分页/筛选 help 仍是未做项。

### 8.101 0.6.0：公开 spec 语料压测（7 份厂商文档，ADR-134，2026-12-18，云主机）

**验的是什么**："一份 spec 长出命令树"这条主路在**别人的文档**上是否稳定：能不能生成、生成的声明是否幂等、
宿主是否真按它长命令、以及撞名后的命令面是否还能读。

| # | spec（官方来源） | 规范 | 大小 | 能力数 | 生成耗时 | 挂载耗时 |
|---|---|---|---|---|---|---|
| 1 | GitHub REST `api.github.com.json` | OAS 3.0 | 14.7 MB | **1307** | 653 ms | 290 ms |
| 2 | Kubernetes `swagger.json` | Swagger 2.0 | 4.4 MB | **1175** | 302 ms | 455 ms |
| 3 | DigitalOcean `DigitalOcean-public.v2.yaml` | Swagger 2.0 | 161 KB | **1011** | 199 ms | 164 ms |
| 4 | Stripe `spec3.json` | OAS 3.0 | 8.3 MB | **612** | 368 ms | 167 ms |
| 5 | Slack `slack_web_openapi_v2.json` | Swagger 2.0 | 1.2 MB | **174** | 61 ms | 58 ms |
| 6 | Swagger Petstore v2 `swagger.json` | Swagger 2.0 | 13.8 KB | **20** | 9 ms | 19 ms |
| 7 | Swagger Petstore v3 `openapi.json` | OAS 3.0 | 17.1 KB | **19** | 8 ms | 18 ms |

每份都核四件事，**28/28 断言全绿**（`STRICT=1 bash scripts/acceptance-http-spec-corpus.sh /tmp/sp/corpus`）：
生成 exit 0 且能力数 >0、两次生成的声明**逐字节相同**、挂载后子命令数 == 能力数 + 4（框架命令）、
入参名无残留 `{占位符}`。

**真调（线上，匿名）**：

| 场景 | 读数 |
|---|---|
| GitHub `/repos/waylondev/loom`（生成命令 `repos-get`） | `ok:true`，对端回 403 + `API rate limit exceeded…` 原文（**状态码是数据**；共享出口 IP 被限流，不是请求发错） |
| Petstore3 `find-pets-by-status --status available` | `ok:true`，真数组 `[{"id":4,"category":…,"status":"available"}]` |
| Petstore3 `get-inventory` | `ok:true`，对端 500 的 JSON 原文照返（不包装成异常） |
| httpbin `get-get --query '{"foo":"bar","n":3}' --headers '{"X-Probe":"loom"}'`（Swagger 2.0 spec 生成，回显型对端） | 对端把收到的原样吐回：`args={"foo":"bar","n":3}`、`headers["X-Probe"]="loom"`、`url=…/get?foo=bar&n=3`——**query 与 header 真的到了线上**，不是只写进本地结构体 |
| httpbin `get-uuid` | `ok:true`，`{"uuid":"46dc5dd6-…"}` |
| Petstore3 `get-pet-by-id --pet-id 4`（路径参数） | `ok:true`，`{"id":4,…,"status":"available"}`——`/pet/{petId}` 的占位符被正确替换 |
| k8s `connect-core-v1get-namespaced-pod-proxy-with-path --help` | `--path`（URL 段）+ `--query-path`（query 参数，说明里写明"线上名仍是 path"）——ADR-134 的消歧在真文档上可读 |

**这一轮被真实文档逼出来的两个修复**：ADR-133（Jira 的 `query` 参数撞通用修饰 → 631 个能力全废）、
ADR-134（k8s 的 `path` 在 query 与 path 两处同名 → 588 条 path 全废）。两次都是"单测全绿、
真文档全废"的形状——与 §8.94 同一条教训。

**已知缺口**：

- 七份里的**写操作**都没打（Stripe/Slack/K8s/GitHub 写操作需要各自凭据），所以"真写"
  仍靠 §「HTTP 真实系统验证」里的自建 Jenkins/Nexus；
- `--help` 在 1300 个能力时是 1311 行，agent 逐条读的成本偏高——help 分页/按 tag 过滤未做；
- DigitalOcean 的 `digitaloceanspaces.com` 直链在本机多次截断（3 MB 处 EOF），改用
  `github.com/digitalocean/openapi` 的镜像才拿到完整文件；这属于分发侧问题，不是解析器问题，
  但"下载完整性"值得以后在脚本里显式核（当前只报 yaml EOF）。

### 8.102 0.7.0：请求预演与管道请求体（ADR-135，2026-12-30，云主机 + 真对端）

**要证的事**：`--dry-run` 真的不发网络、也不回显凭据；`--body -` 真的把 stdin 原样当请求体。

| # | 场景 | 读数 |
|---|---|---|
| 1 | `http get --path /ok --dry-run`（本地 + 真对端） | `ok:true`，`result.dry_run=true`、`sent=false`、`request.url=http://127.0.0.1:PORT/ok`、`body_bytes=0`；**响应体一个字节都没有**（对端内容没被拿回来） |
| 2 | 同上带 `--headers '{"Authorization":"Bearer SECRET-XYZ"}'` | `result.headers={"Authorization":"***"}`，输出里搜不到 `SECRET-XYZ` |
| 3 | `printf '{"from":"stdin","n":7}' \| http send --method POST --path /echo --body -` | `ok:true`，对端 echo 回 `{"marker":"loom-http-echo",…,"json":{"from":"stdin","n":7}}`；`Content-Type: application/json` 仍按缺省补上 |
| 4 | petstore3 `get-pet-by-id --pet-id 4 --dry-run`（spec 派生，通用修饰 + 具名参数） | `ok:true`，`request.url=https://petstore3.swagger.io/api/v3/pet/4`、`sent=false`、**warnings 为空**（出参两态化后不再报"缺少 required 键"） |
| 5 | 同上不带 `--dry-run` | `status=404`、`body=Pet not found` 原文——dry-run 那次确实没打对端（否则这里会看到缓存或第二个请求痕迹） |
| 6 | oauth2 实例（`token_url` 指向计数服务端）跑 `--dry-run` | `ok:true`、对端计数 **0**（令牌没取）、`result.credentials_skipped` 写明跳过了 oauth2 令牌；不带 `--dry-run` 时才取令牌 |
| 7 | `go test ./plugins/http` | 4 条新断言全绿：对端计数为 0、凭据 `***`、stdin 逐字节一致（4125 B）、超 `stdinBodyLimit` 时 `BAD_ARGUMENT` 且请求未发出 |

**门禁**：`STRICT=1 bash scripts/acceptance-http.sh` → **18 PASS / 1 N/A**（原 14 条 + 5A.1–5A.4）。

**这一轮抓到的真缺陷**：`--dry-run` 第一版对 spec 派生能力**不生效**——`buildSpecRequest` 重新构造
params map 时漏了 `dry_run`，flag 被静默吞掉，实测 petstore3 那次照样打了对端（`duration_ms=1454`、
`status=404`）。它逃过了"结果里有 `dry_run:true`"式的断言，只被"对端有没有被打到"抓住。教训已写进
ADR-135：**不该发生的事，断言要落在观察点上**。

**如实记录的边界**：`--dry-run` 只回答"将要发什么"，不校验对端是否接受（不做本地 schema 二次校验）；
`--body -` 上限 16 MiB 是拍死值，没有 `--max-body` 之类的配套旋钮（真要大文件，那不是 CLI 的活）；
`deprecated` 标注仍缺（`sdk/declare.Capability` 没有该字段，改动面在 SDK 而非 http 插件，留待需要时做）。

### 8.103 0.7.0：声明带上人话与废弃标记（ADR-136，2026-12-30，云主机 + 真实 spec）

| # | 场景 | 读数 |
|---|---|---|
| 1 | petstore3（19 命令）`loom http --help` | 首列不再全是能力名：`add-pet  Add a new pet to the store.`、`get-pet-by-id  Find pet by ID.` |
| 2 | `loom schema http.get_pet_by_id` | 结果里多 `"description":"Find pet by ID."`（自省与 help 同源，不出现"一边有一边没有"） |
| 3 | 只有 `description`、没有 `summary` 的 operation | 标题取首行，第二行不进标题（`opTitle`） |
| 4 | `deprecated: true` 的 operation | 声明 `deprecated: true`，help 里 `【已废弃】…`，**仍可调用**（不隐藏） |
| 5 | 参数级 `deprecated` | 该 flag 的说明以 `【已废弃】` 开头，同能力其它 flag 不受影响 |
| 6 | 无 summary 的 spec | 生成的 YAML 与 0.7.0 之前逐字相同（没有 `description:` / `deprecated:` 行） |
| 7 | 门禁 | `acceptance-http-openapi.sh` 3.0a/3.0b 新增（32 → **34 PASS**）；`go test ./...`（宿主 10 包 + 13 插件模块）、`./sdk/declare` 全绿 |

**能力级键的 fail-closed（实测）**：`capabilities: {http.list_pets: {input: …, deprected: true}}` →
exit 2、`CONFIG_INVALID`，message 写明「能力 "http.list_pets" 有未知键 "deprected"（只认 input / output /
write / description / deprecated）」；同一份规则在 `capabilities_file` 路径上生效（`descrption` 同样被拒）；
正确拼写的 `description/deprecated/write` 通过。单测 `TestCapabilityDeclUnknownKeyRejected` 三条断言。

**边界（审计口径）**：`--dry-run` 不改变写审计分类——一个声明为写的能力即使 dry-run，
审计流水里仍会有一条"写意图 + 结果"记录，**但结果里的 `sent:false` 与 `dry_run:true` 说明它没发出去**。
宿主不按 flag 名做特判（那等于让宿主认识一个 HTTP 旋钮），这条边界因此必须写在文档里而不是靠代码兜。

**边界**：`description` 来自 spec 原文，不做翻译、不重写（翻译属于呈现层）；截断到 120 字符时
明确以 `…` 收尾；gRPC 反射通常拿不到注释，所以 `grpc:raw` 这段留空——**不编说明**。

### 8.104 0.7.0：候选清单截断且自述（ADR-137，2026-12-30，云主机 + 1307 能力实例）

| # | 场景 | 读数 |
|---|---|---|
| 1 | GitHub spec（1307 能力）实例上 `loom http qery` | 信封 **48 KB → 3.7 KB**；`message` 只列前 40 个 + `共 1309 个，完整清单见 loom http --help`；`expected.commands_total=1309`、`commands_truncated=true` |
| 2 | 同实例 `loom schema http`（未知能力名） | **56 KB → 2.1 KB**；hint 指路 `--help`，`commands` 40 条 + `commands_total=1317` |
| 3 | 小实例（petstore 19 能力）`loom http qery` | 不标截断：`commands` 全量 19 条、无 `commands_total`/`commands_truncated`（"没截断"不该多出两个字段） |
| 4 | 最近匹配 | `qery` 仍指到最接近的名字（推断跑在全量名单上，截断只影响展示） |

### 8.105 0.7.0：请求体三种形态（ADR-138，2026-12-30，云主机 + 真对端）

- **平台**：云主机 Ubuntu（Linux amd64）· Go 1.26.12 · `http:raw` **0.8.0** · 对端是脚本自带
  Python `ThreadingHTTPServer`（真 socket、真 Content-Length、把收到的 body 原样回显），
  经**真实宿主进程**（`loom --home … http send`）调用——不是单测里的直调。
- **目的**：证明"上传类接口在 CLI 侧真的能调通"，而不是"插件里多了两个 flag"。
  关键读数是**对端见到的 Content-Type、字段名、文件名与文件字节**：任何一处写错，
  服务端要么解不出字段、要么把文件当文本。
- **范围**：只碰 `http` 驱动的请求体构造与声明面；宿主零改动（`capabilities` 仍是数据）。

| 用例 | 读数 |
|---|---|
| 5B.1 `--multipart '{"note":"hi","upload":{"file":"upload.txt"}}'` | 对端 `ct=multipart/form-data; boundary=loom…`，body 含 `name=`、`note`、`filename=`、`upload.txt`、`loom-file-payload`（文件字节原样） |
| 5B.2 `--form '{"b":"2","a":["x y","z&w"]}'` | 对端收到 `a=x+y&a=z%26w&b=2`（字典序 + 同名多段 + 值转义），`ct=application/x-www-form-urlencoded` |
| 5B.3 `--body` 与 `--multipart` 同给 | exit **2** `BAD_ARGUMENT`（不替调用方挑一个） |
| 5B.4 `--form` 与 `--multipart` 同给 | exit **2** `BAD_ARGUMENT` |
| 5B.5 `--multipart` 指向不存在的文件 | exit **2** `BAD_ARGUMENT`，message 点名路径（不静默发空 part） |
| 5B.6 `--dry-run` 同一份 multipart | `body_kind:"multipart"`、`body_bytes:293`（非零且与随后真发一致），真发对端收到同样的段 |

- **单测侧**（`plugins/http`，真实 `httptest` 按 RFC 7578 解析）：文本段+文件段、`filename`/`content_type`
  覆盖、urlencoded 编解码、6 种互斥与坏输入 fail-closed、`http.get` 拒收三种请求体、
  dry-run 与真发字节对账、spec 派生能力"有 requestBody 才露旋钮"且真能发出去、
  出参 schema 含 `body_kind`。全绿。
- **门禁**：`scripts/acceptance-http.sh` **18 → 24 PASS / 0 FAIL / 1 N/A**（N/A 仍是"http 无命令语义错"那一格；
  后续同名多文件段与坏元素两条追加为 26，见 §8.107）；
  `go vet ./...` / `go test ./...` 全绿（`internal/cli` 136.7s）。
- **缺口（如实记）**：此轮只验了"单文件段 + 多文本段"；**多文件同字段**（同名多个 `{"file":…}`）
  当时不支持，已由 §8.107 补上（`http:raw` 0.8.1）；未验厂商托管系统（Jira/Nexus 真实例）上的端到端，理由同 §7 #8（需账号）。

### 8.106 0.7.0：审计用量视图（ADR-139，2026-12-30，云主机 + 真对端）

- **平台**：云主机 Ubuntu（Linux amd64）· Go 1.26.12 · 宿主 `0.7.0` · `http:raw` **0.8.0** ·
  对端是本地 `ThreadingHTTPServer`（真 socket），经**真实宿主进程**产生审计。
- **目的**：证明 `audit stats` 的数字与链里的事实**对得上**，并且"失败"不是从别处猜的。
- **方法**：临时 home，两个实例——`app` 指向真对端、`dead` 指向 `127.0.0.1:1`（必连不上）；
  跑 **5 次 `app` + 1 次 `dead`**，再 `audit stats` / `audit stats --since 1h --top 1` /
  `audit verify` / `audit stats --since 0s`（坏值）。

| 用例 | 读数 |
|---|---|
| `audit stats --top 5` | `records:12`（6 尝试 + 6 结果）、`records_in_window:12`；唯一一行 `http.get`：`calls:6` / `results:6` / `failures:1` / `avg_ms:13`；`error_codes:[{exit_code:5,count:1}]`；`chain_verified:false` + `note` 明说"下界而非账本" |
| `audit stats --since 1h --top 1` | 同上，额外 `since:2026-12-30T08:54:41+08:00`；`commands_total:1`、`commands_truncated:false`（未超 `--top`，不谎报截断） |
| `audit verify` | `valid:true` / `bad_line:0` / `records:12` / `pairing{attempt:6,result:6,attempt_only:0,result_only:0,balanced:true}` —— 与 stats 的 `calls/results` **逐数一致**（两个命令读的是同一份文件、同一口径） |
| `audit stats --since 0s` | exit **2** `BAD_ARGUMENT`（与 `audit verify --since` 同一句文案，不新增第二套解析） |

- **单测侧**（`internal/cli/audit_stats_test.go`，六格）：计数/均值/失败数/排序（同数按名字升序）、
  **跨实例拆分**（同一能力两个实例 → 两行，失败数各自独立）、
  `--top` 截断自述（`commands_total` + `commands_truncated`）、`--since` 双读数（整份 vs 窗口）、
  缺文件给空视图（首启即查不报错）、坏行计入 `unparsable` 并出 warning。
- **门禁**：`go vet ./...` / `go test ./...` 全绿；`audit` 及其子命令仍属**豁免命令**（自身不写审计），
  新增子命令不改 `audit` 默认行为（无参仍是列最近 20 条原文）。
- **缺口（如实记）**：`stats` 不验链（`chain_verified:false` 是刻意的，验链是 `verify` 的职责）；
  审计是采样（ADR-114），因此 `calls` 在锁争用下是**下界**；未做按实例/插件的多维钻取与时间序列，
  需要更多维度请用 `audit export` + 外部工具（归属划分同 05 §4.3）。

### 8.107 0.7.0/0.8.1：multipart 同名多文件段（ADR-138 形态补完，2026-12-30，云主机 + 真对端）

- **平台**：云主机 Ubuntu（Linux amd64）· Go 1.26.12 · 宿主 `0.7.0` · `http:raw` **0.8.1** ·
  对端是脚本自带 `ThreadingHTTPServer`（把收到的 body 原样回显），经真实宿主进程调用。
- **目的**：补掉 §8.105 记下的那条缺口——"一个键只能一个文件"。真实系统里的多附件上传
  （`attachments[]`）在只有单文件形态时**没有可用写法**，而 boundary 拼不出来就是 ADR-138 的起因。

| 用例 | 读数 |
|---|---|
| 5B.7 `--multipart '{"attachments":[{"file":"upload.txt"},{"file":"upload2.bin","filename":"second.bin"}],"note":"hi"}'` | 对端回显里 `attachments` 出现 **2 次**（同名两段），两段 `filename` 分别是 `upload.txt` 与 `second.bin`，字节分别是 `loom-file-payload` 与 `loom-file-two`；文本段 `note=hi` 仍在 |
| 5B.8 同一字段的数组里放嵌套数组 `[[…],[ "x" ]]` | exit **2** `BAD_ARGUMENT`，message 点名 `attachments` 的第 2 个元素（不静默丢元素、不等于整条埋掉） |

- **单测侧**（`plugins/http`，真实 `httptest` 按 RFC 7578 解）：`TestMultipartMultipleFilesSameField` 断言
  同名两段的**段数与顺序**、逐段独立 `filename`（第二段 `renamed-b.txt` 不被第一段污染）、文本段不受影响；
  `TestMultipartBadElementInArray` 断言嵌套数组 → `BAD_ARGUMENT` 且文案定位到"第 2 个元素"。
- **门禁**：`scripts/acceptance-http.sh` **24 → 26 PASS / 0 FAIL / 1 N/A**；`go test ./...` 全绿；
  `scripts/check-plugin-versions.sh` 13 个插件两处版本一致（`http:raw` 0.8.0 → **0.8.1**）。
- **缺口（如实记）**：仍是"一次一个请求"的形态——多附件同字段的所有段必须在同一请求里给全，
  没有流式/分块上传（大文件请走目标系统的分片入口，64 MiB 上限不变）；未验厂商托管实例（需账号，§7 #8）。

### 8.108 0.7.0：索引视图过滤（ADR-140，2026-12-30，云主机 + GitHub 官方 spec）

- **平台**：云主机 Ubuntu（Linux amd64）· Go 1.26.12 · 宿主 `0.7.0` · `http:raw` **0.8.1** ·
  挂载 **GitHub 官方 OpenAPI**（`api.github.com.json`，14,695,085 B / 858 条 path → **1317** 个能力，
  含 10 个内建能力）。实例 `base_url` 指向闭端口（自省不需要对端，只有调用才需要）。
- **目的**：证明"上千条能力的索引在 agent 侧真的可查"，而不是"多了一个 flag"。
- **方法**：`spec --file` 生成 `capabilities_file`（`--yaml`），挂进实例，再跑索引与过滤。

| 用例 | 读数 |
|---|---|
| `loom schema`（无参，全量） | `capabilities: 1317`，端到端 **1.93 s**（含插件握手 + 14.7 MB spec 摘要校验） |
| `loom schema --filter issue --limit 5` | `matched_total:90`、`truncated:true`、展示 5 条，首条 `http.issues_add_assignees`；端到端 **1.57 s** |
| `loom schema --filter runner --limit 0` | `matched_total:58`、`truncated:false`、`shown:58`（`0`=全列，不截断） |
| `loom schema --filter upload` | 名字与说明双通道命中（说明命中例：`http.repos_upload_release_asset` 的 `description="Upload a release asset"`） |
| `loom schema --filter zzzz-nothing` | `ok:true` / `matched_total:0` / warning「没有能力名或说明包含 "zzzz-nothing"（本机共 1317 个能力；不带 --filter 看全量）」 |
| `loom schema http.get --filter a` | exit **2** `BAD_ARGUMENT`（过滤视图与精确查询同给 → 不猜） |
| `--filter ""` / `--limit -1` / 只给 `--limit 3` | 三条均 exit **2** `BAD_ARGUMENT`，message 各自说清正确写法（空串≠不带 flag、0=全列、`--limit` 只与 `--filter` 同用） |
| 单条 `loom schema http.repos_upload_release_asset` | `description: "Upload a release asset"`（说明来自 spec summary，ADR-136 已有） |

- **单测侧**（`internal/cli/schema_filter_test.go` 五格）：名字/说明/大小写三通道、截断时
  `matched_total` 仍为全量匹配数、无匹配给空视图、顺序按字典序稳定、参数面三格 fail-closed。
- **CI 门禁**：新增 job `e2e-schema-filter`（`scripts/acceptance-schema-filter.sh`，仓库内合成
  `120 条 path × 2` 的 spec，零外网零 docker）：在"真宿主 + 真声明 + 250 个能力"上重验一遍——
  名字通道（`--filter attachment` → 80）、说明通道（`--filter ledger` → 120，关键词只在 summary 里）、
  大小写（`ATTACHMENT` → 80）、截断自述（`--limit 5` → 展示 5 / `matched_total` 80 / `truncated:true`）、
  无匹配（`ok:true` + warning）、参数面 5 格 `BAD_ARGUMENT/2`、单能力 schema 不受影响——
  **17 PASS / 0 FAIL / 0 SKIP / 0 N/A**。
- **门禁**：`go vet ./...` / `go test ./...` 全绿；`loom schema` 仍是**豁免命令**（无实例语义），
  `--filter` 只影响无参视图的形状（多四个键），单能力 schema 分支逐字节不变。
- **CI 全绿**：run `52662834637`（`6104706`）**21 job 全绿**，含新增的 `e2e-schema-filter` 与 macOS / Windows 两档
  `build/vet/test/deps/golden`；`e2e-http` 26 PASS、`e2e-http-openapi` 34 PASS 同时绿。
- **缺口（如实记）**：只做子串匹配，不做语义检索、不做 tag 分组、不缓存索引（每次重建目录）；
  过滤只覆盖 `description`（spec 没给 summary 的能力只能按名字命中）；`--filter` 不与 `plugin <ref>`
  形态组合（插件 manifest 是另一份视图，需要时直接读它）。

### 8.109 0.7.0：接入一个新系统（ADR-141，2026-12-30，云主机 · `db:file`(SQLite) 真后端）

- **平台**：云主机 Ubuntu（Linux amd64）· Go 1.26.12 · 宿主 `0.7.0`。
  驱动用 `db:file`（SQLite，真 SQL 引擎）：`login` 之后能直接 `db query` 才叫"接进来了"，
  只验到"config 写进去了"不算。
- **目的**：证明"一条命令接进一个新系统、之后所有调用复用"这件事在真宿主上成立，
  且成立所需的三个承诺（用户文件不被重写 / 密钥不落 argv 与信封 / 连接自检真跑）都成立。

| 用例 | 读数 |
|---|---|
| `printf … \| loom login pg1 --plugin db:file --set dsn=/tmp/s109.db --secret password --secret-store file --probe db.query --probe-arg sql='select 1 as one'` | `ok:true`；`config_created:true`；`config_keys:["dsn"]`；`credentials[0] = {name:password, source:"file:/tmp/s109/secrets/pg1-password", written:true, bytes:N}`；`connect:{ok:true, ms:29}`；`probe:{ok:true, ms:29}`；**端到端 30–63 ms** |
| `result.next` | `loom db query -i pg1 --sql <sql>`（必填入参补成占位，可照着直接跑） |
| 紧随其后的 `loom db query -i pg1 --sql 'select 42 as answer'` | `ok:true`，`rows:[[42]]`，**19 ms**——不再给任何连接参数 |
| 落盘 | `config.yaml` **235 B / 0600**；`secrets/pg1-password` **0600**（父目录 0700） |
| 重复 `login pg1`（不带 `--force`） | exit **2** `BAD_ARGUMENT`，`expected:{"instance":"pg1","existing_plugin":"db:file"}`，config 未改动 |
| `--force` 重登 | `config_replaced:true`，config 里仍只有一条 `pg1` |
| 已有带注释的 config 追加新实例 | `diff before after` **只有追加的 4 行**（+ 一行行内注释前的多余空格被 yaml 编码器归一）；头注释与其它实例逐字节不变 |
| 早期数组形态 + `login` | 就地归一为映射形态，旧实例 `legacy` 与新实例都可用（`loom echo/… -i legacy` 正常） |
| 无 Secret Service 的机器（本机即如此）走默认 `keyring` | exit **4** `SERVICE_NOT_AVAILABLE`，message 带系统原文 `org.freedesktop.secrets was not provided by any .service files`，hint 指 `--secret-store file`，**config 未被写一半**（文件仍不存在） |
| `--probe echo.nope`（不存在的自检能力） | exit **4**，`error.expected:{"instance":…,"config_path":…,"written":true,"probe_code":…}`——交代"配置已写入"，避免 agent 退回重登录 |
| 参数面（缺实例名 / 缺 `--plugin` / plugin 引用坏 / 重复 `--set` 键 / `--cred` ref 不成源 / 两次 `--secret`） | 六格全部 exit **2** `BAD_ARGUMENT`，且都没写出 config（fail-closed 在写盘之前） |
| 多密钥：`--secret-file password=… --secret-file passphrase=…`（无 stdin） | `ok:true`，两条 `written:true`（`bytes:11` / `bytes:13`），`secrets/sec2-password`=`file-secret`、`secrets/sec2-passphrase`=`other-secret`（**没串**），均 0600 |
| 同一个凭据名给两次（`--secret password` + `--secret-file password=…`） | exit **2** `BAD_ARGUMENT`，且发生在**写任何东西之前**——本机无 Secret Service，若先写 stdin 那条就会变成 exit 4，所以这条同时证明了检查顺序 |

- **单测侧**：`internal/config/write_test.go` 六格（新建 0600 / 注释与邻居保留 / 同名替换 /
  数组归一 / 坏文件与不可加载内容都不动原文件 / root+凭据原样写）；`internal/credentials/
  credentials_write_test.go` 五格（0600 与父目录 0700、空值与含换行拒绝、symlink 拒绝、`env:` 拒绝、
  钥匙串服务名与写失败提示）；`internal/cli/login_test.go` 九格（登录后立刻可用、密钥不泄漏且 `bytes`
  正确、幂等与 `--force`、参数面、自检失败仍交代落地、缺插件时 `--no-probe` 仍写声明并给 warning、`--capabilities` 拷文件且是实例同级键 / `--attach` 拷文件 / `next` 指向读业务命令 / 两条同键冲突）。
- **spec 派生实例（`--capabilities` + `--attach`，真 `http:raw` + 官方 petstore）**：
  `spec --file petstore.yaml --yaml` 生成声明（15 个能力）→ `login petstore2 --plugin http:raw
  --set base_url=http://127.0.0.1:1 --attach spec=<petstore 路径> --capabilities <声明>` →
  `capabilities_file:"caps/petstore2.yaml"`、`config.spec=/tmp/caps2/files/petstore2-spec.yaml`、
  紧随的 `loom http list-pets -i petstore2 --dry-run` 直接算出 `GET /pets`（不发网络）、
  `loom schema --filter pet` → `capabilities_total:15 / matched_total:4`。这条链路此前要三步
  （生成声明、手写 `capabilities_file`、把 spec 路径塞进 `config:`），而"`capabilities_file` 写在
  `config:` 里不报错但不生效"是本仓库踩过的坑（ADR-141）。
- **CI 门禁**：新增 job `e2e-login`（`scripts/acceptance-login.sh`，宿主 + echo 驱动，零外部依赖、
  零 cgo、任何 runner 可跑）——**53 PASS / 0 FAIL / 0 SKIP / 0 N/A**，覆盖：登录后立即可用、
  `next` 可执行、密钥 0600 且信封无明文、多密钥不串、同名重复在写盘前失败、`config show` 仍遮蔽、
  幂等与 `--force`、注释/权限/邻居保留、数组归一、参数面六格、自检失败 `expected.written:true`、
  缺插件仍写声明。
- **缺口（如实记）**：
  - **不做 OAuth 3LO**：授权码流程需要浏览器 + 回跳 + 跨调用留存令牌，天然不是一次调用；本轮明确搁置，
    另立 ADR 时再谈。`login` 覆盖的是"凭据能一次给清"的系统（PG/MySQL/Redis/Kafka/SFTP、Jira/Confluence
    的 API Token + Basic、GitHub PAT、Nexus Basic、Jenkins user+crumb）。
  - **不做 `instance rm/list/set` 整套 CRUD**：删改一行 YAML 用户自己会做，且 `loom status` 已能列实例；
    真正高频易错的是"第一次接进来"。
  - **行内注释前的多余空格可能被归一**（yaml 编码器的行为，不是丢注释）：注释文本与所属行不变。
  - 写钥匙串**只能在有桌面会话的机器上验**（CI 的 Linux runner 无 Secret Service）：单元测试用注入的
    读写函数验语义，真机可用性靠本节"默认 keyring → exit 4 且不写半条 config"这条反向读数覆盖。

### 8.110 0.7.0：分离式凭据——"URL + 用户名 + 口令"分三次给（ADR-141 补完，2026-12-30，云主机 · 真 PG 16.4）

- **平台**：云主机 Ubuntu（Linux amd64）· 本地 PostgreSQL 16.4（`/home/user/backends/pg`，端口 5433，
  `pg_hba.conf` 的 `127.0.0.1/32` 从 `trust` 改成 **`scram-sha-256`** 之后重载——口令**真的被校验**，
  否则"连上了"证明不了任何事）。
- **要证的事**：README / `login --help` 一直写 `--set dsn=postgres://app@db/app --secret password`，
  可驱动侧只认 DSN 里的口令，照文档做只会得到 `password authentication failed`。这一节验的是
  "文档承诺的写法现在真的能用"，以及**登录之后不用再给任何连接参数**。

| 用例 | 读数 |
|---|---|
| 先证口令真的被校验：`PGPASSWORD=wrong psql -h 127.0.0.1 -p 5433 -U loom` | `FATAL: password authentication failed for user "loom"`；同一条用正确口令 → `select 1` 返回 1 |
| `printf 'loompass' \| loom login pgp --plugin db:postgres --set dsn='postgres://loom@127.0.0.1:5433/postgres?sslmode=disable' --secret password --secret-store file --probe db.query --probe-arg sql='select 1 as one'` | `ok:true`；`config_created:true`；`config_keys:["dsn"]`（**没有口令**）；`credentials[0]={name:password, source:"file:/tmp/hpg/secrets/pgp-password", written:true, bytes:8}`；`connect:{ok:true,ms:51}`；`probe:{ok:true,ms:51}`；`next:"loom db query -i pgp --sql <sql>"` |
| 紧接着 `loom db query -i pgp --sql 'select 42 as answer'` | `ok:true`，`rows:[[42]]`，`column_types:["int4"]`，**34 ms**——没有任何连接参数 |
| `config.yaml` | `dsn: postgres://loom@127.0.0.1:5433/postgres?sslmode=disable` + `credentials: {password: file:…}`；**口令明文不在 config 里** |
| **踩到过的两个坑**（都写进断言） | ① 不能用 `pc.Password == ""` 判断"DSN 里有没有口令"：pgx 的 `ParseConfig` 会把 `PGPASSWORD` 之类环境缺省值填进去（Windows runner 上真见过 `root`），要按 DSN 自身的 userinfo/keyword 判断。② 不能拿口令原文去 grep config：CI 的 PG 口令就叫 `loom`，而 DSN 里的用户名也是 `loom`，会把正常写法判成"泄漏"——要验的是"DSN 里没有 userinfo 口令" |
| 同一写法给错口令 | `CONNECT_FAILED`，message 是 PG 原文 `failed SASL auth: FATAL: password authentication failed`——错误来自服务端，不是"参数缺失" |
| 单测（pg / mysql / redis / oracle 各一格） | PG：`dsn` 无口令 + `params.password/user` → `pc.Password/User` 补上且 host/db 不变；DSN 自带口令 → **DSN 赢**。MySQL：`applySplitCredentials` 拼出的 DSN 过 `mysql.ParseDSN` 后 `User/Passwd/DBName/ParseTime/MultiStatements` 全对，DSN 已带口令时**原字符串原样返回**（不让 `FormatDSN` 改写用户写的东西）。Redis：`buildClient` 后 `*redis.Client` 的 `Options().Password/Username` 补上，DSN 自带口令时 DSN 赢。Oracle：`applySplitCredentials` 给 `oracle://app@h:1521/svc` 补口令后 userinfo/主机/服务名不变，DSN 自带口令时原样返回 |
| 明文口令进地址的警告 | `login plainp --set dsn='postgres://loom:loompass@…' --no-probe` → `ok:true` + warning "config 的 dsn 里带了明文口令（`user:pass@` 或 URL userinfo）…"；MySQL 的 `loom:loompass@tcp(127.0.0.1:3306)/loom` 同样命中（CI 的 mysql 一节即验这一格，第一版只认 URI 所以在那里红过） |
| 整份后端验收（`PG_DSN=postgres://loom:loompass@127.0.0.1:5433/postgres?sslmode=disable bash scripts/acceptance-backend.sh postgres`） | **29 PASS / 0 FAIL**（2 SKIP 是本机没建低权限/错口令账号，非本节内容）；7.9–7.12 四格全过——自检真连、config 只有 `file:` 引用、登录后免参数查询、明文口令有警告 |
| CI 门禁（`acceptance-backend.sh` §7.9–7.12，真 PG/MySQL/Redis 容器） | 从真实 DSN 用 `sed` 拆出"不带口令的 URL"与"口令"，照用户场景登录 → 自检真连、config 只有引用、登录后免参数查询、明文口令有警告；DSN 本来就没口令时如实 `SKIP`；CI 的 Redis 没设 `requirepass`、没有口令可分离，那一格记 **N/A**（设计上不存在，不是条件没给） |

### 8.110.1 Redis 的分离式凭据（真 `requirepass`，2026-12-30，云主机）

本机没有系统 `redis-server`，但 `pip install redislite` 自带一份**真 Redis 6.2.14 二进制**，
于是这一格从"只有单测"变成了真读数：`redis-server --port 6391 --requirepass loompass`。

| 用例 | 读数 |
|---|---|
| `printf 'loompass' \| loom login rd --plugin db:redis --set dsn='redis://127.0.0.1:6391/0' --secret password --secret-store file --probe db.query --probe-arg sql=PING` | `ok:true`；`connect:{ok:true,ms:31}`；`probe:{ok:true,ms:31}`；`config_keys:["dsn"]`（**口令不在 DSN 里**）；`next:"loom db query -i rd --sql <sql>"` |
| 紧随 `loom db query -i rd --sql PING` | `ok:true`，`rows:[["PONG"]]`，**22 ms**，不带任何参数 |
| 同一实例**不给口令** | `CONNECT_FAILED`，`NOAUTH Authentication required.`——说明服务端真的在要口令 |
| 同一写法**给错口令** | `CONNECT_FAILED`，`WRONGPASS invalid username-password pair or user is disabled.` |

- **CI 侧已从 N/A 变成真 PASS（2026-12-30 补）**：job `e2e-backends` 里另起 `loom-redis-auth`
  （`docker run … redis-server --requirepass loompass`，6380），`REDIS_AUTH_DSN` 存在时脚本
  §7.9–7.12 自动改用它，于是分离式凭据这一格在 CI 上有真读数（此前 CI 的 `redis:7` 无口令，只能记 N/A）。
  挑"无口令那个容器"配 ACL 的写法踩了两次：按 ancestor 取 `head -1` 会随机挑到 auth 实例，
  改成 `label!=loom=aux` 后 CI 直接报 `invalid filter 'label!'`（`docker ps` 不支持否定标签过滤），
  最终用 `--format '{{.ID}} {{.Label "loom"}}' | awk '$2==""{print $1; exit}'`。本地复跑读数：`redis` 22 PASS / 0 FAIL /
  2 SKIP、`postgres` 29 PASS / 0 FAIL / 2 SKIP。
- **缺口（如实记）**：
  - MySQL 的分离式凭据：本机 `mysqld` 未起，只有单测；CI 的 `MYSQL_DSN` 带口令，§7.9 已在容器上真验通过。
  - `redislite` 是 Python 包附带的二进制，不是系统包：上面的读数只证明"驱动 + 凭据 + 真 Redis 的
    `AUTH` 三者能对上"，不证明任何部署形态。
  - `user` 的"DSN 里有没有"按 DSN 自身判断（URI userinfo / keyword `user=`）。MySQL 的 DSN 是
    `user:pass@tcp(...)` 形态，由 `ParseDSN` 给出 `User` 是否为空，语义一致。

### 8.111 `loom status --check`：通不通问得出来（ADR-142，2026-12-30，云主机 · 真 PG 16.4 + 真 Redis 6.2.14）

三件事一起验：**真的连**、**只读**、**连不上不装死**。后端是 8.110 的两个：PG（5433，`scram-sha-256`）与
Redis（6391，`requirepass loompass`），另加一个**故意给错口令**的 PG 实例。

| 用例 | 读数 |
|---|---|
| `loom status`（裸） | `instance_count:1`、`plugins_summary:{ready:1,discovered:0,error:0}`；**无 `check_summary`、条目无 `check`**——纯静态，一个进程都没起 |
| `loom status --check`（真 PG，口令正确） | `check_summary:{checked:1,unhealthy:0}`；条目 `check:{ok:true,ms:143}`；`state:"ready"` 不变 |
| `loom status --check`（真 Redis，口令正确） | `checked:1,unhealthy:0`；`check:{ok:true,ms:52}`（Redis 的 `Connect` 内含 `PING`，所以这 52 ms 是一次真实往返） |
| `loom status --check`（PG 实例给错口令） | `ok:true`、`exit_code:0`；`check_summary:{checked:1,unhealthy:1}`；条目 `check:{ok:false,ms:0,code:"CONNECT_FAILED",message:"… failed SASL auth: FATAL: password authentication failed for user \"loom\" (SQLSTATE 28P01)"}`；warnings 一条：`1 个实例连不上：pgb(CONNECT_FAILED)（按 check.code 修…）` |
| `loom status --check --instance b`（两实例） | `check_summary.checked:1`；只有 `b` 条目带 `check` |

- **失败分类落在既有码里**：口令错是 `CONNECT_FAILED/5`（驱动把 SASL 失败报成连接失败），
  凭据引用坏是 `CREDENTIAL_NOT_FOUND/3`，插件二进制不见是 `PLUGIN_MISSING` 一类——
  `status --check` 不新造错误码词汇。
- **拼错 `--instance` 不是"检查了 0 个"**：`status --check --instance pgpx` → `exit_code:2`、
  `UNKNOWN_INSTANCE`、hint 指出最接近的 `pgp`、`expected.instances:["pgp"]`。
- **`--timeout` 照旧生效**：`status` 不另立超时（root 持久 flag，默认 30s），挂起的对端由它截断成 `TIMEOUT`；
  插件引用写坏（`plugin: nonsense`）的实例不参与连接，`checked` 只数真的连过的。
- **`state` 与 `check` 并列**：上表第三行的 PG 实例 `state` 仍是 `ready`（插件握手成功、声明合法），
  `check.ok=false` 才是"这个实例连不上"。合成一个字段会让 agent 去重装没坏的插件。
- **只读基线**：跑完 `--check` 后 `config.yaml` 与 `secrets/` 的字节与权限不变（验收脚本 9.1–9.7 与
  单测双向守住；`login` 仍是唯一写入面）。
- **门禁**：`scripts/acceptance-login.sh` §9 七条（裸 status 无 `check_summary`、`checked:2/unhealthy:0`、
  条目带 `ms`、`--instance` 只查一个、拿掉二进制后 `ok:true` 且 `unhealthy:2`、warning 点名）；
  全脚本 **53 PASS / 0 FAIL / 0 SKIP / 0 N/A**。单测 `internal/cli/status_check_test.go` 五格。
- **缺口（如实记）**：本机没有"网络可达但握手挂起"的对端，所以 `--timeout` 截断这条路径只有代码语义、
  没有专门读数（PG 死端口属 `CONNECT_FAILED` 有读数，挂起没有）。

### 8.112 多凭据 + 证书文件：自建 SASL_SSL Kafka 的真读数（P2，2026-12-30，云主机）

`--secret-file`（第二个起的凭据）与 `--attach`（实例要读的文件）此前只有单测，端到端没验过。
这一格用**本机自建的真 SASL_SSL broker**补上：Kafka 3.7.0（KRaft，`/home/user/backends/bin/kafka`）
同时开 `PLAINTEXT:9092`、`CONTROLLER:9093`、`SASL_SSL:9096`；证书链是 openssl + keytool 现做的
（CA `CN=loom-test-ca`，broker 证书 `CN=localhost` + `SAN=DNS:localhost,IP:127.0.0.1`；
**坑**：`keytool -certreq` 不加 `-ext SAN=…` 会把 SAN 丢掉，Go 的 TLS 验证不认 CN 回落，必须让 CSR 带 SAN）。
broker 侧 `sasl.enabled.mechanisms=PLAIN`、`listener.name.sasl_ssl.plain.sasl.jaas.config` 里 `user_loom="loompass"`。

| 用例 | 读数 |
|---|---|
| `loom login kf --plugin mq:kafka --set brokers=localhost:9096 --set sasl_mechanism=plain --set tls=true --secret-file sasl_user=… --secret-file sasl_password=… --secret-store file --attach tls_ca=/tmp/kafka-tls/ca.pem --probe mq.partitions --probe-arg topic=loom-t` | `ok:true`；`config_keys:["brokers","sasl_mechanism","tls","tls_ca"]`；`credentials:[{sasl_password, source:"file:…/secret 8 bytes"},{sasl_user, 4 bytes}]`；`connect:{ok:true,ms:129}`；`probe:{ok:true,ms:129}`；`next:"loom mq consume -i kf --topic <topic>"` |
| 紧随 `loom mq partitions -i kf --topic loom-t` | `ok:true`，`count:2`、`partitions:[{partition:1,leader:1,replicas:1},{partition:0,…}]`，**130 ms**，不再给任何凭据 |
| `loom status --check`（同一实例） | `check_summary:{checked:1,unhealthy:0}`、`check:{ok:true,ms:76}` |
| 同一写法**给错口令** | `CONNECT_FAILED/5`，`could not successfully authenticate to localhost:9096 with SASL: [58] SASL Authentication Failed`（口令真的走了 SASL，被 broker 拒） |
| 同一写法**不给 `--attach tls_ca`** | `CONNECT_FAILED/5`，`tls: failed to verify certificate: x509: certificate signed by unknown authority`（证明 `tls_ca` 真的被用上，不是摆设） |

- **一条命令带两样材料**：`--secret-file` 给第二个凭据（stdin 只够一个）、`--attach` 把 CA 拷进
  `--home/files/` 并在 config 写拷贝后的路径。两个键名都是驱动读的 config 键（`sasl_user`/`sasl_password`/`tls_ca`），
  宿主不认识它们的语义。
- **哪些已经验过、哪些没有（口径要分清）**：
  - **Kafka 的 SASL_SSL / SCRAM**：CI job `e2e mq security (kafka sasl_ssl / mqtt auth)` 早就用真 TLS +
    `PLAIN` + `SCRAM-SHA-256` + `StandardAuthorizer`（无 ACL → 7）覆盖过（09 §8.38），本格只是把
    "`login` 的两样材料同一次给清"补上；本机 broker 只配了 `PLAIN`，因为 SCRAM 的用户库要在 broker 侧建。
  - **SFTP**：口令认证在 CI job `e2e sftp file backend (real sshd)`（atmoz/sftp 容器）覆盖；
    **私钥认证**原先是只有"读文件失败/解析失败"的负向单测，现在补了一格正向——`plugins/file-sftp`
    的 `startServerPubKey` 起一个**只认公钥的真 sshd**（同一套 `x/crypto/ssh` + `sftp.NewServer` jail），
    客户端只给 `private_key`（`ssh.MarshalPrivateKey` 写出的 OpenSSH PEM，与 `ssh-keygen` 同形）就能登进去
    并真的 `file.mkdir` 出目录；换一把钥匙 → `CONNECT_FAILED`（服务端真的拒了，不是本地短路）。
    仍没有的：`login --attach private_key` 走容器 sshd 的宿主级闭环（机械上与 Kafka 的 `--attach tls_ca`
    同一路径，后者已有真读数）。

### 8.113 OAuth2 授权码（`auth: oauth2-authcode`，ADR-143）的真读数

**环境**：本机 python3 起一个"最小但真"的授权服务器——`/authorize` 会真的 **302** 回
`redirect_uri?code=CODE-FROM-AS&state=…`（就是浏览器会做的事），`/token` 会真的**校验 `code_verifier`**
（缺了直接 400），`/api/whoami` 只认 `Authorization: Bearer ac-at-777`。实例配置：
`base_url=http://127.0.0.1:18251`、`auth=oauth2-authcode`、`client_id=ac-cli`、`client_secret` 走
`--secret-store file`、`token_file=/…/token.json`、`redirect_port=18252`、`scope=read`。
脚本：`scripts/acceptance-http-authcode.sh`（38 条断言，CI `e2e-http` job 第二步）。

| 步骤 | 读数 |
|---|---|
| `http auth -i acdemo --action status`（尚未授权） | `ok:true`、`{"present":false,"pending":false,"reason":"AUTHORIZATION_FAILED: 没有令牌：/…/token.json（先 loom http auth --action start 再 --action finish）"}` |
| `http auth -i acdemo --action start` | `authorize_url` 含 `response_type=code`、`code_challenge=…&code_challenge_method=S256`、`redirect_uri=http://127.0.0.1:18252/callback`、`state=<32 hex>`；`pending_file` 权限 **600**；`next` 明确"先 finish 等回调，再开 URL；浏览器不在本机就 `--code`" |
| 授权 URL 里是否有 `client_secret` | **没有**（`3.3` 断言） |
| `finish`（后台）+ `curl -L <authorize_url>`（模拟浏览器：302 → 回调） | 回调 **http 200**；`finish` → `{"action":"finish","has_refresh":true,"scope":"read","token_type":"Bearer","expires_at":"2026-12-30T10:25:48Z"}`，**不含 access_token**；`token_file` 权限 **600**；`pending` 已删；token 端点收到的表单含真 `code=CODE-FROM-AS` 与 `code_verifier` |
| 紧随 `http get -i acdemo --path /api/whoami` | `status:200`，对端回显 `auth:"Bearer ac-at-777"` |
| `http get … --dry-run` | `sent:false`，`credentials_skipped:["oauth2 授权码令牌（--dry-run 不读 token_file：它可能已过期）"]` |
| `http auth --action status`（已授权） | `{"present":true,"expired":false,"pending":false,"has_refresh":true,"scope":"read","expires_at":…}`，**无令牌字段** |
| 把 `expires_at` 改到过去后 `http get` | `exit 7`、`AUTHORIZATION_FAILED`、`令牌已于 2020-01-01T00:00:00Z 过期（不自动续）：重跑 --action start 与 --action finish` |
| 删掉 `token_file` 后 `http get` | `exit 7`、`… 没有令牌：…（先 loom http auth --action start 再 --action finish）` |
| 回调的 `state` 换成 `wrong` | 浏览器拿到"state 不匹配，已拒绝"；`finish` → `AUTHORIZATION_FAILED`；**token 端点零请求**（没换码） |
| 只跑 `start` 再 `finish --code PASTED-CODE`（异地浏览器） | `ok:true`；token 端点收到 `code=PASTED-CODE` + `code_verifier`（不监听、不用回调） |
| 普通 `http` 实例调 `http auth` | `BAD_ARGUMENT/2`：`http.auth 需要实例 config 配 auth: oauth2-authcode（当前不是授权码模式）` |
| `http auth --action logout`（先 start 再 logout） | `{"action":"logout","removed":["…/token.json","…/token.json.pending"],"present":false}`，两个文件都不在了；再调 `http get` → exit 7（不静默退化成匿名请求）；**第二次 logout** → `ok:true`、`removed:[]`（幂等） |
| 第三个实例配 `client_auth=none`（公共客户端、无 secret）| `ok:true`；token 端点 **`auth` 为 `null`**（没有伪 Basic / 空 Bearer），表单里只有 `client_id`、没有 `client_secret` |
| 另一实例配 `client_auth=basic` 后 start→`finish --code` | `ok:true`；token 端点的 **`Authorization` 是 `Basic base64(ac-cli:ac-secret2)`**，且表单里**没有** `client_secret`（秘密只在一个位置） |
| `token_file=rel.json`（相对路径） | `BAD_ARGUMENT/2`：`token_file 必须是绝对路径: rel.json` |

- **这组读数证明了什么**：① `start`/`finish` 是**两个进程**，state 与 PKCE verifier 真的靠磁盘交接；
  ② 回调是**真 HTTP 重定向**，监听真的起在环回口上、真的收到并校验了 `state`；③ 换完码之后普通请求
  真的带 Bearer；④ 过期/缺失**绝不发裸请求**，一律 exit 7 并给出能照做的修法。
- **没验的（口径）**：真实厂商的授权服务器（Atlassian/GitLab 等）需要人真的登录一次，本环境没有账号；
  协议面（PKCE S256、`state`、`code_verifier`、`client_auth=basic|body|none`）由本地对端按 RFC 6749/7636
  校验，等价性在协议层而不在产品层。`client_auth=basic` 现在有真读数（§8.113 末行：`Authorization: Basic …` 且表单里不再出现 `client_secret`）；
  `client_auth=none` 也有真读数（同上：`auth` 为 `null`、表单只有 `client_id`）。三种 `client_auth` 至此都在真对端上验过，
  剩下没验的是"厂商侧细节"（refresh 流程、scope 变更、撤销端点），那些不在本插件口径内。

### 8.114 `install.sh`：真包装得上、坏包装不上

**跑法**：`bash scripts/acceptance-install.sh dist/dryrun/<goos>-<arch>/loom-0.0.0-dryrun-<goos>-<arch>.tar.gz`
（CI 的 `release-dryrun` job 在打真包之后紧跟着跑，linux 与 windows 两个 runner 各一遍）。
本机用 `bash scripts/release-package.sh 0.7.0 linux amd64 /tmp/rel` 打的包跑过同一份断言。

| 用例 | 读数 |
|---|---|
| `LOOM_HOME=…/home sh install.sh --from loom-0.7.0-linux-amd64.tar.gz --dir …/bin` | rc=0；输出 5 段进度；`…/bin/loom` 可执行 |
| 同一跑里的 `sha256 OK` | 与包旁 `.sha256` 一致（`8039bfb7…ce20`） |
| 插件落地 | `…/home/plugins` **13 个** = 源码 `plugins/` 13 个 |
| 装好的二进制 | `loom version` → `ok:true`、`version:"0.7.0"` |
| `loom --home … init` 后 `status` | `ok:true`；`registry.on_disk=13`（装完就发现得了，不是"装了但没命令"） |
| 包追加 1 字节后再装 | **rc≠0** + `sha256 不匹配：期望 …，实际 …` |
| 上一条之后 `…/home2/plugins` | **空/不存在**（拒装不留半装状态） |
| 清单一栏写的是别的包名 | **rc≠0** + `sha256 清单里没有 <包名> —— 拒绝安装`（清单与产物不是同一批） |

- **口径**：没有 `SHA256SUMS.txt` / `.sha256` 时（本地包常见）脚本会打印"本次安装未校验"并**继续**装——
  装本地刚打出来的包是常见用法，"没有清单"不等于"清单对不上"；但对不上一律拒装。
- **没验的**：`curl | sh` 那条网络路径（下载 latest release 的 URL 拼装）在 CI 里没有真实 release 可打，
  只能靠同一份脚本的 `--from` 分支证明其余全部逻辑；URL 拼装部分是 3 行字符串，出错会立刻在第一步
  `curl -f` 上失败（不会静默装错版本）。

### 8.115 loom vs「同类 CLI」的 agent 视角成本对账（`scripts/bench-agent-surface.sh`）

**为什么要有这一节**：光说"loom 更适合 agent"没有读数，推广时也没人信。所以把优势拆成**可以数出来的三件事**，
用本机真实存在的对照工具（`curl` / `curl+jq` / `gh` / `redis-cli`；`psql`/`grpcurl`/`kubectl` 本机没有，不假装有）
在**同一个真 HTTP 对端**上各跑一遍。不打分、不做主观评价、不换算 token，只报字节与码。

**跑法**：`bash scripts/bench-agent-surface.sh`（自己构建宿主 + `http:raw`、自己起 python 对端在 18361 端口，
结束时输出一张表 + 一段 JSON 自述；loom 侧与 curl 侧"取到的事实"不一致会让脚本 `exit 1`）。

| 度量（实测） | loom | curl / curl+jq | 读数说明 |
|---|---|---|---|
| 学会调一条命令要读多少字节 | **3802**（`loom schema http.get` 单条能力面：入参/出参/必填/枚举/审计类） | **14888**（`curl --help all`，且它不告诉你这个接口要哪些参数） | 少读 74%；且 loom 这份是**结构化**的，curl 那份是散文 |
| 单次调用返回字节 | 577（含 10 键信封） | 87（只有 body） | 信封是**固定成本**，换来下面每一行 |
| 取同一个事实后落地字节 | 6 | 6 | 打平——loom **不解析响应体**，`body` 原文透传，这层没优势也不该有 |
| 两边取到的事实 | `"rex"` | `"rex"` | 脚本硬对账，不一致直接失败 |
| HTTP 404 | `ok:true`、`result.status=404` | `code=404`；要 `-f` 才非零（`-f` 退出 22） | 状态码**是数据不是错误**，agent 不必猜 |
| 连不上 | `exit=5`、`error.code=CONNECT_FAILED` | `exit=7`、无错误码 | 机器可判的错误码 vs 查 curl 手册 |
| 成败/退出码是否在返回里 | 10 键信封，含 `ok` + `exit_code` | 无信封（靠进程退出码） | 一次解析即知结局，不用二次判断 |
| 一个二进制覆盖的协议 | 2 kind / 11 能力（**本测量环境只装了 `http:raw`**） | 1（HTTP only） | 全量 13 插件的能力面见 §8.113 / 各 backends 节 |

**它证明了什么**：① 发现成本（要 agent 读的说明量）确实是 loom 更低，且是结构化而非散文；② 判读成本
（"这次调用到底成没成、错在哪一类"）确实是一次解析，curl 要两次（退出码 + body）；③ 同一套信封覆盖多 kind，
curl/redis-cli/gh 各有一套参数与输出形状，agent 每接一个系统就要重学一遍。

**它没有证明什么（写在前面，别被拿去当话术）**：
- 不证明"更快"：这份对账没测延迟，loom 多一层进程与信封，单次调用只会更慢一点；
- 不证明"更省 token"：字节数不等于 token 数，这里只报字节，不乘系数；
- 覆盖面那行是**本测量环境**（1 插件）的真读数，不是 13 插件全量——想要全量就照着本节的跑法把插件装齐再跑一遍；
- 对照里 `gh` / `redis-cli` 没有进表：它们各自要求的参数和这个 HTTP 任务不是同一件事，硬拉进表就是造数。

### 8.116 `loom doctor --check-spec` 的读数（ADR-144）

`schema` 一侧的"声明与 spec 是否同一份"此前只在**调用期**才被抓住（`http:raw` 取 operation 索引时
fail-closed，见 09 §8.99）。这一档把它提前到自检：`loom doctor --check-spec` 只算文件摘要比字符串。

| 用例 | 读数 |
|---|---|
| 本机真实 home：`pets`（petstore3.json） | `ok:true`；`declared_sha256` 与磁盘实值均为 `00441c05…5c82` |
| 本机真实 home：`bin`（httpbin.json） | `ok:true`；两边均为 `f31c8bef…edab` |
| 同一 home 不加 `--check-spec` | `instance_spec:*` 条数 **0**（可选加档，默认行为不变） |
| 单测：声明摘要与磁盘不符 | check `ok:false`，`detail` 含"不是同一份"，`declared_sha256` 与 `sha256` 都给出 |
| 单测：spec 文件被删 | check `ok:false`，`detail` 含"读不到" |
| 单测：实例没写 `spec_sha256` | check `ok:true`，`detail` 含"未做漂移对账"（不把"没查"说成"查过"） |
| 单测：`db:`/`mq:`/`file:` 等无 `spec` 键的实例 | 不产生任何 `instance_spec` 条（没有可对的东西） |

- **没验的**：没有拿一份**真在漂移中的远端 spec**（网络盘/CI 产物）跑过——本机两份 spec 都是本地的、稳定的；
  路径解析这件事的边界（相对路径按当前目录算）只有单测覆盖，没在真实网络盘上撞过。
