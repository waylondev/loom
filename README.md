# loom

**Agent-First、插件化的协议 CLI** —— 一个薄 Go 宿主 + 子进程插件，把 DB / MQ / 文件等异构协议
编织成 agent 可直接消费的**单一 JSON 信封**。

```json
{"envelope_version":1,"ok":true,"command":"db.query","instance":"app","plugin":"db-file",
 "result":{"columns":["id","name"],"rows":[[1,"zara"]]},"warnings":[],
 "error":null,"metrics":{"duration_ms":3},"exit_code":0}
```

Agent 不需要理解任何方言：只发一条命令、只解析一个信封、只看 `exit_code` 与 `error.code` 决策。

---

## 它解决什么

Agent 要读数据库、取消息、拉文件，而每个协议都有自己的一套方言、认证与错误语义。
常见做法是在 agent 里塞一堆驱动和 `if dialect`；loom 的做法是把协议适配切成**独立进程插件**，
宿主只保留三件事：

> **发现插件 → 转发请求 → 输出信封**

于是：新增一个数据库 = 新增一个插件，**宿主代码零改动**；插件崩溃不拖垮宿主；agent 永远只见一种输出形状。

**loom 不替你做决定。** 它不做"这条 SQL 是不是好主意"的判断，也不维护"允许的语句白名单"——
那是数据库账号（GRANT / RLS / 只读副本）、消息 ACL、SFTP chroot 的职责，而它们做得比任何自研分类器都完整。
loom 只保证：**你说什么，就完整送到目标系统；返回什么，就原样交给你。**

---

## 设计理念

工程契约（不变量、依赖规则、代码品味、门禁）在 **[AGENTS.md](AGENTS.md)** —— 它自足、可判定、不依赖其他文档编号。
这里只列骨架：

| 原则 | 落到 loom 上的一句话 |
|---|---|
| **KISS** | 宿主只做发现 / 转发 / 信封，其余一律下沉插件 |
| **DRY** | 一份事实一个来源：SQL 只由驱动解释一次，宿主不切分、不改写 |
| **SOLID** | 接口只在边界：宿主面向"能力名 + manifest"，永不面向具体插件类型 |
| **高内聚** | 一个包一句话说清职责；没有 `util` / `common` 包 |
| **低耦合** | 只有两条依赖：宿主 → SDK、插件 → SDK |
| **高扩展** | 能力是数据不是代码（元驱动）：加驱动/加能力/加 kind = 加插件 + 一份自述 manifest，宿主与 SDK 零改动 |
| **组合优于自研** | **不自研任何客户端**；协议一律用官方 / 事实标准库 |

**零号原则：不制造能力天花板。** 任何"替用户把关"的规则，先回答：目标系统是否已有同等或更强的机制？
有 → 删除这条规则。这一条优先级高于以上全部，理由是实测的：自研 SQL 分类器既拦不住
`SELECT my_writing_func()`，又会把合法的 `CREATE TRIGGER … BEGIN … END` 判成非法——
**有孔洞的闸门 + 拦死合法用法 = 负资产**。

三条方法论：**Agent-First**（输出给机器吃）、**Library-First**（不自研客户端）、
**Spec-Driven**（规格 → 契约测试 → 实现，文档与代码冲突先改文档）。
借鉴而不重造：完整客户端语义学 psql / sqlite3，结构化输出与子命令树学 kubectl / gh，
进程插件握手学 go-plugin（细节见 AGENTS.md §2.4）。

---

## 架构

```
┌─────────┐   stdout（单行 JSON 信封）   ┌──────────────┐   net/rpc / yamux   ┌────────────────────┐
│  Agent  │ ──────────────────────────▶ │   loom 宿主   │ ──────────────────▶ │ loom-plugin-<k>-<d> │
│(LLM/脚本)│ ◀────────────────────────── │   零协议库    │                     │  子进程 + manifest  │
└─────────┘                             └──────────────┘                     └────────────────────┘
```

- **进程隔离**：每 instance 一进程，崩溃不传染；请求带实例标识与截止时间，可软取消。
- **宿主零协议库**：`cmd/loom` + `internal/*` 不 import go-plugin / gRPC / protobuf；协议库只出现在 `sdk/plugin`。
- **能力自述**：能力、入参 schema（`config_schemas`）与出参 schema（`output_schemas`）均由 manifest 声明，缺失即拒绝加载（fail-closed）；命令树与出参 schema 由 manifest 动态生成。
- **诊断干净**：正常路径 stderr 为空，插件内部调试日志已静默。

