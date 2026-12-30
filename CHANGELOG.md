## 未发布

### 度量

- 新增 `scripts/bench-agent-surface.sh`：在同一真 HTTP 对端上对账 loom vs `curl`/`curl+jq`/`gh`/`redis-cli`，
  只报字节与码（发现成本 / 判读成本 / 覆盖面），末尾输出 JSON 自述便于贴进 PR。读数见 `docs/09` §8.115。

### 可用性

- `loom doctor --check-spec`：对 `spec` 派生实例**只算摘要**（`sha256(config.spec)` vs `config.spec_sha256`），
  把"声明与 spec 漂移"从调用期提前到自检期；默认不跑（会读磁盘），check 名 `instance_spec:<id>`，
  未声明摘要的实例绿但自述"未做漂移对账"。ADR-144，读数见 `docs/09` §8.116。

## 0.7.0 — 2026-12-30
- **安装体验收口成一条命令（`install.sh`）**：`curl -fsSL …/install.sh | sh` → 按 `uname` 选包 → **先校验
  sha256 再解包**（清单对不上直接拒、清单里没有这个包名也拒、拒装不留半装状态）→ 宿主进 PATH 目录、
  13 个插件进 `$LOOM_HOME/plugins` → 自检 `version`，有 `config.yaml` 才跑 `status`。**只放好文件、不改 PATH、
  不碰已有 config**（少一个猜测就少一个坑）；离线用 `--from <包>`（没有清单时明说"未校验"，不假装验过）。
  验收 `scripts/acceptance-install.sh`（8 条，含"改一字节必须拒装"）进 CI `release-dryrun`，linux/windows 各跑一遍。
- **OAuth2 授权码接进来了，且是"两段式"（`http:raw` 0.9.0，ADR-143）**：此前只有 `client_credentials`
  （服务对服务），而 Jira/Confluence 数据中心、GitLab、各类 SaaS 只给授权码——需要"某个具体的人"在浏览器里
  同意一次。loom 一次调用一个进程，两者天生冲突，所以切成两次调用、靠两个 **0600 文件**交接：
  `loom http auth -i <id> --action start` 出 `authorize_url`（PKCE S256 + state，pending 落盘）；
  人授权后 `--action finish` 起一个只服务一次回调的环回监听、校验 `state`、用 `code+verifier` 换令牌写
  `token_file`（浏览器不在本机就 `--code <粘贴码>`）；之后每个请求读一次令牌加 `Authorization: Bearer`。
  **不自动 refresh**（过期即 `AUTHORIZATION_FAILED/7` + 说清重跑哪两条）；`state` 不匹配的回调直接拒且
  不去打 token 端点；`start`/`finish`/`status` 都不回显令牌，`--dry-run` 不读令牌；`token_file` 必须绝对路径。
  OAuth 知识全在 http 驱动里，宿主仍然零协议认知。真读数（09 §8.113）：真 302 回调 → `finish` ok、
  `token_file` 600、随后 `whoami` 200 且对端看到 `Bearer …`、过期 `exit 7`；验收脚本
  另有 `--action logout` 清掉令牌与未完成授权（幂等）；`scripts/acceptance-http-authcode.sh` **38 PASS**（`client_auth` body/basic/none 三值都在真对端上验过），
  进了 CI 的 `e2e-http` job。
- **CI 的 Redis 分离式凭据从 N/A 变真 PASS（P1）**：`e2e-backends` 里另起 `loom-redis-auth`
  （`docker run … redis-server --requirepass loompass`，6380）——`services` 的 `options` 只当 `docker create`
  的参数，塞不进容器命令（`--requirepass` 恰恰是容器命令，同 mongo 的记法）。脚本在 `REDIS_AUTH_DSN`
  存在时自动改用它验 §7.9–7.12，于是"URL 不带口令 + 口令走密钥"这一格在 CI 上有真读数。
  坑：两个 `redis:7` 容器同时在跑，之前按 ancestor 取 `head -1` 配 ACL 会随机挑到 auth 实例 →
  改成 `--filter 'label!=loom=aux'`。本地复跑：`redis` 22 PASS / 0 FAIL / 2 SKIP，`postgres` 29 PASS / 0 FAIL / 2 SKIP。
- **多凭据 + 证书文件有了端到端读数（P2）**：自建真 SASL_SSL Kafka（3.7.0 KRaft，PLAINTEXT 9092 / SASL_SSL 9096，
  openssl+keytool 现做 CA 与 broker 证书）验 `login` 的两样材料同一次给清：`--secret-file sasl_user` +
  `--secret-file sasl_password` + `--attach tls_ca`。`connect.ms:129`、`probe ok`、随后 `mq partitions` 直接可用（130 ms）、
  `status --check` `ms:76`；错口令 → `CONNECT_FAILED` + SASL `[58]`，去掉 `--attach tls_ca` → `x509: certificate signed by
  unknown authority`（证明 CA 真被用上）。踩坑：`keytool -certreq` 不带 `-ext SAN=…` 会丢 SAN，Go 不认 CN 回落（09 §8.112）。
  仍未取证的两格如实记：SFTP 私钥（本机无 sshd）、Kafka `scram-sha-*`（broker 只配了 PLAIN）。
- **SFTP 私钥认证有一次真的登进去了（补格）**：此前 `private_key` 只有"文件读不到/解析不了"的负向单测，
  CI 的 `e2e-file` 用的是 atmoz/sftp 的**口令**账号。现在 `plugins/file-sftp` 的测试起一个**只认公钥的真 sshd**
  （同一套 `x/crypto/ssh` + `sftp.NewServer` jail），客户端只给 `private_key`（`ssh.MarshalPrivateKey` 写出的
  OpenSSH PEM，与 `ssh-keygen` 同形）→ 真的 `file.mkdir` 出目录；换一把钥匙 → `CONNECT_FAILED`（服务端拒的）。
  顺带把 09 §8.112 的口径改正：**Kafka 的 SASL_SSL/SCRAM 早已被 CI 的 `e2e mq security` 覆盖**（09 §8.38），
  本机 broker 只配 PLAIN 是因为 SCRAM 用户库得建在 broker 侧，不是没验。

- **`loom status --check`：通不通问得出来（宿主 0.7.0，ADR-142）**：`doctor` 明说不连目标系统、`status` 只做静态自省、
  `login` 只在登录那一刻握手——"上周接的那个实例今天还通不通"此前无处可问，只能真发一条业务请求（可能写数据）
  或重跑 `login`（会写 config）。现在 `status --check` 对每个实例（`--instance` 可只查一个）**真的拉起驱动 `Connect` 一次**，
  把 `check:{ok,ms[,code,message]}` 贴在**该实例自己的条目**上，附 `check_summary:{checked,unhealthy}`。
  **只读**（不写 config、不写密钥）；**连不上是数据不是命令失败**（status 恒 `ok:true`，只在 `warnings` 点名）；
  **`state` 与 `check` 并列**（插件 ready ≠ 这个实例连得上）。复用 `login` 的探针，语义只有一份。真读数（真 PG 16.4
  `scram-sha-256` + 真 Redis `requirepass`）：连通 `ms:143` / `ms:52`，错口令 `CONNECT_FAILED` + `SQLSTATE 28P01` +
  `unhealthy:1` 且 exit 0（09 §8.111）。门禁 `e2e-login` 加 §9 七条（45 → **52 PASS**）。

这一轮的主体落在 `http:raw`（0.7.0）与它的验收里——新能力是"同一份声明能长出什么命令"这条主路的补完，
而不是又一套机制，三段分别回答"真文档长不出命令""命令发出去之前能不能先看一眼""请求体怎么从管道喂进来"。
宿主侧只有两处增量，都是把已有的能力接上最后一段：`login` 的分离式凭据补完（ADR-141）与
`status --check`（ADR-142）。

- **第三方 spec 参数撞名不再拒整份文档（ADR-133，`http:raw` 0.5.0）**：参数与通用修饰
  （`--query`/`--headers`/`--body`…）撞名时给参数加 `p_` 前缀、线上名不变、help 写明原名。
  起因是 Jira Cloud 官方 OpenAPI 里有个参数就叫 `query`——修复前整份 631 个 operation 一个命令都长不出来，
  修复后 631 个全出；Confluence Cloud 官方 spec 同类验证 130 个；公开语料另有 GitHub 1307 / k8s 1175 /
  DigitalOcean 1011 / Stripe 612 / Slack 174 / petstore 20+19 个能力。
- **同名参数不同位置按位置消歧（ADR-134，`http:raw` 0.6.0）**：k8s 官方的
  `/pods/{name}/proxy/{path}` 在 query 与 path 各有一个 `path`，此前整份文档 588 条 path 全废；
  现按 `path > query > header > cookie` 保留短名、其余加位置前缀（`query_path`），线上名不变；
  同位置重名仍报错。新增 `scripts/acceptance-http-spec-corpus.sh` 与 CI job
  `e2e-http-spec-corpus`（自带 petstore，零外网），7 份公开 spec 28 条断言全绿。
- **`--dry-run`：发之前先看（ADR-135，`http:raw` 0.7.0）**：每个能力（内建 `http.get`/`http.send` 与
  spec 派生的全部命令）都多一个 `--dry-run`——只算请求、**不发网络**，回 `{dry_run:true,sent:false,
  request:{method,url},headers:{名:"***"},body_bytes,max_bytes[,content_type],note}`。
  头只给名字与 `***`：执行前核对不该顺带把凭据回显一遍。为什么不是宿主的事——只有驱动知道
  method/URL/body 是怎么拼出来的（§3 分层）。
- **`--body -` 读标准输入（同 ADR-135）**：`printf … | loom http send --method POST --path /x --body -`
  直接拿 stdin 当请求体（curl 的老约定），不重编码、不转义。上限 16 MiB，超限 `BAD_ARGUMENT`
  **而不是截断发送**——发半截 JSON 换来的对端 400 只会让根因离调用方更远（ADR-088 同口径）。
- **出参 schema 的两态化（ADR-135）**：`required` 只钉 `request`（两种态都有），响应态独有的
  `status`/`body`/`encoding`/`size`/`truncated`/`bytes_total` 降为 properties——JSON Schema 的
  `required` 表达不了"二选一必给"，硬钉下去会让每次 `--dry-run` 都吐一串"result 缺少 required 键"
  的假警报。代价是这些键的"必给"从机检退到人读，写在 schema 的 `description` 里。
- **声明带上人话与废弃标记（ADR-136，`http:raw` 0.7.0）**：`sdk/declare.Capability` 加两个可选键
  `description`（spec 的 summary，没有则取 description 首行，截 120 字符）与 `deprecated`；
  宿主把它们送进命令 `Short` 与 `loom schema`，废弃能力在 help 里以 `【已废弃】` 开头、仍可调用
  （不隐藏等于不替调用方做取舍）。参数级 `deprecated` 标在该 flag 的说明里。宿主只多一个展示字段，
  判定逻辑零改动；没有 summary 的 spec 生成字节与之前**逐字相同**。
  效果：petstore3 的 19 个命令、Jira Cloud 的 631 个命令在 `--help` 里从"能力名复读"变成人话。
- **真文档规模读数**：Jira Cloud 官方 spec（2.5 MB）632 个能力全部带 description、31 个标 deprecated；
  GitHub 官方 spec（14.7 MB）1307 个能力全部带 description、38 个标 deprecated；两份 `--yaml` 产物都能
  被 python `yaml.safe_load` 回读，挂载后 `loom http --help` 1.0 s 出 632 / 1329 行。
- **能力级键也 fail-closed（同 ADR-136）**：`capabilities:` 里除 `input/output/write/description/deprecated`
  之外的键在解析期报错——`deprected: true` 这类拼写此前被静默忽略，"标了废弃但 help 里没有"只能靠猜。
  内联与 `capabilities_file` 两条路径共用同一份校验。
- **`--dry-run` 也不许取凭据**：oauth2 令牌与 Jenkins crumb 都是真网络往返——第一版"先 build 再截住"
  在 oauth2 实例上仍会打 `token_url`。现把 `dry` 传进 `buildRequest`，跳过这两处并把跳过的内容写进
  `result.credentials_skipped`（不写会被误读成"没配认证"）。
- **一条真实教训**：`--dry-run` 第一版对 spec 派生能力**不生效**——`buildSpecRequest` 重新构造了一个
  `params` map，把通用修饰漏掉了，flag 被静默吞掉，而吞掉的正是"别发网络"这个意图。修好后补了
  观察型断言（对端计数为 0），而不是断言"结果里有个 true"。
- **候选清单截断且自述（ADR-137，宿主 0.7.0）**：`expected.commands` 只列前 40 个并给
  `commands_total` / `commands_truncated`，message 与 hint 两处都截——1307 能力实例上
  `loom http qery` 的信封从 48 KB 降到 3.7 KB，`loom schema http` 从 56 KB 降到 2.1 KB。
  最近匹配/唯一前缀仍在全量名单上算（截断只影响展示）。
- **文档与代码重新对齐（同一版）**：`docs/09` §1 的"全仓唯一体积权威"行还是 0.5.2 的读数
  （15,245,474 / 15,495,330 B），§2 又并列留着自研 wire 时期的 `7,232,000 B`——两处互相矛盾且都自称现状。
  现改为本轮实测（2026-12-30，Go 1.26.12，`0.7.0`）：`-s -w` **15,868,169 B ≈ 15.13 MiB**、
  发布形态 **15,650,978 B ≈ 14.93 MiB**，§2 只引用不再重复数值；§2 插件清单 10 → 13 个 module；
  §1 里程碑行不再枚举 `ci.yml` 的 job（改指 07 §3.1 门禁表），job 增减不会再有第二处打架。
  `docs/13` 补入本轮调研的同类项目（mcp2cli / cli-printing-press / octo-cli / open-connector / mcpo / cortex）
  与四条"为什么不抄"，并把交互式 OAuth 写成**未做待 ADR**而不是"拒绝"，附上无状态约束下的折中形态。
- **请求体三种形态：原文 / 表单 / multipart（ADR-138，`http:raw` 0.8.0）**：上传类接口
  （Jira/Confluence 附件、Nexus 构件）此前在 CLI 侧**调不通**——boundary 只能由客户端生成，
  手拼的 `--body` 发不出去。现在一次调用只能选一种形态：`--body` 原文、`--form`（urlencoded，
  键按字典序、数组同名多段）、`--multipart '{"note":"hi","upload":{"file":"/abs/a.png"}}'`
  （文本段 + 文件段，`filename`/`content_type` 可覆盖，缺省取 basename 与扩展名嗅探）。
  互斥关系与错误一律 fail-closed：同给两种形态、multipart 又给 `--content-type`、文件不存在/
  是目录、对象里有拼错的键（`fileName`）——全 `BAD_ARGUMENT` 并点名位置；整份 body 上限 64 MiB，
  超限报错不截断发送。`http.get` 拒收任何请求体（RFC 9110）。声明面同步：`form`/`multipart`
  只出现在 `http.send` 与**声明了 requestBody** 的 spec 派生能力上，并进入"通用修饰保留字"
  （第三方 spec 里叫 `form` 的参数按 ADR-133 加 `p_` 前缀，不再整份文档卡死）。
  `--dry-run` 增 `body_kind` 与精确 `body_bytes`（取自已构造的请求体，boundary 长度固定，预演与真发对得上）。
- **用量视图从审计链派生（ADR-139，宿主 0.7.0）**：`loom audit stats [--top N] [--since 2h|RFC3339]`
  扫一遍既有 `audit.jsonl`，回三块读数——能力用量（`calls`/`results`/`failures`/`avg_ms`，
  按 `calls` 降序、同数按名字升序）、失败分布（`exit_code` 直方图）、规模（`records` 与
  `records_in_window`）。**零新增状态**：不落第二份计数文件、不在写路径累加，删掉本命令不影响
  任何已有行为；口径与 `audit verify` 同源（`calls` 数尝试事件、`failures` 只在结果事件上有意义），
  `--top` 截断配 `commands_total`/`commands_truncated` 自述。因审计是采样（ADR-114），输出带
  `chain_verified:false` 与一条 `note` 明说"这些数是下界而非账本"——不把观测值冒充账本。
  分组键是"能力 + 实例"（同一能力在两个实例上给两行，不合并不冒充）；真实读数（09 §8.106）：
  6 次真实 `http.get`、其中 1 次对端闭端口 → `calls:6 / failures:1 / avg_ms:13 /
  error_codes:[{5,1}]`，与同文件的 `audit verify` 逐数一致。
- **multipart 同名多文件段（`http:raw` 0.8.1，ADR-138 形态补完）**：`--multipart` 的数组元素也可以是
  文件对象——`'{"attachments":[{"file":"a.log"},{"file":"b.log","filename":"renamed.log"}]}'` 发**同名两段**，
  每段用自己对象里的 `filename`/`content_type`。此前数组里放对象被判为非标量直接报错，
  `attachments[]` 这类"一次传多个附件"的真实接口在 CLI 侧没有可用写法（boundary 拼不出来，
  而这正是 ADR-138 的起因）。坏元素（嵌套数组）仍 fail-closed，并按"第 N 个元素"定位。
  验收 24 → **26 条断言**（5B.7 同名多段、5B.8 坏元素定位），单测两条真解 RFC 7578。
- **索引视图可过滤（ADR-140，宿主 0.7.0）**：`loom schema --filter upload [--limit N]` 在索引视图里
  按"能力名 **或** description 包含子串"（不区分大小写）过滤，输出 `services` + `filter` +
  `matched_total`（全量匹配数）/ `capabilities_total` / `truncated`。起因是一份真实 spec 挂上就是
  上千条能力：GitHub 官方 spec **1317** 个、全量视图一次 1.93 s / 数 MB JSON——能查到但会烧光
  agent 的上下文，而它真正想问的是"有没有跟 issue/runner 相关的接口"。无匹配是 `ok:true` + warning
  （不是错误）；`--filter` 与能力名同给 → `BAD_ARGUMENT`（不猜你要过滤还是精确查）。
  实测：`--filter issue --limit 5` → `matched_total:90 / truncated:true`，端到端 1.57 s（09 §8.108）。
  参数面 fail-closed：空 `--filter ""`（≠ 不带 flag）、负 `--limit`、无过滤却给 `--limit` 全 `BAD_ARGUMENT/2`。
  证据进了 CI：新增 job `e2e-schema-filter`（仓库内合成 120×2 规模的 spec，零外网），
  在真宿主 + 250 个能力上重验过滤/截断自述/参数面，**17 PASS / 0 FAIL**。
- **分离式凭据：URL + 用户名 + 口令可以分开给（ADR-141 补完，db-postgres 0.1.16 / db-mysql 0.1.14 /
  db-redis 0.6.7 / db-oracle 0.1.10）**：`--set dsn=postgres://app@db.internal:5432/app --secret password` 这个写法从
  `login` 的第一版就写在 README 与 `--help` 里，但驱动侧**从来没实现**——pgx / go-sql-driver / go-redis
  （含 oracle）都只认 DSN 里的口令，照文档做只会得到 `password authentication failed`。现在三个驱动在组装连接时用
  params（`instance.config` + 凭据解析结果）的 `password`/`user` 补空缺，规则写死为
  **DSN 有的以 DSN 为准、params 只补空缺**（同一条信息两个来源时优先级不能靠猜）；`user` 是否"DSN 里有"
  按 DSN 自身判断（URI userinfo / keyword `user=`），不拿驱动填好的缺省值反推。真读数见 09 §8.110
  （本地 PG 16.4 + `scram-sha-256`：登录 `connect.ok` 51 ms，之后 `select 42` 34 ms 且不再给任何参数）。
  同一轮补了 **URL 里带明文口令的警告**：`--set dsn=postgres://u:p@h/db` 仍会成功（不拒绝），但信封
  warnings 明说"口令会落进 config.yaml，可改用 `--secret password`"；口令走凭据时不出这条警告。
- **接入一个新系统是一条命令（ADR-141，宿主 0.7.0）**：`loom login <id> --plugin db:postgres
  --set dsn=... --secret password`（密钥从 stdin 读）一次做完三件事——写实例声明（`yaml.Node` 只改
  `instances.<id>` 那一节点，用户注释/顺序/别人的实例不动；早期数组形态就地归一）、存密钥
  （默认钥匙串 `keyring:<id>-<name>`，或无桌面会话时 `--secret-store file` 落 0600）、做一次真实
  连接自检（`--probe db.query --probe-arg sql='select 1'` 可再真查一次），并回一条从 manifest 里挑出的
  `result.next` 命令。此前的三步手工里，任何一步写错都在**另一步**报错（ref 拼错 → 调用时报
  `CREDENTIAL_NOT_FOUND`，看起来像"密码不对"），而 agent 没有"我在哪一层错了"的直觉。
  口径：密钥永不走 argv（会进 history/`ps`/日志），信封只报 `bytes`；stdin 只有一个，第二个及以后的
  密钥用 `--secret-file name=<文件>`（多密钥系统如"口令 + 私钥口令"），同一个名字给两次在**写任何东西
  之前**就 `BAD_ARGUMENT/2`；先写凭据后写 config
  （config 引用的 ref 必须此刻取得到值），config 落地前先 `config.Load` 校验临时文件再 rename
  （失败时原文件一字节不动）；同名默认不动、`--force` 才覆盖；自检失败用 `expected.written:true`
  交代"配置已写"，别让 agent 退回重登录；写不进钥匙串 → `SERVICE_NOT_AVAILABLE/4` + 指 `file:`，
  不自动降级。实测：SQLite 实例 `login` 后紧跟 `db query` 直接出 `[[42]]`（19 ms），config 235 B/0600。
  同一条命令也覆盖 **spec 派生实例**：`--capabilities <声明文件>` 拷进 `<home>/caps/<id>.yaml` 并写
  `capabilities_file`（**实例同级键**，写进 `config:` 里不生效也不报错，是本仓库踩过的坑）、
  `--attach spec=<spec 文件>` 把 spec 拷进 `<home>/files/` 并让 `config.spec` 指向拷贝后的路径；
  `next` 随之升级为"第一条**读**业务命令"（`write:true` 的不选），实测 petstore 15 个能力挂上后
  `loom http list-pets --dry-run` 直接算出 `GET /pets`。
  证据进了 CI：新增 job `e2e-login`（宿主 + echo 驱动，零外部依赖），**45 PASS / 0 FAIL**（09 §8.109）。
- **门禁**：`scripts/acceptance-http.sh` 18 → **24 条断言**（新增 5B.1–5B.6：multipart 文本段+文件段
  经真实宿主与真实对端、urlencoded 字典序与转义、两条互斥 fail-closed、文件不存在、dry-run 对账）；
  `plugins/http` 0.7.0 → **0.8.0**。

## 0.6.0 — 2026-12-18

第二个协议、零行宿主改动（ADR-128），外加一处宿主噪音治理（ADR-127）。这两件事合在一起才是这一轮的重点：
"能力可以是数据"不再只有 HTTP 一个例子，而 agent 读到的 stderr 里不再混进传输库的调试日志。

- **新插件 `grpc:raw`（0.1.0，P0）**：gRPC 服务**反射**出的 `FileDescriptorSet` 投影成与 `http` 插件
  **逐字同形**的能力声明（`spec_file` / `spec_sha256` / `capabilities` / `instance_config`，另加 `skipped`）。
  `spec --target host:port` 走反射（v1 优先、`codes.Unimplemented` 才降 v1alpha），`spec --file x.pb`
  读 protoc 产物；两条入口对同一份描述符集**逐字相同**（摘要作幂等判据）。**不解析 `.proto` 文本**
  ——那等于重实现半个 protoc。宿主为此没改一行代码。
