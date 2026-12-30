# 12 · 各驱动配置一览

每个驱动是独立插件 module，参数按 `config:` 平铺传给插件；凭据走 `credentials:` 引用
（`env:` / `file:` / `keyring:` / 内联明文）。安装与通用配置见 [11-getting-started.md](11-getting-started.md)。

**接一个新系统不用手写 YAML**（ADR-141）：`loom login` 一条命令写声明、存密钥、自检连接。

```bash
printf '%s' "$PGPASS" | loom login pg1 --plugin db:postgres \
  --set dsn=postgres://app@db.internal:5432/app --secret password   # 口令不进 DSN：驱动用地址+用户名连，口令来自凭据
loom db query -i pg1 --sql 'select 1'      # 之后所有调用复用
```

一份 OpenAPI/Swagger spec 也走同一条命令（`--capabilities` 装声明、`--attach` 拷 spec 文件）：

```bash
loom-plugin-http-raw spec --file api.json --yaml > caps.yaml   # stderr 会给出 spec_sha256
loom login myapi --plugin http:raw --set base_url=https://api.example.com \
  --capabilities caps.yaml --attach spec=api.json
loom http list-pets -i myapi --dry-run
```

`--set` 的键就是下面各节的 `config:` 键（哪个键叫 `dsn`、`brokers` 是驱动的事，宿主原样透传）；
`--secret <name>` 的值从 stdin 读，默认进系统钥匙串，服务器/容器上没有 Secret Service 时加
`--secret-store file`（0600 文件）。已存在的实例要覆盖才加 `--force`。

## 1 用免费云端实例验证（无需本机装中间件）

本机没有 Docker / 数据库时，可以用各家免费额度把真实链路跑通。下表按**当前插件的实际能力**给出结论，
不是"厂商有免费版"的清单：

| 目标 | 免费方案（公开可注册） | loom 现在能直连吗 | 说明 |
|---|---|---|---|
| SQLite | 无需服务，本地文件 | ✅ 完整验证 | `dsn: "C:/demo/app.db"`；`scripts/acceptance-db.sh sqlite` 全绿 |
| PostgreSQL | Neon（免账号免卡）、Supabase、Aiven | ✅ 已实测 | 标准 `postgres://…?sslmode=require`；CRUD/DDL/事务/列自省/多语句/错误保真全过 |
| Redis | Upstash、Redis Cloud Free、Aiven for Valkey | ✅ 可用 | Upstash 给的是 `rediss://`（TLS），插件支持 `rediss://` |
| Kafka | Aiven Kafka Free、Redpanda | ✅ 已实测（PLAINTEXT + SASL_SSL） | 真 KRaft broker（09 §8.28）；`SASL_SSL` 上跑通 TLS + PLAIN + SCRAM（09 §8.38）；厂商托管实例未接 |
| MySQL | Aiven MySQL、MySQL HeatWave Always Free、db4free.net | ✅ 已实测（容器） | DSN 需 `multiStatements=true`（插件不再偷偷追加，见 ADR-099） |
| Oracle | OCI Always Free Autonomous Database | ✅ 已实现 | `oracle://user:pass@host:1521/service`；CI `e2e-oracle` 真容器跑绿 |
| MQTT | HiveMQ Cloud Free、EMQX Cloud Free、Mosquitto | ✅ 已实测 | `tcp://host:1883` 或 `ssl://host:8883`；无 offset 语义，游标退化为观测值 |
| SFTP | 任意 Linux 主机 / 容器 | ✅ 可用 | `pkg/sftp`，已在进程内起真实 SSH 服务端验证 |

> **最快领一个真实 PG**：Neon 的 Claimable Neon 可**不开账号、不给信用卡**，一条调用即得真实
> Postgres 连接串（72 小时有效）。`npm i -g neonctl && neon claim create --env-pull`，或 agent 直接走
> `POST https://claimable.neon.tech/v1/agent/identity`（详见 Neon 官方 `neon.com/auth.md`）。

## 2 PG / Redis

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

Redis 连接参数：`tls`（`true`/`false`/`skip-verify`，与 Kafka 同名同义）、`tls_ca`（PEM 路径）、
`tls_cert` + `tls_key`（客户端证书，服务端 `tls-auth-clients yes` 时成对给，只给一半报 `BAD_ARGUMENT`）、
`cluster`（多地址 DSN + `cluster: true`）。

集群注意事项：

