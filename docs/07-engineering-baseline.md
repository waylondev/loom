# loom 工程基线（现代技术栈 · 工具链 · CI · 工程实践）

- 状态：正式（Ratified）。实现/CI 必须满足本文件；任何偏离写入 ADR 并经 N12 同步。
- 覆盖需求：N11、N12、N7。

---

## 1. 技术栈（选型即 ADR 的落点）

| 层 | 选型 | 落点 |
|---|---|---|
| 语言 | Go 1.26.11 | 宿主与全部插件；`CGO_ENABLED=0`。版本以各 `go.mod` 的 `go` 指令为唯一来源，CI 用 `go-version-file` 读取 |
| 插件基座 | hashicorp/go-plugin v1.7.0（仅 `sdk/plugin`） | ADR-001 |
| 插件 wire 客户端 | 自研极简 net/rpc（仅 yamux + stdlib） | ADR-011（唯一自研例外） |
| CLI | spf13/cobra v1 | 宿主命令树 + flag |
| 配置 | gopkg.in/yaml.v3 | 读 `config.yaml` / `plugin.yaml` |
| 日志 | 标准库 `log/slog` | ADR-006（零依赖） |
| 凭据 | github.com/zalando/go-keyring v0.2 | ADR-003（纯 Go，默认构建即启用，无 build tag） |
| 文件型 SQL | modernc.org/sqlite v1.52 | `plugins/db-file`（纯 Go，CGO=0） |
| PostgreSQL | jackc/pgx/v5 v5.7 | `plugins/db-postgres` |
| Redis | redis/go-redis/v9 v9.24 | `plugins/db-redis` |
| MySQL | go-sql-driver/mysql v1.9（官方，`multiStatements`） | `plugins/db-mysql` |
| Oracle | sijms/go-ora/v3（纯 Go，免 Instant Client、免 CGO） | `plugins/db-oracle` |
| MongoDB | go.mongodb.org/mongo-driver/v2 v2.10（官方 v2，纯 Go） | `plugins/db-mongo` |
| MQTT | eclipse/paho.mqtt.golang v1.5（官方） | `plugins/mq-mqtt` |
| Kafka | segmentio/kafka-go v0.4 | `plugins/mq-kafka` |
| SFTP | pkg/sftp + golang.org/x/crypto/ssh | `plugins/file-sftp` |
| HTTP/REST | 标准库 `net/http`（零第三方 HTTP 客户端） | `plugins/http`（ADR-059；传输与 OpenAPI 解耦） |
| gRPC | google.golang.org/grpc v1.83 + protobuf v1.36 | `plugins/grpc`（ADR-128；事实源是反射/`FileDescriptorSet`，**不**解析 `.proto` 文本） |
| 测试服务端 | alicebob/miniredis（仅 `_test.go`） | 测试替身，不进产物 |
| 构建/任务 | go-task（Taskfile.yml）+ Makefile 兼容 | 跨平台统一；也可 `go build` |

> 选型硬门槛：任何新增依赖若引入 CGO/外部动态库 → 必须先 ADR + 评审（N7 第 4 行）。协议驱动只允许出现在插件模块（N8）。
>
> 表内即为**当前实际依赖**，与各 `go.mod` 一致（含 M3 落地的 MySQL / Oracle / MQTT）。未列入的选型即未引入：宿主不解析语义版本（`SDKVersion` 0.x 全等比较，见 sdk/types）、不校验 JSON Schema（`config_schemas` 只合成不校验，ADR-016，唯一例外是 `enum` 成员判断与 `internal/schemacheck` 的出参对账）。

> **许可证事实**：全部依赖均为**独立分发友好的宽松许可**——cobra(MIT)、yaml.v3(MIT+Apache-2.0)、yamux(MPL-2.0)、go-keyring(MIT)、go-plugin(MIT)、modernc-sqlite(BSD-3-Clause)、pgx/v5(MIT)、go-redis/v9(BSD-2-Clause)、kafka-go(MIT)、pkg/sftp(BSD-2-Clause)、x/crypto(BSD-3-Clause)、miniredis(MIT，测试专用，不进产物)。无 GPL/AGPL 依赖。

## 2. 仓库与模块布局（ADR-007）