- **能力命名与边界（P1）**：`grpc.<pkg>_<svc>_<method>` 全小写、非字母数字归一成 `_`；归一后撞车 →
  声明期 `BAD_ARGUMENT`（不静默丢能力）。客户端流/双向流不进能力面但进 `skipped`（"看见并记下"不是
  "静默消失"）；反射自带的基础设施服务被过滤，health checking 保留。
- **入参（P1）**：顶层标量字段展开成 flag（string/整型/浮点/bool/bytes(base64)/enum），message /
  repeated / map 走 `--request`（整条 protojson）；另有 `--metadata`。`--request` 与字段 flag **互斥**，
  同一 oneof 给两个成员报错。字段 flag 撞 `--request`/`--metadata` 声明期即拒。
- **服务端流能力化（P1，`grpc` 0.2.0 / ADR-132）**：`stream Resp` 方法照常长出命令，多一个
  `--max-messages`（默认 100）——收满即关流（`truncated:true`），EOF 即 `complete:true`；客户端流/双向流
  仍进 `skipped` 并写明"一次调用一个进程，没法分多次发送"。流半途断开时**已收到的消息照返**
  （`complete:false` + `result.error_status_code`/`error_message`），一条都没收到才算传输层错误——
  到过线上的数据是事实，换成异常就是丢证。
- **gRPC 状态码是数据（P1）**：只有传输层失败才是 error——`Unavailable`→`CONNECT_FAILED`、
  `DeadlineExceeded`→`TIMEOUT`、`Canceled`→`CANCELLED`；`NotFound`/`InvalidArgument`/`PermissionDenied`
  等 → `ok=true` + `result.status_code`/`status_message`，exit 0。gRPC 无读写动词，审计分类保守取
  `write`（要精确分类在实例声明里覆盖）。描述符漂移（`config.spec` 摘要 ≠ 声明里的）→ 连接期
  `CONNECT_FAILED` 并给出照做的修法。
- **宿主 stderr 过滤（ADR-127，P2）**：go-plugin 的 yamux 用 `log.New(os.Stderr, …)`，日志落在宿主
  进程，收尾期偶发 `yamux: Failed to write header`。现在宿主用 `os.Pipe()` 把 `os.Stderr` 指向管道写端，
  按行过滤已知噪音、其余原样按序转发；退出前 `FlushHostStderr()` 用唯一标记握手，不丢末行诊断
  （实测 80 次真实调用 yamux 行数 0，Flush 235 µs）。
- **类型边界 fail-closed（`grpc:raw` 0.1.1，ADR-129，P1）**：`--small 5000000000` 曾静默环绕成
  `705032704`、`--big -1` 静默变成 `18446744073709551615`、float32 字段溢出静默变 `+Inf`、JSON 大整数
  经 float64 进位后变负数——四处都"命令成功、对端回话正常，只有值不对"。现在 int32/uint32/uint64/float32
  越界一律 `BAD_ARGUMENT`（不碰网络），`uint64 > 2^63-1` 的中间值 message 直接指向 `--request`。
- **诊断与超时（`grpc:raw` 0.1.2）**：反射建流失败时 message 同时给出 v1 与 v1alpha 两条错误
  （此前只说"v1alpha 建流失败"，连不上会被误读成"服务端只支持老协议"）；新增 `Slow` 方法把
  `--timeout` 的归因钉死为 `TIMEOUT`(6) 而不是 `CONNECT_FAILED`。
- **声明面收进 SDK（ADR-130，P1）**：新增 `sdk/declare`——`Declaration`/`Capability`/`Skipped`
  与 `YAML()`/`JSON()`/`SHA256File()`/`Abs()`/`Name()`/`Kebab()` 一处定义。`http:raw` 0.4.2 与
  `grpc:raw` 0.1.3 都改成别名 + 调用，两个插件的 `spec --yaml` 从此**逐字同形**（此前一个走 yaml 库
  编块状、一个手写内联 JSON）。协议知识仍留在各自插件里——`declare` 不认识 OpenAPI 也不认识 gRPC。
- **实例配置拼写 fail-closed（ADR-131，P1）**：`http:raw` 0.4.3 与 `grpc:raw` 0.1.4 显式列出自己认的
  `config:` 键，拼错即 `BAD_ARGUMENT` 并在 message 里给出认识的全表。此前 `spec_sha_256` 这类拼写会被
  静默忽略——**漂移检测没开而用户以为开着**。与 ADR-118（flag 层拼错不静默）同一口径。
- **门禁**：新增 CI job `e2e-grpc-declarative`（`STRICT=1 bash scripts/acceptance-grpc-declarative.sh`，
  37 条断言，仓库内 testserver，零外网零 docker），登记进 `docs/07 §3.1`；插件模块从 12 个变 13 个，
  `check-plugin-versions.sh` 同步。
- **如实记录的边界**：显式 `--debug=false` 与"没给 `--debug`"在 flag 层不可区分（宿主对 bool 总是下发，
  这是既定口径）；流式方法暂不提供能力；`Any`/扩展字段/proto2 group 不做专门投影（protojson 原样）；
  反射降级路径（v1→v1alpha）只有单测覆盖。

## 0.5.25 — 2026-12-18

对 0.5.24 的声明面做了一轮"用敌对 spec 打自己"的复核（ADR-126）。五处都不是解析失败，而是**解析成功、
结果与调用方想的不一样**——命令能跑、响应 200，唯独打到了另一个资源、或少了一个参数。

- **路径参数不再双重编码（`http:raw` 0.4.0 → 0.4.1，P0）**：插件曾先 `url.PathEscape`、传输层写入
  `url.URL.Path`（已解码形态）再编码一次，`a b` 实际发成 `/x/a%2520b`（服务端解码得字面量 `a%20b`），
  `100%` → `%2525`。现在值原样交给 `net/url` 编码；`/` `?` `#` 与 CR/LF/NUL 会改变 URL 结构，
  一律 `BAD_ARGUMENT` 并点名字符。
- **capability 名不得顶替内建能力（宿主 + 插件，P1）**：`operationId: get` 生成 `http.get` 声明后，
  宿主把它当成内建 `http.get` 的"另一个变体"，`--path` 被划给"兄弟插件"，`loom http get --path /x`
  当场失效且报错读起来像调用方拼错 flag。现在插件 `spec` 生成期即拒（exit 2），宿主对"声明重复表达
  同一插件已声明的能力"报 `CONFIG_INVALID`，命令树照建但**能力命令一律不执行**（元命令不受影响）。
- **声明不再静默丢参（插件）**：同一 operation 内两个参数归一后同名（query `id` + header `id`）、
  或参数名与通用修饰（`query`/`headers`/`body`/`content_type`/`max_bytes`）撞名 → 生成期报错。
  此前是后者静默覆盖前者：命令面少一个 flag，agent 会得出"这个 API 不需要它"。
- **Swagger 2.0 的 `basePath` 拼进路径**：此前整份 spec 少一层前缀，请求落到 404；而 404 在 loom 里
  是数据（ADR-059），于是它表现为一份"正常的空响应"。path item 的 `$ref` 同时展开（此前整条路径静默消失）。
- **诊断与路径**：声明的 `spec_file`/`instance_config.spec` 改为绝对路径（它会被抄进
  `instance.config.spec`，按 cwd 解析）；实例声明了能力但 `config.spec` 缺失/索引里没有该 operation 时，
  给出两句可执行的诊断而不是 `not implemented`；命令名归一撞车（`http.list_pets` 与 `http.list-pets`）
  报 `CONFIG_INVALID`。
- 测试：`plugins/http` +8、`internal/cli` +2；端到端脚本 23 → **32 条断言**（新增线上 request-target
  只编码一次、结构字符与 cookie 分隔符拒绝、生成期错误、Swagger2 basePath 真实请求）。CI 的
  `e2e-http-openapi` job 直接覆盖。

## 0.5.24 — 2026-12-17

- **一份 spec 长出一棵命令树（ADR-125，宿主 + http 插件）**：新增**实例级能力声明**——`config.yaml` 的
  `instance.capabilities`（内联）或 `instance.capabilities_file`（外部文件，相对 config 目录解析，二者
  二选一，同时给即解析期报错）。宿主把声明原样聚合进命令树（与 manifest 声明共用同一套聚合规则），
  **不认识 OpenAPI、不认识 HTTP**；声明只携带 `input`/`output` schema 与 `write` 标记。
- **`http:raw` 新增 `spec` 子命令（0.3.3 → 0.4.0）**：`loom-plugin-http-raw spec --file openapi.yaml`
  把 OpenAPI 3.x / Swagger 2.0 投影成能力声明（JSON；`--yaml` 只输出可直接落盘的 `capabilities:` 段）。
  覆盖：路径/查询/头/cookie 四类参数、本地 `$ref`（外链**参数**引用直接报错，不静默少一个 flag）、
  路径级参数合并、`requestBody`（OAS3 `content` 与 Swagger2 `in: body`）、无 `operationId` 时按
  `method + path` 派生、归一后撞名报错。
- **`http.<operationId>` 直接可调**：插件在 `Connect` 读 spec 并核对 `spec_sha256`（不符 →
  `CONNECT_FAILED`，message 给出重新生成的命令）；调用期把扁平参数还原成一次真实请求
  （路径占位符 `PathEscape` 替换、具名参数进 query/header/cookie、`--body` 原文透传）。
  具名参数与 `--query`/`--headers` 同键 → `BAD_ARGUMENT`「请只写一处」，不静默取舍。
- **命名只一条规则**：能力名是声明键（全小写 snake，与 `registry.validCapability` 同一字符集），
  命令名由 `_ → -` 得到（`http.list_pets` → `loom http list-pets`）。
- **出参零改动**：复用 `http.get`/`get` 的 `httpOutputSchema`，响应体仍原文透传（ADR-088）；
  spec 的 `responses` 不用来"结构化"结果。
- 测试：`internal/config` 8 条（内联/文件/缺文件/二选一/前缀/字符集/非 object/未实现不算错）、
  `internal/cli` 3 条、`plugins/http` 11 条；新增端到端 `scripts/acceptance-http-openapi.sh`
  （23 条断言，真起 python 对端逐项核对 method/path/header/cookie/body），已进 CI `e2e-http-openapi`。
- **已知缺口（不假称已修）**：宿主侧 go-plugin 收尾期偶发一行 stderr（`yamux: Failed to write header`，
  60 次 1 次；根因是 go-plugin 用 `yamux.Client(conn, nil)`，yamux 自己 `log.New(os.Stderr,…)`，
  日志器落在宿主进程里，绕过插件侧噪音过滤）；gRPC 的能力派生（`.proto`/reflection）只定了判据与
  形状，未实现。
- **明确不做（并记了理由）**：宿主解析 OpenAPI；每份 API 生成一个插件二进制；实例感知 manifest；
  把 requestBody 属性展开成 flag；远程 `$ref` 解析；把传输层从 netrpc 换成管道纯文本问答
  （方向成立，但要先写 ADR 并做三处保真补偿，退出条件写在 ADR-125 里）。

## 0.5.22 — 2026-12-14

- **"空数组"提示跟该参数自己的声明走（ADR-123，宿主）**：`--documents ''` / `'   '` 此前一律劝「要表达空数组请显式写 []」，可 `documents` 声明了 `minItems: 1`——agent 照这句改成 `--documents '[]'` 会被**同一个宿主**再拒一次（「至少要 1 个元素（minItems 声明），收到 0 个」），提示把人推进死循环。现在文案按 `minItems` 分岔：`minItems ≥ 1` → 「--documents: 不能为空，也不接受空数组（minItems N）；至少给 N 个元素」；没有 `minItems` 的（`pipeline`）才保留「要表达空数组请显式写 []」——那里的 `[]` 确实合法（= 全表）。两处触发点（`--f=`/`--f ''` 与"展开了但元素是空串"）共用 `emptyArrayMsg`。
- **插件侧元素级错自带 `--params` 前缀（ADR-123，SDK）**：`--params '[{"a":1}]'` 此前只回「params[0] 是嵌套对象……」，没有主语，agent 认不出是哪个 flag。现在五处元素级 message（数值无法解析、嵌套数组、嵌套对象、`$b64` 非法、类型不支持）都以 `--params ` 开头，并把修法写进同一句（二进制用 `{"$b64":"<base64>"}`，文档字面量请自行序列化成字符串）。**仍无 hint**：`types.PluginError` 没有 `Hint` 字段，加字段＝改传输契约，本轮不做（ADR-123 记录取舍）。
- 测试：`sdk/types/bind_test.go` 的 bad 用例循环新增 `HasPrefix(pe.Message, "--params ")`；`internal/cli` 新增 `TestEmptyArrayAdviceMatchesSchema`（`minItems ≥ 1` 的参数不许出现"写 []"，无 `minItems` 的必须保留）。
- **stdout 污染判定不再被时序漏判（ADR-124，宿主 P0）**：ADR-071 的"EOF 排空"依赖自研客户端的 `stdoutDone`，随 ADR-085 换官方 go-plugin 一起删掉了——`StdoutOK` 只在 `Count()>0` 时才等，而丢字节的场景恰好是 `Count()==0`。`TestEchoChaos` 因此在 run `49290299663` 的 macos job 拿到 `ok:true` 的正常信封（`duration_ms:42`）。现在 `Kill` **之前**先 `DrainStdout`（第一字节窗口 10ms → 有字节后连续 2ms 静默即排空 → 上限 300ms），顺序固定 `DrainStdout → Kill → StdoutOK`。
- 测试：`internal/runtime` 新增 `TestDrainWaitsLateBytes` / `TestDrainBoundedWhenNoBytes`；CI 三平台 build/test job 加 `TestEchoChaos -count=10`（单跑一次中不了这条竞态）。
- 代价（如实记）：每次成功调用多付一个 10ms 常量（排空第一字节窗口）；污染/错误路径不多付。
- **发版脚本接受 Windows 盘符路径（工具链）**：`scripts/release-package.sh` 与 `release-smoke.sh` 此前只认相对/POSIX 路径；Git-bash 下传 `D:\…` 时 `mkdir -p` 会建出一个叫 `D:\…` 的字面目录、GNU tar 把 `D:` 读成**远程主机**（`Cannot connect to D:`），产物写不到预期位置或直接失败。现在两处入口把盘符归一成 POSIX（`D:\x` → `/d/x`），相对路径与 Git-bash 路径不变；CI 的 release-dryrun 走相对路径，行为不变。
- 插件版本不 bump：能力、参数、声明一律未变，变的只是错误文本的**主语**，由 SDK 单点供给、五个驱动共用。
- **已知缺口（不假称已修）**：插件侧语义 `BAD_ARGUMENT` 仍无 hint；`--documents '[]'` 的 minItems 文案不带 `expected.given`。
- **四条口径取舍已决、全部维持现状（2026-12-15，无对外可见行为改变，故不新增 ADR）**：审计 detail 上限维持 200 **字节**（不换 rune、不分档）；网络盘上审计丢 30–45% 不加锁等待/退避重试（那是文件系统属性，采样是声明行为）；`db-mongo` DSN 缺库名不在 `config_schemas` 标 required/加 pattern（自写正则表达"必须带库名"＝ §1.1 禁止的自造分类器）；`db.query --max-bytes` 默认保持 `0` 不限、不设默认上限（§1.1 不制造能力天花板，该由 agent 显式提）。四条的依据与**翻案条件**见 `docs/09` §8.90。
## 0.5.21 — 2026-12-14

- **审计链不再因中文 detail 截断自毁（ADR-121，宿主 P0）**：`sanitize` 此前用 `detail[:200]` 按**字节**切，切在多字节字符中间产出非法 UTF-8；`encoding/json` 写盘时把坏字节转义成 `\ufffd`（6 字节），校验时解码成真正的 U+FFFD 再输出 `EF BF BD`（3 字节）——同一事实两串字节，**哈希必对不上**。干净 home 上一条 64 汉字 SQL 就能让链第 3 行断掉、`audit verify` 从此对整份文件报 `GENERIC/1`，不可自愈。现在按 rune 边界截断（`truncBytes` + `strings.ToValidUTF8` 兜底），上限仍是 200 字节。
- **doctor 的 audit 项纳入"链能否校验"（ADR-121，宿主）**：此前只算配对，断链 home 上 `audit verify` 全线报错而 doctor 仍 `ok:true`（自检说好、校验说坏）。现在 `chain{valid,records,bad_line}` 一并给出，`valid:false` → `ok:false` + 说清坏行；若已因"存储不可写/曾降级"红了，不会被泛泛的"链损坏"覆盖根因。
- **显式空值不等于"没给"（ADR-122，宿主 + mongo）**：`--filter ''` / `' '`、mongo `--documents ''` / `'   '` 一律 `BAD_ARGUMENT/2`「--<flag>: 不能为空；无条件请显式写 {}」。此前 `--filter ''` 在读路径上等价于无条件——**返回全表**，而写路径却被拒；`--filter ' '` 反而报错。`--params ''` 例外（空串与省略同为"不绑定"）。
- **JSON 文本入参的顶层形状由插件声明（ADR-122，宿主 + 四个 SQL 驱动）**：新增声明式键 `x-loom-json-top: "array"|"object"`，`params` 声明 `array`。`--params '{}'` / `'5'` / `'"x"'` / `'null'` 现在在**起插件之前**就 `BAD_ARGUMENT/2`（0ms，message 以 `--params` 开头、带 `hint` + 两张 flag 表 + `given`）。此前活库 62–184ms、死后端直接变 `CONNECT_FAILED`——agent 会去查库而不是改参数。
- **db-file 的连接延迟到第一次真正用到（ADR-122，插件）**：`Connect` 只记住 URI，`handle(ctx)` 才 `sql.Open` + `Ping`。此前 DSN 打不开时任何参数错都被 `CONNECT_FAILED` 抢先（mongo 在 ADR-119 已改，db-file 漏了）。
- 插件版本：db-mongo 0.1.11、db-file 0.1.8、db-postgres 0.1.15、db-mysql 0.1.13、db-oracle 0.1.9。
- **已知缺口（不假称已修）**：字符串数组"不展开"仍只有单测（全库无入参字符串数组，端到端造不出）；SQLite 多给 `--params` 仍静默；MySQL 0 参数交服务端 1064；插件侧语义 `BAD_ARGUMENT` 仍无 hint。
## 0.5.20 — 2026-12-14

- **入参顶层类型按 schema 判，`null` 不是"无条件"（ADR-120，宿主 + mongo）**：`config_schemas` 声明 `type: object` 的入参，宿主在起插件前核对顶层类型——`--filter '[]'` / `'null'` / `'5'`、`--sort '[]'` 都是 `BAD_ARGUMENT/2`（0–1ms，后端活不活都一样）。此前 `[]`/`null` 被当"无条件"**读全表**、`sort '[]'` **排序静默失效**、`'5'` 漏出 BSON 类型名并以 `GENERIC/1` 报错。无条件请显式写 `{}`；db-mongo 的 `docParam` 用同一句文案再判一次（插件是独立边界）。
- **`--params` 的个数不匹配归 `BAD_ARGUMENT`（ADR-120，SDK + 四个 SQL 驱动）**：`sdk/types.BindCountViolation` 一处判定四个驱动的固定措辞（`missing argument with index` / `unused argument` / `insufficient arguments` / `expected N arguments, got M`），统一回 `BAD_ARGUMENT/2`、message 仍是驱动原文。此前"参数写错了"被报成 `GENERIC/1`（"后端出错"）。
- **`--params` 的内容在起插件前预校验（ADR-120，宿主 + 四个驱动 schema）**：`params` schema 加 `contentMediaType: application/json`，宿主做 JSON 语法校验——`--params notjson` **0ms** 拒（此前 233ms，等建连），message 用 Go 解码器原文。
- **flag 取值解析失败也是同一个信封（ADR-120，宿主）**：`--max-rows abc`（非数字）、`--timeout`（缺取值）不再只有 pflag 英文原文和空 `instance`：补 `hint` + `expected.flags`，与 `--max-rows -1`（越界）同一副可修手段。
- **`expected.flags` 与 `expected.instance_flags` 两个字段并存（ADR-120，宿主）**：`flags` 是完整 command 面（判断"这个 flag 存不存在"），`instance_flags` 是本实例真正收的入参（照什么重试）。hint 指向后者——照全集重试会撞上兄弟 flag 拒绝、再拿到同一张表，形成循环。两表格式一致（都带 `--`）。
- **`--pipeline ''`/`--documents ''` 一类错的信封补齐（ADR-120，宿主）**：`argFail` 统一挂 `hint` + `expected`，空元素、数组文本残缺、混用写法、`paramViolation` 全部同一形状（0–1ms 拒）。
- 插件版本：db-mongo 0.1.10（`docParam` 顶层断言）、db-file 0.1.7（`params` 个数错归 `BAD_ARGUMENT`）、db-postgres 0.1.14、db-mysql 0.1.12、db-oracle 0.1.8（同一条映射 + `params` 加 `contentMediaType`）。
- **已知缺口（不假称已修）**：SQLite 的**多给**参数仍静默（`select ? as a` + `[1,2]` 返回 1）——`database/sql` 不暴露 bind 个数、modernc `NumInput()` 恒 `-1`，而自己数 `?` 会误拒合法语句；已写入 ADR-120 与 docs/03/09。

## 0.5.19 — 2026-12-14

- **参数错永远是 `BAD_ARGUMENT`，与后端活不活无关（ADR-119，宿主 + mongo）**：`required` 与数组 `minItems` 改由宿主按 `config_schemas` 的声明、在拉起插件**之前**判；db-mongo 的 `Connect` 不再 `Ping`（只解析 DSN、建客户端句柄）。此前同一句"少传 `--documents`"在活库上回 `BAD_ARGUMENT`（28ms）、在死角本上回 `TIMEOUT/6`（2002ms），agent 会去调大 `--timeout` 而真因是少参数。`--documents '[]'`、不给 `--documents`、不给 `--pipeline` 现在在后端不可达时也是 `BAD_ARGUMENT/2`（≈0ms）。
- **`expected.flags` 收敛成一个口径（ADR-119，宿主）**：兄弟 flag 拒绝与 unknown flag 现在给**同一张表**——`cmdFlags(cmd)` 一处产出，本地 + 继承、带 `--`、去重、按名排序（`db query` 为 16 项，含 `--config`/`--timeout`/`--output`）。此前一个是 7 项无前缀、不含全局 flag，另一个 16 项带前缀，agent 按一种格式解析就会拼错。hint 也改成"本命令的**完整** flag 表见 expected.flags"，不再声称"能用的"（兄弟 flag 也在这张表里）。
- **显式空值不再静默当空数组（ADR-119，宿主）**：`--pipeline ''` / `--documents ''`（含 `--f=` 形式）回「数组元素不能为空；要表达空数组请显式写 []」。此前 `--pipeline ''` 被当成 `[]` 直接跑全表，而 `--documents ''` 报错——同一种"给了个空的"两副处置；要全表请显式写 `[]`。
- **插件侧必填文案加 `--` 前缀（ADR-119，mongo）**：`--documents 必须提供非空数组`、`--pipeline 必须提供（空管道表示全表…）`，与宿主侧的 `--<flag>: …` 一致。插件侧语义错仍不带 `hint`（flag 表对它无帮助），这点在 ADR 里如实记为开着的账。
- 插件版本：db-mongo 0.1.9（`documents` schema 加 `minItems: 1`、`Connect` 去 `Ping`、必填文案加前缀）。