- 集群账号需要 `+cluster` 权限，否则建拓扑时就报 `NOPERM`；**最小 ACL 是 `+@read +cluster +ping`**
  （`CLUSTER SHARDS` 与握手 `PING` 都要）。
- **ACL 是 per-node 配置、不随集群传播**，每个节点都得 `ACL SETUSER`，否则表现为随机的 `WRONGPASS`。
- `db.scan` 按分片遍历：把上一批的 `next_node` / `next_cursor` 原样回填到 `--node` / `--cursor`，
  `done` 只在最后一个分片扫完时为真（不需要自己判断"cursor 归零就换分片"）。
- `db.schema` 逐主节点取键、并集后按名字排序（全库口径，与单机一致）。

## 3 Kafka（含 SASL_SSL）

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

**消息流续读**：单次 `--max-messages`（≤1000）不是能力上界——位置由你入参决定、loom 透传。
给 `--group g` 走 broker 组位置（消费后提交），给 `--offset n` 走显式绝对起点；信封回 `"next_offset"`，
把上一批的 `next_offset` 作为下一次的 `--offset` 即可把长流翻页取完。

**一条命令接入（多凭据 + 证书文件一起给）**：`login` 支持"口令类凭据 + 文件类材料"同一次给清，
两个凭据分别是 `--secret-file`（避免 stdin 只够一个）与 `--attach`（把 CA 拷进 `--home/files/` 并在
config 里写拷贝后的路径，实例跟着 `--home` 走）：

```bash
loom login events --plugin mq:kafka \
  --set brokers=localhost:9096 --set sasl_mechanism=plain --set tls=true \
  --secret-file sasl_user=/tmp/user.txt \
  --secret-file sasl_password=/tmp/pass.txt --secret-store file \
  --attach tls_ca=/tmp/ca.pem \
  --probe mq.partitions --probe-arg topic=demo
```

凭据键名就是驱动读的 config 键（`sasl_user`/`sasl_password`）——宿主不认识它们，只是把解析后的值并进
params（见 02 §1.1）。真实读数（自建 SASL_SSL broker，见 09 §8.112）：`connect.ms:129`、`probe ok`、
之后 `loom mq partitions -i events --topic demo` 直接可用、`status --check` 给 `ms:76`。

**组消费的启动延迟**：新组首次分配要等 broker 的 `group.initial.rebalance.delay.ms`（默认 3000），
实测首次读到消息在 ~4s。`--wait` 小于该窗口会出现"有消息但这次没读到"——把 `--wait` 放到 10s 以上。

**看组、看积压**：`mq groups`（列组）/ `mq groups --group g`（状态、成员分配、逐分区
`committed`/`last`/`lag`）。`lag` 在"该分区从未提交"时为 `null`（报 0 或报全额都是假数）；
出参 `offsets` 按 topic 真实分区逐行出，从未提交的分区是 `committed:-1` / `lag:null`；
`total_lag` 只累加已知的 lag。`mq offsets` 的 `available` = `last - first`。

**大文件读取**：`file open` 单块上限 16 MiB，但不是能力上界——用 `--offset` 翻页读完任意大小文件；
未读完时信封带 `"trunc": true`，以 `offset + len(data)` 作为下一次的 `--offset`。

## 4 MQTT

```yaml
instances:
  iot:
    plugin: "mq:mqtt"
    config:
      broker: "tcp://broker.emqx.io:1883"   # ssl://host:8883 走 TLS
      qos: "1"                              # 0 / 1 / 2
      # client_id: "loom-agent-01"          # 省略则每次调用随机生成
```

**TLS（ADR-103）**：默认交给 paho 校验（系统根 + 主机名），不静默放宽。内网自签或双向 TLS 时给证书材料：

```yaml
instances:
  iot-mtls:
    plugin: "mq:mqtt"
    config:
      broker: "ssl://10.0.0.9:8883"
      tls_ca: "/etc/loom/certs/company-ca.pem"    # 私有 CA；不给则只认系统信任库
      tls_cert: "/etc/loom/certs/agent.pem"       # 客户端证书（服务端要求双向 TLS 时）
      tls_key: "/etc/loom/certs/agent.key"
```