---

## 当前能力

宿主命令面：

| 命令 | 说明 |
|---|---|
| `db` | `query`（返回结果集）/ `write`（返回受影响行数）/ `schema`（表/视图 + 列定义）；插件可在 kind 内追加（如 `db-redis` 的 `scan` / `pipeline`） |
| `mq` | `consume` / `publish`（Kafka 另有 `partitions` / `offsets` / `groups`：组清单、组状态与成员分配、逐分区 committed/last/lag） |
| `file` | `list` / `open` / `write` / `delete` / `stat` / `rename` / `mkdir` / `chmod` |
| `plugin` | `list` / `show` / `init` / `build` / `install` / `uninstall`（生态工具，04 §7） |
| `schema` | 能力自省（JSON Schema 合成） |
| `status` | 实例与插件状态 |
| `audit` | 审计检索、哈希链校验与整链导出（`list` / `verify` / `export`） |
| `config` `init` `doctor` `version` `echo` | 配置 / 初始化 / 自检 / 版本 / 链路测试 |

> `db query` 与 `db write` 的区别是**结果形态**（`columns+rows` vs `affected`），不是权限。
> 两者都能执行驱动支持的任何语句；能写与否由数据库账号决定。

插件能力（全部为真实客户端，生产路径无本地替代后端）：

| 能力 | 插件 | 引擎 | 状态 |
|---|---|---|---|
| `db.*` | `db-file` | `modernc.org/sqlite`（纯 Go，CGO=0） | ✅ 端到端实测：CRUD / DDL / 触发器体复合语句 / 多语句 / 错误保真 |
| `db.*` | `db-postgres` | `jackc/pgx/v5`（simple protocol，与 psql 一致） | ✅ 真实 Neon 端到端实测：CRUD / DDL / 多语句 affected 累加 / 事务回滚 / 列自省 / 错误保真（见 §免费云端实例） |
| `db.*` | `db-mysql` | `go-sql-driver/mysql`（官方） | ✅ CI `e2e-backends`（真实 mysql:8.0 容器）：连 / 读 / 写 / 错误原文 / 协议契约；`multiStatements` + `AllRowsAffected` 逐句累加有单测（09 §8.18） |
| `db.*` | `db-oracle` | `sijms/go-ora`（纯 Go、免 CGO、免 Instant Client） | ✅ **真实服务端闭环**：CI `e2e-oracle` 用真 `gvenzl/oracle-free` 容器跑通（run `46425102003`，11 job 全绿；无需授权凭据，09 §8.33） |
| `db.*` | `db-redis` | `redis/go-redis/v9`（官方） | ✅ CI `e2e-backends`（真 `redis:7`）：最小闭环 + 完整客户端口径 `acceptance-db.sh redis`（18 项断言，09 §8.36） |
| `db.*` | `db-mongo` | `go.mongodb.org/mongo-driver/v2`（官方） | ✅ CI `e2e-backends`（真 `mongo:7`，`docker run` 起以便传容器命令）+ 本机 `mongod 7.0.14 --auth`：`acceptance-mongo.sh` **31 PASS / 0 FAIL / 0 SKIP**（run `47629409972`，15 job 全绿；含 `failCommand` failpoint 造出的 TIMEOUT=6）；出参是 `documents` / `affected`，不是 `columns+rows`（ADR-081，09 §8.54、§8.56） |
| `mq.*` | `mq-kafka` | `segmentio/kafka-go` | ✅ CI `e2e-mq`（真实 Kafka KRaft）：发布 → 回环消费（base64 逐字对账）→ partitions / offsets → 错误原文 → 协议契约（09 §8.28）；另由 `e2e-mq-security` 在真 `SASL_SSL` 监听上验证 PLAIN / SCRAM（证书现生成）+ 缺 CA、错密码、机制串用三类失败原文（09 §8.38） |
| `mq.*` | `mq-mqtt` | `eclipse/paho.mqtt.golang`（官方） | ✅ CI `e2e-mq`（真实 Mosquitto）：retained 发布 → 回读 → 错误原文 → 协议契约；无 offset 语义如实退化为观测游标（09 §8.28）；另由 `e2e-mq-security` 验证 `username/password` 与匿名被拒（09 §8.38） |
| `file.*` | `file-sftp` | `pkg/sftp` + `x/crypto/ssh` | ✅ 进程内真实 SSH+SFTP 单测（读写列删 / 截断 / root 越界 / host key pinning）+ CI `e2e-file`（atmoz/sftp 真 sshd）：三次真跑，run `46401497119` 十 job 全绿，并揪出路径语义 bug（`file-sftp` 0.2.1，09 §8.31） |
| `http.*` | `http:raw` | 标准库 `net/http`（ADR-059） | ✅ CI `e2e-http`（`STRICT=1` 真跑）：`PASS: 14 / SKIP: 0 / N/A: 1`；另用公网真服务验认证与传输（Duende 的 `client_credentials` 令牌端点 + httpbingo 回显，09「HTTP OAuth2 真实验证」，ADR-065）；只属于具体产品的协议前置（Jenkins crumb / Nexus EULA / 401 语义）见 ADR-067 |
| `echo.*` | `echo` | — | ✅ 链路 / golden / 混沌（stdout 污染 → `PLUGIN_CRASHED`） |
| `cache.*` | `cache-memory` | 进程内 KV（无外部依赖） | ✅ 首个非 db/mq/file 生态 kind，端到端实证「新 kind 接入无需改宿主/SDK」（ADR-041 元驱动）；换 Redis 后端仅改本插件。**注意语义**：loom 每次调用起独立进程（ADR-010），所以 `set` 之后另起一次 `get` 必然 `found:false`——它是扩展模型实证件，不是可用的缓存客户端（09 §8.49） |