```
loom/  (module github.com/waylondev/loom)
├── go.work                 # 串联 ./、./sdk、./plugins/*
├── go.mod                  # 宿主（零协议依赖）
├── cmd/loom/main.go
├── internal/{cli,config,registry,runtime,envelope,credentials,audit,pathroot,schemacheck}
├── sdk/                    # module github.com/waylondev/loom/sdk
│   ├── plugin/  types/  client/  testing/
├── plugins/
│   ├── db-file/  db-postgres/  db-mysql/  db-oracle/  db-redis/  db-mongo/
│   ├── mq-kafka/  mq-mqtt/
│   ├── file-sftp/  http/  grpc/  cache-memory/  echo/   # 各独立 module
├── docs/
└── testdata/golden/
```

> 宿主侧**没有** `internal/guard` / `internal/policy`：授权归目标系统（ADR-027，08 §2.1）。

## 3. CI 流水线（GitHub Actions 三平台）

> 本节描述**仓库里实际运行的** `.github/workflows/ci.yml`。计划中但尚未接入流水线的项单独列在 §3.1，不得当作已生效门禁。
>
> **同一 ref 只保留最新一跑**（`concurrency: ci-${{ github.ref }}` + `cancel-in-progress`）：连推几个 commit 时
> 旧的那些会排队占住 runner，"等 CI 绿"的时间从 O(1) 变成 O(提交数)。tag 触发的 release 走自己的 ref，不受影响。