## 0.5.18 — 2026-12-14

- **两种数组写法不许混用（ADR-118，宿主）**：同一次调用里既有整段数组文本又有逐元素值，回 `BAD_ARGUMENT`「不要混用数组文本与逐元素写法」。此前两段各自合法的输入会被打成 `documents[0] 不是 JSON 对象`，把根因指错。
- **兄弟参数拒绝补 hint + expected.flags（ADR-118，宿主）**：`--sql 未由插件 db:mongo 声明` 这类错误现在带 `hint`（指向 help 的归属标记）与 `expected.flags`（本实例真正能用的 flag 表），与 unknown flag 同一副可修手段，agent 不必再跑一次 `--help`。
- **空数组的语义还给插件（ADR-118，宿主 + mongo）**：`[]` 展开成零个元素照常下发，`docsParam` 把 `required`（没给）与 `allowEmpty`（给了但为空）拆开。`--documents '[]'` 仍被拒（无可写，由插件说），**`--aggregate --pipeline '[]'` 放行**——MongoDB 接受空管道，等于全表；此前插件把 `required` 当"非空"用，是自造的能力天花板。
- **归属记号压成短标记（ADR-118，宿主）**：`[仅 mongo]`、`[仅 file/mysql/oracle/postgres]`，去掉 `db:` 前缀与重复的"其他驱动会 BAD_ARGUMENT"，记号含义在 docs/03 定义一次。
- 插件版本：db-mongo 0.1.8。

## 0.5.17 — 2026-12-14

- **兄弟插件的 flag 在 help 里说清归属（ADR-117，宿主）**：命令面是能力的并集，所以 mongo 实例下 `db query --help` 也能看到 `--sql`，照抄必吃 `BAD_ARGUMENT`。现在只有**部分**兄弟插件声明的键，会在这条 flag 的描述末尾追加 `仅 db:postgres 声明；其他驱动会 BAD_ARGUMENT`；全体声明的键（`--max-rows`）不加这句。运行期仍是 fail-closed，宿主不替你挑驱动、也不静默丢弃。
- **对象数组入参收两种等价写法（ADR-117，宿主）**：`items.type=object` 的数组入参既可以重复 flag，也可以**一次**给整段 JSON 数组文本（`--documents '[{"a":1},{"a":2}]'`）。判定从严：只有一个值且以 `[` 开头才展开，JSON 残缺或空数组都是 `BAD_ARGUMENT`——此前会被当**一个**元素，插件只能回"documents[0] 不是 JSON 对象"。字符串数组仍走 CSV/重复 flag，避免改写带方括号的路径字面量。
- **db-mongo 两种写法写明（ADR-117，插件）**：`documents`/`pipeline` 的 schema 描述注明两种写法等价，`loom schema` 与 help 口径一致。
- 插件版本：db-mongo 0.1.7（仅描述变化，行为一致）。
## 0.5.16 — 2026-12-14

- **六个 db 驱动的截断自述统一（ADR-116，插件）**：`db.query` 里 `truncated=true` 现在**必然**伴随非空 `warnings`。此前只有 db-file 说"行数到顶"，pg/mysql/oracle/mongo/redis 五个驱动只把标志翻成 true 就不出声，agent 拿到 `row_count:1000 / truncated:true` 无从判断"够没够、怎么多取"。
- **文案只有一份事实（ADR-116，SDK）**：新增 `types.TruncRowWarning(maxRows, unit)` 与 `types.TruncBytesWarning(maxBytes, count, used, unit)`；单位按驱动语义给（mongo 说"文档"，其余说"行"），两份文案都写明上限值、还有更多未返回、以及 `--max-rows 0` 不限 / 调大 `--max-bytes` 或分页取。
- **出参 schema 补声明 `warnings`（ADR-116，插件）**：pg/mysql/oracle/mongo/redis 的 `db.query` 出参此前没声明 `warnings`，真实结果却可能带它——现在补上，`loom schema` 与 result 一致。
- **Oracle 的行数截断同样自述（ADR-116，插件）**：Oracle 仍不支持 `max_bytes`（能力缺口，出参 schema 不声明），但 `max_rows` 到顶不再静默。
- 插件版本：db-file 0.1.6、db-postgres 0.1.13、db-mysql 0.1.11、db-oracle 0.1.7、db-mongo 0.1.6、db-redis 0.6.6。
## 0.5.15 — 2026-12-14

- **读写混跑不再产生假配对缺口（ADR-115，宿主）**：0.5.14 只有一条带 kind 标记的栈，读结果撞上未闭合的写 attempt 时会判 `result_only`，对面 `write_invoke` 又留在栈里成 `attempt_only`——10 写+10 读并发报 5+5，40+40 报 55+55（全部调用 ok）。现在读/写各一条未闭合计数（`invoke_result` 只回填读、`write_result` 只回填写），10+10、40+40 实测均 `balanced`。
- **没有 `audit.jsonl` 不再报"链断了"（ADR-115，宿主）**：`audit.Store.Verify()` 对 `os.IsNotExist` 返回空链 valid（`records:0`），与 0 字节文件、`audit list`、`doctor` 口径一致；新装机/CI 首跑不再红。
- **`--since` 边界收紧（ADR-115，宿主）**：显式传空串与 `0s`/`-1h`/自然语言同样回 `BAD_ARGUMENT/2`（此前空串静默当"无窗口"）；非法值收敛成一条文案模板。
- **窗口记录数显式化（ADR-115，宿主）**：带 `--since` 时信封额外给 `records_in_window`（窗口内 attempt+result），`records` 保持整份文件行数。
## 0.5.14 — 2026-12-13

- **审计配对改成逐条栈式判定（ADR-114，宿主）**：0.5.13 的 `unpaired` 是净差 `|attempt-result|`，历史欠账会把新账吃掉（旧账 result 多 57 条时，新增 25 条"有尝试无结果"反而让读数变小、方向指反）。现在按记录顺序做栈式配对、写/非写两条序列互不配对，输出 `attempt/result/attempt_only/result_only/balanced`。
- **`audit verify --since`（ADR-114，宿主）**：支持相对时长（`2h`/`30m`）或 RFC3339 起算点，只统计窗口内的配对（链校验仍覆盖整份文件）；其它写法回 `BAD_ARGUMENT/2`。
- **`doctor` 按最近 24h 判审计健康（ADR-114，宿主）**：`audit.pairing` 是窗口内读数并决定 `ok`，`audit.pairing_all` 只报历史总量——0.5.12 留下的 57 条缺口不再让升级后的 doctor 永久红。
- **审计定性为采样（ADR-114，文档）**：150 并发实测覆盖率约 48%（143/300），docs/05 写明"审计是尽力而为的可观测证据，不是账本/计费依据"，账本级数字取目标系统计数。
- **`--timeout` 墙钟上界修正（ADR-114，文档）**：帮助文案原写"约 6s=2×3s 锁等待+≤2s 回收"，算术自相矛盾；统一为 8s。
## 0.5.13 — 2026-12-13

- **握手超时不再被标成 `SDK_VERSION_MISMATCH`（ADR-113，宿主）**：`internal/runtime` 的 `SdkVersion` 握手此前对任何错误都返回 `SDK_VERSION_MISMATCH/4`，于是 `--timeout 20ms` 抖动时报出 `message` 写 `TIMEOUT`、`code` 却是版本不匹配、`exit 4`，还引导用户重装插件（与 D-09/D-10 同类）。现在 `sdkVersionErr` 先认已分类的 `TIMEOUT`/`CANCELLED`（`types.FromError`）与裹着的 ctx 结局（`types.CtxCodeOf`），**原样透传**为 `TIMEOUT/6` + hint + `expected.timeout`；只有真正的版本差异才落 `SDK_VERSION_MISMATCH`。
- **跳过审计时连结果记录一起跳过（ADR-113，宿主）**：ADR-112 允许锁等待超限时跳过 invoke，但结果记录仍会写，留下孤儿 `invoke_result`——链 valid，"一次调用一对记录"却已破。现在 `runInvoke` 里 invoke 写失败即不再写结果（不会出现"有结果没尝试"）；反向缺口（invoke 成功、结果落盘失败）无法消除，但被 `pairing.missing` 如实标注。
- **配对成为可事后观测的第二条不变式（ADR-113，宿主）**：新增 `audit.Store.Pairing()`；`audit verify` 输出 `pairing{attempt,result,unpaired,missing,balanced}` 并在不配对时给 warning（`valid` 仍只表示哈希链）；`doctor` 的 audit 检查改为读文件算配对，`unpaired>0` 时 `ok:false`。此前 `doctor` 只读进程内 `Healthy()`，别的进程跳过过它不知道。
- **`--timeout` 语义写明（ADR-113，文档）**：它只约束目标系统调用窗口；审计落盘不占窗口，墙钟最多可多超约 8s（2×3s 锁等待 + ≤2s 回收）。`--timeout` 帮助文案与 docs/03 都已注明，避免 Agent 侧按短看门狗误杀。
- **stderr 不是信封契约（ADR-113，文档）**：stdout 只允许一行信封；高并发下 stderr 可能含 go-plugin/yamux 噪声（`broken pipe`、`stream closed`）。Consumption 方不要用 `2>&1` 判信封，只看 stdout。

## 0.5.12 — 2026-12-13

- **审计锁不再无限期阻塞（ADR-112，宿主）**：`audit.lockedAppend` 的 flock 改为 `LOCK_NB` 轮询 + 指数退避，最多等 3s（Windows 用 `LOCKFILE_FAIL_IMMEDIATELY`）。等不到就**跳过本条记录**（不写 → 不产生链分支，`audit verify` 仍 valid），并在信封 `warnings` 写 `audit: cross-process audit lock not acquired within wait window`，`doctor` 的 `audit.healthy` 同步为 false。根因：云主机 hpvs_fs 上单次 flock 等待 1–7s，20 并发被逐级放大到 100s+。
- **审计等待不再占用 `--timeout` 预算（ADR-112，宿主）**：session 只建可取消基 ctx，带超时的操作 ctx 改在 `runInvoke` 里、审计写入**之后**创建，`instReq` 的 deadline 随之从操作起点算。此前审计阻塞会吃光 30s 窗口，最后报出假的 `plugin handshake timed out`。
- **TIMEOUT 的 `duration_ms` 不再被误读（ADR-112，宿主）**：hint 补明"duration_ms 还包含超时后的进程回收（最长 2s），不等于窗口长度"——那是 go-plugin 固定 Quit grace，不是窗口被吃。

## 0.5.11 — 2026-12-13
## 0.5.11 — 2026-12-13

- **`TIMEOUT/6` 带生效超时值（ADR-111 R-5，宿主）**：此前 `error.message` 只有底层原文 `context canceled`，窗口长度只能从 `metrics.duration_ms` 反推（`--timeout 30s` 报 `duration_ms:1041`）。现在 `message` 不变（I4），另给 `hint` + `expected.timeout`（如 `"500ms"`），明确"宿主 `--timeout` 窗口到期，不是目标系统报错"。已有插件级 hint 不覆盖。
- **配置不可解析时口径统一（ADR-111 R-4，宿主）**：同一台 home 上此前 `db query`/`status` → `CONFIG_INVALID/2`，`config show` → `BAD_ARGUMENT/2`，`plugin list` → `ok:true` 且无警告。现在 `config show` 改报 `CONFIG_INVALID/2`；`plugin list` 保持正常输出但在 `warnings` 追加 `config not parseable: …`（"文件不存在"仍属首启正常状态，不进 warning）。
- **`USAGE` 错误码进入契约枚举（ADR-111，文档）**：`audit export` 缺 `--out` / 导出到自身时用的 `USAGE` 只在 docs/02、docs/05 出现过，docs/03 §3.1 的码表没有它。已补入枚举并写明 exit 2。

## 0.5.10 — 2026-12-13

- **宿主静态分组不再"静默成功"（ADR-110 D-14，宿主）**：`plugin zzz` / `audit zzz` / `config zzz` 此前 stdout 0 B、stderr 打用法、**exit 0**（cobra 把 `flag.ErrHelp` 吞成 nil）。现在三个分组共用 `attachGroupRunE`：无参数 → 用法（stderr，exit 0）；不认识的子命令 → `BAD_ARGUMENT/2` 信封 + `hint` + `expected.commands`。动态分组也改成复用同一入口。
- **叶子命令的位置参数不再被当成"未知子命令"（ADR-110 D-11）**：`echo -i mem hello --bogus` 此前只报 `unknown command hello`、`commands:null`。`unknownVerb` 在叶子命令处停止判定；`applyVerbHint` 在候选为空时直接不发 hint。
- **多给的位置参数一律报错（ADR-110 D-12/D-15）**：`status zzz` / `doctor zzz` / `plugin list extra` 此前位置参数被静默丢弃、`ok:true`；`db query ... extra` 被说成 `unknown command`。新增 `noPositional`，message 为 `unexpected argument "x" for "loom status"：本命令只接受 flag，不接受位置参数`；`echo`/`schema`/`plugin adopt` 保持各自的位置参数上限。
- **同一根因一套文案（ADR-110 D-13）**：动态分组的"不是 db 下的能力"与重走参数的"不是子命令"统一为 `X 不是 <path> 下的子命令；最接近的是 Y`。
- **`schema <cap>` 区分"写错"与"没装"（ADR-110 D-16）**：名字不在命令树里 → `BAD_ARGUMENT/2` + 候选清单；名字存在但没有实例声明（含插件缺失）→ 保持 `SERVICE_NOT_AVAILABLE/4`。
- **配置未知键 fail-closed（ADR-110 D-07，config）**：顶层只认 version/instances，实例只认 id/plugin/config/credentials/root；`path:` 这类拼错的键在解析期报 `CONFIG_INVALID` 并点名键与实例，不再静默忽略后在调用时才炸。
- **db-postgres 0.1.12（ADR-110 D-08）**：`params` 描述不再写"语句须单条"这条我方规矩，改为协议事实（extended 协议只装一条语句，多语句由服务端原文报错，插件不预判；要一次执行多条请省略 params）。
- 读数见 `docs/09-acceptance.md` §8.74。

## 0.5.9 — 2026-12-13

- **带 `-i <实例>` 的解析期报错不再冒出假 hint（ADR-109 D6，宿主）**：0.5.8 为"按命令树重走参数"只跳了 `--flag value`，`-i` 的短 flag 值没被吃掉，实例名 `pg` 被当成"多余的子命令"，于是 `--output yaml`、未知 flag、`--max-rows abc`、`-i` 换位置这四类日常错误都附带 `hint:"pg 不是 db.query 下的子命令"` 且 `expected.commands:null`。现在 `unknownVerb` 按"这个 flag 吃不吃值"成对跳过（`takesValue` 查 Flags/InheritedFlags/根 PersistentFlags，布尔与 `NoOptDefVal` 不吃值，未知 flag 按值型处理），已识别的 flag 值不参与动词判定。
- **动词拼错时 `error.message` 与 `hint` 同源（ADR-109 D7，宿主）**：`db qery --max-rows 3` 的 message 长期是 cobra 的 `unknown flag: --max-rows`，而 hint 已指向 `qery → query`。现在根因是动词时 message 改写为 `unknown command "qery" for "loom db"（可用: …）`；根因不是动词时保持原文（I4）。
- 仅宿主改动，插件不变。读数见 `docs/09-acceptance.md` §8.73。

## 0.5.8 — 2026-12-13

- **`partial` 的单位统一为行（ADR-108 D1，db-postgres 0.1.11）**：上一轮 PG 报 `applied`=语句数、`unit:"statements"`，SQLite 报 `applied`=行数、`unit:"rows"`——同一字段两个单位，agent 拿它核对会算错。现在 PG 的 `applied` 是已完成语句的 `CommandComplete` 行数之和、`unit:"rows"`，另加可选 `statements` 保留"执行到第几条"。真 PG 三形态与库内行数逐条对账一致。
- **MySQL 仍不给 `partial`，但把原因写进契约（ADR-108「被否决的方案」，docs/03 §3.2.2）**：`go-sql-driver/mysql@v1.9.3` 的 `mysqlConn.Exec`（connection.go:340）失败时 `return nil, markBadConn(err)`，逐条 `affectedRows` 只在未导出的 `mc.result` 里、`*mysqlResult` 仅成功路径返回。重跑一遍去数会二次写入，反射读私有字段依赖上游实现——两条都不做。要精确读数请拆成独立 `db.write`。
- **动词拼错不再被 unknown flag 盖住（ADR-108 D2，宿主）**：`loom db qery --max-rows 3` 会被 cobra 先报 `unknown flag: --max-rows`，于是"能力名拼错"的修正位根本没机会执行，hint 把 agent 引向换 flag。现在按命令树重走参数（`unknownVerb`：子命令往下走，flag 连同 `--k v` 的值一起跳过），第一个不是子命令的词即拼错的动词，修正位指向能力名 + 该能力的 `expected.commands`。
- **配置坏掉时不再补"子命令不存在"（ADR-108 D3，宿主）**：config 解析失败 → 命令树为空 → 任何能力名都"不存在"；此时补动词 hint 等于把根因（配置不可用）降级成手误。`CONFIG_INVALID` 信封现在只留配置原文。
- **`file.chmod --mode 600` 直接可用（ADR-108 D4，file-sftp 0.3.3）**：旧口径只收十进制 0..511，`600` 被当成十进制 600 拒掉、必须写 384。现在按 chmod 惯例读八进制（600→0o600、644→0o644、0755→0o755），含 8/9 的数字（384、493）或 `0o` 前缀按字面进制，统一校验到 0..0777；入参 schema 上限放宽到 7777 并在 description 写明。
- **MySQL 多语句查询不再自带两条假警告（ADR-108 D5，db-mysql 0.1.10）**：ADR-095 实现的 `result_set_count` / `result_sets` 一直没进 manifest 的 `output_schemas`，宿主把**已声明的成功字段**判成未声明键。补进 schema 后成功路径 warnings 归零。
- 真后端读数见 `docs/09-acceptance.md` §8.72。
## 0.5.7 — 2026-12-12

- **PG 的 `partial.rolled_back` 改成按服务端事务语义算（ADR-107 D1，db-postgres 0.1.10）**：0.5.6 用 `PgConn().TxStatus()` 判定，但 PG 把一条 Query 里的多条语句放在**同一个隐式事务**里执行，报错后整批回滚、状态又回到 `'I'`——于是真 PG 16.4 上 `INSERT 1; INSERT 1`（无 BEGIN）失败时信封说 `rolled_back:false`，而库里是 0 行。现在只认服务端确实回过 `COMMIT`：`rolled_back = !(results 里出现过 COMMIT)`，`applied`/`rows` 只统计非事务控制语句。真库三种形态实测：显式事务失败 → `true`/`count=0`；隐式多语句失败 → `true`/`count=0`；`INSERT;COMMIT;INSERT` 失败 → `false`/`count=1`。判定抽成纯函数 `summarizeCompleted` 并被 `TestSummarizeCompleted` 锁住。
- **MySQL 失败批不再被执行两次（ADR-107 D2，db-mysql 0.1.9）**：`write` 先走 `Raw` 取 `AllRowsAffected`，失败时返回 `ok=false`，调用方又会**降级到 `ExecContext` 再跑一遍同一条语句串**——真 MySQL 上 `INSERT 8001; INSERT 8001` 失败后第一行被写了两遍（`count(*)=2`）。现在 `rawAffected` 返回三态，只有"驱动没有 `Execer` 通道"才允许降级；失败即返回错误。失败时还会在同一条连接上发 `ROLLBACK`，不把未结束的事务还回连接池（此前 `BEGIN` 之后失败，池里的下一位使用方会继承那个事务）。
- **真后端验证面补齐（docs/09 §8.71）**：云主机上拉真 PG 16.4 / MySQL 8.0.40 / Redis 7.2.5 / MongoDB / Kafka 3.7 / mosquitto / sshd(SFTP) / httpbin，把 PG、MySQL、Mongo、Kafka、MQTT、SFTP 的成功路径全部跑通并留读数（含 `audit verify` 8 路并发 `valid:true`）。Oracle 仍无真实实例，继续标注缺口。
- 宿主只 bump 版本号（承载两个插件 patch）；顺带修一处缺空格的错误文案（`实例 lite声明的驱动` → `实例 lite 声明的驱动`）。

## 0.5.6 — 2026-12-12

- **`partial.rolled_back` 按真实事务结局算（ADR-106 D1，db-file 0.1.5 / db-postgres 0.1.9）**：0.5.5 把它写成了常量 `false`——调用方自写 `BEGIN; …; COMMIT;` 中途失败时，数据库其实已回滚，信封却说"没回滚"。现在 `db:file` 在同一条连接上发一次 `ROLLBACK` 让数据库回答（成功=有未提交事务→`true`，报 `no transaction is active`=已提交→`false`），`db:postgres` 用 `PgConn().TxStatus()`（`'I'` → `false`，`'T'/'E'` → `true`）。实测：显式事务 `[[0]]` 对 `rolled_back:true`，隐式多语句 `[[1]]` 对 `rolled_back:false`。
- **`db.write` 的 `affected` 与 `commands` 分开（db-redis 0.6.5）**：此前 Redis 数"命令条数"，`DEL k1 k2 k3` 真删 3 个键却报 `affected:1`。现在 `affected` = 各命令整数回复之和（`SET` 回 OK → 0，`DEL` → 3），`commands` = 实际执行条数；入参/出参 schema 同步写清（ADR-106 D2）。
- **`db.query` 跑 `SCAN` 家族时补 warning（db-redis）**：说清 `rows[0][0]` 是游标（`"0"`=本轮扫完）不是键名，续扫用 `db scan`；形状不改（ADR-106 D3）。
- **`doctor` 每项都有显式 `ok`（ADR-106 D4）**：`instance_binary:*` 成功时不再靠"字段缺席"表达通过，`ok:true` + `verifies:"binary_present_and_executable"` 一起读。
- **超时信封保留驱动原文（`sdk/client`，ADR-106 D5）**：软取消宽限期内插件返回错误时，message 用插件原文——`Get "https://httpbin.org/delay/10": context deadline exceeded` 不再被改写成 `rpc call Invoke cancelled`；码仍按 ctx 结局定（`TIMEOUT`/6）。
- **`cache.get` / `cache.del` 也带"进程内、跨调用不存在"的 warning（cache-memory 0.1.3，ADR-106 D6）**：`found:false` 是事实，原因一起给。
- **db 业务错误码不细分类（口径不变，落成 ADR-106「被否决的方案」）**：`UNIQUE constraint failed` / `WRONGTYPE` / `wrong number of arguments` 一律 `GENERIC`(1) + 驱动原文；分类归目标系统（AGENTS §1.1 / I5 / ADR-064/079）。

## 0.5.5 — 2026-12-12