> **状态列只是指针，不是事实源。** 判定依据只有两处：`docs/09` 的实跑记录（§5 / §8.x）与
> `.github/workflows/ci.yml` 里对应 e2e job 的存在性——两者由 `internal/cli` 的
> `TestDocsBackendStatus` 机械对齐（09 §8.32）。本表与 `docs/09` 冲突时，以 09 为准并回改本表。

**result 的形状由 `loom schema` 自己交代**，而且是同一份定义生成的（不是两份人工维护的文档）：

```powershell
.\loom.exe schema db.write     # → {"output":{"properties":{"affected":{"type":"integer"}},"required":["affected"]}, ...}
.\loom.exe schema file.open    # → {"output":{"properties":{"data":{"type":"string","contentEncoding":"base64"}, ...
```

两条硬规则，agent 侧照做即可：

- **数组恒为 `[]`**，永不是 `null`；
- **二进制恒为 base64**（`file.open.data`、`mq.consume.messages[].key|value` 是 base64 **字符串**；`db.query` 行里的二进制值是 `{"$b64":"…"}` **对象**，与入参 `params` 同构）——把任意字节当文本直出会静默损坏成 U+FFFD，所以不做。


---

## 安装（发布产物）

每个 release 提供 `loom-<version>-<os>-<arch>.tar.gz`：**宿主 + 全部第一方插件**打进同一个包，另有 `SHA256SUMS.txt`。当前版本见 [Releases · v0.5.2](https://github.com/waylondev/loom/releases/tag/v0.5.2)。

```bash
tar -xzf loom-0.5.2-linux-amd64.tar.gz        # Windows 用 tar -xzf 亦可（Win10+ 自带 tar）
sudo install loom /usr/local/bin/loom          # 或放进 ~/.local/bin
mkdir -p ~/.loom/plugins && cp plugins/* ~/.loom/plugins/
loom init                                      # 生成 $LOOM_HOME/config.yaml 骨架 + plugins/
loom version && loom status                    # 版本 / 注册状态（JSON 信封）
```

包内 `INSTALL.txt` 是同一条路径的离线副本。宿主是**纯净版**：不含任何协议实现，能力全部来自 `plugins/`。

从源码构建：`make release`（当前平台）或 `bash scripts/release-package.sh 0.5.2 linux arm64`。

---

## 快速开始（Hello, DB）

```powershell
$env:CGO_ENABLED='0'; $env:GOPROXY='https://goproxy.cn,direct'

# 1. 构建宿主（纯净版，不含任何插件）
go build -ldflags="-s -w" -o loom.exe ./cmd/loom

# 2. 初始化主目录：生成 config.yaml 骨架 + plugins/ 目录
.\loom.exe init

# 3. 构建一个驱动插件（每个插件是独立 module），放进插件目录
cd plugins/db-file; go build -o ..\..\loom-plugin-db-file.exe .; cd ..\..
Move-Item loom-plugin-db-file.exe $env:LOOM_HOME\plugins\   # 未设 LOOM_HOME 时默认 ~\.loom\plugins\
```

写配置 —— 规范形态是 `kind:driver`（`$LOOM_HOME/config.yaml`）：

```yaml
version: 1
instances:
  app:
    plugin: "db:file"
    config:
      dsn: "C:/demo/app.db"
```

```powershell
# 4. 建表（库文件不存在会自动创建，与 sqlite3 CLI 一致）
.\loom.exe db write  --instance app --sql "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)"

# 5. 插入 / 查询
.\loom.exe db write  --instance app --sql "INSERT INTO t (v) VALUES ('a'), ('b')"
.\loom.exe db query  --instance app --sql "SELECT * FROM t"
.\loom.exe db schema --instance app

# 6. 驱动支持什么就能做什么：多语句、触发器、显式事务
.\loom.exe db write --instance app --sql "CREATE TRIGGER trg AFTER INSERT ON t BEGIN UPDATE t SET v='touched' WHERE id=NEW.id; END"
.\loom.exe db write --instance app --sql "BEGIN; INSERT INTO t (v) VALUES ('c'); COMMIT"
```

> **没有策略文件，也没有只读开关。** 想只读，就给 loom 一个只读账号（SQLite 用文件权限 /
> `PRAGMA query_only`，PG 用只读角色或 `default_transaction_read_only`，Redis 用 ACL）——
> 这是唯一权威、也最完整的授权点。

---

## 用免费云端实例验证（无需本机装中间件）

本机没有 Docker / 数据库时，可以用各家免费额度把真实链路跑通。下表按**当前插件的实际能力**给出结论，
不是"厂商有免费版"的清单：

| 目标 | 免费方案（公开可注册） | loom 现在能直连吗 | 说明 |
|---|---|---|---|
| SQLite | 无需服务，本地文件 | ✅ **完整验证** | `dsn: "C:/demo/app.db"`；`scripts/acceptance-db.sh sqlite` 全绿 |
| PostgreSQL | Neon（免账号免卡，见下）、Supabase、Aiven for PostgreSQL | ✅ **已实测** | 走标准 `postgres://…?sslmode=require`，pgx 原生支持 TLS；CRUD/DDL/事务/列自省/多语句/错误保真全过 |
| Redis | Upstash、Redis Cloud Free、Aiven for Valkey | ✅ **可用** | Upstash 给的是 `rediss://`（TLS），插件已支持 `rediss://` |
| Kafka | Aiven Kafka Free（免卡）、Confluent Cloud（需卡）、Redpanda | ✅ **已实测（PLAINTEXT + SASL_SSL）** | CI `e2e-mq` 跑通真 KRaft broker（09 §8.28）；CI `e2e-mq-security` 在同一 broker 的 **`SASL_SSL` 监听**上跑通 TLS + PLAIN + SCRAM-SHA-256，并断言三类失败（缺 `tls_ca`、错密码、SCRAM 用户串用 PLAIN）都是原文（09 §8.38）；**厂商托管实例未接**（无免费账号，09 §7 #8） |
| MySQL | Aiven MySQL、Oracle MySQL HeatWave Always Free、db4free.net | ✅ **已实测（容器）** | `go-sql-driver/mysql`，DSN 需 `multiStatements=true`（插件自动追加）；CI `e2e-backends` 跑通 mysql:8.0（09 §8.18） |
| Oracle | OCI Always Free Autonomous Database（2 实例 / 每实例 20GB） | ✅ **已实现** | `go-ora`（纯 Go 免 CGO），DSN `oracle://user:pass@host:1521/service`；CI `e2e-oracle` 用 `gvenzl/oracle-free:23-slim` 真跑绿（`46425102003`，09 §8.33） |
| MQTT | HiveMQ Cloud Free、EMQX Cloud Free、Mosquitto（自建） | ✅ **已实测** | `paho.mqtt.golang`，broker `tcp://host:1883` 或 `ssl://host:8883`；CI `e2e-mq` 跑通真 Mosquitto（09 §8.28）；无 offset 语义，游标退化为观测值 |
| SFTP | 任意 Linux 主机 / 容器 | ✅ **可用** | `pkg/sftp`，已在进程内起真实 SSH 服务端验证 |

PG 与 Redis 的配置形态：

```yaml
instances:
  pg:
    plugin: "db:postgres"
    config:
      dsn: "postgres://user:pass@ep-xxx.ap-southeast-1.aws.neon.tech/neondb?sslmode=require"
  cache:
    plugin: "db:redis"
    config:
      dsn: "rediss://default:pass@xxx.upstash.io:6379"
  # 企业自建 CA + 三分片 TLS 集群（ADR-062）：
  cache-cluster:
    plugin: "db:redis"
    config:
      dsn: "rediss://app:pass@10.0.0.1:7000,10.0.0.2:7000,10.0.0.3:7000/0"
      cluster: true
      tls: true
      tls_ca: "C:/certs/company-ca.pem"   # 不给就只认系统信任库；联调可用 tls: skip-verify
```

> Redis 连接参数：`tls`（`true`/`false`/`skip-verify`，与 Kafka 同名同义）、`tls_ca`（PEM 路径）、
> `tls_cert` + `tls_key`（客户端证书，服务端 `tls-auth-clients yes` 时成对给，只给一半报 `BAD_ARGUMENT`）、
> `cluster`（多地址 DSN + `cluster: true`）。集群账号需要 `+cluster` 权限，否则建拓扑时就报
> `NOPERM`；**集群客户端的最小 ACL 是 `+@read +cluster +ping`**（`CLUSTER SHARDS` 与握手 `PING` 都要），
> 且 **ACL 是 per-node 配置、不随集群传播**，每个节点都得 `ACL SETUSER`，否则表现为随机的 `WRONGPASS`；
> 集群下 `db.scan` 按分片遍历：把上一批的 `next_node`/`next_cursor` 原样回填到 `--node`/`--cursor` 即可，
> `done` 只在最后一个分片扫完时为真（不需要自己判断"cursor 归零就换分片"）；
> `db.schema` 在集群上逐主节点取键、并集后按名字排序（全库口径，与单机一致）。

> `config` 下的键**原样平铺成插件的 `ConnConfig.Params`**，不要写成 `config.params` 再嵌套一层
> （插件只会看到一个叫 `params` 的 JSON 字符串）。`root` 是例外：它写在**实例级**（`root:` 与
> `plugin:` 同级），既是 pathroot 边界，也是 file 类连接的默认寻址。SFTP 这类多参驱动按
> `host / port / user / password`（或 `private_key`）平铺，密码建议走 `credentials:` 引用。

凭据不要写进配置文件，用引用（解析后只留在宿主，不进插件环境）：

```yaml
    credentials:
      dsn: "env:NEON_DSN"          # 或 file:~/.secrets/neon（要求 0600）、keyring:neon
```

```powershell
$env:NEON_DSN='postgres://...'
.\loom.exe db schema --instance pg
.\loom.exe db query  --instance pg --sql "SELECT version()"
REDIS_DSN=rediss://... bash scripts/acceptance-db.sh redis
```

> **最快领一个真实 PG**：Neon 的 Claimable Neon 可**不开账号、不给信用卡**，一条调用即得真实 Postgres 连接串（72 小时有效，期间 100MB 存储）。用 CLI：
>
> ```bash
> npm i -g neonctl
> neon claim create --env-pull      # 把连接串写进 .env
> ```
>
> 或 agent 直接走 HTTP API（`POST https://claimable.neon.tech/v1/agent/identity`，匿名注册→换 token→取
> `database_url`，见 Neon 官方 `neon.com/auth.md`）。想长期保留时用返回的 claim 链接登录认领，限额随之解除。
> 本项目已用此法对 `db-postgres` 跑通真实端到端（`SELECT version()`→PostgreSQL 17，CRUD/DDL/事务回滚/列自省/多语句
> affected/错误保真全过）。

Kafka 的 `SASL_SSL` 形态配置示例（自建 broker 与厂商托管实例用同一套 config 键；协议形态已由 CI `e2e-mq-security` 真跑，09 §8.38）：

```yaml
instances:
  events:
    plugin: "mq:kafka"
    config:
      brokers: "xxx.aivencloud.com:12345"
      group: "loom-agent"
      sasl_mechanism: "scram-sha-512"   # plain / scram-sha-256 / scram-sha-512
      sasl_user: "avnadmin"
      tls: "true"                        # true / skip-verify（自签联调）/ false
      # tls_ca: "C:/certs/ca.pem"        # 私有 CA 时指定
    credentials:
      sasl_password: "env:KAFKA_PASSWORD"
```

```powershell
$env:KAFKA_PASSWORD='...'
.\loom.exe mq publish --instance events --topic demo --value '{"hello":"kafka"}'
.\loom.exe mq consume --instance events --topic demo --max-messages 5
```

> **消息流续读**：`mq consume` 单次 `--max-messages`（≤1000）不是能力上界——位置由你入参决定、loom 透传。
> 给 `--group g` 走 broker 组位置（消费后提交），给 `--offset n` 走显式绝对起点；信封回 `"next_offset"`，
> 把上一批的 `next_offset` 作为下一次的 `--offset` 即可把长流翻页取完。
>
> **组消费的启动延迟**：新组首次分配要等 broker 的 `group.initial.rebalance.delay.ms`（默认 3000），
> 实测首次读到消息在 ~4s。`--wait` 小于该窗口会出现"有消息但这次没读到"——把 `--wait` 放到 10s 以上。
> **看组、看积压**：`mq groups`（列组）/ `mq groups --group g`（状态、成员分配、逐分区 `committed`/`last`/`lag`）。
> `lag` 在"该分区从未提交"时为 `null`：组会按 `auto.offset.reset` 从最早或最晚开始，报 0 或报全额都是假数。
> 出参 `offsets` **按 topic 的真实分区逐行出**：从未提交的分区是 `committed:-1` / `lag:null`（不是「没有这一行」），`total_lag` 只累加已知的 lag。
> `mq offsets` 的 `available` = `last - first`（末 offset 是下一次写入位置，不含）。
> **大文件读取**：`file open` 单块上限 16 MiB，但不是能力上界——用 `--offset` 翻页即可读完任意大小文件。
> 未读完时信封带 `"trunc": true`，以 `offset + len(data)` 作为下一次的 `--offset`。

---

## HTTP 实例配置（`http:raw`，ADR-059 / ADR-065）

```yaml
instances:
  jira:
    plugin: "http:raw"
    config:
      base_url: "https://your-domain.atlassian.net"
      auth: "basic"                     # none / basic / bearer / header / query / oauth2
      username: "bot@example.com"
      headers: '{"Accept":"application/json"}'   # instance 级默认头（JSON 字符串）
    credentials:
      password: "env:JIRA_TOKEN"        # API token 放凭据，不写明文

  saas:
    plugin: "http:raw"
    config:
      base_url: "https://api.vendor.com"
      auth: "oauth2"                    # client_credentials
      token_url: "https://auth.vendor.com/oauth/token"
      client_id: "svc-account"
      scope: "read:things write:things"
      client_auth: "basic"              # basic（client_secret_basic，默认 body）
      token_params: '{"audience":"https://api.vendor.com"}'  # 附加表单字段（Auth0/SAP 等）
    credentials:
      client_secret: "env:VENDOR_SECRET"
```

| 键 | 作用 |
|---|---|
| `auth` | `none` / `basic` / `bearer` / `header`（自定义头，`header_name`，默认 `X-Api-Key`）/ `query`（`query_name`，默认 `api_key`）/ `oauth2` |
| `oauth2` 族 | `token_url`（必填）、`client_id` + `client_secret`（必填）、`scope`、`audience`、`client_auth`=`body`\|`basic`、`token_params`（任意附加表单字段） |
| `headers` / `query` | instance 级默认请求头与查询参数（JSON 字符串），逐请求入参优先 |
| `preflight` | `jenkins-crumb`：写请求前先取 CSRF crumb（进程内缓存） |
| 网络 | `proxy`=`none`\|`off`\|`direct`\|URL（`http`/`https`/`socks5`）、`ca_file`、`client_cert`+`client_key`（mTLS）、`insecure` |

> **令牌缓存在进程内**：loom 一次调用一个进程（无隐藏状态），所以 `oauth2` 的 access_token 不会跨两次
> CLI 调用复用——每次调用都会各取一次令牌（实测一次多 ~2.3s）。401 时作废并**只重取+重发各一次**，
> 不会无限重试。**这是刻意如此**：loom 的 CLI 就是"一次命令一个进程"，不提供常驻会话/守护进程——跨调用摊薄令牌、连接、reader 都不属于 loom 的职责。需要复用长期凭据时，由调用方自己持有令牌并走 `auth: bearer`（`token: "env:XXX"`），刷新节奏归调用方。
>
> **4xx/5xx 是数据**：`status` 照实返回、`ok:true`，4xx 不转成错误——Nexus/Confluence 常用 401/404
> 遮掩未授权，把状态码当异常会让这类系统永远调不通。

---

## 错误语义

`error.code` 表达类别，`error.message` 是**目标系统的原始报错**（不包装、不改写）：

| code | 含义 | exit |
|---|---|---|
| `BAD_ARGUMENT` | 参数形状不对（空 `--sql`、超 `--timeout` 上限、入参越出声明区间、拼错能力名、多余位置参数、`--output` 非 json） | 2 |
| `UNKNOWN_INSTANCE` | 实例未配置 | 2 |
| `CONFIG_INVALID` | 配置文件读不出来/解析失败（命令树为空，别当成"命令不存在"） | 2 |
| `PATH_VIOLATION` | 路径逃出 instance root | 3 |
| `PLUGIN_UNAVAILABLE` / `SERVICE_NOT_AVAILABLE` | 插件缺失 / 能力未声明 | 4 |
| `CREDENTIAL_NOT_FOUND` | 凭据引用解析失败（fail-closed，不降级） | 4 |
| `CONNECT_FAILED` | 连不上目标系统、凭据不对，或目标系统**暂时没就绪**（如 Kafka `[15]/[16]` 协调器未就绪）——重试有意义 | 5 |
| `TIMEOUT` | 超过命令超时 | 6 |
| `AUTHORIZATION_FAILED` | 连上了、认证过了，但目标系统不许这个身份做这件事（重试没用，换身份才有用） | 7 |
| `GENERIC` | 目标系统自身的错误（语法、语义、约束…，如 Kafka `[3]` topic 不存在），看 message 原文 | 1 |

```json
{"envelope_version":1,"ok":false,"command":"db.write","instance":"app","plugin":"db-file","result":null,
 "warnings":[],"error":{"code":"GENERIC","message":"SQL logic error: no such table: nope (1)"},
 "metrics":{"duration_ms":5},"exit_code":1}
```

### 写错了就报错，不替你猜（ADR-074）

宿主对调用方输入**只有一处改写**：`file.*` 的路径按 instance `root` 归一化（越界即 `PATH_VIOLATION`）。其余写错一律 `BAD_ARGUMENT`，不会"看起来成功"：

| 你可能这么写 | 结果 |
|---|---|
| `loom db qury -i app --sql …`（拼错） | exit 2，message 带 `unknown command "qury" for "loom db"（可用: pipeline query scan schema write）` |
| `loom db query -i app "select 1"`（位置参数） | exit 2——入参只从 flag 来，位置参数不会被猜成 SQL |
| `--output yaml` | exit 2（本版本只有 json） |
| `--timeout 999s` / `--timeout abc` | exit 2（不静默截断成 300s、不静默回落 30s） |
| `mq consume --max-messages 5000`（声明 `[1,1000]`） | exit 2，`超出声明范围 [1,1000]`——以前会被静默换成 10 条 |

区间与枚举都来自插件 `manifest` 的 `config_schemas`：插件声明什么，宿主就只拦什么。

---

## 目录结构

```
├─ cmd/loom        宿主入口（唯一可执行门面）
├─ internal/       宿主：registry / runtime / envelope / audit / credentials / config / pathroot
├─ sdk/            client（宿主调用面）+ plugin（插件服务端）+ testing（mock host）+ types（唯一共享类型面）
├─ plugins/        驱动插件，每个独立 module（db-file / db-postgres / db-mysql / db-oracle / db-redis / db-mongo / mq-kafka / mq-mqtt / file-sftp / http / cache-memory / echo）
├─ docs/           设计文档与决策记录（ADR）
├─ scripts/        验收脚本（acceptance-db.sh）
└─ testdata/golden JSON golden 基线
```

---

## 构建 / 测试 / 门禁

```powershell
$env:GOPROXY='https://goproxy.cn,direct'

gofmt -l .                 # 必须为空
go vet ./...
go test ./...              # 宿主全部包（含出参契约：schema 声明 == 真实 result）
# 每个插件是独立 module，需各自执行：
cd plugins/db-file; go test ./...; cd ..\..
# （db-postgres / db-redis / mq-kafka / file-sftp / echo 同理）

# 薄宿主门禁（依赖方向，不是体积）
bash scripts/check-host-deps.sh       # 宿主 go.mod 直接依赖白名单（能力必须长在插件里）
$env:CGO_ENABLED='0'; go build -ldflags="-s -w" -o loom.exe ./cmd/loom
(Get-Item loom.exe).Length / 1MB      # 体积只记录不设门禁（ADR-085：宿主用官方 go-plugin 客户端）

# 完整客户端验收
bash scripts/acceptance-db.sh sqlite
REDIS_DSN=redis://127.0.0.1:6379/0 bash scripts/acceptance-db.sh redis
```

CI（`.github/workflows/ci.yml`）：三平台 build + vet + test + 依赖方向门禁 + golden，另有 `lint`（gofmt + govulncheck）与 `fuzz-smoke`。本地统一入口：[Taskfile.yml](Taskfile.yml) / [Makefile](Makefile)。

---

## 里程碑

| 里程碑 | 内容 | 状态 |
|---|---|---|
| **M1** | 宿主骨架 + SDK + echo 插件 + 信封（draft-07 schema / status 生命周期 / Taskfile / CI） | ✅ |
| **M2** | 完整 DB 客户端能力：db-file + db-redis + 错误保真 + 信封纪律 | ✅ |
| **M3** | 第一方驱动：db-postgres / db-mysql / db-oracle / db-redis / mq-kafka / mq-mqtt / file-sftp | ✅（PG Neon / MySQL+Redis 容器 / Kafka+MQTT 真 broker / SFTP 真 sshd 均已有真实闭环；Oracle 也已真跑绿（`e2e-oracle`，run `46425102003`），见 09 §5） |
| **M4** | 生态工具：`loom plugin init/build/install/uninstall` + sdk/testing mock host + SHA-256 完整性校验 + plugin-guide | ✅ |
| **M5** | 凭据 / 审计闭环 | ✅ 凭据 provider 链 + 审计 6 事件接线（`boundary_deny`/`write_invoke`/`write_result`/`credential_load`/`invoke`/`invoke_result`，ADR-054）+ 脱敏 + 哈希链 verify |

> 验收报告：[docs/09-acceptance.md](docs/09-acceptance.md)。

---

## 兼容目标

单一插件系统接入 **oracle / postgresql / redis / mysql / oceanbase / kafka / mqtt / sftp** 等协议。
路径一致：每个目标 = 一个 `loom-plugin-<kind>-<driver>` 独立 module + manifest 自述能力与入参 schema，
**宿主零改动**。

---

## 文档与契约

- **工程契约（必读，自足）**：[AGENTS.md](AGENTS.md) —— 设计理念、三条方法论、不变量、依赖规则、代码品味、门禁。
- **设计与决策记录**：[docs/README.md](docs/README.md)

## 许可证

**Apache-2.0**，见 [LICENSE](LICENSE)。可以自由用于商业项目、修改与再分发，只需保留版权与许可声明。

依赖侧无 GPL/AGPL：cobra(MIT)、yaml.v3(MIT+Apache-2.0)、yamux(MPL-2.0)、go-keyring(MIT)、modernc-sqlite(BSD-3-Clause)、pgx/v5(MIT)、go-redis/v9(BSD-2-Clause)、kafka-go(MIT)、pkg/sftp(BSD-2-Clause)、x/crypto(BSD-3-Clause)（逐项列在 07 §1）。

> 注意 MPL-2.0（yamux）是**文件级** copyleft：修改 `yamux` 自身源码需开源改动文件，把 loom 用在自己的产品里不受影响。