| Job | 内容 |
|---|---|
| `lint` | `gofmt -l .` 必须为空；`govulncheck ./...`；插件隔离 grep 门禁（插件 go.mod 不得 require 宿主/其他插件，源码不得 import 宿主 `internal`/`cmd`） |
| `fuzz-smoke` | 四个纯函数不变量各 45s：`pathroot.FuzzWithin`（成功结论必须在 root 内）、`types.FuzzCanonical`（任何 JSON 值都能规整成可序列化且幂等的线格式）、`config.FuzzParsePluginRef`（不放行空段、成功时 kind 过 `ValidKind`）、`registry.FuzzManifestValidate`（坏 manifest 只得到错误，不会得到"可用的半个插件"） |
| `build-vet-test` | 三平台 matrix（ubuntu / macos / windows）：`CGO_ENABLED=0` + `-ldflags="-s -w"` 构建宿主并跑 `scripts/check-host-deps.sh`（依赖方向门禁；体积只打印，ADR-085）；产出 12 个插件二进制（`echo` 属测试 kind，不单独出二进制）；`go vet` / `go test` 覆盖宿主 + SDK + 13 个插件 module（ubuntu 额外 `-race`）；末段 golden step：`TestGoldenFiles` / `TestVersionGoldenShape` / `TestExemptCommandsNoInstanceNoPlugin`。其中 `TestDocsConsistentWithTree` 断言目录树/插件清单与磁盘一致（07 §2 ↔ `internal/*`/`plugins/*`），`TestDocsBackendStatus` 断言能力表状态列与 `ci.yml` 的 e2e job 一致（09 §8.32）；`TestCapabilityCoverage` 断言每个插件声明的每个能力都在 acceptance 脚本里真被调用过（豁免项须写明理由，僵尸豁免报错），`TestErrorCodeMatrix` 按后端对账错误码证据（09「证据矩阵」） |
| `e2e-mq` | services `apache/kafka:3.9.0`（KRaft 单节点）+ 容器内 `eclipse-mosquitto:2`（容器内生成 LF 匿名配置，避免工作副本 CRLF 干扰，仅 CI）；`scripts/acceptance-mq.sh kafka\|mqtt` 冒烟：发布 → 回环消费（base64 载荷逐字对账）、Kafka 分区/首末 offset、连不上 → exit 5 + 原文含 refused、协议契约；另有 `kafka-paging` 模式在独立 topic 上做**真翻页**（3 批 × 2 条 + 空批游标回显 + 不给 offset 的起点语义，09 §8.39）。三个 MODE 的步骤都带 `STRICT=1`：脚本没有 SKIP 分支（缺凭据走 `${VAR:?}` 硬失败），加 STRICT 是为了以后有人补一个 `skip()` 时立刻变红，而不是静默变成"验过"（09 §8.57/§8.58） |
| `e2e-mq-security` | `docker run`（services 无法挂载证书，故不用 services）起 `apache/kafka:3.9.0` 的 **SASL_SSL 监听（自签 CA + broker 证书，openssl 现生成，不进仓库）** + 容器内 `eclipse-mosquitto:2`（`password_file` + `allow_anonymous=false`）；`scripts/acceptance-mq.sh kafka-sasl\|mqtt-auth`：TLS 握手 + PLAIN、仅存在于 SCRAM 存储的用户走 SCRAM、`tls_ca` 缺失 → x509 原文、错密码/匿名 → 认证失败原文、协议契约（09 §8.38）。两个 MODE 同样带 `STRICT=1`（理由见 `e2e-mq` 行） |
| `e2e-backends` | services 容器（postgres:17 / mysql:8.0 / redis:7）+ **`docker run` 的 `mongo:7`**（`--setParameter enableTestCommands=1` 是容器命令，services 的 `options` 会被 `docker create` 当自己的参数接受并报 exit 125，故 M7 起改成 docker run + 自等就绪）+ `scripts/acceptance-backend.sh` 冒烟：连/读/写/错误原文/协议契约（`envelope_version`、`exit_code` 恒等、instance/plugin 定位）；redis 额外跑一遍完整客户端口径 `scripts/acceptance-db.sh redis`（18 项断言，09 §8.36）；mongo 走独立脚本 `scripts/acceptance-mongo.sh`（同样在 `e2e-backends` job 内，09 §8.54、§8.56）；各后端的验收步骤统一经 `scripts/acceptance-selfcheck.sh` 跑**两个方向**（正向 `STRICT=1` 断言一格都不许 SKIP，反向 `--unset <VAR>` 断言缺条件时必须 SKIP、退出码仍 0、且"反向 PASS+SKIP == 正向 PASS"）——`SKIP` 分支本身也要被验（09 §8.57）。`PASS/FAIL/SKIP/assert` 的实现只有一份：`scripts/lib-assert.sh`。与 `acceptance-db.sh`（完整客户端验收）分工见 09 §8.18；§7.9–7.12 另验**分离式凭据**（从真实 DSN 拆出"不带口令的 URL"与口令，照 `login` 的文档写法登录 → 自检真连、config 只有引用、登录后免参数查询、明文口令有警告；DSN 本身不带口令时如实 SKIP；redis 的两个实例分工明确——服务里的 `redis:7`（6379）无口令、供其余 redis 用例使用，另一个 `docker run` 起的 `loom-redis-auth`（6380，`--requirepass loompass`，aux 标签 + `--format ... | awk` 让"挑容器配 ACL"那步不会挑错（`docker ps` 不支持 `label!=`））专供这一格，`REDIS_AUTH_DSN` 出现时脚本自动改用它，于是 CI 上 §7.9–7.12 是**真 PASS**（本地无 auth 实例时如实 N/A，替代读数见 09 §8.110.1） |
| `e2e-file` | 容器 `atmoz/sftp:alpine`（真 sshd；services 无法覆盖 entrypoint 建账号参数，故 `docker run`）+ `scripts/acceptance-file.sh`：写 → 分块读（`max_bytes`/`offset`）→ `stat` → `mkdir` → `chmod` → `rename` → root 边界（含 rename 的 `to`）→ 连不上/密码错原文 → 协议契约。`file` 的 4 个新能力有真服务端覆盖（三次真跑，run `46401497119` 十 job 全绿，09 §8.31）；容器里的账号走**口令**认证，`private_key` 认证由插件单测里的**进程内真 sshd**（`startServerPubKey`，只认公钥）覆盖正向与错钥。与 DB 侧同一形状经 `acceptance-selfcheck.sh` 跑两个方向：反向 `--unset SFTP_DENIED_DIR`（5.3 目录无权必须 SKIP），正向 `STRICT=1` 断言 `SKIP: 0`（09 §8.57/§8.58） |
| `e2e-oracle` | `docker run` 起 `gvenzl/oracle-free:23-slim`（真 Oracle，**免授权凭据**；`services` 拿不到"实例可查询"的信号，故手工起 + 端口等待）+ `scripts/acceptance-backend.sh oracle`：`SELECT 1 FROM DUAL` 读 → CREATE/INSERT/COUNT 写 → `SELECT * FROM loom_no_such_table` 错误原文 → 协议契约；脚本内 1.x 循环等实例就绪（≤300s，TCP 通 ≠ 可查询） | 真跑绿：run `46425102003` 十一 job 全绿（首次 `46417733583` 揪出 `NUMBER` 字符串断言口径，已修；09 §8.33） |
| `e2e-http` | 脚本内用 `python3`（或 `python`，脚本自己解析 `PYTHON`/`python3`/`python`）标准库起真实 HTTP 服务端（服务端只是"对端"，不是被测对象）+ `scripts/acceptance-http.sh`：`/ok` → 0、403/404 → **exit 0（状态码是数据）**、闭端口 → 5 且原文含 `refused`、`/slow`（睡 5s）+ `--timeout 1s` → 6 且 1s 处返回、飞行中 SIGINT → 1 `CANCELLED`（09「错误码 × 后端」矩阵）。步骤直接以 `STRICT=1` 跑：Linux 上不该有任何 SKIP；「语义错 → GENERIC」那格记 `N/A`（设计上不存在，不是没条件验），SIGINT 的"信号早到"改重试 3 次而不是记 SKIP（09 §8.57/§8.58）；5A.1–5A.4 覆盖 `--dry-run`（自述 `sent:false`、不带响应体、凭据不回显）与 `--body -`（stdin 原样上送），共 **18 条断言**（ADR-135）；第二步 `scripts/acceptance-http-authcode.sh`（**38 条**）验 OAuth2 授权码：真对端会 302 回调、token 端点真校验 `code_verifier`，链路 start → 回调 → finish → 带 Bearer 请求 → 过期 exit 7 → logout 幂等 → `client_auth` body/basic/none 三值的请求形状；ADR-143 |
| `e2e-http-openapi` | `scripts/acceptance-http-openapi.sh`（脚本自己用 `python3` 起回显对端，端口可用 `OPENAPI_PORT` 覆盖）：把 `plugins/http/testdata/petstore.yaml` 投影成能力声明 → 落进 `config.yaml`（内联 `capabilities` 与 `capabilities_file` 两条路径都跑）→ 宿主命令树长出 `loom http list-pets` 这类命令 → 真发请求，在**对端收到的字节**上断言 method/path/query/header/cookie/body；另含反例：具名参数与 `--query` 同键 → `BAD_ARGUMENT`、读 operation 给 `--body` → unknown flag、缺必填 → 2、改 spec 后摘要不符 → `CONNECT_FAILED`、路径参数只编码一次（`%20` 而非 `%2520`）、结构字符（`/` `?`）与 cookie 分隔符拒绝、生成期拒"顶替内建能力"与"参数归一撞名"、Swagger 2.0 `basePath` 真实拼进请求（ADR-126，共 34 条断言；3.0a/3.0b 覆盖 help 与 schema 里的 description，ADR-136）；`STRICT=1` 直接门禁（零 SKIP 格）。存在的理由：ADR-125 这条链路跨三层（spec 文本 → 声明 → 命令树 → 请求字节），三段单测各自只能证一段，"发出去的到底是什么"只有真对端能证（09 §8.91） |
| `e2e-grpc-declarative` | `scripts/acceptance-grpc-declarative.sh`（仓库内 `plugins/grpc/testserver` 起真 gRPC 服务，手搓 `FileDescriptorProto` + `reflection.Register`，随机端口，零外网）：服务反射 → 描述符集 → 能力声明 → 宿主命令树 → 线上消息整链断言——反射与 `--file` 生成的声明**逐字相同**（摘要作幂等判据）、客户端流进 `skipped`、服务端流带 `max_messages` 有界采集、标量字段成 flag 而 repeated/嵌套只走 `--request`、`--metadata` 真到线上、`NOT_FOUND` 走 `result.status_code`（`ok=true`/exit 0）而服务停掉才 `CONNECT_FAILED`、`--request` 与字段 flag 互斥、坏 JSON/未知方法/未声明命令各自 exit，枚举/bytes/类型边界值真发、四类越界 fail-closed（int32 环绕/uint64 负数/float32 Inf/非法枚举）、服务端不回应 → TIMEOUT(6)、反射两代协议的错误都在 message 里、描述符集换了而声明没换 → 连接期 fail-closed（共 37 条断言，含服务端流自然结束/收满关流两条）；`STRICT=1` 直接门禁（零 SKIP 格）。存在的理由：ADR-128 这条链跨四层，单测只能证"声明形状"，证不了"点下去发出的是哪条消息"（09 §8.93） |
| `e2e-http-spec-corpus` | `scripts/acceptance-http-spec-corpus.sh`：一份 spec → 声明 → 命令树这条主路的**多输入**回归。不给参数时只吃仓库自带的 `plugins/http/testdata/petstore.yaml`（零外网、零 docker），核四件事：`spec --file` exit 0 且能力数 >0、两次生成的声明**逐字节相同**（幂等）、挂进真宿主后子命令数 == 能力数 + 5 个框架命令（get/send/auth/spec/validate）、入参名无残留 `{占位符}`；给一个目录就跑目录下所有 `.json/.yaml`——厂商官方文档（GitHub 1307 / k8s 1175 / DigitalOcean 1011 / Stripe 612 / Slack 174）即按此形状在本地跑出读数（09 §8.101）。存在的理由：ADR-133/134 两次修复都是被"真实官方 spec"逼出来的，而单测的 spec 都是自己写的（09 §8.94 同一条教训） |
| `e2e-schema-cap` | `scripts/acceptance-schema-cap.sh`（纯 Go、零外部依赖，用 `db:file`/SQLite 做可复现取证）：造 300 张 × 101 列 → `db.schema` 必须 `truncated:true`、信封 ≤1.15 MB、保留表数落在 50–250、告警含"字节上限/保留数与总数/改用 db.query"；对照组 2 张表必须 `truncated:false` 且无告警；`db.query` 不回归。存在的理由：ADR-102 当初是手工造 250 表验完即 DROP，无法复现 | `STRICT=1` 直接门禁（零 SKIP 格） |
| `e2e-schema-filter` | `scripts/acceptance-schema-filter.sh`（仓库内合成 spec，零外网、零 docker）：造 `SPEC_PATHS`（默认 120）条 path × 2 个 operation → `spec --file` 生成声明 → 挂进实例 → `loom schema --filter` 上断言五件事——**名字通道**（能力名含关键词命中全量）、**说明通道**（关键词只在 description 里也命中）、**大小写不敏感**、**截断自述**（`--limit 5` 只影响展示，`matched_total` 仍是全量、`truncated:true`，展示顺序按字典序）、**无匹配是 `ok:true` + warning 而不是错误码**；参数面四格 fail-closed（空 `--filter` / 负 `--limit` / 只给 `--limit` / 与能力名或 `--capability` 同给 → exit 2），外加"单能力 schema 不受过滤分支影响"。共 **17 条断言**；`STRICT=1` 直接门禁。存在的理由：ADR-140 的需求来自"上千条能力"的规模，纯函数单测证不了声明→命令树→索引这一层（09 §8.108） |
| `e2e-login` | `scripts/acceptance-login.sh`（宿主 + echo 驱动，零外部依赖、零 cgo）：`loom login <id> --plugin echo:echo` 走完整链路——**声明落地**（config_created、实例立即可用、`next` 是条能跑的命令）、**密钥路径**（只从 stdin 读、第二个起走 `--secret-file`、同名给两次在写盘前就 exit 2、落 0600 文件、`config show` 仍遮蔽、信封里无明文、长度自报）、**幂等与覆盖**（重复登录 exit 2、`--force` 才覆盖且不产生第二条）、**用户文件不被重写**（头注释/行内注释/权限/`--force` 前的其它实例全部保留、数组形态就地归一）、**参数面 fail-closed**（六格 exit 2 且不写半条实例）、**自检失败仍交代落地事实**（`expected.written:true`）、**spec 派生实例**（`--capabilities` 拷进 `caps/` 且是实例同级键、`--attach` 拷进 `files/`、`next` 指向第一条读业务命令、派生能力进命令树、两条参数冲突 fail-closed）、**`status --check`**（裸 status 不起进程、连通实例 `check.ok`+`ms`、`--instance` 只查一个、拿掉插件后 `unhealthy` 与非零且 status 仍 `ok:true`、warning 点名、拼错 `--instance` → `UNKNOWN_INSTANCE/2`，ADR-142）。共 **53 条断言**；`STRICT=1` 直接门禁。存在的理由：ADR-141 的核心承诺是"登录一次、之后复用"，而这个承诺由"config 是用户的文件 + 密钥不落 argv + 连接自检"三件事共同保证，纯函数单测证不了（09 §8.109） |
| `e2e-windows` | `windows-latest` + `scripts/acceptance-db.sh sqlite`（零外部依赖的文件库全口径 34 项）+ `scripts/acceptance-http.sh`。存在的理由：windows/macos 原先只跑 build/vet/单测，**插件发现按 `<binary>.exe`、Git-Bash 把 `--path /slow` 改写成 `D:/Program Files/Git/slow`** 这类问题只有真跑才暴露。平台差异记 SKIP 不记 FAIL：`5.1 请求飞行中 SIGINT` 在 Windows 下 MSYS 的 `kill -INT` 不是控制台 CTRL_C 事件，无法复现优雅取消（由 ubuntu job 覆盖） |
| `plugin-scaffold` | `loom plugin init` 生成骨架 → `plugin build` → `plugin check --strict` → 骨架自带 `go test`；骨架建在仓库外，SDK 用仓库内 `sdk/` 的 replace 解析（只验证 init/build/check 工具链本身；外部作者独立开发需已发布的 `loom-sdk` module）|
| `plugin-scaffold-external` | 取仓库里**最新的 `sdk/v*` tag** 作为 SDK module 版本（`fetch-depth: 0` 后 `git tag --sort=-v:refname`），把它写进 `plugin init` 骨架的 `require` 后 `go mod tidy` → `plugin build` → `plugin check --strict` → 骨架 `go test`。**不 replace 本机 sdk**，走公网代理取已发布代码：这是外部作者的真实路径（ADR-057）；新 tag 在 sumdb 有收录延迟，故 job 内 `GOSUMDB=off`（做的是"取得到、编得过"的可用性验证，不是供应链门禁）。无任何 `sdk/v*` tag 时直接失败并出 annotation |
| `release-dryrun` | 把 `release.yml` 的那条链在每次 push 上跑一遍，**原生两档**：`{linux/amd64 @ ubuntu, windows/amd64 @ windows}` 各跑 `scripts/release-package.sh 0.0.0-dryrun <goos> <goarch>` → `scripts/release-smoke.sh <tarball>`（解包、`loom version` 与文件名版本相等、stdout 单行、宿主体积只记录、插件个数 == `plugins/*/` 目录数、插件文件名合约定、`.sha256` 与产物逐字相符）→ `scripts/acceptance-install.sh <tarball>`（**8 条**：真包装进空的 `--dir`/`LOOM_HOME`、插件齐、init 后 `status.on_disk` 认得出、改一字节必须拒装且不留半装状态、清单缺项必须拒装）。为什么必须原生：smoke 会**执行**包内宿主，交叉编译的产物在别的 runner 上跑不了；windows 档走的是 `.exe` + Git-bash 分支，与 linux 不是同一条路径。存在的理由：发版断言原先只写在 `release.yml` 里，**只有打 tag 那天才第一次执行**，写错一个正则的代价是重打一个 tag（09 §8.55）；darwin 两档仍只在 tag 流程的原生 macos runner 上验。它验"脚本本身"，**验不了 job 装配**（脚本在不在工作区、`$TAG` 有没有来源）——那两条由 `build-vet-test` 里的 `TestWorkflowJobWiring` 静态钉住：`run:` 引用 `scripts/` 的步骤所在 job 必须先 `actions/checkout`，用到 `$TAG`/`${TAG#v}` 的步骤必须有 `env: TAG`（v0.5.1 首发 `47633491936` 就是 publish 缺 checkout → `exit 127`） |
| `release` | tag `v*` 触发：五平台打包（宿主 + 13 个插件同包）+ 版本注入自检 + `SHA256SUMS.txt` + GitHub Release。细节见 §3.2 |