| 情况 | 行为 |
|---|---|
| 没给任何 `tls_*` | 与改前一致（`ssl://` 用 paho 默认 TLS） |
| 只给 `tls_ca` | 用该 CA 校验服务端证书，仍校验主机名 |
| 给了 `tls_cert` 没给 `tls_key`（或反之） | `BAD_ARGUMENT`(2)，连接前就判死 |
| 证书文件读不到 / 不含 PEM | `BAD_ARGUMENT`(2)，message 给原因 |
| `broker` 是 `tcp://` 却给了证书 | `BAD_ARGUMENT`(2)——不把 TLS 配置静默丢掉 |
| 证书链校验不过 / 服务端要客户端证书 | `CONNECT_FAILED`(5)，driver 原文透出（`x509: …` / `tls: certificate required`） |

**不提供 skip-verify**：跳过校验等于把加密降级成"看起来加密"，与本项目的 fail-closed 口径冲突；
自签 broker 请给它自己的 CA 文件。

`mq consume` 每条消息透传 broker **实际投递**的属性，不是订阅时请求的值：

| 字段 | 含义 |
|---|---|
| `qos` | 实际投递的 QoS（0/1/2） |
| `retain` | `true` = broker 补位的 retained 消息（上线即收到最后一条），不是实时推送 |
| `dup` | `true` = QoS1/2 重发造成的重复投递，去重由上层决定 |
| `value` / `encoding` | 载荷按 base64 透传，不猜文本编码 |

**缺口**：MQTT5 的 user properties 拿不到 —— `paho.mqtt.golang` v1.5 只实现 3.1/3.1.1，
`SetProtocolVersion` 合法值仅 3、4。要 agent 侧用 v5 属性，得换客户端库，属于扩依赖。

**client_id**：省略时自动生成随机后缀。MQTT 同 client_id 再连会踢掉前一条连接，
而 agent 会并发调 consume/publish，固定默认值会让两次并行调用互相顶掉（实测：实时消费拿不到消息）。
显式配置则原样使用，便于按 client id 配 broker ACL。

## 5 SFTP

按 `host / port / user / password`（或 `private_key`）平铺；`root` 写在实例级，作为 pathroot 边界：

```yaml
instances:
  fs:
    plugin: "file:sftp"
    root: "/data/inbox"
    config:
      host: "10.0.0.9"
      port: 22
      user: "agent"
    credentials:
      password: "env:SFTP_PASSWORD"
```

路径越出 `root` 即 `PATH_VIOLATION`（exit 3），不做"猜测改正"。

## 6 HTTP（`http:raw`，ADR-059 / ADR-065）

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
      password: "env:JIRA_TOKEN"

  saas:
    plugin: "http:raw"
    config:
      base_url: "https://api.vendor.com"
      auth: "oauth2"                    # client_credentials
      token_url: "https://auth.vendor.com/oauth/token"
      client_id: "svc-account"
      scope: "read:things write:things"
      client_auth: "basic"              # basic（client_secret_basic，默认 body）
      token_params: '{"audience":"https://api.vendor.com"}'  # 附加表单字段
    credentials:
      client_secret: "env:VENDOR_SECRET"
```

| 键 | 作用 |
|---|---|
| `auth` | `none` / `basic` / `bearer` / `header`（自定义头，`header_name`，默认 `X-Api-Key`）/ `query`（`query_name`，默认 `api_key`）/ `oauth2`（client_credentials）/ `oauth2-authcode`（授权码，需人工授权一次） |
| `oauth2` 族 | `token_url`（必填）、`client_id` + `client_secret`（必填）、`scope`、`audience`、`client_auth`=`body`\|`basic`、`token_params` |
| `headers` / `query` | instance 级默认请求头与查询参数（JSON 字符串），逐请求入参优先 |
| `preflight` | `jenkins-crumb`：写请求前先取 CSRF crumb（进程内缓存） |
| 网络 | `proxy`=`none`\|`off`\|`direct`\|URL（`http`/`https`/`socks5`）、`ca_file`、`client_cert`+`client_key`（mTLS）、`insecure` |

**授权码（`oauth2-authcode`，ADR-143）**：给"必须由某个具体的人在浏览器里同意一次"的系统
（Jira/Confluence 数据中心、GitLab、各类 SaaS）。令牌不经过宿主，命令面只暴露三个动作：

```bash
# 1) 先配实例（token_file 必须绝对路径；redirect_port 默认 8787，只监听 127.0.0.1）
printf '%s' "$CLIENT_SECRET" | loom login jira-ac --plugin http:raw \
  --set base_url=https://jira.example.com \
  --set auth=oauth2-authcode \
  --set authorize_url=https://jira.example.com/rest/oauth2/latest/authorize \
  --set token_url=https://jira.example.com/rest/oauth2/latest/token \
  --set client_id=loom-cli --secret client_secret \
  --set token_file=/home/me/.loom/tokens/jira-ac.json \
  --secret-store file --no-probe