- **`${VAR}` 未定义即报错，不再静默造库（ADR-105 D1）**：`config:`（递归）/`credentials:`/`root:` 里的 `${NAME}` 现在展开环境变量；未定义、未闭合、空名 → `CONFIG_INVALID`(2) 并点名变量。此前 `dsn: "${LOOM_PROBE_DSN}"` 在变量没设时被当字面量交给 SQLite，会在工作目录**造出一个名为 `${LOOM_PROBE_DSN}` 的 0 字节库**并让 `SELECT 1` 返回 `ok:true`。只认 `${NAME}`：`$1`、`$$`、裸 `$` 不展开，不做 `${NAME:-默认}`。
- **失败信封能回答"改了几条"：`error.partial`（ADR-105 D2，db-file 0.1.4 / db-postgres 0.1.8）**：多语句写在中途失败时，`error.partial` 给出 `{"applied":n,"unit":"rows|statements","rolled_back":false}`，让 agent 知道别按 `ok:false` 重放整批。`db:file` 用 SQLite `total_changes()` 差值、`db:postgres` 用已完成 `CommandComplete` 计数；mysql/oracle 取不到就不填（不造数）。**仍不代包事务**（ADR-029）。顺带修 `DecodeWireError` 重建对象丢字段的问题（否则 `partial` 恒为 `null`）。
- **命令面跟着已安装插件走（ADR-105 D3）**：插件装了但 config 里没为它声明实例时，命令与 `schema` 此前都不存在，调用退化成 `BAD_ARGUMENT: unknown command "cache"`；现在扫插件目录（走 manifest 缓存、命中零进程）把能力挂进命令树，执行时给 `UNKNOWN_INSTANCE`(2)。`capInstances` 仍只记配置实例。
- **Redis 不再吞引号字符（ADR-105 D4，db-redis 0.6.4）**：`SET k "{"uid":1}"` 会被旧分词器静默写成 `{uid:1}` 且 `ok:true`；现在闭合引号后紧跟非空白即报错，并提示"整体单引号包裹"或"内部 `\"` 转义"。
- **`plugin list` 从 3.4s 降到"一次最慢握手"（ADR-104 D1）**：它此前逐个 `registry.ReadManifest`，每个插件都真起一个进程做 `validate` 握手——磁盘缓存（`ReadManifestCached`）早就写好了，只是这条命令没走它。现在改走缓存 + 并行握手（上限 8），缓存命中零进程启动。`plugin show` 同步走缓存。
- **`doctor` 把射程说全（ADR-104 D2）**：检查名 `instance:<id>` → `instance_binary:<id>`，加 `verifies:"binary_present_and_executable"`，成功时 detail 明写 `connectivity NOT verified`，信封增 `scope:"host-only"`。此前 PG 没启动、broker 在 `192.0.2.99` 上，doctor 全绿——绿得没错，但它没说自己绿的是"文件在"。**不新增"真连"**：没有安全且通用的探针，属能力面扩张。
- **`cache.set` / `cache.del` 不再假成功（ADR-104 D3，`cache-memory 0.1.2`）**：回 `ok:true` 然后下次 `get` 必然 miss，是这套输出契约里最贵的一种谎；现在一律 `SERVICE_NOT_AVAILABLE`(4)，message 写明"一次调用一个插件进程"，`write_capabilities` 随之删除。`cache.get` 保持 `found:false`（"这里什么都没有"是事实）。修订 ADR-091 决策 3。
- **`loom schema` 接受 `--capability`（ADR-104）**：与位置参数同义，同时给则 `BAD_ARGUMENT`。此前按"flag 才叫参数"的直觉写 `schema --capability db.query` 只会拿到空视图。

## 0.5.4 — 2026-12-12

- **宿主 0.5.4**：只 bump 版本号（本版无宿主行为变化）；承载 `mq:mqtt 0.2.6`（TLS）与五个 db 驱动的 `db.schema` 上限 patch，SDK 同步 `sdk/v0.3.1`。
- **`mq:mqtt` 支持 TLS 证书材料（0.2.6，ADR-103）**：实例配置新增 `tls_ca` / `tls_cert` / `tls_key`，自签 CA 与双向 TLS 的 broker 现在能连（此前只能走 paho 默认、只认系统根）。三条 fail-closed：明文 `tcp://` 给了证书 → `BAD_ARGUMENT`(2)（不静默丢掉加密配置）；`tls_cert`/`tls_key` 只给一半 → `BAD_ARGUMENT`(2)；文件读不到或不是 PEM → `BAD_ARGUMENT`(2)。**不提供 skip-verify**。真机取证（mochi-mqtt v2.7.9，明文 `:18830` + 双向 TLS `:18883`，openssl 自签）：正向 publish/consume 通（`qos:1`、`retain:true`），缺 CA → `CONNECT_FAILED`(5) `x509` 原文，缺客户端证书 → `CONNECT_FAILED`(5) `tls: certificate required`。
- **`db.schema` 上限变成可复现夹具**：新增 `scripts/acceptance-schema-cap.sh`（纯 Go、零外部依赖，`db:file` 造 300 表 × 101 列）+ CI job `e2e-schema-cap`（`STRICT=1`，16 项 PASS）。ADR-102 当初是手工造 250 表、验完 DROP，不可复现；现在每次合并都重跑一遍截断点、信封字节、告警文案与对照组的 `truncated:false`。
- **SDK 打 `sdk/v0.3.1`**：SDK 代码已领先 `sdk/v0.3.0`（错误 JSON 化 + `OrderedObject` 等），骨架 `sdkModuleVersion` 与 `examples/sdk-plugin/go.mod` 同步到 `0.3.1`，外部作者可 `require github.com/waylondev/loom/sdk v0.3.1`。
- **`db.schema` 加信封字节上限（ADR-102，五个 db 驱动各 +1 patch）**：`tables` 数组按 JSON 字节累计不超过 1 MiB，超限按**整表**从头保留、其余省略，并恒给 `truncated`（未截断为 `false`）+ `warnings`（保留数/总数/下一步）。真机取证（PG 16.4 临时建 250 张 × 101 列）：改前信封 1,101,913 B、agent 一次吃光；改后 `tables 134 张`、`truncated: true`、warning 写明"仅返回 134/251 张表"。正常库（lite/redis/mysql）`truncated: false`，`db.query` 无回归。不加过滤入参、不改写 SQL、不自动降级成摘要模式。
- **`mq:mqtt` 消息元数据透传（0.2.5）**：`mq.consume` 的每条消息补 `qos` / `retain` / `dup` —— broker **实际投递**的属性，不是订阅时请求的 qos。agent 据此能分辨"retained 补位消息 vs 实时推送"和"QoS1/2 重发造成的重复投递"。`retain` 与 `dup` 在真机（本地 mochi broker）取证：retained 消息 `retain:true`、实时推送 `retain:false`、`qos:1` 为实际值。
- **`mq:mqtt` 默认 `client_id` 改为每次随机**：MQTT 同 client_id 再连会踢掉前一条连接，而 agent 会并发调 consume/publish，固定默认 `loom-mqtt` 会让两次并行调用互相顶掉（实测：实时消费一条都收不到）。显式配置 client_id 仍原样使用，便于按 client id 配 broker ACL。
- **缺口如实记录**：MQTT5 user properties 无法透传（`paho.mqtt.golang` v1.5 只支持 3.1/3.1.1），换客户端库属扩依赖，不做。
- **文档结构整理（README 只留"是什么/怎么跑"）**：README 从 467 行压到 171 行——安装、配置、凭据、常见误用移入 `docs/11-getting-started.md`，各驱动配置（PG/Redis/Kafka/SFTP/HTTP、云免费实例、续读分页、令牌缓存口径）移入 `docs/12-connectors.md`，历史审计报告移到 `docs/audit/`；`index.html` 同步精简（去掉架构图/适用场景/设计取舍正文，只留 hero + 快速开始 + 插件 + 错误码 + 文档索引），版本号对齐 0.5.3。README 仍保留机器门禁需要的三段结构（能力表、插件目录树、审计事件计数），`TestDocs*` 全绿。
- **错误改为类型化通道：`PluginError` 跨进程编成单行 JSON（协议号 bump 到 0.3.0，ADR-101）**。旧形态是 `<CODE>: <message>` 文本前缀，目标系统报错自带冒号（`dial tcp 127.0.0.1:3310: connect: refused`）时前缀切分会把 `dial tcp 127.0.0.1` 误当 code → 静默退化成 `GENERIC`（真机取证：MySQL 死端口由 `GENERIC/1` 修正为 `CONNECT_FAILED/5`，message 逐字保留）。旧前缀保留为回落，`PluginError.Error()` 不变（日志/信封仍给人读）。
- **未登记结构体在编码前判死（ADR-100）**：`types.Canonical` 改 `(any, error)`，报错带**路径 + 类型名**（`$.doc 是 myDoc：结构体不能上 wire…`），不再等到 gob 编码端崩成 `reading body unexpected EOF`；可上 wire 的只有 `map/slice/标量/[]byte` + `sdk/types` 登记过的载体（`RegisterWireStruct`，当前仅 `OrderedObject`）。
- **声明边界加守卫**：`scripts/check-plugin-versions.sh` 对账 `plugin.yaml` 的 `version` / `sdkVersion` 与代码常量、`types.SDKVersion`，并进 CI lint job（此前 version 已两次对不上，sdkVersion 无守卫）。
- **修 `Makefile build-plugins` 漏掉 `plugins/db-mongo`**：发布包会带旧 mongo 二进制，install 时 MANIFEST_MISMATCH。已补 12 个插件全编。
- **文档/编码一致性复查（纯修正，零行为变化）**：`docs/04` 曾被打进 NUL 与制表符，正文里出现 `现 \0.2.0`、`= <TAB>ypes.SDKVersion` 这类不可见脏字节（`git` 已把它当二进制处理）；`examples/sdk-plugin/README.md` 与 `plugins/cache-memory/plugin.yaml` 是 CRLF。已全部修回 LF + 现行口径（协议版本 0.3.0），并全仓扫了一遍控制字符（`*.md/*.go/*.yaml/*.sh/*.json` 零命中）。

- **撤掉写侧的 `encoding` 入参，改成"写什么就是什么"**（`file.write` 0.3.2、`mq.publish` 0.4.6 / 0.2.4）：写侧只收 UTF-8 原文，解码交给调用方。读侧仍自述 `encoding:"base64"`（没有类型信息就只能照字节给，并说清）。理由：入参是替调用方改语义，出参才是如实自述——这个不对称是刻意的。
- **`db:mongo` 不再丢字段顺序**（0.1.5）：`bson.D` 解出来按原序进 JSON。踩坑：第一版用插件私有类型，**gob 上 wire 直接报 `gob: type not registered for interface: bson.E`**（真机一跑就现形）——跨进程 interface 的具体类型必须两端都注册过，所以载体落在 `sdk/types.OrderedObject`（struct，`MarshalJSON` 按原序输出，校验层按 `reflect.Struct` 认作 object）。真机回读 `{z:1,a:2,m:{y:3,b:4}}` 字段顺序与写入一致。
- **补上"真产品 + 真鉴权"这块缺口：本机真 Jenkins 2.580.3 八项场景全通**（`docs/09` 新增专节）。对端是 `jenkins.war` + 本地用户库（`admin`，匿名读关闭，`useCrumbs=true`），不是夹具：鉴权 GET 200/匿名 403/错密码 401/带 crumb 的 POST **201 + queue location（真排队）**/不带 crumb 的 POST 403 `No valid crumb`/构建后 `lastBuild` 为 `number:1, result:SUCCESS`/`--max-bytes 300` 截断自述/404 原文。审计同时核对：8 次调用无一处记录口令。附一条口径：Jira / Confluence 当年是协议级服务（`api_atlassian.py`），**不是真产品**（需 license + 数 GB），不要当成"真产品已验"。
- **工具链升到 go1.26.12 + x/net v0.64.0（修 govulncheck 新报两条漏洞）**：`GO-2026-7051`（net/http IDNA）、`GO-2026-7052`（httputil.ReverseProxy）。升版后 `go mod tidy` 把 `github.com/spf13/pflag` 的 `// indirect` 摘掉——这是**事实归位**（`internal/cli/root.go` 直接 import 它，此前标注是陈旧的）。于是 `scripts/check-host-deps.sh` 的白名单补一行 `spf13/pflag`（cobra 的 flag 解析底层，非业务驱动，v1.0.9 本来就在 go.mod 里）。白名单仍只放 CLI/配置/凭据/插件传输四类，没有放开任何数据库/缓存/消息/文件传输驱动，薄宿主判据不变。踩坑记录：先把 `// indirect` 硬贴回去，build 能过，但 `release-package.sh` 立刻报 `updates to go.mod needed`，`release dryrun` 两平台全红——go.mod 的标注可以说谎，go 命令不会陪你说谎，按事实改才对。
- **ADR-099 二进制口径统一（不再自行包装/转写，三处纠偏）**：
  - `db:mysql`（0.1.7）：**删掉 `normalizeDSN`**，用户 DSN 原样交驱动。此前没写 `multiStatements` 就静默追加 `multiStatements=true`——插件替用户拆掉驱动默认的注入防护，信封里还一个字不说。现在按驱动语义失败、错误原文透传；`db.query`/`db.write` 的 `sql` 描述写明"多条语句需 DSN 显式 `multiStatements=true`"，agent 读 schema 就能自己修。
  - `db:mongo`（0.1.4）：`bson.Binary` 与 `bson.Raw` 兜底改出 `{"$b64":"..."}`（`types.BinaryValue`），与 pg/mysql/file/oracle 同形。裸 base64 串让 agent 分不清字节与字面量。
  - `http`（0.3.3）：`Transport.DisableCompression = true`——此前 Go 传输层偷偷加 `Accept-Encoding: gzip` 并自动解压、抹掉 `Content-Encoding`，与 ADR 自述"不自行解压"不符。现在与 curl 默认一致；调用方显式要 gzip 时 body 按字节原样（`encoding=base64`），`content-encoding` 保留。另：截断且 `bytes_total=-1` 时 warnings 补"总量未知（chunked）"。
  - `file-sftp`（0.3.1）/`mq-kafka`（0.4.5）/`mq-mqtt`（0.2.3）：`file.open`、`mq.consume` 每条消息补 `encoding:"base64"`（与 http 同名字义）；`file.write`、`mq.publish` 接受可选 `encoding`（缺省 `utf8`），`open→write`、`consume→publish` 可直接回喂。
  - 真实公网闭环（无认证公开实例）：Jenkins `ci-builds.apache.org`、Jira `issues.apache.org`、Confluence `cwiki.apache.org`，三家 status 即数据、body 原文、截断自述（见 09 §已知缺陷上方）。
- **说明性补充（不改任何行为）**：redis `db.query` 的 `sql` 描述写明"回复按结构原样映射、SCAN 家族 `rows[0][0]`=游标 / `rows[1]`=成员列表、插件不解释命令语义"（db-redis 0.6.2）；`docs/09` 记入两条口径（db 以 Linux 真机为权威证据、redis 形状属协议本身）。
- **db 族新增 `--max-bytes`（ADR-097）**：`max_rows` 只管行数，`SELECT *` 撞大文本/JSONB 列时形同无上限（实测 500 KB 单格、信封 500,279 B、`truncated:false`）。pg/mysql/file/redis/mongo（含 mongo `db.aggregate`）统一加字节预算，缺省 `0`=不限；超预算即停并写 `truncated=true` + `warnings`，单行本身超预算时返回 0 行而不是越界。共用 `sdk/types.BudgetRows`，不新增统一输出层。
- **审计不再记载荷原值（ADR-098）**：`detail` 里 `params`/`documents`/`update`/`value`/`content` 只写 `<payload N bytes>`；`sql`/`command`/`key`/`path` 等意图字段照常记录。根因是形态脱敏认不出任意 token（`S3cr3t-…` 原样落盘）。
- **验收：公网对端断言加重试（`assert_net`）**：同一断言重试 3 次，仍 `CONNECT_FAILED` 才记 `SKIP`（环境），其它错误照常 `FAIL`。三轮复跑中 MQTT 第 3 轮 2 条 `CONNECT_FAILED` 首次触发该分支。
- **业务场景 S4**：大字段不撑爆上下文（无上限复现 500 KB → 加预算 590 B、`truncated=true`、warnings 自述、部分行保留 3/5）。
- 插件版本：db-postgres/db-mysql 0.1.6、db-file 0.1.2、db-mongo 0.1.3、db-redis 0.6.1。

- **宿主 0.5.3：能力名拼错时的建议改为两条纯结构规则**（`internal/cli/root.go` / `dynamic.go`）：编辑距离最近（`qery` → `query`）与唯一前缀（`q` → `query`）。**不维护任何别名表**——命令树就是能力名（`db.query` → `loom db query`），加别名会让宿主变胖且要长期维护；代价是 `db exec` 这类"同义词幻觉"仍然只落到 `expected.commands` 全清单，不猜。
- **`echo` 的 `BAD_ARGUMENT` 补 `hint`**：此前只有一句自然语言，是全项目唯一一条"缺少必填参数却不给修正位"的错误（03 §3.2 要求给得出下一步就别让调用方猜）。
- **`http` 0.3.2：`bytes_total=-1` 自己说出来**：对端未声明长度（chunked）时加一条 `warnings`（"本次实际收到 N 字节，见 size"）。`size`（本次收到）与 `bytes_total`（整份长度，未知为 -1）并列时最容易读错，按 ADR-090 的老规矩不猜、说清楚。
- **`acceptance-file.sh` 加夹具探测**：`127.0.0.1:2222` 不可连时不再逐条判红，而是整段 `SKIP 33` + `exit 3`（环境缺失，不是产品失败）；`STRICT=1` 下仍判 `FAIL`（CI 的 sshd 夹具必须齐备）。

- **插件族全覆盖实测（09 §插件族全覆盖矩阵）**：`probe_extra.py` 补上 `db:file`(SQLite) 8 项、`echo` 4 项、`cache:memory` 2 项，本机 14/14；四后端 36/36、Kafka 12/12、mqtt 10/10、http 14 PASS。
- **验收断言去夹具化**：Kafka 4.1（`count:1` → `≥1`）、4.3（任一分区非零 → 分区 `available` 之和 >0）、4.5（未知 topic 必报 `[3]` → 一次性 topic 探测两轮，broker 开着 `auto.create` 时 `SKIP` 并说明）。本机夹具与 CI 形状不同不再假红，`acceptance-mq.sh kafka` 15 PASS / 1 SKIP。
- **插件版本号双写修复**：`plugin.yaml` 与插件 `main.go` 的 `version` 漏同步会 `MANIFEST_MISMATCH`；本轮统一（db-mysql / db-postgres / db-oracle `0.1.5`、db-file `0.1.1`）。
- **ADR-095 `db.query` 多语句结果集对齐真实 CLI**（`db-mysql` / `db-file` / `db-postgres` 0.1.5，SDK 新增 `types.CountStatements`）：
  - MySQL 返回全部结果集：`result.result_set_count` + `result.result_sets`（第 2..n 组，与 `result` 同形状）；此前只回首个且 `ok:true`、`warnings:[]`，`UPDATE …; SELECT count(*)` 的校验结果被静默丢弃。
  - PG / SQLite 驱动给不出后续组（pgx v5 无 `NextResultSet`；`modernc` 不实现 `driver.RowsNextResultSet`），改为在 `warnings` 里如实说明"共 N 条、本次返回第 1/最后 1 条、要逐个取请拆成独立调用"。
  - 单语句信封形状一字未改（无 `result_set_count`、`warnings:[]`）。

## v0.5.2 — 断言原语收成一份，验收结果分四类（2026-12-06）

> 版本：宿主 `0.5.1` → `0.5.2`；插件零改动（12 个 module 版本不变）。
> 没有新增能力，全部是**让"验过"这件事本身可被验证**。

- **断言原语收口到六个脚本 + 结果分四类**：`acceptance-file.sh` / `acceptance-http.sh` /
  `acceptance-mq.sh` 删掉各自的 `ok/bad/assert/skip`，改 `source scripts/lib-assert.sh`（此前 file 与 http
  的 `skip()` 连 `STRICT` 都没有，等于那两条的 SKIP 分支既没被执行过、也无法判红）。`lib-assert.sh` 新增
  第四类结果 `N/A`：**设计上不存在这一格**（如 http 的"语义错 → GENERIC"）与"条件没给"必须分开，
  否则一开 `STRICT` 就把设计性空缺判成失败。汇总恒打印 `PASS / FAIL / SKIP / N/A` 四数（09 §8.57/§8.58）。
- **http 的 SIGINT 用例从 `SKIP` 改重试**：信号早于宿主装好 handler 是竞态，不是分类错误——重试最多 3 次，
  3 次仍早到才 `FAIL`（那说明宿主真没装 handler）。于是 `e2e-http` 可以直接以 `STRICT=1` 当门禁。
- **`e2e-file` 接入双向自检**（`--unset SFTP_DENIED_DIR`，5.3 目录无权必须 SKIP）；`e2e-mq` /
  `e2e-mq-security` 的五个 MODE 全部带 `STRICT=1`（它们没有 SKIP 分支，缺凭据是 `${VAR:?}` 硬失败，
  加 STRICT 是防以后有人补一个 `skip()` 就静默变成"验过"）。
- **`SKIP` 也要被验（扩到全部后端）**：`PASS/FAIL/SKIP/assert` 收进 `scripts/lib-assert.sh`（三个
  `acceptance-*.sh` 共用一份，`STRICT` 语义与 `!子串` 否定断言不再各写一遍）；新增
  `scripts/acceptance-selfcheck.sh` 跑两个方向——正向 `STRICT=1`（一格都不许 SKIP）、反向
  `--unset <VAR>`（必须 SKIP、退出码仍 0），并核结构不变量 `反向 PASS+SKIP == 正向 PASS`
  （比"PASS 应等于 31"这种魔法数更难过期）。CI 里 pg / mysql / redis / mongo / oracle 五个后端
  的步骤全部改走它，都在现成 job 内，没有新增 job。`acceptance-db.sh` 无 SKIP 分支，不套自检（09 §8.57）。
- **`release-dryrun` 扩到 windows/amd64（原生两档）**：smoke 会**执行**包内宿主跑 `loom version`，
  交叉编译的产物在别的 runner 上跑不了，所以按 goos 分档——`linux/amd64 @ ubuntu`、`windows/amd64 @ windows`
  （`.exe` + Git-bash 分支，与 linux 的 tar 路径不是同一条；v0.5.0 那次正是本地重打 windows 包才发现差异）。
  darwin 两档仍只在 tag 流程的原生 macos runner 上验，这条边界写进 09 §8.55、07 §3。
- **`TestWorkflowJobWiring`：把"job 装配"也变成门禁**。v0.5.1 首发失败（publish 缺 checkout → `exit 127`）
  那类错误 `release-dryrun` 结构上照不到，于是加一条静态契约测试（跑在 `build-vet-test`）：`run:` 引用
  `scripts/` 的步骤所在 job 必须先 `actions/checkout`；用到 `$TAG`/`${TAG#v}` 的步骤必须有 `env: TAG`。
  两条都先写了负例验红（删 checkout / 删 env TAG 各报一次），否则第一版把判据写成字面量 `${TAG}`
  会对着 `${TAG#v}` 空跑成绿（09 §8.55、07 §3）。
- **CI 实测**：run `47650942898` 16 job 全绿。`e2e-file` `acceptance-selfcheck ok`（正向 33 PASS / 0 SKIP；
  反向 32 + 1 = 33）；`e2e-http` 以 `STRICT=1` 跑出 `PASS: 14 / SKIP: 0 / N/A: 1`，SIGINT 那条第 1 次即中；
  `e2e-mq`（kafka 16 / paging 19 / mqtt 10）与 `e2e-mq-security`（kafka-sasl 18 / mqtt-auth 10）全部 `SKIP: 0`。


## v0.5.1 — 把"发版路径"和"最后一格错误码"都变成 CI 事实（2026-12-06）

> 版本：宿主 `0.5.0` → `0.5.1`；插件零改动（12 个 module 版本不变）。
> 这一版没有新增能力，全部是**把"只有打 tag 那天才验一次"的东西提前到每次 push**。