- 门禁：`lint` / `fuzz-smoke` / `build-vet-test`（含 golden step）/ `plugin-scaffold` / `plugin-scaffold-external` / `release-dryrun`（linux + windows 两档原生）/ `e2e-mq` / `e2e-mq-security` / `e2e-backends` / `e2e-file` / `e2e-http` / `e2e-http-openapi` / `e2e-grpc-declarative` / `e2e-windows` / `e2e-oracle` / `e2e-schema-cap` / `e2e-schema-filter` / `e2e-login` 全绿才可合并（N11/N12）。`release` 不在合并门禁里，它是 tag 触发的发布流水线（见 §3.2），其断言本体由 `release-dryrun` 在合并前覆盖。
- 失败可诊断性：Actions 的 step 日志要登录才能读（公开仓库亦如此），故两处失败路径都产出 GitHub annotation，无凭证即可定位——单测由 `scripts/ci-go-test.sh` 包装 `go test`（失败用例名 + 断言位置），后端冒烟由 `scripts/acceptance-backend.sh` 的 `bad()`（断言描述 + 信封片段）。包装不改变门禁语义：退出码与 `go test` 恒等。

### 3.2 发布（tag `v*`）：宿主与插件同包

发布不是"再跑一遍构建"，而是**同版本一起发**：宿主与 13 个第一方插件必须在同一个归档里，否则用户拿到的是一个没有任何能力的空壳。