# 2) 拿 URL；先让 finish 在等回调，再在浏览器里打开 authorize_url
loom http auth -i jira-ac --action start
loom http auth -i jira-ac --action finish        # 另一个终端；等到浏览器 302 回来即完成
# 浏览器不在本机：loom http auth -i jira-ac --action finish --code <粘贴的授权码>

# 3) 之后照常调用；过期不会自动续（exit 7 让你重跑 2）
loom http auth -i jira-ac --action status
loom http auth -i jira-ac --action logout      # 清除令牌（连带未完成的 pending）
loom http get -i jira-ac --path /rest/api/2/myself
```

> 两个文件都是 **0600**：`token_file`（访问/刷新令牌）与 `pending_file`（一次未完成授权的 state/PKCE
> verifier，兑换后立即删除）。`start`/`finish`/`status` 都**不回显令牌**；`--dry-run` 不读令牌。
> Windows 上令牌文件的权限靠目录 ACL 继承（POSIX 的 0600 在那里不生效）——把 `token_file` 放在
> 只有你自己的目录里。
>
> 需要长期无人值守时用 `oauth2`（client_credentials）或 `auth: bearer` + 自己刷新。

> **令牌缓存在进程内**：loom 一次调用一个进程（无隐藏状态），`oauth2` 的 access_token 不会跨两次
> CLI 调用复用——每次调用各取一次令牌（实测一次多 ~2.3s）。401 时作废并**只重取+重发各一次**。
> 需要复用长期凭据时，由调用方自己持有令牌并走 `auth: bearer`（`token: "env:XXX"`），刷新节奏归调用方。
>
> **4xx/5xx 是数据**：`status` 照实返回、`ok:true`——Nexus/Confluence 常用 401/404 遮掩未授权，
> 把状态码当异常会让这类系统永远调不通。

**发之前先看一眼 / 从管道喂 body（ADR-135，`http:raw` 0.7.0）**：每个能力（含 spec 派生的全部命令）
都有 `--dry-run` 与 `--body -`。

```bash
loom http get-pet-by-id --pet-id 4 -i pets --dry-run      # 只算请求，不发网络
# → {"dry_run":true,"sent":false,"request":{"method":"GET","url":"…/pet/4"},
#    "headers":{},"body_bytes":0,"max_bytes":1048576,"note":"…"}

printf '{"name":"doggie"}' | loom http send --method POST --path /pet -i pets --body -
```

`--dry-run` 的头只回名字、值一律 `***`（执行前核对不该顺手回显凭据）；`--body -` 上限 16 MiB，
超限 `BAD_ARGUMENT` 而不是截断发送。两个旋钮对 spec 生成的上千个命令**一视同仁**，agent 只需学一次。

**请求体三种形态（ADR-138，`http:raw` 0.8.0）**：一次调用只能选一种，两两互斥（同给即 `BAD_ARGUMENT`）。

```bash
# 上传文件（Jira/Confluence 附件、Nexus 构件这类 multipart 接口）
loom http send -i jira --method POST --path /rest/api/3/issue/ABC-1/attachments \
  --multipart '{"upload":{"file":"/home/me/report.pdf"}}'

# 多附件同字段（数组里放多个文件对象 → 同名多段，逐段各自 filename/字节）
loom http send -i jira --method POST --path /rest/api/3/issue/ABC-1/attachments \
  --multipart '{"attachments":[{"file":"./a.log"},{"file":"./b.log","filename":"renamed-b.log"}]}'

# 文本字段 + 文件一起（数组 → 同名多段；文件名与类型可覆盖）
loom http send -i nexus --method POST --path /service/rest/v1/components \
  --multipart '{"note":"release","artifact":{"file":"./a.jar","filename":"a-1.0.jar","content_type":"application/java-archive"}}'