- **发版路径进 CI**：`release.yml` 里的解包断言抽成 `scripts/release-smoke.sh`（版本注入 == 文件名版本、
  stdout 单行、体积 <10MB、插件个数 == `plugins/*/` 目录数、插件文件名合约定、`.sha256` 与产物相符），
  `release.yml` 与新的 `ci.yml` job `release-dryrun` 调同一份；后者每次 push 打一个 linux/amd64 包并跑断言，
  于是"打包/断言写错"不再等到打 tag 才暴露。边界如实写：它只覆盖 linux/amd64，五平台矩阵仍只在 tag 流程里（09 §8.55）。
- **错误码矩阵最后一格补上**：`db-mongo` 的 `6`（TIMEOUT）从"未做断言"变成 CI 真断言——服务端
  `failCommand` failpoint 让 `find` 阻塞 8s，`--timeout 2s` 时 2~3s 返回 `TIMEOUT`。控制通道是
  `plugins/db-mongo/cmd/mongofail`（官方驱动跑 `configureFailPoint`），**不进能力面**；账号用 `MONGO_ADMIN_DSN`
  （只开 failpoint，不参与授权判定）。缺条件时不冒充：`SKIP` 并写明缺的是哪一条（09 §8.56）。
- **`enableTestCommands` 逼出的一条 CI 事实**：service 的 `options` 是给 `docker create` 的**参数**，
  塞不进容器命令——`--setParameter` 会让 docker 自己报 `exit 125`，容器根本没起（run `47627981300`）。
  mongo 因此从 `services` 改为 `docker run … mongo:7 --setParameter enableTestCommands=1` + 自等就绪，
  这条约束写进 07 §3.1 与 09 §8.56，避免下次再往 services 里塞容器命令。
- **发布 job 缺 checkout（v0.5.1 首发挂在发不出去）**：断言脚本进仓库后，`publish` 只有
  `download-artifact`、没有 `checkout`，`bash scripts/release-smoke.sh` 直接 `exit 127`
  （run `47633491936`：五个平台打包全绿，发布 0 产物）。已补 `actions/checkout@v4` 与
  `env: TAG`。**这也是 `release-dryrun` 结构上照不到的地方**——它验脚本本身，验不了 job 装配，
  边界写在 09 §8.55。

## v0.5.0 — 第五个 db 驱动：`db:mongo`（文档库）（2026-12-06）

> 版本：宿主 `0.4.10` → `0.5.0`；新增插件 module `plugins/db-mongo`（`0.1.0`）。
> **宿主与 SDK 零改动**——这条路径（新驱动 = 新 module + 一份 manifest）正是 ADR-041 元驱动要证的事，
> 本轮是它的第一次实战：命令树、flag 推导（`object`/`array` 入参）、写审计、出参对账全都没动一行。

- **能力面**：`db.query`（`collection` + `filter`/`projection`/`sort`/`max_rows` → `documents`/`document_count`/`truncated`）、
  `db.aggregate`（pipeline 逐段原样下发，插件不解释阶段名）、`db.write`（`op` = insert/update/delete，
  `affected` = `InsertedIDs` / `MatchedCount` / `DeletedCount`）、`db.schema`（集合 + 索引，集合名排序）。
  形状决策记在 **ADR-081**：能力名是语义位，查询语言归驱动；把 filter 硬塞进 `--sql` 才是撒谎。
- **类型保真**：入参走 `bson.UnmarshalExtJSON`（`json.Marshal` → ExtJSON），不用 `map[string]any` 直转——
  后者只能拿到 `float64`，会把每个整数静默存成 double；出参 ObjectID → hex、Decimal128 → 字符串、
  Binary → base64（不猜文本编码）、DateTime → RFC3339Nano。
- **错误分类**（ADR-076 的同一套）：只按驱动错误号判——`13` → 7 AUTHORIZATION_FAILED、`18` → 5、
  `net.Error` → 5、建连阶段默认 5、其余 1；URI 形状错由 `connstring.ParseAndValidate` 在 `Connect` 之前
  拦成 2（而不是让它在 `Connect` 里以"连不上"的形式冒出来）；message 一律驱动原文，只把 URI 里的口令换成 `***`。
- **`Connect` 就 ping**：Mongo 的认证失败发生在第一条命令上，不 ping 的话"口令错"会拖到第一次查询才暴露。
- **验收**：新增 `scripts/acceptance-mongo.sh`（Mongo 没有 SQL，塞进 `acceptance-backend.sh` 会把每条断言
  变成 if 分支），带 `# matrix-backends: mongo` 自述与 `[E<码>:mongo]` 标签；CI 的 `e2e-backends` 加
  `mongo:7` service（`loom` = readWrite、`loom_low` = read，权限仍由 Mongo 角色判定）。
  **`6`（TIMEOUT）这格如实写"未做断言"**：Mongo 没有 `pg_sleep` / `BLPOP` 那样"服务端自己可控地慢"的原语，
  `$where`/`$function` 要服务端开 JS 且耗时不确定——拿不确定性当证据，比空着更糟。
- **顺带揪出宿主一个真 bug**：`array` 入参原来一律用 pflag 的 `StringSlice`，它按逗号做 CSV 解析——
  而"元素是 JSON 对象"的数组（`--documents '{"_id":1,"n":1}'`）里逗号是数据的一部分，切完直接
  `BAD_ARGUMENT`（`bare " in non-quoted-field`）。现在 `items.type == "object"` 走 `StringArray`
  （不切分），字符串数组保持原有 `--k a,b` 约定；判据只看 manifest 自述的 shape，与驱动名无关。
  这条以前没暴露，是因为没有哪个插件声明过"对象元素数组"——Mongo 是第一个真实用例。
- **单测**：`main_test.go` 覆盖 DSN/默认库取值、ExtJSON 数字类型（1 → int32、2147483648 → int64、1.5 → double）、
  文档数组形状、`norm` 的 base64/ObjectID/DateTime、`classify` 的 13/18/net/ctx、`sanitize` 只抹口令、
  manifest ↔ `Invoke` 双向对账（声明不缺 schema、schema 里没有幽灵能力、每个能力都走得到自己的分支）；
  宿主侧新增 `TestArrayFlagJSONElementsSurviveCommas` 钉住上面那个 CSV 切分 bug（修前必红）。
- **CI 真绿的口径**：run `47615571723` 第一次跑挂在 `mongo e2e`（26 FAIL，全是 `unknown command "db"`）——
  脚本"先 build 成 `.exe`、失败再退"的写法在 Linux 上第一句就成功（`go build -o` 不在乎扩展名），
  于是插件目录里只有 `loom-plugin-db-mongo.exe`，而宿主 `registry.BinaryName` 在 Linux 找的是无后缀名；
  本机 Windows 恰好命中 `.exe` 分支，所以本机 30 PASS 把这个缺陷盖住了。修法（`48ec798`）：按 `uname`
  决定名字 + 构建后断言文件存在。修后 run `47616062694` **14 job 全绿**，`mongo e2e` 步骤日志是
  30 PASS / 0 FAIL / 1 SKIP（逐条 PASS 在日志里，不是"job 绿"就算过，09 §8.54）。

## v0.4.10 — `exit 6` 一行补齐（2026-12-06）

> 版本：宿主 `0.4.9` → `0.4.10`（只有版本常量）；插件无改动。改动面是 `acceptance-file.sh` 与文档。

- **错误码矩阵最后一个空格填上**：`file-sftp` 的 `6`（TIMEOUT）此前标"未做断言"，理由是
  `pkg/sftp`/`x/crypto/ssh` 的握手不吃 `ctx`。那句话没错，但结论下早了——`--timeout` 到点给 6 是
  **宿主契约**（03 §5），由 SDK 2s 宽限期兜底，所以这条路归验收。`acceptance-file.sh` 5.5 起一个只
  `accept`、永不发 SSH banner 的 TCP 端口，`--timeout 2s` → `exit 6` + `code:"TIMEOUT"`；
  5.5b 单独断言信封上那句 `plugin did not return in grace window`，让"这是宽限期兜底、不是插件被打断"
  写在明处，不会被后来人读成"插件配合了取消"。
- **无 python3 时 SKIP 并写原因**，不冒充 PASS。

## v0.4.9 — 清单里能推进的四件（2026-12-06）

> 版本：宿主 `0.4.8` → `0.4.9`（只有版本常量）；插件无改动（`db-file` 只多了一个 golden 测试与一次纯重构）。
> 同时补发 `v0.4.7` / `v0.4.8` 两个此前只合 main、没打 tag 的版本。

- **`mq groups --group` 进 CI**（原来只有真机记录）：`acceptance-mq.sh` 加 `[E0:kafka] 4.4b`——先用固定组名
  真消费一批（JoinGroup + 提交位点），再断言详情里 `member_count`/`offsets`/`lag`/`total_lag` 四个字段都在。
  过程中撞到一条时序真相：全新 broker 上第一次组操作要懒创建 `__consumer_offsets`，在此之前 broker 回
  `[16] Not Coordinator For Group`（插件如实映射成 5）。**3 次×2s 的重试窗口不够**，改成 8 次×5s 并打印每次失败码，
  而不是把断言放松成"允许失败"。
- **Kafka 的 `7` 进 CI**：`e2e-mq-security` 的 broker 打开 `StandardAuthorizer` + `allow.everyone.if.no.acl.found=false`，
  `super.users` 只给基础设施（`ANONYMOUS` 管管理口、`loom` 管正常读写），SCRAM 用户显式灌 ACL，
  新增一个"凭据对、ACL 没有"的 PLAIN 用户；脚本加 `[E7:kafka] 2.4`（`TOPIC_AUTHORIZATION_FAILED` → exit 7 + 原文）。
- **插件侧出参 golden 门禁**（`docs/10` 长期自认"部分完成"）：`plugins/db-file/golden_test.go` 对每个能力真 Invoke，
  **双向**断言——required 键齐全、result 无未声明键、声明件里没有"从没产出过"的死成员（`limit` 那类死参数的形状）。
  为让声明只有一份，`main.go` 抽出 `buildManifest()`。变异验证：给 `db.schema` 的 schema 加一个 `views` → 红。
- **fuzz 从 1 个目标变 4 个**：`internal/pathroot`（路径边界）、`sdk/types`（`Canonical` 可序列化且幂等）、
  `internal/config`（`ParsePluginRef` 不放行空段）、`internal/registry`（坏 manifest 只得到错误），各 45s。
- **`rowsToResult` 四份重复：不归并，写清理由**（`docs/02` ADR-080）。归并的唯一落点是 `sdk/types`，
  而那会把 `database/sql` 塞进"零依赖类型面"。兜底是行为断言而非注释。
## v0.4.8 — 把"声明了没人验"的三格补成断言（2026-12-06）

> 版本：宿主 `0.4.7` → `0.4.8`（只有版本常量）；插件无改动。改动面是脚本、CI 与文档。

- **`max_rows` 补齐验收断言**：四个 db 驱动都实现了 `--max-rows`，此前只有 `db-file` 一个单测，
  任何 acceptance 脚本里一次都没出现过——`docs/02` ADR-061 只承认"Oracle 分支无断言"，
  实际 pg/mysql/oracle 三条都没验。现在 `acceptance-db.sh sqlite` 有 `C6/C6b/C7`，
  `acceptance-backend.sh` 给 pg/mysql/oracle 各加 `2.3/2.4`（`truncated=true` 且 `row_count` 相符，
  以及"不给上限就不截断"）。本机 sqlite：34 PASS / 0 FAIL。
- **新增 CI job `e2e-windows`**：windows/macos 此前只跑 build/vet/单测，acceptance 一条不跑。
  新 job 在 `windows-latest` 上跑 `acceptance-db.sh sqlite` 与 `acceptance-http.sh`。
  为让它真能跑，脚本侧补了三处平台差异：插件产物 `$PLUG_EXT`、`WORK` 走 `cygpath -m`
  （否则 `--home /d/...` 与 `--path /slow` 被 MSYS 双向改写）、`PY` 由 `PYTHON`/`python3`/`python` 解析。
- **首跑红在 CI 自己的配置上**：`47601411683` 十三绿一红，`e2e real brokers` 的 4.5 拿到 `count:1`、
  exit 0 —— CI 的 services kafka 与 `e2e-mq-security` 手写的 `server.properties` 都还开着自动建 topic
  （只改了本机 fixture）。补上 `auto.create.topics.enable=false` 后 `9625f52` / `47602135298` 十四 job 全绿。
- **Kafka 的 `1` 进 CI**：`mq partitions` 查未知 topic → `[3] Unknown Topic Or Partition` → exit 1 + 原文。
  前提是 broker 关掉 `auto.create.topics.enable`：开着的话元数据请求会顺手把 topic 建出来，
  这条路径永远走不到（实测 `consume` 退化成"窗口内没有消息"的 `ok:true`）。CI 两个 kafka 服务端都加了该配置，
  本机 Kafka 4.4 也按同一形状（单分区 + 关自动建 topic）重建，`kafka` 15 PASS / 0 FAIL、`kafka-paging` 19 PASS / 0 FAIL。
- **平台差异记 SKIP 不记 FAIL**：`5.1 请求飞行中 SIGINT` 在 Windows 上无法复现——MSYS 的 `kill -INT`
  打到原生进程不是控制台 `CTRL_C_EVENT`，进程直接终止（exit 130、无信封）。判的是"平台没有这条语义"，
  不是"分类错了"，由 ubuntu job 覆盖。
- **文档**：07 §3.1 登记 `e2e-windows` 与门禁清单；09 新增 v0.4.8 段（三格的"原来/现在/证据"）；
  09 矩阵 Kafka `1` 从"真机"改为"CI + 真机"；02 ADR-061 的后续状态同步为"四个驱动都有断言"。

## v0.4.7 — 能力覆盖也进机器对账 + 补 http.send / mq groups（2026-12-06）

> 版本：宿主 `0.4.6` → `0.4.7`（只改版本常量）；插件无改动。

- **新增门禁（`TestCapabilityCoverage`）**：遍历每个 `plugin.yaml` 的 `capabilities`，要求每个能力
  都在某个 `scripts/acceptance-*.sh` 里**真被调用过一次**。不该出现在脚本里的进豁免表并写明理由
  （目前只有 `cache.get/set/del` 与 `echo.echo`：进程内实现/协议骨架，由插件单测覆盖），
  能力改名后留下的**僵尸豁免**也会报错。变异验证：把 `mq groups` 改成 `mq groups2` → 红。
- **补 `http.send`（原来只有单测）**：`acceptance-http.sh` 的服务端加 `do_POST` 回显（方法 + 原文 body），
  断言 POST 到达、body 逐字透传、`PUT` 不被改写、写方向的 `404` 仍是 `status` 数据（exit 0）。
- **补 `mq:groups` 的 `ListGroups`**：kafka 段新增 `mq groups --instance app`（不带 `--group`，
  不碰组协调者，因此不引入 `[15] Coordinator Not Available` 的时序）。带 `--group` 的 members/lag
  路径仍只有真机记录——新组名在 CI 里不稳定，写在 09 里而不是装成 CI。
- **文档时效**：`docs/02` ADR-061 里"`db:oracle` 未实测、仅单测"一句加了后续状态（已进 CI 容器实测；
  `max_rows` 的 Oracle 分支仍无断言），不改写 ADR 原文；07 §3.1 门禁表登记这两个新门禁。
- **仓库卫生**：`.gitignore` 补 `/plugins/*/*.exe`（Taskfile 的 `<driver>.exe`）与 `/videos/`，
  否则 `git status` 常年挂着三个未跟踪产物、一次 `git add -A` 就会入库。
- **脚本本机可跑（原先是谎话）**：三个 acceptance 脚本的插件产物补 `$PLUG_EXT`（Windows 加 `.exe`）。
  宿主的 `registry.Find` 按 `<binary>.exe` 查找，无扩展名的文件被当作非二进制跳过，症状是
  `unknown command "mq"`——脚本头部写着"也可本机跑"，那就得真能跑。本轮 `acceptance-http.sh`（Ubuntu）
  与 `acceptance-mq.sh kafka`（本机 59092 的 Kafka 4.4）都跑通了，新断言 `4.4 groups 列组可达` 实测 PASS。

## v0.4.6 — 矩阵证据细化到后端 + 补上两个"1"（2026-12-06）

> 版本：宿主 `0.4.5` → `0.4.6`（只改版本常量）；插件无改动。

- **矩阵对账细化到后端粒度**：`TestErrorCodeMatrix` 原来只认脚本级 `[E<码>]`，"这个脚本里有这条断言"
  被当成了"这一格跑过"——而 `acceptance-backend.sh` 一个脚本服务四个后端。现在标签形如
  `[E6:$BACKEND]`（脚本头部 `# matrix-backends: pg mysql oracle redis` 自述展开）或 `[E7:pg]`（点名）；
  标签里的后端不在自述里直接报错，不会静默失效。两个方向都做了变异验证。
- **纠正五格过期记录**：PG/MySQL/Redis 的 `0`、`1`、`5`、`7` 原来写"真机"——但 `e2e-backends` /
  `e2e-oracle` 早就为四个驱动建了低权限与错口令账号并跑 4.5 节，实际是"CI + 真机"。降级写成"真机"
  不是谦虚，是让读者以为 CI 不覆盖。
- **补 `http` 的 `1`**：`acceptance-http.sh` 5.1 用真信号（`/slow` 飞行中 `SIGINT`）断言
  `exit 1` + `CANCELLED`。信号可能先于 host 装好 handler 到达（进程按默认动作退出、没有信封），
  那记 **SKIP**；"有信封但不是 1"才是 **FAIL**——那说明分类错了。
- **补 `file-sftp` 的 `1`**：`acceptance-file.sh` 5.4 `file list` 一个不存在的目录，路径过得了 root
  边界检查，是服务端说 `no such file` → `GENERIC`(1)。这一格原来写"未做断言"。
- **仍然留着的一格**：`file-sftp` 的 `6`。`pkg/sftp` 没有 ctx 语义，插件打断不了在途读写，6 完全由
  宿主 2s 宽限期兜底，插件侧没有可断言的行为——写在 09 里，不装成"验过"。

## v0.4.5 — ctx 的结局只有一个判定（ADR-079）+ 错误码矩阵被机器对账（2026-12-05）

> 版本：宿主 `0.4.4` → `0.4.5`；插件 `db-mysql`/`db-postgres`/`db-oracle` `0.1.3→0.1.4`、
> `db-redis 0.5.2→0.5.3`、`mq-kafka 0.4.2→0.4.3`、`mq-mqtt 0.2.1→0.2.2`。宿主代码只改版本常量。

- **修复（ADR-079）**：`mq-kafka` 的 `describeGroups` 重试等待里 `case <-ctx.Done()` 一律给 `TIMEOUT`，
  于是 Ctrl-C 打断 `mq groups` 被**谎报成超时**；同一函数的 `coordAddr` / `DescribeGroups` 又把驱动返回的
  `context.DeadlineExceeded` 直接归 `CONNECT_FAILED`(5)——ADR-077 的同类现场，只是不在 db 插件里。
- **归并**：判定提到共享面 `types.CtxCode(ctx)` / `types.CtxCodeOf(err)`（纯函数，只依赖 `context`）：
  活着一律 `""`、到期 `TIMEOUT`、取消 `CANCELLED`。`mq-kafka`（3 处）、`mq-mqtt`、四个 db 驱动（含 redis pipeline）
  全部改走它；db 侧的取消从 `GENERIC` 变成 `CANCELLED`（退出码同为 1，只是信封说清是谁打断的）。
- **新增门禁**：`TestErrorCodeMatrix` 双向对账 09 的「错误码 × 后端」矩阵与 acceptance 脚本——
  矩阵标 `CI` 的格必须有 `[E<码>]` 断言，脚本里的 `[E<码>]` 也必须在矩阵里被认作 `CI`。
  对账当场纠正了三处过期记录：PG 的 `6`（其实早就在 CI 里跑 `pg_sleep`）、SFTP 的 `5`（闭端口/错口令都在 CI）、
  SFTP 的 `1`（原本写"CI"，实际没有用例，改为"未做断言"）。
- **测试**：`sdk/types` 的 `TestCtxCode`/`TestCtxCodeOf`（含"DeadlineExceeded 不得判成 CONNECT_FAILED"回归点）、
  `mq-kafka` 的 `TestCtxCut`（修复前必红）、四个 db 驱动的 canceled 行。对账测试两个方向都做过变异验证。
## v0.4.4 — MQ 消费不再把"没跑完"报成成功（ADR-078）（2026-12-05）

> 版本：宿主 `0.4.3` → `0.4.4`（只改版本常量）；插件 `mq-kafka 0.4.1→0.4.2`、`mq-mqtt 0.2.0→0.2.1`。

- **修复**：`mq-kafka` / `mq-mqtt` 的 `mq.consume` 在宿主 `--timeout` 或信号到达时，
  原来只看到 `ctx` 到期就 `break`，返回**已取到的（可能是 0 条）批次**——等于告诉 agent
  "窗口里没有更多消息"，而窗口根本没走完。现在区分两个时限来源：父 ctx 活着 = `--wait`
  用完（空批是事实）；父 ctx 到期/取消 = `TIMEOUT`(6) / `CANCELLED`(1)，message 明说批次不完整。
  插件版本：`mq-kafka 0.4.1→0.4.2`、`mq-mqtt 0.2.0→0.2.1`；宿主代码未变。
- **测试**：两个插件各加 `TestParentCtxErrIsNotEmptyBatch`（父 ctx 活 → nil / deadline → 6 /
  cancel → 1，修复前必红）；`acceptance-mq.sh` 5.3 断言 `mq consume --wait 5s --timeout 1s`
  → `exit 6 TIMEOUT`（kafka 带一次性组名，因为多分区无组消费是 `BAD_ARGUMENT`）。

## v0.4.3 — 我方 deadline → `TIMEOUT`(6)（ADR-077）+ 错误码证据进 CI（2026-12-05）

> 版本：宿主 `0.4.2` → `0.4.3`；插件 `db-mysql 0.1.2→0.1.3`、`db-postgres 0.1.2→0.1.3`、
> `db-oracle 0.1.2→0.1.3`、`db-redis 0.5.1→0.5.2`。宿主代码只改版本常量。

- **修复（ADR-077）**：`context.DeadlineExceeded` 实现了 `net.Error`，被"`net.Error` → 连接失败"
  先命中，导致"我方超时"报成 `CONNECT_FAILED`(5)。CI 首次把慢语句 + `--timeout` 变成断言时，
  MySQL 分支实测为 `exit 5 CONNECT_FAILED / context deadline exceeded`。现在四处分类函数
  （`db-mysql` / `db-postgres` / `db-oracle` / `db-redis`，含 redis pipeline）先判
  `errors.Is(err, context.DeadlineExceeded)` → `TIMEOUT`(6)。
  插件版本：`db-mysql 0.1.2→0.1.3`、`db-postgres 0.1.2→0.1.3`、`db-oracle 0.1.2→0.1.3`、
  `db-redis 0.5.1→0.5.2`。宿主代码未变。
- `scripts/acceptance-backend.sh` 新增 **4.5 错误分类**：语义错→`exit 1 GENERIC`、
  慢语句 + `--timeout 1s`→`exit 6 TIMEOUT`、真实低权限账号→`exit 7 AUTHORIZATION_FAILED`、
  真实错口令→`exit 5 CONNECT_FAILED`。没给对应 DSN 的项打印 **SKIP**（独立计数），
  "没验"不会被显示成"验过"。