| 组成 | 内容 |
|---|---|
| 触发 | `ci.yml` 在 `main` 绿之后打 tag `vX.Y.Z`；`release.yml` 由 tag 触发（不是由 merge 触发） |
| 打包 | `scripts/release-package.sh [version] [goos] [goarch] [outdir]`：构建宿主（`-X internal/cli.version=<tag>`）与全部插件，产出 `loom-<v>-<os>-<arch>.tar.gz` + `.sha256`；插件二进制名取自插件 `main.go` 的 `kind`/`driver` 常量（唯一事实源，与 06 §3 完整性校验同名） |
| 矩阵 | linux/amd64、linux/arm64、darwin/amd64、darwin/arm64、windows/amd64（`CGO_ENABLED=0`，交叉编译即可） |
| 自检 | 断言本体在 `scripts/release-smoke.sh`（版本注入 == 文件名版本、stdout 单行、体积只记录、插件个数 == `plugins/*/` 目录数、插件文件名合约定、`.sha256` 与产物相符）；`release.yml` 在 publish 前对 linux/amd64 产物调它，`ci.yml` 的 `release-dryrun` 每次 push 在 linux/amd64 与 windows/amd64 两档原生各调一次同一份 |
| 产物 | GitHub Release 附 5 个 tar.gz + `SHA256SUMS.txt`（由各平台 `.sha256` 汇总排序） |
| 本地复现 | `make release` / `task release` / 直接 `bash scripts/release-package.sh`（无参数 = 当前平台 + `internal/cli/misc.go` 里的版本） |
| SDK 模块 tag | SDK 是独立 module（`github.com/waylondev/loom/sdk`，ADR-056 已对齐托管地址），单独打 `sdk/vX.Y.Z` tag（本次 `sdk/v0.3.0`），不产二进制、不参与宿主版本号。它现在是**真的可用分发点**：`go get github.com/waylondev/loom/sdk@v0.3.0` 可解析（09 §8.25）。宿主与第一方插件仍以二进制分发，`go install` 不是受支持的安装路径 |
| 不用 goreleaser | 插件是各自的独立 module，goreleaser 的 `builds` 不跨 module；一个脚本能让"宿主 + 插件"的版本与文件名在同处决定，本地可复现，CI 与本地同一条路径 |

