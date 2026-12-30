# loom

[![ci](https://github.com/waylondev/loom/actions/workflows/ci.yml/badge.svg)](https://github.com/waylondev/loom/actions/workflows/ci.yml)
[![license](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
![go](https://img.shields.io/badge/go-1.26%2B-00ADD8.svg)

**Agent-First、插件化的协议 CLI** —— 一个薄 Go 宿主 + 子进程插件，把 DB / MQ / 文件 / HTTP 等异构协议
编织成 agent 可直接消费的**单一 JSON 信封**。

```json
{"envelope_version":1,"ok":true,"command":"db.query","instance":"app","plugin":"db-file",
 "result":{"columns":["id","name"],"rows":[[1,"zara"]]},"warnings":[],
 "error":null,"metrics":{"duration_ms":3},"exit_code":0}
```

Agent 不需要理解任何方言：只发一条命令、只解析一个信封、只看 `exit_code` 与 `error.code` 决策。

## 真实终端录屏

[![真实终端录屏：一份 OpenAPI spec 长出的命令树，真打 petstore3](assets/demo/03-real-call.webp)](assets/demo/loom-demo.mp4)

上面这张图点开就是 56 秒录屏（`assets/demo/loom-demo.mp4`）：真敲命令、真发网络，
对端是公开的 petstore3 与 httpbin。画面来自 pty 里 bash + loom 的真实输出，没有画界面、没有剪接假数据。
宣传页（[index.html](index.html)）里有同一段录屏与逐功能截图。
录制脚本是 [scripts/record-demo.py](scripts/record-demo.py)（pty + pyte + ffmpeg），可以自己重录一遍对账。

---

## 它解决什么

Agent 要读数据库、取消息、拉文件，而每个协议都有自己的一套方言、认证与错误语义。
loom 把协议适配切成**独立进程插件**，宿主只保留三件事：

> **发现插件 → 转发请求 → 输出信封**

于是：新增一个数据库 = 新增一个插件，**宿主代码零改动**；插件崩溃不拖垮宿主；agent 永远只见一种输出形状。

**loom 不替你做决定。** 它不做"这条 SQL 是不是好主意"的判断，也不维护语句白名单——
那是数据库账号（GRANT / RLS / 只读副本）、消息 ACL、SFTP chroot 的职责。
loom 只保证：**你说什么，就完整送到目标系统；返回什么，就原样交给你。**

```
┌─────────┐   stdout（单行 JSON 信封）   ┌──────────────┐   net/rpc / yamux   ┌────────────────────┐
│  Agent  │ ──────────────────────────▶ │   loom 宿主   │ ──────────────────▶ │ loom-plugin-<k>-<d> │
│(LLM/脚本)│ ◀────────────────────────── │   零协议库    │                     │  子进程 + manifest  │
└─────────┘                             └──────────────┘                     └────────────────────┘
```

---

## 快速开始

```bash
# 1) 装（推荐：下载 → 校验 sha256 → 宿主进 PATH 目录、插件进 ~/.loom/plugins）
curl -fsSL https://raw.githubusercontent.com/waylondev/loom/main/install.sh | sh
#    离线/指定版本：sh install.sh --from loom-0.7.0-linux-amd64.tar.gz --dir ~/.local/bin
#    手工：tar -xzf loom-<version>-<os>-<arch>.tar.gz && cp plugins/* ~/.loom/plugins/
loom init && loom version

# 2) 从源码：宿主是纯净版，不含任何协议实现
go build -ldflags="-s -w" -o loom.exe ./cmd/loom
```

接一个新系统：一条命令写声明、存密钥、自检连接，之后所有调用复用它。

```bash
printf '%s' "$PGPASS" | loom login prod-pg --plugin db:postgres \
  --set dsn=postgres://app@db.internal:5432/app --secret password
loom db query -i prod-pg --sql 'select 1'     # 不再给连接参数
```

密钥只从标准输入读（不走 argv、不回显），默认进系统钥匙串，`--secret-store file` 时落 0600 文件；
`--probe db.query --probe-arg sql='select 1'` 可在登录时就真查一次。手写 config 的注释与顺序不动。

一份 spec 接入一个 HTTP API 也是同一条命令：

```bash
loom-plugin-http-raw spec --file api.json --yaml > caps.yaml   # 生成声明（stderr 给出 spec_sha256）
loom login myapi --plugin http:raw --set base_url=https://api.example.com \
  --attach spec=api.json --capabilities caps.yaml               # 拷进 --home 并在实例里留引用
loom http list-pets -i myapi --dry-run                          # 业务命令已经长出来
```

需要**人在浏览器里同意一次**的系统（Jira / Confluence / GitLab …）走授权码，也是声明式的：

```bash
loom http auth -i jira-ac --action start     # → authorize_url（PKCE + state，可直接打开）
loom http auth -i jira-ac --action finish    # 等本机回调；浏览器不在本机就 --code <粘贴码>
loom http get -i jira-ac --path /rest/api/2/myself   # 之后照常调用；过期不会偷偷续（exit 7）
```

也可以直接手写实例（`$LOOM_HOME/config.yaml`，规范形态是 `kind:driver`）：

```yaml
version: 1
instances:
  app:
    plugin: "db:file"
    config:
      dsn: "C:/demo/app.db"
```

```bash
loom db write --instance app --sql "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)"
loom db write --instance app --sql "INSERT INTO t (v) VALUES ('a'), ('b')"
loom db query --instance app --sql "SELECT * FROM t"     # 信封里是 columns + rows
loom schema  db.write                                     # 出参形状由插件 manifest 自述
```

> 没有策略文件，也没有只读开关。想只读，就给 loom 一个只读账号——这是唯一权威、也最完整的授权点。

细节都在文档里：[安装与配置](docs/11-getting-started.md) · [各驱动配置](docs/12-connectors.md)。

---

## 命令面

| 命令 | 说明 |
|---|---|
| `db` | `query`（结果集）/ `write`（受影响行数）/ `schema`（表 + 列定义）；插件可在 kind 内追加（如 `db-redis` 的 `scan` / `pipeline`） |
| `mq` | `consume` / `publish`；Kafka 另有 `partitions` / `offsets` / `groups` |
| `file` | `list` / `open` / `write` / `delete` / `stat` / `rename` / `mkdir` / `chmod` |
| `http` | `get` / `send`（任意方法；4xx/5xx 是数据，不是错误）；**外加一份 OpenAPI/Swagger spec 派生出来的业务命令**（见下） |
| `plugin` | `list` / `show` / `init` / `build` / `install` / `uninstall` |
| `login` | `<id>`：把一个新系统接进来（写实例声明 + 存密钥 + 连接自检，一条命令） |
| `schema` `status` `audit` `config` `init` `doctor` `version` `echo` | 自省 / 状态 / 审计 / 配置 / 自检；`status --check` 真的连一遍每个实例（只读） |

> `db query` 与 `db write` 的区别是**结果形态**（`columns+rows` vs `affected`），不是权限。

---

## 插件

每个目标 = 一个独立 module + 一份自述 manifest；生产路径全部是真实客户端，没有本地替代后端。
状态列只作指针，**判定依据是 [docs/09](docs/09-acceptance.md) 的实跑记录与 `ci.yml` 里的 e2e job**。

| 能力 | 插件 | 引擎 | 状态 |
|---|---|---|---|
| `db.*` | `db-file` | `modernc.org/sqlite`（纯 Go） | ✅ CRUD / DDL / 触发器 / 错误保真 |
| `db.*` | `db-postgres` | `jackc/pgx/v5` | ✅ 真实 Neon 端到端 |
| `db.*` | `db-mysql` | `go-sql-driver/mysql` | ✅ `e2e-backends`（真 mysql:8.0） |
| `db.*` | `db-oracle` | `sijms/go-ora`（免 CGO） | ✅ `e2e-oracle`（真 oracle-free 容器） |
| `db.*` | `db-redis` | `redis/go-redis/v9` | ✅ `e2e-backends`（真 redis:7） |
| `db.*` | `db-mongo` | `mongo-driver/v2` | ✅ 真 mongo:7（31 PASS，出参是 `documents`） |
| `mq.*` | `mq-kafka` | `segmentio/kafka-go` | ✅ `e2e-mq` + `e2e-mq-security`（SASL_SSL） |
| `mq.*` | `mq-mqtt` | `paho.mqtt.golang` | ✅ `e2e-mq` + `e2e-mq-security`（凭据） |
| `file.*` | `file-sftp` | `pkg/sftp` + `x/crypto/ssh` | ✅ `e2e-file`（真 sshd） |
| `http.*` | `http:raw` | `net/http` | ✅ `e2e-http`（26 PASS / 1 N/A）；一份 spec 派生能力面 ✅ `e2e-http-openapi`（34 条断言）；OAuth2 授权码 ✅ `acceptance-http-authcode`（38 PASS） |
| `grpc.*` | `grpc:raw` | `google.golang.org/grpc` | ✅ `e2e-grpc-declarative`（33 条断言：反射/描述符集 → 声明 → 命令） |
| `echo.*` | `echo` | — | ✅ 链路 / golden / 混沌 |
| `cache.*` | `cache-memory` | 进程内 KV | ✅ 新 kind 接入无需改宿主（非可用缓存客户端，见 09 §8.49） |

自检还能加一档：`loom doctor --check-spec` 只算 `config.spec` 的 sha256 与 `config.spec_sha256` 是否一致（不解析 spec），把"声明与 spec 漂移"从调用期提前到自检期——读数见 `docs/09` §8.116。

度量（可重跑的对账，不是打分）：`bash scripts/bench-agent-surface.sh` —— 与 `curl`/`curl+jq` 在同一真对端上比“发现要读多少字节 / 404 是数据还是错误 / 连不上有没有错误码”，读数见 `docs/09` §8.115。

### 一份 spec，一棵命令树（ADR-125）

```bash
# 1) 把 spec 投影成"能力声明"（宿主不认识 OpenAPI，这一步在 http 插件里做）
loom-plugin-http-raw spec --file petstore.yaml --yaml > petstore.capabilities.yaml

# 2) 在 config.yaml 的 instance 上引用它（也可内联 capabilities:，二者二选一）
#    instances:
#      - id: pets
#        plugin: http:raw
#        config: { base_url: "http://127.0.0.1:8080", spec: petstore.yaml, spec_sha256: "…" }
#        capabilities_file: petstore.capabilities.yaml

# 3) 命令树直接长出来，参数就是 spec 里的参数
loom http list-pets --instance pets --limit 3
loom http get-pets-by-pet-id --instance pets --pet-id 7
loom http create-pet --instance pets --instance-headers '{"X-Trace":"t1"}' --body '{"name":"milo"}'
```

规则只有三条：能力名 = 声明键（全小写 snake，`http.list_pets`），命令名 = `_ → -`；入参是 spec 里
那个 operation 的扁平参数（路径占位符 / query / header / cookie），body 走 `--body` 原文透传；
`--query`、`--headers` 与具名参数**同键即报错**，不静默取舍。spec 改了而声明没重生成 → `CONNECT_FAILED`
并在 message 里给出重新生成的命令，不会拿旧声明去打新 API。

**result 的形状由 `loom schema` 自己交代**，且与真实输出同源（不是两份人工维护的文档）。
两条硬规则：**数组恒为 `[]`**（永不是 `null`）；**二进制恒为 base64**（`db.query` 行里的二进制值是 `{"$b64":"…"}` 对象）。

---

## 错误语义

`error.code` 表达类别，`error.message` 是**目标系统的原始报错**（不包装、不改写）。

| code | 含义 | exit |
|---|---|---|
| `BAD_ARGUMENT` | 参数形状不对（空 `--sql`、拼错能力名、超出声明区间、多余位置参数） | 2 |
| `UNKNOWN_INSTANCE` | 实例未配置 | 2 |
| `CONFIG_INVALID` | 配置文件读不出来（命令树为空，别当成"命令不存在"） | 2 |
| `PATH_VIOLATION` | 路径逃出 instance root | 3 |
| `PLUGIN_UNAVAILABLE` / `SERVICE_NOT_AVAILABLE` | 插件缺失 / 能力未声明 | 4 |
| `CREDENTIAL_NOT_FOUND` | 凭据引用解析失败（fail-closed，不降级） | 4 |
| `CONNECT_FAILED` | 连不上或目标系统暂未就绪——重试有意义 | 5 |
| `TIMEOUT` | 超过命令超时 | 6 |
| `AUTHORIZATION_FAILED` | 连上了、认证过了，但目标系统不许这个身份做（重试没用） | 7 |
| `GENERIC` | 目标系统自身的错误（语法 / 约束…），看 message 原文 | 1 |

---

## 文档

| 想了解 | 看 |
|---|---|
| 工程契约（不变量、依赖规则、门禁，自足） | [AGENTS.md](AGENTS.md) |
| 愿景 / 需求 / 架构与 ADR | [docs/00](docs/00-vision.md) · [docs/01](docs/01-requirements.md) · [docs/02](docs/02-architecture.md) |
| Agent 运行时契约（信封 / 退出码 / 自省） | [docs/03-agent-contract.md](docs/03-agent-contract.md) |
| 插件 SDK 与作者指南 | [docs/04](docs/04-plugin-sdk.md) · [plugin-guide](docs/plugin-guide.md) |
| 安全 / 平台 / 工程基线 | [docs/05](docs/05-security.md) · [docs/06](docs/06-platform.md) · [docs/07](docs/07-engineering-baseline.md) |
| 安装、配置、常见误用 | [docs/11-getting-started.md](docs/11-getting-started.md) |
| 各驱动配置（PG / Redis / Kafka / HTTP …） | [docs/12-connectors.md](docs/12-connectors.md) |
| 验收报告（真实回归，无 mock） | [docs/09-acceptance.md](docs/09-acceptance.md) |
| 变更记录 | [CHANGELOG.md](CHANGELOG.md) |

---

## 仓库结构

```
├─ cmd/loom        宿主入口（唯一可执行门面）
├─ internal/       宿主：registry / runtime / envelope / audit / credentials / config / pathroot
├─ sdk/            client + plugin + testing + types（唯一共享类型面）
├─ plugins/        db-file / db-postgres / db-mysql / db-oracle / db-redis / db-mongo / mq-kafka / mq-mqtt / file-sftp / http / grpc / cache-memory / echo
├─ docs/           设计文档、ADR、安装与连接器说明、验收报告
├─ scripts/        验收与门禁脚本
└─ testdata/golden JSON golden 基线
```

```bash
gofmt -l . && go vet ./... && go test ./...
bash scripts/check-host-deps.sh        # 依赖方向门禁：能力必须长在插件里
bash scripts/check-plugin-versions.sh  # plugin.yaml ↔ 代码常量对账
```

---

## 许可证

**Apache-2.0**，见 [LICENSE](LICENSE)。依赖侧无 GPL/AGPL（MPL-2.0 仅 yamux，文件级 copyleft，不影响使用）。