- `e2e-backends` 为 PG / MySQL / Redis 各建一个只有登录权的账号（`loom_low` /
  `mysql_low` / `redis_low`，Redis 用 ACL 只给 `+get +ping`）；`e2e-oracle` 建 `ora_probe`
  （只有 `CREATE SESSION`）。权限判定全部落在目标系统，插件侧没有任何白名单。
- `acceptance-mq.sh` 新增 mqtt 5.0：往 `"$TOPIC/#"` 发布（发布主题带通配符是协议违规）→
  `exit 1 GENERIC` + paho 原文；`acceptance-file.sh` 新增 5.3：目录 `mode 000` →
  `exit 7 AUTHORIZATION_FAILED`（目录由脚本自己建：CI 预先 mkdir 会在 atmoz entrypoint 之前
  把 `/upload` 建成 root 属主，首跑实测整条 sftp 验收全挂）。
- 新增 `scripts/acceptance-http.sh` + CI job `e2e-http`（python3 标准库起真实 HTTP 服务端）：
  `/ok` → 0、`/forbidden`(403) / `/missing`(404) → 0（**状态码是数据**）、闭端口 → 5 且原文含
  `refused`、`/slow`(睡 5s) + `--timeout 1s` → 6 且 1s 处返回。实测 9 PASS / 0 FAIL。
- `acceptance-backend.sh` 4.5.2 补齐两个后端的慢操作：oracle `BEGIN DBMS_SESSION.SLEEP(5); END;`
  （匿名块走 `db write`）、redis `BLPOP loom:never-exists 5`（阻塞命令）。慢必须由服务端自己产生，
  不拿网络延迟凑。
- 只为测试基础设施改动；插件二进制除四处分类修复外无其他变化。
- CI 全绿：run `47514932954`（修完 ADR-077 后 12 job）、run `47516657635`（加 `e2e-http` 后 13 job，
  含 `e2e-http` 9 项断言与 `e2e-backends` / `e2e-oracle` 的 6 / 7 断言）。

## v0.4.2 — 错误分类只用驱动类型，删掉文本启发式（ADR-076）（2026-12-05）

> 版本：宿主 `0.4.1` → `0.4.2`；插件 `db-mysql 0.1.1→0.1.2`、`db-postgres 0.1.1→0.1.2`、
> `db-oracle 0.1.1→0.1.2`、`db-redis 0.5.0→0.5.1`。

- **删掉三份"按报错文本猜类别"的代码**：PG / MySQL / Oracle 的
  `strings.Contains("connection"|"dial tcp"|"refused"|"no listener"|"tns:"…)`。
  这类判定会把 `syntax error at or near "connection"` 判成连接失败，驱动换措辞就整体失效。
  现在只用驱动类型：`*pgconn.PgError`（42501→7、28xxx→5）、`*mysql.MySQLError` 错误号、
  `pgconn.SafeToRetry`、`net.Error`、`driver.ErrBadConn`；Oracle 只给文本，因此按
  `ORA-\d{5}` 的**错误号**判定，不猜整句。判不出来一律 `GENERIC`，message 原文透传。
- **Redis 不再对任意 error 做前缀匹配**：改用 go-redis 自带的 `HasErrorPrefix`
  （只认服务端错误类型 + 前缀）。顺便补上 `NOAUTH`/`WRONGPASS` → `CONNECT_FAILED`，
  与 `docs/03` 里"认证失败归连不上"的说法对齐（以前落 `GENERIC`）。
- **真机验证**：Redis 7.2.5 ACL 用户只给 `+get` → `SET` 得到
  `NOPERM User loomro has no permissions…`，类型/前缀判定均命中，归 7；错误口令
  `WRONGPASS …` 归 5。本机 Redis 5.0 用错误口令 → `exit 5` + 原文 `ERR invalid password`。
- **未真机回归**：MySQL / PG / Oracle 的分类改写目前只有单测（本机无实例，已在
  `docs/09` 标明）。→ **同日补齐**：PG 17.2（42501/28P01/42601）、MySQL 8.0.28（1142/1045/1064/1146）、
  超时 `exit 6`（`pg_sleep` + `--timeout 2s`，2.2s 返回，未降级成 1/5）均已实测；Oracle 进 CI 真机。
- **测试**：`db-mysql`、`db-oracle` 的 `TestQueryErrClassify` 改表驱动（含"文本相似但语义错"回归）；
  `db-postgres` 新增 `TestQueryErrConnect`；`db-redis` 的 `authz_test.go` 改用服务端错误替身
  `redisErr`，并新增"普通错误不看文本"的回归。

## v0.4.1 — Kafka「broker 暂时没就绪」归 `CONNECT_FAILED`（ADR-075）（2026-12-05）

> 版本：宿主 `0.4.0` → `0.4.1`（仅为与插件同步发版）；插件 `mq-kafka 0.4.0` → `0.4.1`，其余插件零改动。

- **修错误类别**：新建 KRaft broker 首次组消费真机返回 `[15] Group Coordinator Not Available`，
  修复前信封是 `GENERIC` / exit 1——message 是原文，但类别告诉 agent"别再试了"，而它其实几秒后就自愈。
  现在 15/16/14/5/6/80/41/19/20 这一**窄集合**归 `CONNECT_FAILED` / exit 5（03 §3.1 里 exit 5 即"重试有意义"），
  原文一个字不改（I4）。
- **为什么不直接用 `kafka.Error.Temporary()`**：kafka-go 把协议 retriable 集合整体实现进它，
  含 `UnknownTopicOrPartition`(3)、`InvalidMessage`(1)——那是"你要的东西不存在 / 请求写错"，
  归 exit 5 等于把参数错伪装成服务抖动。语义错仍如实 `GENERIC`。
- **顺带修掉的真机缺陷**：`probeGroupAccess` 首版把 `describeGroups` 已分类的错误又包了一层，
  实测把 15 从 exit 5 降回 exit 1，还往 message 塞了 `CONNECT_FAILED: ` 前缀。现在 `fail` 对
  `PluginError` 直接透传（错误只处理一次）。
- **测试**：`plugins/mq-kafka/retriable_test.go`（九个可重试码含包装形态 / 四个语义码保持 `GENERIC` /
  授权优先 / 二次包装守卫）。
- **真机验证**（`docs/09-acceptance.md`「Kafka 错误类别」）：全新数据目录的 KRaft 单节点，端口一开即抢窗口，
  15 与 16 都是 exit 5 + 原文；`[3] Unknown Topic Or Partition` 仍是 exit 1 `GENERIC`；
  publish / consume --group / groups 正常路径同日复跑通过。

## v0.4.0 — 误用即报错：宿主不再静默修正调用方输入（ADR-074）（2026-12-05）

> **破坏性变更（有意）**：以前"能跑"的几类错误写法现在返回 `BAD_ARGUMENT` + exit 2。
> 版本：宿主 `0.3.0` → `0.4.0`；插件零改动（`db-redis 0.5.0`、`mq-kafka 0.4.0` 等不变）。

- **修掉五类"看起来成功"的误用**（每条都是真机复现后才改的）：
  - `loom db frobnicate` 以前 `exit 0` + **stdout 0 字节**（cobra 对不可运行的父命令走 `ErrHelp`）——
    拼错能力名等于"成功且无输出"。现在：`BAD_ARGUMENT` + exit 2，message 带
    `unknown command "frobnicate" for "loom db"（可用: pipeline query scan schema write）`。
  - 能力命令后的**多余位置参数**以前被静默丢弃（`loom db query -i x "select 1"` 的语句根本不生效）。
    现在 `Args: cobra.NoArgs` → `BAD_ARGUMENT`。
  - `--output yaml` 以前被忽略并返回 json。现在 `PersistentPreRunE` 统一校验：只认 `json`。
  - `--timeout abc` 静默回落 30s、`--timeout 999s` 静默截断 300s。现在都 `BAD_ARGUMENT`，
    message 点明上限实际是多少。
  - 入参越出插件自述的 `minimum`/`maximum`（`--max-messages 5000`、`--count 5000`、`--max-rows -1`）
    以前被插件**静默换成默认值**（5000 条变成 10 条，信封还是 `ok:true`）。现在宿主在调用前按声明
    区间判定 → `BAD_ARGUMENT`，message 为 `超出声明范围 [1,1000]`。与 ADR-045 的 `enum` 同一处判定。
- **为什么由宿主拦区间而不是各插件自己拦**：`minimum`/`maximum` 已经是插件自述的**数据**，
  宿主只做判断（与 `enum` 分工一致）；交给插件会造成 11 份重复边界判断，新插件漏写就退回静默。
- **归因修正**：config 不可解析时，`--output`/`--timeout` 这类契约 flag 的错误不再被
  `CONFIG_INVALID` 掩盖（只有"未知命令"这一类才归因到 config）。
- **测试**：新增 `internal/cli/misuse_test.go`（未知子命令 / 裸群组 / 位置参数 / `--output` /
  `--timeout` 四值 / `parseTimeout` 边界 / `rangeViolation` 表驱动 / enum 优先）。
- **真机验证**（`docs/09-acceptance.md`「误用即报错」）：9 条误用断言 + 7 条正常路径（sqlite / redis /
  cache / Nexus / 本机 Kafka / echo）同一会话复跑；越界参数在 **1 ms** 内被拒且**未建连**。
- **文档**：ADR-074、`docs/03-agent-contract.md` §5.5「误用即报错」、README「写错了就报错」。

## v0.3.0 — Redis 双向 TLS、`db.scan` 翻页游标交还插件；HTTP 大响应与 Kafka 同组并发的真实对账（ADR-073）（2026-12-05）

- **补能力：Redis 客户端证书（mTLS，ADR-073）**
  之前只有 `tls`/`tls_ca`，服务端 `tls-auth-clients yes` 时**连不上也没有参数可给**——这是能力缺口不是"没测"。
  新增 `tls_cert`/`tls_key`（PEM 路径），**必须成对**：只给一半 → `BAD_ARGUMENT` 并在原文里点名缺哪个；
  不猜另一半、不静默退化成"不认证"。插件 `db-redis` `0.4.2` → `0.5.0`。
- **修契约：`db.scan` 出参补 `next_node`/`next_cursor`**
  原来只回 `node`/`cursor`，换分片要靠调用方自己推「cursor 归零 ⇒ node+1」。本轮验收脚本第一版就写错了：
  **51 次调用、每次同一批键、`done` 永远 false**。改为插件算好下一跳、调用方原样回填；`nextPage` 抽成
  纯函数 + `TestNextPage`。真集群上翻完全库 3 次调用、无重复、与 `db.schema` 键集一致。
- **真实系统验证（云主机真集群，非替身）**：
  - **mTLS**：3 主 3 从 TLS 集群 + `tls-auth-clients yes`（脚本 `MTLS=1` 现签客户端证书）。
    带证书读写正常；不带证书 → exit 5 + `remote error: tls: certificate required`；只给 cert → exit 2 +
    点名缺 `tls_key`；有证书无 CA → exit 5 + `x509: certificate signed by unknown authority`。
    验收 `scripts/acceptance-redis-mtls.py` **23 项 0 失败**。
  - **TLS 下的故障转移**：`kill -9` 主节点 → 窗口期每次都是 exit 5 + `connection refused` 原文，
    **6.8s / 8.4s** 两次实测后同一条命令读到原值（从节点升主、一次调用内重取拓扑）。TLS 与明文在
    failover 语义上无差异。
  - **HTTP 大响应截断**：本机 Nexus `loom-page` 传 3 MiB 二进制，默认 `max_bytes` 下 `size:1048576`、
    `truncated:true`、解码后**逐字节等于原文件前 1 MiB**；抬到 4 MiB 则 3,145,728 字节完全一致。
  - **Kafka 同组并发消费**：两个 `mq consume` 进程同组同时跑 → 分区互斥（一个拿 p1、一个拿 p0）、
    **0 条重复**；如实记下无状态语义：一次调用只覆盖分给它的分区，读满 `max_messages` 就退出。
- **回归**：拓扑验收 29 项、TLS+ACL 验收 14 项在新插件上复跑全绿；本机 PG（`acceptance-pg.ps1` 49 项）与 MySQL（含 `AUTHORIZATION_FAILED` + 1142 原文）重启复跑通过。
- **版本**：宿主 `0.2.9` → `0.3.0`；插件 `db-redis` `0.4.2` → `0.5.0`。

## v0.2.9 — Redis Cluster 全量遍历的静默漏数据 + CI 抖动治理（ADR-071/072）（2026-12-05）

- **修掉真集群才暴露的缺陷 7：集群分片枚举丢元素（ADR-072）**
  `ClusterClient.ForEachMaster` 给**每个主节点起一个 goroutine** 调回调，`clusterMasters`
  在回调里无锁 `append`。3 分片真集群上 60 次 `db.scan` 有 **4 次只拿到 2 个分片**（≈7%）：
  少扫一整个分片，末片还可能提前 `done:true`——agent 会把它当"扫完了"。
  `go test -race` 直接命中 DATA RACE。修法：收集抽成 `collectMasters`，`append` 加锁，排序在收集后做。
- **修掉真集群才暴露的缺陷 8：`db.schema` 在集群上只回一个分片（ADR-072）**
  `KEYS *` 是单键命令，`ClusterClient` 只发到一个分片——实测全库 7 个键只回 1 个。
  改为逐主节点取 `KEYS *` 再并集、按名字排序；单机路径不变。
- **CI 抖动：`TestEchoChaos` 在 macOS 上偶发通过（ADR-071）**
  `Kill()` 发完 `Control.Quit` 就 `mux.Close()`，流上没被 `io.Copy` 读走的污染行被直接丢掉，
  `StdoutOK` 于是看到"干净"。改为先等 `stdoutDone`（EOF 随插件退出到来，2s 兜底）再关 mux。
  本机 `TestEchoChaos -count=15` 15/15 通过。
- **真实系统验证（本机自建真集群，非替身）**：
  Ubuntu 云主机源码编译 Redis 7.2.5（机器无 docker/无 apt），3 主 0 从 7000/7001/7002。
  `db.scan` 按 `node`/`cursor` 扫完三片得 7 个键、与三节点 `dbsize` 之和一致、无重无漏；
  `db.schema` 稳定 7 键有序；跨分片 `SET`/`MSET`(hash tag)/`db.write` 正常；
  跨 slot `MGET` 与 pipeline 中的跨 slot 行各自回 `CROSSSLOT` 原文（pipeline 其余行不受影响）；
  `cluster: true` 配单地址 → `BAD_ARGUMENT`；漏配 `cluster` 的单机实例对集群节点 → `MOVED` 原文透出。
  结论：`MOVED` 由 go-redis 内部跟随，**不为 cluster 加特判**。真机记录见 `docs/09-acceptance.md`「Redis Cluster 第二轮」。
- **版本**：宿主 `0.2.9`；插件 `db-redis` `0.4.1` → `0.4.2`。
- **发布后补测（同日）**：把集群换成 3 主 3 从，补上「拓扑会变」的那一半——`CLUSTER FAILOVER` 主从切换、`kill` 主节点的自动切换、槽迁移中的 `ASK` 重定向与 `TRYAGAIN` 原文、迁移后的 `db.scan`/`db.schema` 与 `dbsize` 对账，29 项断言全过；脚本化在 `scripts/redis-cluster-lab.sh` + `scripts/acceptance-redis-topology.py`。记录见 `docs/09-acceptance.md`「拓扑会变的那一半」。
- **发布后补测（同日，第二轮收尾）**：①**规模**——3 主各 10 万键，`db.schema` 1.65s / 9.3MB 单次产出（单机对照同量级），`db.scan` 全量 300 次调用 28.2s，全集群 `kill` 后 exit 5 / `CONNECT_FAILED` + `dial tcp … connection refused` 原文；灌库脚本 `scripts/redis-cluster-load.py`（`--pipe`/`benchmark` 不跟随 `MOVED`），验收 `scripts/acceptance-redis-scale.py`。②**TLS + ACL**——`make BUILD_TLS=yes` 起 3 主 TLS 集群（`scripts/redis-cluster-tls-lab.sh`），`rediss://` + `tls_ca` 正常、缺 CA 回 x509 原文、`skip-verify` 可控；ACL 只读账号写被拒 → exit 7 / `AUTHORIZATION_FAILED` + `NOPERM` 原文；记下两条操作事实：ACL 是 per-node（每节点都要建）、集群客户端 ACL 最小集为 `+@read +cluster +ping`。验收 `scripts/acceptance-redis-tls-acl.py`（14 项）。

## v0.2.8 — Kafka 分区/组语义收口 + Jenkins 带参构建、Nexus 翻页真实闭环（ADR-069/070）（2026-12-05）

- **修掉真机才暴露的缺陷 3：`mq:publish` 全落 0 号分区（ADR-069）**
  `publish` 一直是 `DialLeader(c.partition)`，而 `partition` 是 instance 配置、零值 `0`——
  "没配分区"被当成了"钉死 0 号分区"，`--key` 只写进消息头、从不参与分区选择。
  真机实测：8 条不同 key 的消息全部落在 `p0`。
  修法：分区交给**库的分区器**（`kafka.Murmur2Balancer`，与 Java 客户端/librdkafka 同算法），
  分区集合取 topic 的真实分区清单；显式配置 `partition` 时仍是定点写。
  另修：无 key 时 `msg.Key` 必须是 `nil`（空切片会被分区器当成"有 key 且为空"，固定哈希回一个分区）。
- **修掉真机才暴露的缺陷 4：无组消费静默只读一个分区（ADR-069）**
  kafka-go 的非组 Reader 只能读一个分区（`ReaderConfig.Partition` 零值 0），
  所以 `mq consume --topic <3 分区>` 安静地只读 0 号分区。现在：单分区 topic 直接读（用法不变），
  多分区且无组 → `BAD_ARGUMENT` 并点名出路（给 `--group` 或配置 `partition`），不再用一次静默漏读换"没报错"。
- **修掉真机才暴露的缺陷 5：组授权拒绝伪装成空批（ADR-070）**
  对没有 `group READ` 权限的组消费，kafka-go 把 `JoinGroup` 的 `GROUP_AUTHORIZATION_FAILED` 吞在后台重试里，
  对外只表现为"窗口内没有消息"（`ok:true` + `count:0`）。现在组消费前先向协调者要一次 `DescribeGroups`：
  授权拒绝 → `AUTHORIZATION_FAILED`（exit 7）+ broker 原文；组不存在（`Dead`）不报错。
- **修掉真机才暴露的缺陷 6：`mq.groups` 的 `lag:null` 分支不可达（ADR-070）**
  行集原本取自 `OffsetFetch`（只返回**有已提交位点**的分区），未提交的分区干脆不出现——
  "不知道"被表达成"没有这一行"，`total_lag` 被读成"没积压"。
  改为以 `ReadPartitions` 的真实分区为准逐行出行：未提交 = `committed:-1` / `lag:null`，`total_lag` 只累加已知部分。
- **真实系统验证（本机真服务，非替身）**：
  - Kafka 4.4.0 KRaft + SASL_SSL/PLAIN + `StandardAuthorizer`：9 条 keyed 消息分布 `p0=2/p1=5/p2=2`、
    同 key 三次都在 `p1`、8 条无 key 覆盖 `{0,1,2}`；无组多分区消费 `BAD_ARGUMENT`(2)、单分区消费正常；
    无权限组消费 `AUTHORIZATION_FAILED`(7)；`groups --group` 在"部分提交 / 全未提交 / 单分区"三种情形下
    分别给出 `lag=3 | null | null`，`total_lag=3`。
  - Jenkins LTS（自建 18080）：`buildWithParameters` 表单 body `201` + `Location`，队列轮询到 build `#1`，
    `actions[parameters]` 回读 `MSG=hello-from-loom; FLAG=True`；参数走 `--query` 同样 `201` 且回读一致。
  - Nexus CE 3.99.0-15（自建 8081）：`components` 首屏 100 条 + `continuationToken`，续读 20 条 →
    共 120 条**无重复无遗漏**；伪造 token → `400`（`ok:true`，HTTP 状态是数据）。
- 版本：宿主 0.2.8；插件 `mq-kafka` 0.3.1 → 0.4.0（`plugin.yaml` 与 `main.go` 常量两处同改）。

## v0.2.7 — `http:raw` 用真实 Jenkins/Nexus/Jira/Confluence 打通，修掉两个真机缺陷（ADR-067/068）（2026-12-05）

- **修掉真机才暴露的缺陷 1：Jenkins crumb 与会话不同行（ADR-067）**
  `DefaultCrumbIssuer` 的令牌绑在 `JSESSIONID` 上；插件原本"无 cookie jar"，把取令牌时的 `Set-Cookie` 丢了，
  于是真实 Jenkins 上 `POST /createItem` 稳定 `403 No valid crumb was included in the request`。
  修法：**只**在 `preflight: jenkins-crumb` 时挂一个纯内存 `cookiejar`（进程内、不落盘、不跨实例），默认面仍无 jar。
  原来的单测只校验请求头里有没有令牌值，假服务器不绑会话——**测试全绿、功能全废**。
- **修掉真机才暴露的缺陷 2：`path` 里的查询串被编码进路径（ADR-068）**
  `--path "/createItem?name=x"` 时 `?` 被编码成 `%3F`，请求打到另一个资源上（Jenkins 回 404，信封仍 `ok:true`）。
  改为按 curl 语义在第一个 `?` 处切开解析进 query；`#` 显式拒绝；同一个键同时出现在 `path` 与 `--query` → `BAD_ARGUMENT` 点名。
- **真实系统验证（不需要任何账号，搭的是真协议实现）**：
  - Jenkins LTS（自建 18080，真实安全域 + 默认 CSRF）：无 preflight → 403；有 → 建任务 200、读回 `description` 一致、
    触发构建 `201` → `lastBuild` `number:1 result:SUCCESS`、删任务后 `404`、错口令 `401`。
  - Nexus CE 3.99.0-15（自建 8081，JDK 25）：`status`/`repositories` 200；EULA `GET`→`POST` 204（空 body）；
    `PUT` 制品 201 → `GET` 内容逐字节一致 → `DELETE` 204 → `GET` 404；REST 建仓库 201 → 删 204；错口令 401。
  - Jira `jira.atlassian.com`（10.3.29）：`serverInfo` 200、`myself` 匿名 401（401 是数据不是错误）。
  - Confluence `confluence.atlassian.com`：`content?limit=1` 200、CQL `search` 200。
- **仍未实测（如实保留）**：Jira/Confluence 的**写路径**（建 issue、带 `X-Atlassian-Token: no-check` 传附件、建页）
  需要可写站点 + API token；Atlassian Cloud 免费站点要账号、Server 版要 license，属"无法接入"，保持现状。
- 版本：宿主 0.2.7；插件 `http-raw` 0.3.0。

## v0.2.6 — 跨 kind 落地 `AUTHORIZATION_FAILED`（exit 7）+ Kafka 组协调者修正（ADR-066）（2026-12-04）

- **新增错误码 `AUTHORIZATION_FAILED`（退出码 7）**：语义定为"连接与认证都成功，目标系统说这个身份不许做这件事"。
  与 `CONNECT_FAILED`(5) 的分界是**处置动作不同**：5 是"换个凭据/查网络再试"，7 是"重试永远不会好，换身份或降操作"。
  词汇只在 `sdk/types` 定义一次，各插件映射，宿主只做 code→exit 映射。