### 3.3 SDK 模块发布（`sdk/vX.Y.Z`）分步清单

SDK 是独立 module、独立 tag、不产二进制（ADR-056），而它的"版本"与协议版本是两条轴（ADR-057）——所以这一步最容易被想当然地并进 `vX.Y.Z` 发布。按下面的顺序做，任何一步不满足就停在那儿，不要"先把 tag 打了再说"。

| 步 | 动作 | 判据 / 命令 |
|---|---|---|
| 1 | 判定要不要 bump | 只有 `sdk/types`、`sdk/plugin`、`sdk/client` 的**导出面**变了才 bump：新增/修改导出符号、错误码、常量、`Handler` 方法集。第一方插件的内部实现、出参映射、单测不算 |
| 2 | 判定是不是 wire 可见面（ADR-057） | 动 `types.SDKVersion`、RPC 方法名、信封字段集、**破坏性**能力名变化的，属协议变更：**先写 ADR**，宿主 + 全部第一方插件同批改，再把 `SDKVersion` bump；只加能力名不算破坏性（09 §8.28 的口径） |
| 3 | 在 `main` 上过门禁 | `gofmt -l .` 空、`go vet ./...` 绿、三平台 `go test` 绿、`e2e-backends` / `e2e-mq` / `e2e-file` 绿、`plugin-scaffold-external` 绿（07 §3） |
| 4 | 打注解 tag 并推 | `git tag -a sdk/vX.Y.Z -m "sdk: <一句变更摘要>"` → `git push origin sdk/vX.Y.Z`。**只推 `sdk/` 前缀**，不带宿主 tag |
| 5 | 等代理收录（不是等 `git push` 成功） | `curl -s "https://proxy.golang.org/github.com/waylondev/loom/sdk/@v/list"` 里出现 `vX.Y.Z`；尚未出现时用 `GOPROXY=direct` 本机先验 `go get`（09 §8.25 的做法） |
| 6 | 外部最小 module 验一遍 | 空目录 `go mod init tmp` → `require github.com/waylondev/loom/sdk vX.Y.Z` → 写一个 `main` 调 `types.Canonical` → `go build ./...`。这步不给 CI 之外开新口子：`plugin-scaffold-external` 每次都取**最新** `sdk/v*` tag 走同样路径 |
| 7 | 对外口径同步 | `plugin init` 骨架注释里的版本、`docs/04` §8 的"当前可 `go get` 的版本"、README 的安装段（若有）三处一致 |
| 8 | 出问题怎么办 | tag 已被代理收录 ⇒ **不删**（删了外部作者的 `go.sum` 会挂），直接发下一个补丁 tag；确实没被收录过才允许删并记 ADR |
| 9 | 不要做的事 | 不要在 `sdk/` tag 上触发 `release.yml`（它由宿主 `v*` 触发、产归档）；不要把 SDK 版本写进宿主 `version`；不要让第一方插件的 `go.mod` 指向 `sdk/v*` tag（仓库内一律 `replace` 到本地 `sdk`） |
### 3.1 计划中（未接入 CI，不当门禁）