# 普通表单（urlencoded，键按字典序编码，值里的空格与 & 会被转义）
loom http send -i app --method POST --path /login --form '{"user":"bot","scope":["a","b"]}'
```

| 形态 | 入参 | Content-Type |
|---|---|---|
| 原文 | `--body <文本>` / `--body -`（stdin，16 MiB 上限） | `--content-type`，缺省 `application/json` |
| 表单 | `--form '<JSON 对象>'` | `application/x-www-form-urlencoded` |
| multipart | `--multipart '<JSON 对象>'` | `multipart/form-data; boundary=…`（boundary 由插件生成） |

`--multipart` 的值是标量（文本段）、标量数组（同名多段）或 `{"file":"<本地路径>"}`（文件段；
`filename` / `content_type` 可选，缺省取 basename 与按扩展名嗅探的类型）。**数组里也可以混放文件对象**
——`attachments[]` 这类接口一次传多个附件就是同名多段，每段用自己对象里的 `filename`/`content_type`。**不静默取舍**：文件不存在、给的是目录、对象里有
不认识的键（`fileName` 这类拼写）、`--form` 与 `--multipart` 同给、multipart 又给
`--content-type`——全部 `BAD_ARGUMENT` 并说清哪一个字段/哪条路。整份 multipart body 上限
**64 MiB**，超限报错而不是截断发送。`http.get` 不接受任何请求体（GET 的 payload 无定义语义）；
spec 派生的 operation 只有声明了 `requestBody` 才露 `--form`/`--multipart`。

`--dry-run` 对三种形态一视同仁：报 `body_kind`（`text`/`form`/`multipart`）与精确的
`body_bytes`（取自已构造的请求体；boundary 长度固定，所以预演与真发的字节数对得上）。
预演会读一次待上传文件以给出这个数，但**不发网络、不取凭据**。

## 6.5 gRPC（`grpc:raw`，ADR-128）

一份描述符集长出命令树：先反射（或喂 protoc 产物），再把 `capabilities` 段贴进实例。

```bash
# 1) 反射抓描述符集并直接打印可落盘的 capabilities 段
loom-plugin-grpc-raw spec --target 10.0.0.9:9090 --out ./greeter.pb --yaml > greeter.capabilities.yaml

# 2) 装好的主机上同一条链（宿主不认识 gRPC，它只认这份数据）
loom grpc --help            # 已按声明长出 greeter_v1_greeter_say 这类命令
loom grpc greeter-v1-greeter-say -i greeter --name waylon
```

```yaml
instances:
  - id: greeter
    plugin: "grpc:raw"
    capabilities_file: "./greeter.capabilities.yaml"
    config:
      url: "10.0.0.9:9090"        # 只写 host:port，scheme 由 tls 表达
      spec: "/abs/greeter.pb"     # 描述符集（声明里给的绝对路径）
      spec_sha256: "…"            # 与声明一致，否则连接期 fail-closed
      tls: "false"                # 企业内网 h2c 常见；TLS 时配 ca_file / client_cert+client_key
      metadata: '{"x-tenant":"acme"}'   # 每次调用都带的 metadata
      max_recv_bytes: "8388608"   # 单条响应上限（默认 4 MiB）
```

| 键 | 作用 |
|---|---|
| `url` | `host:port`；也可用顶层 `dsn` |
| `tls` / `ca_file` / `client_cert` / `client_key` | 明文 / 私有 CA / mTLS；`ca_file` 只在 `tls=true` 时有效 |
| `authority` | 覆盖 `:authority`（网关按虚拟主机路由时用） |
| `metadata` | 每次调用都带的 metadata（JSON 对象，键小写） |
| `spec` / `spec_sha256` | 描述符集与摘要；派生能力的消息类型只能来自它 |

> **gRPC 状态码是数据**：`NOT_FOUND`/`PERMISSION_DENIED` 这类"服务端回了话"的失败走
> `result.status_code`（`ok:true`、exit 0），只有连不上/超时才是 `CONNECT_FAILED`/`TIMEOUT`。
> **服务端流有界**：`stream Resp` 方法照常长出命令，多一个 `--max-messages`（默认 100）——收满就关流，
> 结果里 `truncated:true`。客户端流/双向流不给能力，`spec` 把它们列进 `skipped`（看见并记下，不静默消失）。
> 具名字段 flag 只覆盖顶层标量；嵌套/`repeated`/`map` 用 `--request '<protojson>'`（与字段 flag 互斥）。

## 7 单例 / 多实例

`instances:` 是命名映射：同一插件可以配任意多个实例（不同库、不同环境、只读副本），
命令里用 `--instance` 选。插件进程按 instance 启动，互不影响。