- **各驱动映射（都是目标系统自己的判据，不做字符串猜测）**：
  - PostgreSQL `42501`（`insufficient_privilege`）；`28xxx` 仍归 5。
  - MySQL `1044 / 1142 / 1143 / 1227`；`1045` 仍归 5。
  - Redis `NOPERM` 前缀；`NOAUTH` / `WRONGPASS` 仍归 5。
  - Oracle `ORA-01031`；`ORA-01017` / `ORA-28000` 归 5（由 GENERIC 提升为 CONNECT_FAILED，认证类不再模糊）。
  - Kafka kafka-go 的 `*_AUTHORIZATION_FAILED` 哨兵（`errors.Is`）。
  - SFTP `os.ErrPermission` **与** `*sftp.StatusError` 的 `SSH_FX_PERMISSION_DENIED` 两条都认。
- **修掉两个真机暴露的缺陷**：
  - **`mq groups` 不找协调者**：kafka-go 的 `DescribeGroups`/`OffsetFetch` 只发到调用方给的地址，单 broker 侥幸能过，
    多 broker 必然 `NOT_COORDINATOR(16)`（ACL 测试首跑即命中）。改为先 `FindCoordinator` 再请求，
    并对"组从未提交过"这个时序（首轮必 16、次轮正常）做**有界重试**（最多 3 轮 / 300ms）。
  - **`fsErr` 只认 `StatusError`**：`pkg/sftp` 把 `SSH_FX_PERMISSION_DENIED` 归一化成 `os.ErrPermission`，
    真实服务器上的权限拒绝因此一直报 `GENERIC`(1)。改为先判 `os.ErrPermission`。
  - 附带：`mq groups` 的响应级错误（`resp.Error`/`g.Error`/`p.Error`）统一走 `fail()`，不再绕过授权映射。
  - 附带：`db-redis` 的 `db.query`（`engine.do`）有独立错误分支、绕过了 `classify()`，`NOPERM` 在 `db.query` 上仍是
    `GENERIC`（而 `db.pipeline`/`db.scan` 正确）——同一插件三条命令两种答案。已统一走 `classify()`。
- **真实验证（全部"允许/拒绝"两侧对照）**：PG 17.2（受限角色读写 → 7，超级用户 → 0）、MySQL 8.0.28
  （`1142` 两种 → 7，`1045` → 5）、Kafka 4.4.0 + `StandardAuthorizer`（无权限 topic/group → 7，有权限 → 0，
  消费后 `lag:0` 对得上）、公网 `test.rebex.net` 只读 SFTP（写 → 7，错口令 → 5）、
  Redis 6.0.16 ACL（`NOPERM` 两种 → 7，`WRONGPASS` → 5；在云主机 Linux 上跑，Windows 仅有 5.0 移植版无 ACL）。
- 单测：每个驱动各一组"授权 vs 认证"边界用例；`internal/envelope` 钉死 `AUTHORIZATION_FAILED → 7` 且不与既有码冲突。
- 版本：宿主 0.2.6；插件 `mq-kafka` 0.3.1、`db-redis` 0.4.1、`file-sftp` 0.2.2、`db-postgres`/`db-mysql`/`db-oracle` 0.1.1。

## v0.2.5 — HTTP 认证补 OAuth2 client_credentials（ADR-065）（2026-12-04）

- **`http:raw` 新增 `auth: oauth2`**（client_credentials）：`token_url` / `client_id` / `client_secret` /
  `scope` / `audience` / `client_auth`（`body`|`basic`）/ `token_params`（任意附加表单字段）。
  令牌按 instance 缓存在**进程内**（`expires_in` −30s 余量），注入 `Authorization: Bearer`。
  - 401 → 作废并**只重取 + 只重发各一次**，仍是 401 就作为 `status:401` 的数据返回。
  - 必填缺失 / `token_url` 非绝对 URL / 与 `token`·`username`·`password` 同声明 → 连接期 `BAD_ARGUMENT`（fail-closed）。
  - token 端点非 2xx → `CONNECT_FAILED` + 端点原始响应体（`invalid_client` 等原文不加工）。
- **真实验证**（公网两段式）：Duende IdentityServer 演示实例换令牌 → httpbingo 回显 `Authorization: Bearer eyJ…`；
  错误凭据 → `token_url 返回 400: {"error":"invalid_client"}`；`/status/401` 恒 401 → 恰好两次请求后返回 `status:401`
  （`duration_ms` 为 200 例的两倍，证明重试有界）。单测 6 组覆盖缓存命中、401 重取、恒 401 收敛、端点错误、缺参、叠加认证。
- **如实记录的代价**：令牌缓存只在一个插件进程内有效——loom 一次调用一个进程，故两次 CLI 调用之间不复用令牌，
  每次各取一次（实测 +2.3s）。**不做常驻会话去摊薄**：CLI 即一次命令，需要长期凭据时调用方持令牌走 `auth: bearer`。

## v0.2.4 — Kafka 消费组可观测 `mq.groups` + 分区条数语义修正（ADR-063/064）（2026-12-04）

- **`mq:kafka` 新增能力 `mq.groups`**（只读）：不给 `group` 列全部组（组名 / 协议类型 / 协调者），
  给了 `group` 出该组的 `state`、成员分配（`member_id` / `client_id` / `client_host` / 逐 topic 分区）
  与逐分区 `committed` / `last` / `lag` + `total_lag`。两种用法**同一份出参**（I1 字段集恒定）。
  - `lag = last − committed`，`committed = -1`（从未提交）时 `lag` 为 `null`——组会按 `auto.offset.reset`
    从最早或最晚开始，报 0 或报全额都是假数。
  - 行按 `topic` + `partition` 稳定排序（`OffsetFetch` 返回 map，否则同状态两次调用顺序不同）。
  - 安全层复用与 `Reader`/`Writer` **同一份** TLS/SASL（`kafka.Transport{Dial: dialer.DialFunc, …}`）。
- **修掉一个静默错数**：`mq.offsets` 的 `available` 一直按 `last-first+1` 算，把"下一次写入位置"当成
  "最后一条的下标"。真实 broker 上 5 条消息报 **6**，空分区（0/0）报 **1**。改为 `last-first`。
  单测同步改成真值（原用例把 `{0,0}→1` 当"恰好一条"，等于用错误期望锁死错误实现）。
- **实测**（Kafka 4.4.0 KRaft，`SASL_SSL`，PLAINTEXT/SCRAM 用户）：
  组清单 / 组详情 / **消费中的 `Stable` + 成员分配 `[0,1,2]`** / 位点续读 / `topic` 过滤 / `available` 三个分区
  全部对上；`StandardAuthorizer` 下**允许与拒绝两条路径都通**——无权限写 `[29] Topic Authorization Failed`、
  无权限组 `[30] Group Authorization Failed`，`error.message` 均为 Kafka 原文。
- **两个真实约束（已写入 ADR-063/064 与验收文档）**：
  1. 新组首次读要在等 `group.initial.rebalance.delay.ms`（默认 3s），实测首次出消息 ~4s；`--wait` 小于该窗口会出现"有消息这次没读到"。
  2. 开启 ACL 后**同一类授权失败在不同能力路径上落到不同错误码**（写 `CONNECT_FAILED` / 读 `GENERIC`）。
     本轮不加 `AUTHORIZATION_FAILED`：Redis `NOPERM`、PG/MySQL 权限拒绝同样落在现有码上，只给 Kafka 加一个
     会把同一事实写成四份形状。跨 kind 的补齐方案记在 ADR-064，属下一阶段。

## v0.2.3 — Redis 连接面：自定义 CA、skip-verify 与 Cluster（ADR-062）（2026-12-04）

- **`db:redis` 新增连接参数**（宿主零改动，参数走 `ConnConfig.Params`）：
  - `tls`：`true` / `false` / `skip-verify`，与 `mq:kafka` 同名同义；不写则由 DSN 的 `rediss://` 决定。
  - `tls_ca`：PEM 文件路径 → `x509.CertPool`，企业自建 CA / 自签证书不再需要灌系统信任库。
  - `cluster`：多地址 DSN（`rediss://u:p@h1:6379,h2:6379,h3:6379/0`）→ `redis.NewClusterClient`。
    地址不足两个、或裸多地址 DSN → `BAD_ARGUMENT`，不做自动探测、不退化。
- **修掉一个静默缺陷**：`db.scan` 在集群上原本只扫一个分片（`ClusterClient` 没有集群级 SCAN，
  `Cmdable.Scan` 落到随机节点），6 个键只回 3 个且 `done:true`。改为 `ForEachMaster` 逐分片扫描，
  新增入参 `node` 与出参 `node`/`nodes`，分片按地址排序保证跨调用稳定，`done` 仅在最后一个分片结束时为真。
- **实测**（Linux 云主机，Redis 6.0.16）：`tls_ca`（系统信任库**不含**该 CA）→ `PING` 通；
  `skip-verify` → 通；只给 `rediss://` 不给 CA → `x509: certificate signed by unknown authority`；
  三主分片 TLS 集群 → 跨分片写 6 键 `affected:6`、`db.scan --node 0/1/2` 取回全部 6 键、`--node 9` →
  `BAD_ARGUMENT`、跨槽 `MGET` → `CROSSSLOT` 原文、集群 `db.pipeline` 2/2 成功；
  多地址但不加 `cluster` → `MOVED`（说明开关必须显式）。记录见 `docs/09-acceptance.md`。
- **实测发现的两个真实约束**（已写入 ADR-062 与 README）：集群账号需 `+cluster` 权限（否则 `CONNECT_FAILED`
  报 `NOPERM … 'cluster' command`）；集群 `db.scan` 必须按 `node` 翻页。

## v0.2.2 — 客户端完整性：db.query 显式上限（ADR-061）（2026-12-04）

- **`db.query` 增 `--max-rows`**（`max_rows`，0=不限）：读满即停，出参恒定带 `truncated`。
  补齐能力面最后一个"无上限"缺口；SQL 仍原样下发，不拼 `LIMIT`，不静默截断。
  四个 db 插件（file/mysql/postgres/oracle）同构实现，flag 由 manifest 自动生成。
- **实测**：sqlite / PostgreSQL 17.2 / MySQL 8.0.28，5 行表 `--max-rows 2` → 2 行 + `truncated:true`，
  不带参数 → 5 行 + `truncated:false`；单测 `TestQueryMaxRows`。
- **记录未实测能力**：`docs/09-acceptance.md` 新增清单，`db:oracle` 明确标注未实测及原因（ADR-061 交叉引用）。
- **修掉测试基建死锁**：`internal/cli.runCLI` 先 `Run` 后读管道，Windows 管道容量约 4KB，
  信封涨到 4.1KB 后 `TestSchemaEmptyInstance` 永久阻塞（Linux 64KB 的 CI 一直是绿的）。
  改为 Run 期间并发读——测试不再依赖"信封恰好小于缓冲区"。

## v0.2.1 — 真实后端验证 + 同能力多插件声明修复（ADR-060）（2026-12-04）

- **补齐 4 个"仅自省未实测"驱动的真实后端验证**（官方二进制临时起在本机，跑完即停）：
  PostgreSQL 17.2 / MySQL 8.0.28 / Redis（Windows 移植版）/ Kafka 4.4.0 KRaft 单节点。
  逐项过：读、写、多语句 `affected` 聚合（两条 INSERT → 2，PG 与 MySQL 都是**真实计数**）、
  回读一致、自省（`db.schema`/`db.scan`/`mq.partitions`/`mq.offsets`）、错误原样保真
  （PG `SQLSTATE 42P01`、MySQL `Error 1146 (42S02)`、Redis `ERR unknown command` 均原文）、
  `--timeout` → `TIMEOUT` exit 6。报告见 `docs/audit/audit-v0.2.1.md`。
- **修掉 1 个真缺陷：同能力多插件时 schema/校验归属错位**。真实症状是向 Kafka 发布成功后
  仍报 `warnings:["result 缺少 required 键 \"retain\""]`——宿主按"config 里第一个出现的插件"
  取声明，把 mqtt 的出参 schema 套到了 Kafka 的真实结果上。同一根因还导致
  `--retain` 会因 Kafka 排在前面而从 CLI 消失（能力天花板），以及 `schema` 的 `plugin` 字段
  随书写顺序漂移。修法（ADR-060）：命令面 flag 取各插件声明**并集**；运行期边界/`enum`/
  出参对账/写审计分类改用**实例所属插件**的声明；兄弟插件独有参数被显式给出时
  `BAD_ARGUMENT`（不静默忽略）；`loom schema` 顶层给确定性 primary，`plugins` 数组给逐插件
  精确声明。单插件能力的输出形状不变。
- **新增单测** `internal/cli/capability_variants_test.go`（3 条）：并集与 primary 确定性（正/逆序
  书写同结果）、`forInstance` 取本插件出参、自省变体互不污染。
- **补 HTTP 认证流实测**（公网，无需真实 token）：basic 200 / basic 错 → 401 且 `ok:true`、
  bearer 回显 200。
- **门禁**：`gofmt` / `go vet` / 根包全部包 / 11 个插件 module / `plugin check --strict` 11/11 /
  `loom schema` 37 能力 37/37 / 公网矩阵 19/19；宿主二进制 7,276,544 B。
- **仍不做（记录在案）**：`db:oracle` 无真实后端可验（无免费二进制/无公网实例，拒绝用替身冒充）；
  CI 用 docker 起后端（本机无 docker/WSL2）；Kafka SASL/TLS 与 Redis 集群需目标集群。

## v0.2.0 收尾审计（2026-12-04，未发版）

- **修掉 1 个真缺陷**：`file:sftp` 声明了"全局 `path` 边界"（capability 留空 = 全部能力），
  但 `file.rename` 只有 `from`/`to` → `plugin check --strict` 的 `boundary-param` 直接 fail
  （"边界永不生效"）。改为逐能力声明（7 条 `path` + rename 的 `from`/`to`），与 `plugin init`
  的模板写法对齐，运行期行为不变。
- **10 个一等公民插件补齐 `plugin.yaml`**（此前只有 `plugins/http` 有）：安装期对账才有对象。
  `plugin install --dir` 11/11 通过；反证（改 `version` → 0.9.9）得 `MANIFEST_MISMATCH` exit 4。
- **`sdkVersion` 单一事实源**：9 个 `main.go` 的硬编码 `"0.2.0"` 改为 `types.SDKVersion`。
- **`apiVersion` 统一**：`plugin init` 与 example 模板由 `v1` 改为 `loom/v1`（与 `plugins/http` 一致）。
- **验证口径**：`go vet` / 根包 9 个包测试 / 11 个插件 module 测试 / `plugin check --strict` 11/11 /
  37 个能力 schema 自省 37/37 / 公网真实系统 19 项场景全通过（httpbingo、api.github.com、
  test.rebex.net、broker.hivemq.com）。完整报告见 `docs/audit/audit-v0.2.0.md`。
- **未修（记为债务）**：宿主 `internal/cli` 错误码仍是字面量（69 处），共享类型面只覆盖插件侧；
  属零行为变更重构，单独立 ADR 再做。

## v0.2.0 — 新增 `http` 协议族（`http:raw`，ADR-059）（2026-12-04）

- **loom 缺的协议族是 HTTP/REST，不是某个产品**。新增 `kind=http` 的第一个驱动 `raw`：
  `http.get`（read）/ `http.send`（任意方法，write）。宿主与 SDK **零改动**，命令树、schema、
  写审计分类全部由 manifest 自述生成。
- **传输与 spec 解耦**：`net/http` 标准库；OpenAPI 只作为作者侧 codegen 的输入（本期未实现），
  运行期不读 spec。理由与代价见 ADR-059。
- **认证按五维拆解**：v1 支持 `none|basic|bearer|header|query` 与 `jenkins-crumb` 前置；
  凭据仍由宿主从 `env:`/`file:`/`keyring:` 解析，插件只决定"往哪放、怎么派生"，
  `result.request.url` 与错误文本一律脱敏。
- **`status` 是数据不是错误**：3xx/4xx/5xx 照实返回、`ok:true`；不跟随重定向、不重试、无 cookie jar。
- **出参统一 8 键**（`status/headers/body/encoding/json/size/truncated/request`），非 UTF-8 走 base64。
- **门禁**：`plugins/http` `gofmt`/`go vet`/`go test` 全绿；`plugin check --strict` 8 项 pass；
  端到端实测见 ADR-059。
- **连接与资源边界（落地后补）**：截断后有界排污再 `Close`（3 次截断仍复用 1 条连接）、
  响应头上限 256 KiB、`insecure` 只关证书校验而保留 TLS 1.2 基线、crumb 缓存加锁
  （8 并发只取一次）、body 归属由能力决定（`http.get` 拒绝 body）。
  本机无 cgo（`-race` 不可用），CI 对 `plugins/http` 单独跑一次 `go test -race`。
- **企业网三件套（认证之外真正卡住接入的部分）**：`ca_file`（私有 CA）、
  `client_cert` + `client_key`（mTLS，必须成对）、`proxy` 三态
  （未声明=沿用环境 / `none`=直连 / URL=固定代理）。宿主侧同步把
  `HTTP(S)_PROXY`、`NO_PROXY` 纳入 `MinimalEnv` 白名单——否则插件进程看不到企业代理，
  "沿用环境"无从生效（表现为全部超时）。
- **明确不做并记录触发条件**：NTLM/Negotiate、Digest、OAuth2 refresh、cookie 会话登录。
- **instance 级默认头/查询参数**：`config.headers` / `config.query` 连接期解析、逐请求覆盖；
  坏 JSON 连接期报错。起因是实测发现"写进 config 的 headers 被静默忽略"——
  GitHub 的 `Accept` / `X-GitHub-Api-Version`、内网网关的 `X-*` 都需要这一层。
- **发布前验收（2026-12-04，公共 API，不需要真实 token）**：20 项里 19 项首轮通过——
  basic 正确/错误（**401 是数据**）、bearer 回显、`PRIVATE-TOKEN`、query 认证（`request.url` 脱敏）、
  instance 默认头、数组 query、404 是数据、302 不跟随、gzip 自动解压、`max_bytes` 截断、
  POST/PATCH/DELETE/HEAD、GitHub `/rate_limit` 与 `/octocat`、死域名 `CONNECT_FAILED`（exit 5）、
  `--path https://…` 逃逸拦截（exit 2）。第 20 项（1s 超时）是**我的阈值设得太紧**
  （跨境链路 ~1.2s），换 `/delay/3` 复测确认 `TIMEOUT` exit 6。
- **本地 TLS 夹具验收**：私有 CA（无 `ca_file` → CONNECT_FAILED，有 → 200）、
  mTLS（带证 200 且服务端看到证书 CN，不带证 → `certificate required`）、
  `proxy` 三态（env 代理被真正使用、`proxy: none` 无视 env）。

## v0.1.8 — `internal/cli` 用例跨平台化：摘掉 22 处"本测试默认 Windows 跑"门控（2026-12-04）

- **门控是假判定，不是平台差异（09 §8.51）**。v0.1.7 的 `internal/cli` 有 22 处
  `if runtime.GOOS != "windows" { t.Skip("…本测试默认 Windows 跑") }`：schema 声明、审计链、
  信封/错误码、db-file/db-redis 端到端在 Linux / macOS 上从未执行。CI 的 12/12 里 ubuntu
  那一档实际跳过了这一整片——"绿"只是本机绿。
- **改法**：新增 `pluginbin_test.go`，插件按模块在进程内**只构建一次**（`sync.Mutex` + 表），
  用例共享并按需硬链进 `<home>/plugins`；`TestMain` 收尾清理。22 条用例从"各自 go build"
  变成"各自安装"，跨平台不再是成本问题（本机 `internal/cli` 214.3s → 约 80s）。
- **二进制名收口到一处**：`firstPartyPlugins` 表给模块 → `kind-driver`（`plugins/echo` 的产物是
  `loom-plugin-echo-echo`），文件名由 `pluginBin()` 按平台生成，用例不再拼 `.exe`。
- **`buildPlugin` 不再硬塞 `GOPROXY=https://goproxy.cn,direct`**：调用方已给 `GOPROXY` 时不顶替
  （CI runner 有自己的 proxy 与模块缓存）。
- **保留的门控只剩真平台语义**：无 `+x` 权限位（`TestDoctorPluginNotExecutable` 与
  `status.isExecutable`）、`chmod` 只有只读位（`audit_export_test.go` 的 `0600` 断言）、
  二进制扩展名（`pluginBin()`）。
- **门禁**：本机 Windows `gofmt`/`go vet ./...` 干净、`go test ./...` 全绿；三平台覆盖以 CI
  `build/vet/test (ubuntu|windows|macos)` 为账。

## v0.1.7 — 路径边界收口：符号链接父目录 + 新文件不再逃逸（2026-12-02）

- **§7 #18 的缝是真的（09 §8.47）**。`pathroot.Within` 只在 `EvalSymlinks(整个目标)` 成功时复核符号链接，
  而写路径的常态是目标**尚不存在**——解析必然失败、复核被跳过，只剩语法前缀判定。Linux 上构造
  `root/link -> 外部目录` 后 `Within(root, "link/new.txt")` 直接放行，真实写入落到 root 外。
- **改法**：本机存在 root 时解析**最近的已存在祖先**再把剩余段拼回（`resolveExisting`），越界拒绝、
  内部放行并返回真实路径；远端 root（本机不存在）仍是纯语法判定，SFTP 语义不变。
- **测试**：`TestSymlinkParentEscapeNewFile`（修复前放行）、`TestSymlinkInsideAllowed`（内部软链放行且返回真实路径）、
  `TestRemoteRootStaysSyntactic`（远端 root 不被误判）。`go vet ./...` 干净、`go test ./...` 全绿。
- **边界面**：远端软链仍由服务端解析（05 §1.1）；校验与 open 之间的 TOCTOU 不在本次范围（单进程模型下不构成实际绕过）。
- **Ubuntu 全量能力验收 + 两处命令面修（09 §8.49）**：10 个插件、9 个实例、32 个能力在 Ubuntu 22.04 上
  全部实连真跑（PG/MySQL/Redis/Kafka/MQTT/sshd 全本机真起），9 条自带验收脚本 PASS 0 FAIL。
  验证中抓到两处命令面问题并修：①`loom --help` 有两条 `echo`、`loom echo echo` 被静态命令吃掉，
  `dynamicKindCmds` 现按 `root.go` 原注释的本意跳过 `echo` kind（一个 kind 一种命令面）；②`plugin init`
  骨架开箱 build 只报裸 `missing go.sum entry`，`buildFailHint` 追加一句"先 go mod tidy"（构建命令不替用户改工程文件）。
  同时把 `cache-memory` 不跨调用、`config` 键平铺（`root` 在实例级）两条口径写进 README。
- **pathroot 跨平台误报（09 §8.50）**。v0.1.7 的 §8.47 修法在 Linux 全绿，Windows/macOS 上
  `PATH_VIOLATION` 误报了所有内部路径：复核把 target 换成真实路径，却仍拿原始 root 比——Windows 8.3
  短名（`RUNNER~1`→`runneradmin`）、macOS `/var`→`/private/var` 让同一目录出现两种写法。改法：复核通过后
  两侧统一到真实形态。新增 `TestRootSymlinkResolvedForInsidePath`。**这条是 CI 47123049157 挡下的**。
- **`doctor` 补上两条空头承诺（09 §7 #19 / §8.48）**：文档说它检查"插件可执行"与"keyring 可用性"，实际只查文件存在性。
  现在 `instance:<id>` 追加可执行位判定（Unix `mode&0o111`，Windows 无该语义），并新增 `credentials:<id>` 检查
  ——逐条 `Parse`/`Resolve` 只判"取不取得到"，失败报引用名与原因、绝不回显值。两个用例都先在修复前跑红。