| 项 | 现状 |
|---|---|
| golangci-lint | 未引入；当前以 `gofmt -l` + `go vet` 覆盖，引入需先补配置与门槛 |
| goreleaser | **不引入**：插件是独立 module，`builds` 不跨 module，无法在一个归档里同时装宿主与插件；改用 `scripts/release-package.sh` + `release.yml`（§3.2），本地与 CI 同一条路径 |
| SBOM | 未产出；发布目前只给 tar.gz 与 `SHA256SUMS.txt` |
| RTM 覆盖检查 | 未接入；`TestDocsConsistentWithTree` 只做目录树/清单/链接，不解析追溯矩阵 |

## 4. 语义版本策略

- 宿主与 SDK 均 SemVer；manifest `sdkVersion` 约束宿主兼容范围（04 §3）。
- 破坏性变更（03 §6.3）⇒ 主版本；新增能力/字段 ⇒ 次版本；修复 ⇒ 补丁。
- changelog 引用需求编号（N12）。

## 5. 文档即契约（N12）

1. **PR 规则**：触碰行为（信封字段/退出码/能力/安全策略/平台行为/CLI 语法）→ 必须同步 docs/ 对应文件 + RTM（README）。
2. **CI 检查**：`docs/*.md` 内部链接不 404、目录树/插件清单与磁盘一致（`TestDocsConsistentWithTree`，07 §3）；`docs/README.md` 追溯矩阵每个 F/N 编号都能在 01 里找到对应条目——**尚未接入 CI**（见 §3.1），当前靠评审。
3. **评审**：ADR 变更需评审；安全相关变更必须过 05 的安全检查单。

## 6. 质量与可复现

- `go.sum` 锁定；`tools.go` 固定 lint 版本。
- `Makefile`/`Taskfile.yml` 提供 `build/test/lint/fuzz/golden/release` 目标，三平台一致。
- 宿主体积基线只作记录（`docs/09` §1 是唯一权威）；不设阈值（ADR-085）——"薄宿主"由依赖方向门禁（`scripts/check-host-deps.sh`）守。