## v0.1.6 — 审计跨进程链完整 + doctor 审计可写性 + `registry.Find` 惰性化（2026-12-01）

- **审计哈希链不再被多进程并发打断（09 §7 #17 / §8.46）**。一次调用一个进程，Agent 并发调用就是多个进程
  同时追加同一个 `audit.jsonl`；原来只有进程内 `sync.Mutex` + `O_APPEND`，各进程 `New` 时各自读链尾，
  并发时写出相同 `prev_hash`，`audit verify` 报 `line N: prev_hash mismatch`（6 个真进程并发必现，
  4 个并发曾侥幸通过——是时序运气）。改法：追加时对**审计文件自身的句柄**取 OS 级排他锁
  （Linux `flock` / Windows `LockFileEx`，Windows 锁区间在文件末尾之外，不挡 `verify`/`export` 读方），
  **持锁后重读链尾**再算 hash；取不到锁不改语义——记录照写、调用照成功，只把 `Healthy()` 置 false 让
  `doctor` 看见降级。实现路径上被证伪过两版：`O_EXCL` 轮询锁在 8 写者下饥饿（断在 `line 8`）；独立
  `.lock` 文件 + 常驻锁句柄并发正确但信封 +14ms，且句柄常驻让 Windows 上 `t.TempDir()` 清理失败。
  Windows 另有一个坑：`LockFileEx` 要求句柄带读权限，`O_WRONLY` 打开会 `Access is denied`（错误被
  "降级"分支吞掉后表现为"锁形同虚设"），因此追加句柄改用 `O_RDWR|O_APPEND`。新增依赖
  `golang.org/x/sys`（原 indirect，现直接）。
- **`doctor` 补上审计可写性检查（09 §7 #15 / §8.44）**。`audit.jsonl` 被目录占据时调用仍成功（降级是对的），
  但 `doctor` 五项检查里没有审计项，文档却声称"doctor 可见降级"。`audit.New` 不能当探针（路径是目录也返回
  成功），故新增 `audit.Writable`：建目录 + 拒符号链接 + 以 `O_CREATE|O_WRONLY|O_APPEND` 打开后立即关闭
  （**只打开不写**，不污染哈希链）；`doctor` 新增第 5 项 `audit`，不可写 → `ok:false` + 原因，降级中 → `ok:false`。
- **`registry.Find` 的 `LookPath` 惰性化（09 §7 #16 / §8.45）**。每次调用跑两遍 `Find`（建树 + `bind`），
  每遍 21–53ms 几乎全花在 `exec.LookPath`（Windows PATH × PATHEXT），而插件目录命中时 LookPath 结果必然被丢弃。
  改为"先查目录、命中即返回，未命中才走 PATH"。交错 A/B：信封中位 302→247ms、宿主前段 173→110ms、wall 475→357ms，
  语义不变（PATH 兜底仍在，4 个用例锁死）。
- **仍不做的两件事（09 §7 #14 / §8.43）**：进程池/帧格式/分页改名仍在"条件触发"状态（常驻/serve 或单会话多能力
  连续调用出现，或实测进程启动 + 哈希占比 > 50% 才启动），现在不做。`pathroot` 的符号链接父目录逃逸面列为待验证
  （§7 #18），未证实前不动代码。

## v0.1.5 — 单次调用延迟：manifest 两层缓存（2026-12-01）

- **§7 #7 单次调用延迟落地（09 §8.41）**。先固定测量口径（同机同 home，`loom db query --instance app --sql "select 1 as n"`，
  12 次取中位，同时记 `wall` 与信封 `metrics.duration_ms`），再拆成本：一次插件 `validate` 约 82ms，16.2MB 二进制
  SHA-256 约 81ms，`loom version` 的宿主启动 wall 约 246ms，单次 RPC 拉起插件约 100ms。问题在于一次调用里 manifest
  被读**两次**（`buildCatalog` 建树一次、`session.bind` 校验能力声明一次），等于为"读一段 JSON"付 2–3 次进程启动。
- **改法**：新增 `registry.ReadManifestCached`（`internal/registry/manifest_cache.go`），key = 二进制绝对路径 + `size` + `mtime`，
  两层缓存——进程内 `sync.Map`（同一次调用里建树结果直接被 bind 复用）+ 磁盘 `<home>/cache/manifests/<binary>.json`
  （插件升级/重编译即失效，损坏/缺失自动回落真实 `validate`）。**不加能力、不动协议、不改完整性口径**：spawn 前的
  SHA-256（`VerifySHA256`）照旧每次独立执行，缓存只是宿主私有派生数据，删掉只影响一次调用的延迟。
- **效果（同机 A/B，12 次中位）**：`wall` 723ms → 398ms（−45%，p90 790→445ms）；信封 358ms → 245ms（−32%）。
  首次调用（缓存为空）仍付两次 `validate`，信封约 295ms。剩下的是结构性成本（宿主启动 + 一次插件进程 + 二进制哈希 ~400ms），
  要再降只能改进程模型，不在本项。
- **回归**：`internal/registry/manifest_cache_test.go` 用本地工具链构建只支持 `validate` 的 fake 插件，靠 sidecar 文件数真实进程启动：
  同一身份只 spawn 一次（进程内/磁盘各命中一次）、触摸二进制必须重新 spawn、缓存损坏回落并覆写。
- **文档**：09 §7 #7 从"优化项"改为已闭环（带数字与剩余成本说明），新增 `### 8.41`（口径 + 成本拆解 + A/B 表 + 单测表）。

## v0.1.4 — 错误归因补齐 + 安全层与游标真验（2026-12-01）

- **游标续读有了真翻页验收，并揪出一个契约缺陷**（09 §8.39，run `46579157688` 十二 job全绿）。`e2e-mq` 新增
  `kafka-paging` 模式：在独立 topic `loom-ci-paging` 上顺序发 6 条，再按 `next_offset` 续读 3 批（每批 2 条），
  断言载荷顺序、`next_offset = 本批末条 +1`、6 条各出现一次、空批游标原样回显、不给 `offset` 时起点是分区最早一条。
  红过两次：先是 topic 复用导致 `offset 0` 不是首条（断言在验别步污染）；改独立 topic 后暴露**真缺陷**——
  kafka-go 的 `ReaderConfig.StartOffset` **只对消费组生效**，无组单分区直读时 `--offset` 被静默忽略，每批都从
  最早一条重读，Agent 照 `next_offset` 续读会无限重复同一批。修法：无组时建 Reader 后显式 `r.SetOffset(*offset)`
  （组消费仍归 broker 组位置），`mq-kafka` 升 **0.2.1**。
- **`SASL_SSL` 与 MQTT 凭据有了真实验证：新增 CI job `e2e-mq-security`（09 §8.38，run `46571633341` 十二 job 全绿）**。
  之前 §7 #8 的写法是"SASL（PLAIN / SCRAM）+ TLS 已实现，托管实例（SASL_SSL）未接"——单测只证明 `buildDialer`
  拼得对，不证明真 broker 认这个拼法。厂商托管实例要账号（凭据不该进公开仓库 CI），于是把服务端自己起出来：
  `apache/kafka:3.9.0` 同时开 PLAINTEXT 与 `SASLSSL:SASL_SSL` 两个监听，CA / broker 证书由 `openssl` 在 runner 上现生成
  （SAN 必须 `IP:127.0.0.1`），`scripts/acceptance-mq.sh` 扩出 `kafka-sasl` / `mqtt-auth` 两个模式。Kafka 侧五个实例即
  五条结论（PLAIN+TLS 回环、独立 SCRAM 用户回环、缺 `tls_ca` 的 x509 原文、错密码、SCRAM 用户串用 PLAIN），
  MQTT 侧三个（带凭据发布回读、错密码、匿名被拒）。调试链记在 §8.38：镜像自带 `configure` 在 KRaft+SSL 下崩、
  JAAS 必须 listener 级、`SASL_SSL` 作监听器名有歧义（只能用 `SASLSSL`）、SCRAM 回环被组位置覆盖 `--offset`、
  `password_file` 容器 root 属主导致宿主机 `chmod` EPERM。`.ci/` 进 `.gitignore`（证书/私钥不入库）。
  仍没验的：厂商托管实例本身；`mq-mqtt` 无 `tls_ca` 参数，自签 CA 形态只验了凭据（补 TLS 属能力扩展，不做）。
- **配置不可解析不再被说成"命令不存在"**：新增 `error.code = CONFIG_INVALID`（exit 2），
  建树期（`newRootCmd` / `dynamicCommands` 返回 error）与会话期（`newSession` L1、`schema`、`status`）两条路径都按
  "配置不可用"归因；**命令树在配置非法时仍然为空**（树由 config 驱动，ADR-041；修的是归因不是树）。
  回归测试 `internal/cli/config_invalid_test.go` 4 个用例，含"同一坏 config 下 `version` 仍 exit 0"、
  "正常 config 里真拼错的命令仍 `BAD_ARGUMENT`"（两件事不合并）。09 §7 #13 闭环 → §8.37。
- **redis 完整 acceptance 进 CI（并修两个真缺陷）**。`acceptance-db.sh redis` 的 redis 模式在追加
  "不可达实例"时把 `version: 1` / `instances:` 又写了一遍，YAML 重复顶层键 → 配置解析失败 →
  **整棵命令树退化**，于是 A4 之后每条命令都是 `unknown command "db" for "loom"`（exit 2、`BAD_ARGUMENT`）。
  首跑（run `46546800122`）就是这么红的，不是环境问题。修好后 `e2e-backends` 在真 `redis:7` 上跑
  18 项完整口径断言（run `46556625973` 十一 job 全绿，09 §8.36）。
  定位手段记在文档里：job 日志要 token，但 **check-run annotation 匿名可读**（且每 check-run 只有 10 条配额，
  诊断时聚合成一条）；本机用 Git 自带 `bash.exe` + `miniredis`（db-redis 的测试依赖）复现同一组 FAIL。
- **修 stdout 污染判定的竞态**：`TestEchoChaos` 在 macOS runner 偶发判成"成功"——RPC 已返回、
  yamux 流 0 上的污染字节还没被读走，`StdoutOK` 就下了结论（`46554799963` 的 mac job）。
  `runtime.Client` 增加 `stdoutDone`，等流 0 排空（EOF）后再判定，最多等 2s。
- **README 许可证段纠偏**：仓库自 Initial commit 就有 `LICENSE`（Apache-2.0），但 README 写着"未设置 ——
  私有原型阶段"。改为 Apache-2.0 + 依赖许可清单，并点明 yamux（MPL-2.0）是**文件级** copyleft。
- **文档**：03 §5.4 补资源边界声明（无 CPU/内存配额、无看门狗、不熔断、不自动重启；约束来自 OS 与调用方）；
  09 §7 #5 改为"已闭环"，新增 #13（配置非法导致命令树退化，本轮只记录不改）。

## v0.1.3 — `file` 在真 SFTP 上不可用（修复）+ 后端覆盖闭环（2026-11-30）

- **补上最后一块后端缺口：`e2e-oracle` 接入 CI 并真跑绿**（run `46425102003`，十一 job 全绿）。
  `scripts/acceptance-backend.sh` 新增 `oracle` 分支（`SELECT 1 FROM DUAL` 读 / `NUMBER`+`VARCHAR2` 写 /
  表不存在错误原文 / 协议契约；Oracle 无 `DROP TABLE IF EXISTS`，清理失败即忽略；实例就绪由脚本轮询
  `DUAL` 判定，因为端口通 ≠ 可查询），`ci.yml` 起 `gvenzl/oracle-free:23-slim`（**真 Oracle Database Free**，
  免授权凭据）。**首次真跑是红的**（`46417733583`，10/11）：Oracle 的 `NUMBER` 经 go-ora 以字符串呈现
  （`[["1"]]` 而非 `[[1]]`），断言把验收绑在了数值类型上——改为按主键取回写入的字符串列，三后端同口径（09 §8.33）。
- **新增 `loom audit export --out <path>`（ADR-058）**：审计链的**逐字节副本**（不裁剪/不过滤/不重排/不重签），
  副本 `0600`、临时文件 + `rename` 原子落盘，信封自证 `records` / `bytes` / `sha256` / `first_hash` /
  `last_hash` / `chain_valid`。副本可脱离原路径用 `loom audit verify` 重放校验。
  **留存策略明确不做**：轮转、删除、OTel 汇聚归外部工具（05 §4.3 / 09 §8.34）。
- **新增 CI YAML 门禁 `TestCIWorkflowIsValidYAML`**：`ci.yml` 用 `yaml.v3` 真解析，解析结果与文本 job 集合交叉比对
  —— 缩进写坏在本地就红，不必等 GitHub（09 §8.18 记过一次这类事故）。

- **修复（真 bug，用户可感知）：`file` 的请求路径语义**（`file-sftp` 0.2.1）。SFTP 的请求路径由服务端按
  **会话初始目录**解释，而 `root` 只是 instance 的边界声明，两者不必然相同。插件原来只发 root 内相对路径
  （隐含假设 cwd == root），在真 sshd 上全部能力报 `file does not exist` / `permission denied`——
  **v0.1.2 的 `file` 能力在真实服务器上是坏的**。现 `Connect` 用 `Getwd()` 取会话 cwd（取不到 fail-closed，
  不猜），`remotePrefix(cwd, root)` 计算前缀后再拼路径；补 `TestRemotePrefix` + `TestSFTPRootIsSubdirOfSessionCwd`（09 §8.31）。
- **修复 `file.list` / `file.stat` 的 `mod_time` 出参**（`file-sftp` 0.2.1）：原来直接放 `time.Time`，
  gob 编码端失败（宿主只见 `reading body unexpected EOF`），且与 `output_schemas` 声明的 `string` 不符；
  现为 RFC3339Nano 字符串，并补 `assertGobSafe`（gob 能编码 == 能跨 RPC）与进程内真实 sshd 的 `TestStructureOpsOnRealServer`。
- **验收：`e2e-file` 接进 CI**（`ci.yml` + `scripts/acceptance-file.sh`）：起真 sshd（`atmoz/sftp`）跑
  写 / 分块读 / `stat` / `mkdir` / `chmod` / `rename` / root 边界 / 连接失败原文 / 协议契约。
  三次真跑：`46398649609` 红（路径语义）→ `46399864706` 红（两条脚本自查错）→ `46401497119` 十 job 全绿。
  前两次红各改掉一个真问题，不是"写完就绿"。
- **`acceptance-backend.sh` redis 模式新增 section 5**：`db.scan` 用 cursor 循环读满 100 键、`db.pipeline`
  的 `count`/`failed`/逐条 `index`、以及"单条坏命令不拖垮整批"。
- `file.list` 的 `entries` items schema 补 `required`，与真实出参逐键对齐（04 §4.2）。
- **文档/门禁（无对外行为变化）：能力表状态列改为指针，并机械化对齐**（09 §8.32）。此前"哪个后端有真实闭环"
  在 README 能力表、README 里程碑、09 §1、09 §5、09 §7 五处各写一遍，v0.1.2 接入 `e2e-mq` / `e2e-backends`
  后两处未跟上，导致按文档会误判"只有 SQLite/PG/SFTP 可信任"。现统一：事实源 = 09 的实跑记录 + `ci.yml`
  job 存在性；新增 `TestDocsBackendStatus` 盯住 ①CI job ↔ 07 §3.1 ②e2e job ↔ README/09 §5 对应行
  ③`e2e-file` 必须有 §8.31 ④插件 module 计数与磁盘一致 ⑤§8.31 记下绿 run 后状态行不得再写"待补"。
- **docs/03 §5.4 补并发模型、docs/05 §4.3 补审计导出与留存归属**：一次调用 = 一个插件进程、无队列、无背压协商
  （并发度 = 并发 CLI 进程数，各自带 deadline）；审计留存的归属划分见 ADR-058——既有事实的文档化，不是新行为。

## v0.1.2 — 能力面补宽 + 真后端 e2e 进 CI（2026-11-30）

- **文档/CI（无对外行为变化）**：ADR-057 明确 module 版本（`sdk/vX.Y.Z`）与协议版本（`types.SDKVersion` = manifest `sdkVersion`，现 `0.2.0`）是两条独立版本轴——协议版本只在 wire 可见面变化时 bump，且须宿主与全部插件同批发布。
- 新增 CI job `plugin-scaffold-external`：用**已发布的最新 `sdk/v*` tag** 建骨架（不 replace 本机 sdk），验的就是外部作者 `go get` 的真实路径。
- **能力面（纯插件增量，宿主零改动）**：Redis 增 `db.scan`（SCAN 游标分批）/ `db.pipeline`（多行命令一次往返、逐条回报）；Kafka 增 `mq.offsets` / `mq.partitions`；SFTP 增 `file.stat` / `file.rename` / `file.mkdir` / `file.chmod`（rename 的 from/to 双侧 root 边界）；MQTT `mq.publish` 增 `retain`（布尔），并订正三处“只有结论没有原因”的错误文本为客户端报错原文。插件版本：db-redis 0.3.0、mq-kafka 0.2.0、mq-mqtt 0.2.0、file-sftp 0.2.0。协议版本仍 `0.2.0`（新增能力不构成破坏性变化）。
- **CI 新增 `e2e-mq`**：真 Kafka（KRaft 单节点容器）+ 真 Mosquitto，跑 `scripts/acceptance-mq.sh`——发布 → 回环消费 → 分区/offset → 错误原文 → 协议契约。
- **修复（真后端 e2e 揪出）**：`mq.consume` 的 `timestamp` 与 `mq.partitions` 的 `leader` 曾直接塞 `time.Time` / `kafka.Broker`，gob 编码失败导致宿主只看到 `reading body unexpected EOF`；现分别改为 RFC3339 字符串与 broker ID，并补 `TestMessageOutIsWireSafe` / `TestPartitionOutUsesBrokerID`（09 §8.29）。
- **CI `e2e-mq` 修正**：显式预建 1 分区 topic（避免自动创建与 leader 选举竞态）；`acceptance-mq.sh` 失败时把 stderr 写进 annotation（无日志权限时唯一取证通道）。- **修复**：连接阶段失败时信封 `error.message` 曾漏出线协议前缀（`CONNECT_FAILED: ...`），与 Invoke 路径不一致；现统一为驱动原文，并加测试盯住（03 §2 / I4）。


按 SemVer（docs/07 §4）。每条对外可见的行为都对应 `docs/` 里的条款与测试；细节见 `docs/09-acceptance.md`。

## v0.1.1 — module 身份对齐托管地址（2026-11-30）

- **宿主 / SDK / 第一方插件的 module 路径统一为真实地址**（ADR-056）：`github.com/waylondev/loom`、`github.com/waylondev/loom/sdk`、`github.com/waylondev/loom/plugins/<dir>`。前一版把 module 声明写成 `github.com/loom-cli/...`，而那个组织并不存在——`go get` 第一步就 404。
- **SDK 成为可分发 module**：tag `sdk/v0.3.0`；外部作者可 `require github.com/waylondev/loom/sdk v0.3.0`（旧 `sdk/v0.2.0` 作废，它的 `go.mod` 声明是旧路径）。
- `plugin init` 生成的 `go.mod` 改用占位 module（`example.com/loom-plugin-<kind>-<driver>`）并给出两条接法（已发布 tag / 本地 `replace`）；v0.1.0 归档里的骨架会生成旧路径，**升级到 v0.1.1 才拿到可用骨架**。
- 对外可见行为零变化：信封字段、退出码、能力名、错误码、manifest `sdk_version`（协议版本仍 `0.2.0`）均未变；宿主与第一方插件仍只以归档二进制分发（不承诺 `go install`）。
- 验收：宿主 `go build/vet/test` 全绿，10 个插件 module 与 SDK 各自 `go test` 全绿，CI 六个 job 全绿；`go get ...@v0.3.0` + 外部最小 module 编译/运行通过（docs/09 §8.25）。

## v0.1.0 — 首个发布（2026-11-30）

已发布：<https://github.com/waylondev/loom/releases/tag/v0.1.0>（5 个平台归档 + `SHA256SUMS.txt`）。

第一个可发布版本：**薄宿主 + SDK + 10 个第一方插件 + 生态工具 + 审计/凭据闭环 + 真后端 CI**。

### 宿主与契约
- stdout 恒为**单行 JSON 信封**，失败亦同；`envelope_version` 为信封首键（ADR-050）
- `exit_code` 与进程退出码恒等；`error.code` 表达类别，`error.message` 保留目标系统原文（N16）
- 命令树由 config + manifest **动态生成**：新增能力/驱动无需改宿主
- `loom schema <kind>.<capability>` 自述入参/出参契约；出参在写进 wire 前由 SDK 规整（ADR-055）

### 第一方插件（每个都是独立 module）
| kind | drivers |
|---|---|
| db | file / redis / postgres / mysql / oracle |
| mq | kafka / mqtt |
| file | sftp |
| cache | memory |
| echo | echo |

- `db-postgres`：空结果集返回 `"rows":[]`（此前为 `null`，破坏"数组恒为数组"；由真实后端 E2E 抓到，09 §8.22）

### 生态与运维
- `loom plugin init / build / install / uninstall / check / adopt`；`status` 对账（孤儿、漂移、manifest 漂移）
- 插件 SHA-256 完整性校验（spawn 前）；凭据 provider 链（fail-closed，明文不入插件 env）
- 审计 6 事件 + 哈希链 `loom audit verify`：`boundary_deny` / `write_invoke` / `write_result` / `credential_load` / `invoke` / `invoke_result`，结果事件带 `duration_ms` 与 `exit_code`（ADR-054）

### CI / 发布
- `ci.yml`：三平台 build + vet + test + 体积断言（<10MB）+ golden、`govulncheck`、插件隔离 grep、`FuzzWithin` 冒烟
- `e2e-backends`：真实 PostgreSQL / MySQL / Redis 容器上的最小闭环（连/读/写/错误原文/协议契约）
- 失败即 **GitHub annotation**（`scripts/ci-go-test.sh`、`scripts/acceptance-backend.sh`），CI 日志需登录也能定位
- tag `v*` → `release.yml` 五档矩阵打包（宿主 + 全部插件同包）+ `SHA256SUMS.txt` + GitHub Release
- `plugin-scaffold` job：`plugin init` 骨架 → `plugin build` → `plugin check --strict` → 骨架自带 `go test`，工具链可用性由 CI 盯着
- module 身份对齐托管地址（ADR-056）：宿主 `github.com/waylondev/loom`、SDK `github.com/waylondev/loom/sdk`、插件 `github.com/waylondev/loom/plugins/<dir>`；SDK 打 `sdk/v0.3.0`，外部作者可直接 `go get`（`sdk/v0.2.0` 作废）

### 已知边界（不当"已实现"讲）
- Oracle 真实服务端断言未闭环（唯一剩下的后端；Kafka / MQTT 已由 `e2e-mq`、MySQL / Redis 由 `e2e-backends`、SFTP 由 `e2e-file`（run `46401497119`）闭环，见 docs/09 §5）
- Kafka 托管形态（SASL_SSL）未接真实实例：PLAINTEXT 真 broker 已验（docs/09 §7 #8）
- 审计文件轮转未实现（docs/09 §7 #9）
- 插件签名（分发完整性目前只到 SHA-256 基线）
- 宿主与插件不承诺 `go install` 安装路径：对外分发是归档里的二进制；`go get` 只对 SDK 成立





