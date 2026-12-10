# Changelog

## 未发布

### 云主机起 Kafka 3.7 KRaft：发给新 topic 的首条消息必然失败、错误分类被自己的包装截断（2026-12-10，ADR-094）

同一台云主机（无 docker、无 root）把 Kafka 3.7.0 KRaft 单节点就地起在 127.0.0.1:9092/9093，12 项矩阵修后 12/12。

- **`mq-kafka` 0.4.4**：① 往新 topic 发第一条消息必然 `GENERIC`(1) `[3] Unknown Topic Or Partition`，第二条才成功——`publish` 在 `DialLeader` 前先读分区元数据并把读不到当错误。改为 `readPartitionsRaw` 保留原始 `kafka.Error`，遇 3 号码短窗重读 3 次 ×150 ms（broker 在 metadata 请求时就按 `auto.create.topics.enable` 建 topic，实测如此），首条 254–310 ms 成功。不做"回退 0 号分区硬发"——关闭自动创建时会吞成假成功。② `mq.partitions` 对不存在的 topic 回 `[3] Unknown Topic Or Partition` 术语，换成"topic 不存在（broker 上还没有这个 topic）"。
- **通用坑**：`readPartitions` 把错误包成 `*types.PluginError`，而它没有 `Unwrap`，上层的 `errors.Is(err, kafka.UnknownTopicOrPartition)` 永远为假——**先分类再返回的函数，无法被上层二次分类**；需要二次判断的地方必须留一条不经包装的读取路径。
- **实测确认**：publish 回真实 partition/offset 且递增、跨分区组消费、载荷逐字节相等（中文/emoji/换行）、空窗 `messages=[]`+exit 0、两分区带 leader、offsets 水位、组状态、带 key 定点、16 KB 往返、`BAD_ARGUMENT`(2) 两类、死 broker `CONNECT_FAILED`(5)。
- **判红两处是矩阵自己的错**：consume 的 `value` 是 base64（schema 已声明）而判据按明文比；16 KB 用例与前面的小消息共用 topic，组消费先给出那条 23 字节的。改成"解码后比对" + 大载荷独立 topic 后 12/12。
- **留证未修**：`mq.consume` 出参恒 base64 而 `mq.publish` 入参是明文（二进制安全但常路要 agent 自己解码）；broker 关闭自动创建时首条仍失败且未提示该开关；SASL/TLS 无真机覆盖。

### 云主机就地起四个真后端：空 filter 直接报错、死端口报 TIMEOUT、redis 无行数上限（2026-12-10，ADR-093）

云主机没有 docker 也没有 root，四个后端就地起在 127.0.0.1：Redis 7.2.5（源码构建）、MongoDB 7.0.14、MySQL 8.0.40（官方 minimal tar + 本地 libaio）、PostgreSQL 16.4（源码编译）。36 项矩阵修后 36/36。

- **`db-mongo` 0.1.2**：① 不带 `--filter` 的 `db.query` 直接失败——驱动 v2 的 `Find(ctx,nil)` 回 `document is nil`，被透传成 `GENERIC`；改成缺省归一 `bson.D{}`。② `row_limit` 已在出参里返回却没声明，每次调用都挂一条"未声明键"告警；补进 schema。③ 死端口 10 s 报 `TIMEOUT`(6) 而消息里写着 `connection refused`；新增 `connectErrWithCtx`：宿主未到死线 → `CONNECT_FAILED`，宿主已结束 → 归还宿主的码。
- **`db-redis` 0.6.0（破坏性）**：`db.query` 没有行数上限（`LRANGE`/`SMEMBERS`/`KEYS` 长度由数据决定），且不标注。改为与 SQL/mongo 同口径：默认 1000 行、`--max-rows 0` 不限、出参补 `row_limit`/`truncated`。
- **实测确认**：中文/emoji/换行逐字节往返、`column_types` 精确、`row_limit`+`truncated`、服务端原文（`SQLSTATE 42P01`/`Error 1146`）、死端口 0.1 s 归因、mongo 管道与命中数、redis 多命令/扫描游标/pipeline/`WRONGTYPE`。
- **留证**：redis 的 list 结果一行一元素、hash 结果一行一对象，形状差异没有在 schema 里说清；Oracle 仍无法本机真跑（无 root/docker/公开实例）。

### 公网免费端点真跑 mq/sftp：file.open 截断不自述、键名三套写法（2026-12-10，ADR-092）

本机没有 docker，四个 SQL 驱动与 kafka 也没有免注册的公开实例可连。改用两类**真的公开、免注册**的端点把 `mq:mqtt` 与 `file:sftp` 跑起来：`broker.hivemq.com:1883`、`test.rebex.net:22`（demo 只读账户，`/pub/example` 16 个真实文件），18 项修后 18/18。

- **`file-sftp` 0.3.0（破坏性）**：`file.open` 截断时只给 `trunc=true`、`warnings=[]`，agent 会把前 100 字节当成整份 379 字节文件；且键名是 `trunc`，而 http/db 用 `truncated`。改为 `truncated` + 新增 `bytes_total`（同会话 Stat，-1=未知）+ 截断时写 `result.warnings`（含"共 379 字节、按 offset=100 继续翻页"）。
- **`mq-mqtt`**：`mq.publish` 的 `partition`/`offset` 恒 0 却无说明，agent 会当"可续订游标"。schema 改成"恒 0：MQTT 无分区/游标语义"。
- **实测确认**：retained 跨进程送达、载荷逐字节相等（中文/emoji/换行）、`+` 通配、空窗 `messages=[]` + exit 0、连不上 `CONNECT_FAILED`(5)、只读 SFTP `AUTHORIZATION_FAILED`(7)、越界 `PATH_VIOLATION`(3)、不存在 `GENERIC`(1)+原文、80 KB PNG 整份还原。
- **留证未修**：`test.mosquitto.org:1883` 握手 EOF、`8883` 证书链不被信任且插件无 `ca_file` 逃生口；载荷只能走 argv（Windows ≈32 KB 上限），`mq.publish`/`http.send` 都没有 `*_file` 入口，大载荷传不进去。

### 非 http 插件复测四处：缺驱动不再说"补 --instance"、残卷/旁路事实必须自述（2026-12-10，ADR-091）

把 `db:file` / `cache:memory` / `echo` / `sys:env` / `file:builtin` 按 http 那套标准过一遍，真机 21 项矩阵修前 17/21。四处问题都是"agent 照信封行动会走错"：

- **宿主：`file.*` 缺件不再报"`--instance` 必须指定"**。`file` 8 个能力的命令面来自内置兜底声明（ADR-020 L2），插件没装、也没实例时旧报文让 agent 一直补 `--instance`——而正确动作是装 file 插件 + 声明实例，这条路径补不出来。现在按状态分两句：kind 有实例 → `BAD_ARGUMENT`(2) + `expected.instances`；kind 零实例且只有兜底 → `PLUGIN_UNAVAILABLE`(4) + "命令面来自内置兜底声明（插件未安装）" + `{kind, instances: [], builtin_drivers, fix}`。
- **插件 `db-file`：`max_rows` 截断自述**。1200 行表被缺省 1000 行切掉时，`truncated=true` 但 `warnings=[]`——与 ADR-090 给 http 定的标准不一致。现在截断时写信封 `warnings`（"只返回前 N 行……`--max-rows 0` 表示不限"）。**不补 COUNT**：对任意 SQL 再跑一次，代价与副作用不可控。
- **插件 `cache-memory` 0.1.1：`set` 自述不跨调用**。后端是进程内 map，每次调用一个插件进程，`set` 之后 `get` 必然 miss；旧报文 `ok:true` + 无警告等于骗 agent。现在 `result.warnings` 写明"值只活在本次调用，下一次调用读不到；要真正缓存请换外部后端驱动"。定位仍是 ADR-013 实证件，**不**改造成半吊子持久缓存。
- **宿主：`echo` 补 `--message`**。schema 里入参叫 `message`，CLI 只收位置参数，agent 按 schema 拼 `--message` 拿到 `unknown flag`，而 `expected.flags` 里只有通用 flag——据此永远拼不出正确调用。现在位置参数与 `--message` 二选一，两个都给或都不给都是 `BAD_ARGUMENT` 并把两种写法写在 message 里。
- **真机复测**：插件矩阵 21/21（db 8 / cache 3 / echo 1 / sys 2 / file 3 / 跨 kind 4），宿主 19/19、HTTP 15/15 + 8/8 无回归。

### HTTP 公网实测三处：信封不转义 HTML、插件告警上抬、截断自述（2026-12-10，ADR-090）

拿 `http` 插件跑 15 个真实公网场景（GitHub / PyPI / httpbingo / 世界银行），修前 12/15。三处问题都属"agent 看不见或看见了也没用"：

- **宿主：信封不再做 HTML 转义**。`encoding/json` 默认把 `< > &` 写成 `\u003c` 等，语义不变但字节虚增——世界银行 300 国 XML（body 138,058 B、5,668 个「<`」）信封 202,808 B = body 的 **146.9%**，约 28 KB 纯属转义；agent 读日志看到的也是转义形态。改 `json.Encoder.SetEscapeHTML(false)`，解码结果不变（`TestBodyNotHTMLEscaped` 钉住）。
- **宿主：`result.warnings` 提升进信封 warnings**。信封 warnings 此前只有宿主能写，插件说"结果是残卷"只能塞 `result`——agent 不会翻，schemacheck 还会把它当"未声明键"。现在插件放字符串数组，宿主上抬并摘除；形状不对原样保留。
- **插件 `http` 0.3.1：截断必须自述**。`truncated=true` 时 `result.warnings` 写明"共 N 字节，只返回前 M 字节（--max-bytes=M），0 表示不截断"，`result.bytes_total`（-1 = chunked 无长度）恒出现。此前 PyPI `orjson` 4.5 MB 被切在 `"sha256":"589e…` 中间却 `warnings=[]`、`exit 0`，R4 里 loom 因此给出错答案。
- **插件：`max_bytes=0` = 不截断**（原来直接 `BAD_ARGUMENT`，agent 想下载资产/校验摘要时无路可走）；**`set_cookie`** 给 Set-Cookie 原值数组（`headers` 里按 RFC 7230 逗号合并，但 Set-Cookie 值含 `Expires=Wed, 21 Oct …` 的逗号，合并不可逆）。
- **真机复测**：19 项宿主矩阵 18/19（H17 截断转绿），HTTP 15 项矩阵 15/15；PyPI 4.5 MB 信封 4.93 MB（107.7%，含 JSON 引号转义），XML 信封降到 141.8%。

### 插件缺件归因成 `PLUGIN_UNAVAILABLE`，不再伪装成"命令不存在"（2026-12-10，ADR-089）

来源是宿主层真机矩阵（19 项）里的高严重度缺口，不是设想：驱动插件没装时命令树缺节点，cobra 只能报 `unknown command "http"`、exit 2（`BAD_ARGUMENT`），agent 会去改调用名而不是装插件。

- **建树期二次归因**：顶层名字等于 config 里声明的 kind、且该 kind 下所有实例的 driver 都不可用（二进制找不到，或 manifest 读不出）→ `PLUGIN_UNAVAILABLE`、**exit 4**，`hint` 给修复动作，`expected` 给 `{kind, drivers, instances, plugin_dir, builtin_drivers}`。三种破坏方式实测同一条路径：整目录删、只删 `loom-plugin-http-raw.exe`、exe 被非插件二进制冒充（后者此前要 20.8 s 才报）。
- **提示不再被降级**：`applyArgHint` 的通用"子命令不存在"提示在 `error.hint` 已存在时不再覆盖，根因不会被改写成手误。
- **`schema` 兜底能力补 `plugin` 字段**：宿主兜底的 `file.*`（插件未装，ADR-020 L2）原先缺 `plugin`（8/18 条），agent 会读成"不需要插件"。现恒给 `<kind>:builtin` + `builtin: true`。
- **契约文档**：03 §2.6 新增 `PLUGIN_UNAVAILABLE` 归因规则、§4.2 补 `plugin` 恒出现、§5.1 把"--help 在缺件时"的三种 code 分开写清。
- **测试**：`internal/cli/plugin_missing_test.go`（缺插件→`PLUGIN_UNAVAILABLE`+hint+expected+stderr 0 B；真拼错→仍 `BAD_ARGUMENT`；schema 每项都有 `plugin`，兜底项 `builtin=true`）。全量 `go test ./internal/...` 绿。

### `http.*` 出参删除 `json` 副本，body 回归纯透传（2026-12-09，ADR-088）

起因是真实测量，不是审美：Apache Jenkins `/api/json`（body 14,594 B）的信封 **31,731 B**，其中 `body` 14,594 B、`json` 14,550 B——同一份响应被发了两遍，占 46%。

- **破坏性变更**：`http.get` / `http.send` 的 `result` 不再有 `json` 键（`required` 只剩 `status`/`headers`/`body`/`encoding`/`size`/`truncated`/`request`）。读 `result.json` 的调用方会拿到 nil，这是有意的——宁可立刻报错，也不继续喂一份被改写过的数据。
- **为什么必须删而不是留着**：`body` 本来就是 JSON 文本，客户端再 `Unmarshal` + 序列化出来的副本没有新增信息，却会改字节：`1.0` → `1`、超 `int64` 走 `float64` 掉精度、重复 key 被合并、缩进与字段顺序全变。实测同一份 Jira issue 响应，`body` 47 B、重排后 44 B，**两者不逐字节相等**——那不是"原文副本"，是第二手数据。
- **口径统一**：JSON / XML / HTML / 文本 / 二进制一律同样处理，`body` 逐字节等于服务端响应（`size` 亦为原文长度）；要结构化由 agent 自己解析一次。非 UTF-8 仍走 `encoding=base64`。
- **真机复测**：同一 URL 31,731 B → **17,181 B**（-45.8%）；Jira/Confluence 与真实 Jenkins 三个业务场景三个工具（loom / python / curl）成功率与答案不变。
- **测试**：`plugins/http` 新增 `TestBodyIsTransparentNoJSONCopy`——断言结果无 `json` 键、body 与原文逐字节一致（含空格、字段顺序、`1.0`、19 位整数）、`size` 等于原文字节数。

### 失败信封带机器可读修正位 + stderr 彻底静音（2026-12-09）

来源是第三轮 Windows 真机对比实测的两个缺口（不是设想）：10 个错误场景 0 个带可执行修正、参数解析路径仍向 stderr 打 31 B。

- **`error.hint` / `error.expected`（03 §3.2.1）**：`Emit` 的失败信封新增两个**可选**字段——`hint` 是一句话修正指令，`expected` 是形状固定的机读值。只覆盖调用方自己能改对的三类：flag 名写错（含 `--max_rows` 这种下划线手误，按归一化 + 编辑距离找最接近的合法 flag）、能力名写错（列全部候选能力）、实例名拼错（给最近实例 + 全量实例清单）。给不出可执行修正的场景**不给**（避免把噪音塞进信封，也保住"无修正时与旧版逐字节一致"）。
- **兼容性**：两者都是 omitempty 的向后兼容新增，不递增 `envelope_version`；agent 仍以 `error.code` 做分支主键，`expected` 的键稳定、hint 文案不承诺稳定（03 §3.2.1）。
- **stderr 不再复述错误**：`RunWith` 的兜底路径删掉 `fmt.Fprintln(errOut, "loom:", err)`。03 §1 的"失败绝不静默"由信封本身承担，于是"stderr 恒 0 字节"在成功路径与参数错误路径上都成立（此前 `unknown flag` 会漏 31 B，且发生在 stderr 静音层启动之前）。
- **真机复测（同一台 Windows、同一套 10 场景矩阵）**：可判定性维持 10/10，带修正位 0/10 → **3/10**（恰好是那三个"能自己改对"的场景），脏 stderr 从 1 个场景 31 B → **10 个场景全部 0 B**；并发 8 线程 p50 1,114.6 ms、60 次顺序 echo p50 274.9 ms、30 次混合调用解析率 100%（与修复前一致，未引入回归）。
- **测试**：`internal/cli/hint_test.go` 五个用例——下划线→连字符命中、实例拼错给清单与最近项、能力拼错给候选、**反向口径**（想不出修正就不得有 hint/expected）、参数错误路径 stderr 为空。

### loom-sdk 可作为独立 module 被外部依赖（B 方案，2026-12-09）

目标：把"loom 的插件生态"从"必须 clone 仓库"变成"任何项目 `go get` 就能依赖 SDK"。改的是发布契约与脚手架，不是运行时。

- **脚手架默认真实版本**：`loom plugin init` 生成的 `go.mod` 从 `require .../sdk v0.0.0`（配 replace 注释）改成 `require github.com/waylondev/loom/sdk v{SDKVersion}`，`go mod tidy` 直接可通。**踩过一个坑并已修正：骨架一度写 v0.3.1，而该 tag 尚未发布——GOPROXY 落空后 go 会转去 `git ls-remote`，实测卡 300 s 才报错，等于「生成即不可用」。骨架只能锁代理上真能解析的号，因此默认值是已发布的 v0.3.0；本批 SDK 改动对应的 release tag 是 `sdk/v0.3.1`，发布后把 sdkModuleVersion 常量 bump 上去。** replace 只在「改 SDK / 完全离线」时启用。理由：`v0.0.0` 把"没发布"的成本转嫁给每个新作者，而作者看到的第一条报错就是 `missing go.sum entry`。
- **SDK 下一枚 release tag `sdk/v0.3.1`（尚未发布；代理上可解析的是 `sdk/v0.3.0`）**：`sdk/` 有自己的 `go.mod`，Go 的子模块版本必须走 `sdk/vX.Y.Z` tag；宿主 `types.SDKVersion` 与 manifest `sdk_version` 靠握手对齐，不一致 → `SDK_VERSION_MISMATCH`(4)。SDK tag 与宿主 release 成对发布。**`sdk/v0.3.0` 已发布且模块代理上可 `go get`（更早的 `sdk/v0.2.0` 早已作废），所以本批只能往后排 v0.3.1；而 `types.SDKVersion` 仍是 0.2.0——模块版本管解析、握手版本管兼容，两套号分开演进（03 §6.1）。**
- **外部依赖 smoke 门禁** `scripts/check-sdk-external.sh`：临时模块 + 最小探针，`GOWORK=off` 下只依赖公开 sdk 包编译；三条判据（外部能编过 / 外部闭包无 `loom/internal/` / sdk 模块自身也不import internal）。`local` 模式已接入 CI（`build-vet-test`，紧跟依赖方向断言）；`remote` 模式走模块代理，tag 未推送时显式跳过（避免 `go get` 退化成"主模块里找 sdk 包"的误导报错）。
- **对外契约写进文档**（03 §6.1）：可依赖的只有三面——① CLI 信封（`envelope_version` 仅破坏性递增、`error.code` 只增不改语义）；② SDK 模块（独立 module + tag + 永不 import internal）；③ `pkg/loomhost`（**无承诺**的可选能力，只适合"一轮跑几十条命令"）。
- **示例收进仓库** `examples/sdk-plugin/`：一个独立 module 只依赖 SDK，118 行新增 kind `sys:env`（宿主 0 改动）；CI 的 `build-vet-test` 单独 `GOWORK=off go build` + `go run . validate`，避免示例腐烂。
- **顺带**：`internal/envelope` 增加 `SetOutput`、`internal/cli` 拆分出 `RunWith(ctx, args, out, errOut)`（`Run` 保留信号处理），为同进程嵌入/测试铺路；本批不影响 CLI 行为。

### 缺省行数上限 + 插件 stderr 噪音过滤（ADR-087，2026-12-09）

面向 agent 的两处硬修，都不属于性能问题：

- **`db.query` 缺省上限 1000 行**（`db-file` / `db-mysql` / `db-postgres` / `db-oracle` / `db-mongo` 同步）：未显式给 `max_rows` 时按 1000 封顶，`result` 增 `row_limit` 回显生效上限，`truncated` 语义不变；显式 `max_rows=0` 仍不限。理由：十万行 JSON 是上下文预算事故，而"照你说的全给"和"悄悄截断"都不诚实。**放在插件不放在宿主**——宿主对结果零解释（ADR-013/027/031、02 §7.4），能力自述（`schema` 的 `default: 1000`）与运行期行为同源。
- **go-plugin 的 RPC 关闭噪音双层过滤**：`plugin/rpc_server.go` 用标准库 `log.Printf` 打 `plugin: plugin server: … use of closed network connection`，绕过 `hclog.NullLogger`。SDK 侧在插件进程内丢弃（覆盖新插件），宿主侧 `runtime.PluginStderr` 再兜一层（覆盖工作目录里的老二进制）。只丢 `plugin:` 前缀的生命周期噪音，作者日志原样透传；`LOOM_PLUGIN_DEBUG=1` 可关。
- **文档补齐两条口径**（03 §2.5 / §2.6）：① HTTP 4xx/5xx 是 `ok=true` + `result.status`，只有连不上才是 `CONNECT_FAILED`(5)——“接口报错”和“命令挂了”不能混；② `unknown command` 的三层归因（`BAD_ARGUMENT`(2) / `PLUGIN_UNAVAILABLE`(4) / `CONFIG_INVALID`(2)）。
- **验证**：`internal/cli` 120.7s 全绿、`internal/*` 9 包全绿、`sdk/*` 绿；`plugins/db-file` 新增 `TestQueryDefaultMaxRows`（1200 行 → 1000 + `truncated=true` + `row_limit=1000`；`max_rows=0` → 1200）；`sdk/plugin` 新增 `TestNoiseFilterDropsGoPluginLifecycle`、`internal/runtime` 新增 `TestNoiseWriterHostBackstop`。Linux 真机 1200 行查询：`row_count=1000`、信封 7,197 B（未截断时约 22k B）。

### 宿主依赖漏洞归零：grpc v1.83.1 / x/net v0.60.0（2026-12-08）

- ADR-085 引入的 `go-plugin v1.7.0` 默认带 `grpc v1.61.0` 与 `x/net v0.38.0`，CI 的 `govulncheck` 报出 **6 个可达漏洞**（GO-2026-6348/6061/6617/6612/6611/6603）。升级到 `grpc v1.83.1` + `x/net v0.60.0` 后归零，宿主代码未改。
- 连带 `x/sys v0.48.0` / `x/text v0.42.0` / `genproto` / `protobuf v1.36.11`（全部 indirect）；`scripts/check-host-deps.sh` 的直接依赖清单不变。

### 路径边界改用标准库 `os.Root`（ADR-086，2026-12-08）

- **减少自研**：`internal/pathroot` 的真实层复核（`EvalSymlinks` + 最近已存在祖先回退 + 双形态前缀比对）整段删除，改由标准库 `os.Root`（chroot 式根句柄，与 runc/containerd 同语义）判定。判据：解析成功 / `fs.ErrNotExist` → 在 root 内；`fs.ErrPermission` → 交给目标系统；其余 → `PATH_VIOLATION`（不确定即拒绝）。
- **修掉一个真缺陷**：`hasPrefixPath` 原来无条件 `strings.ToLower`，在 POSIX / SFTP 上把边界放宽一格（root=`/srv/a` 放行 `/srv/A/x`）；现在只有 Windows 折叠大小写，POSIX 逐字节比较（新增 `pathroot_windows_test.go`）。
- **行为收紧（如实记录）**：root 内的**绝对**符号链接改为 `PATH_VIOLATION`（`os.Root` 立场）；`Within` 返回归一化逻辑路径，不再回写解析后的真实路径（由目标系统自行解析）。用户侧处置：把绝对软链改成相对软链。
- **被否决的库**：`cyphar/filepath-securejoin` 对外部绝对软链静默夹成 root 下路径、不报错，会把越界退化成"路径不存在"；`gofrs/flock` 按 path 加锁而非已打开 fd，与 `internal/audit` 语义不同。两者理由均记入 ADR-086。

### 撤销宿主体积门禁，宿主改用官方 go-plugin 客户端（ADR-085，2026-12-08）

- **撤的是一条自我否定的约束**：`空载宿主 < 10MB`（N3/I9）迫使宿主自研 go-plugin wire 客户端——
  协议行、三条流序、broker 交换、Dispense 全部复刻一遍。而 `AGENTS.md` §4 的第一句是"与外部
  系统对话的代码，一律用官方或事实标准库，零例外"。体积是自己定的度量，原则是原则；让度量赢，
  等于把原则写成例外。
- **现在的做法**：`internal/runtime` 直接 `import github.com/hashicorp/go-plugin`（只开 `netrpc`，
  `SkipHostEnv=true`），531 行自研客户端整层删除；宿主只保留产品语义——环境白名单（I7）、
  插件 stdout 纪律（ADR-006，改挂 `SyncStdout`）、SDK 版本握手（04 §3.3）。
- **"薄"改由依赖方向守**：新增 `scripts/check-host-deps.sh`，断言宿主 `go.mod` 的直接依赖只有
  CLI/配置/凭据/插件传输/SDK；出现任何 DB/缓存/消息/传输驱动即失败。CI 的体积步骤、`Taskfile`
  的 `size`、`release-smoke` 的体积断言、`acceptance-db.sh` 的 `0.1` 全部改为依赖方向断言
  （`0.1` 编号不变，断言总数不变）。
- **代价（如实记录）**：宿主体积 7.2 MB → **15,245,474 B ≈ 14.54 MiB**（linux/amd64，
  `CGO_ENABLED=0 -s -w`，2026-12-08）；`grpc/protobuf/genproto` 以 indirect 身份进入 `go.mod`
  （宿主只走 netrpc，不触发 gRPC 代码路径）。
- **实测**：宿主 8 包全绿；`TestEchoGoldenE2E` / `TestEchoChaos` PASS；
  `acceptance-db.sh sqlite` **53 PASS / 0 FAIL**；`scripts/check-host-deps.sh` 通过（8 项直接依赖）。

### 二进制值出成 `{"$b64":"..."}`，与入参同构（ADR-084，2026-12-07）

- **修的是数据损坏**：`SELECT x'00FF80FE'` 以前出来是 `"\u0000\ufffd\ufffd\ufffd"`——
  `[]byte` 直接 `string()` 交给 JSON 编码器，非法 UTF-8 字节被替换成 U+FFFD，**4 字节丢 3 个
  且不可逆**。现在二进制值出成 `{"$b64":"AP+A/g=="}`，非二进制值保持原样。
- **值自己带标签**：初版做法是"裸 base64 + column_types 说明"，被真机打回——表达式列
  （`SELECT x'00FF80FE'`、MySQL `UNHEX(...)`）驱动不给类型名，agent 无法区分裸 base64 与普通
  文本。对象形态让"这是字节"由值自身可判定，且与入参 `{"$b64":...}` 同构：读出的字节能原样写回。
- **判据仍是列类型**：go-sql-driver 对文本列也返回 `[]byte`，按 Go 类型判会把整表文本都编码掉。
  类型名集合 + 编码收在 `sdk/types`（整名比对，不做子串匹配）；类型名缺失且字节不是合法 UTF-8
  时按字节出（唯一允许的推断，因为 string() 必然损坏）。
- **入参对称**：`--params '[{"$b64":"AP+A/g=="}]'` 绑定成 `[]byte`；键集合必须恰好是
  `{"$b64": string}`，坏 base64 / 多带键一律 `BAD_ARGUMENT` 并说明口径。
- **实测**：`acceptance-db.sh sqlite` `PASS: 54 / FAIL: 0 / SKIP: 0 / N/A: 0`（新增
  C9/C9b/C9c/C9d 读、G9/G9b/G9c/G9d 写，含"字节无损往返"与无类型名表达式列）；
  `db-file` 新增 `TestQueryBinaryColumnBase64`；`sdk/types` 新增六个单测；
  pg/mysql/oracle 由 `acceptance-backend.sh` 的 7.8 在真实后端核对（各自造 4 字节序列）。

### `db.query` 出参补列类型 `column_types`（ADR-083，2026-12-07）

- **补上出参侧的缺口**：`rows` 里的值在插件层就被归一化成 JSON 可表达的形状（时间→RFC3339
  字符串、JSONB→字符串、BLOB→字符串），agent 拿到 `"2026-12-07T00:00:00Z"` 无法判断它是时间、
  普通文本还是 JSON。`columns` 只给名字，类型信息在整个出参里没有位置。现在
  `db.query` 额外返回 `column_types`：**与 `columns` 同序、等长的字符串数组**，内容是驱动
  自述的类型名（SQLite `INTEGER/TEXT`、PG `int4/text/jsonb`、MySQL `INT/VARCHAR`、
  Oracle `NUMBER/VARCHAR2`）。
- **不做统一映射**：把 `int4`/`INT`/`NUMBER` 归一成"integer"就是把"数据库说它是啥"改写成
  "我们以为它是哪类"，同一事实两处表达且必然在某个方言上错。取值口径随方言，这正是它的价值。
- **取不到给空串，长度恒等于 `columns`**：PG 的 OID 反查、自定义类型未注册时会得到 `""`，
  不阻断结果返回；agent 不需要 defensive parsing。
- **实测**：`acceptance-db.sh sqlite` `PASS: 46 / FAIL: 0 / SKIP: 0 / N/A: 0`（新增 `C8`
  非空、`C8b` sqlite 逐字 `["INTEGER","TEXT"]`、`C8c` 叠加后 `row_count` 不变）；
  四个插件 module `go test ./...` 全绿；pg/mysql/oracle 的类型名由 CI 真实后端核对。

### `db.query` / `db.write` 支持参数绑定（ADR-082，2026-12-07）

> 宿主一行没动（命令树的 `--params` 由既有 manifest schema 推导自动长出）；改动全在插件与 SDK。

- **补上"驱动支持、loom 没入口"的最后一种 SQL 语法**：四个 SQL 驱动一直把 `--sql` 原样交给
  `QueryContext/ExecContext`，但**从不传 args**——`database/sql` 的绑定通道在 loom 里不存在。
  agent 要传值只能拼进 SQL 文本，值里带单引号/换行就崩或注入。现在 `--params '[1,"a",null,true]'`
  按占位符顺序绑定，`$1`（PG）/`?`（MySQL/SQLite）/`:1`（Oracle）原样交给驱动（不翻译占位符）。
- **解析只有一份**：`sdk/types.BindArgs`（`json.Number` 区分 int64/float64，19 位整数不丢精度；
  嵌套值与尾部多余内容 `BAD_ARGUMENT` 并给出做法；参数个数不预检，由驱动原文报出）。
- **两处协议互斥，如实写进 ADR 而不是偷偷让步**：PG 的绑定只能走 extended（单条语句），多语句是
  simple 协议的专属能力，两者互斥时由服务端原文报；MySQL 带 `params` 时必须跳过 Raw 通道
  （那条只收语句串，走了等于把参数静默丢掉），`affected` 按单条语句报。
- **`db:redis` / `db:mongo` 不声明 `params`**（没有可绑定的位置位）；给它们传 `--params` 会被宿主
  fail-closed 拒成 `BAD_ARGUMENT`，不静默忽略。
- **实测**：`acceptance-db.sh sqlite` `PASS: 43 / FAIL: 0 / SKIP: 0 / N/A: 0`（新增 G1–G8，含
  「带引号+换行的值逐字往返」「占位符数与参数数不符 → `missing argument with index 2` 原文 + exit 1」
  「嵌套/坏 JSON → 2」「`9223372036854775807` 精确」）；`acceptance-backend.sh` 增 7.1–7.6 给
  pg/mysql/oracle（本机无服务端，由 CI `e2e-backends` / `e2e-oracle` 跑，见 09 §8.59）。

### `db.schema` 的声明精确到列（2026-12-07）

- 四个 SQL 驱动的 `output_schemas["db.schema"]` 此前只到 `tables: {type: array}`（sqlite）或
  `columns: {type: object}`（其余三个）就断了——agent 只读 `loom schema db.schema` 无法知道
  `tables[]` 里有什么、`columns[]` 里叫什么。现在统一声明
  `tables[].{name,kind,columns[].{name,type}}`（PG 多一个 `schema`），`required` 只锁真正必有的
  （`name`/`kind`/`name`+`type`），`columns` 保持可选（虚拟表可能拿不到列）。
- 这类"opaque 声明"运行期对账（ADR-044）结构上查不出（`type: array` 与任何数组都匹配），
  所以断言落在声明本身：`acceptance-db.sh sqlite` 新增 `C4c`——`loom schema db.schema` 的输出里
  必须出现 `"required":["name","type"]`。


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
  `--timeout` → `TIMEOUT` exit 6。报告见 `AUDIT-v0.2.1.md`。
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
  test.rebex.net、broker.hivemq.com）。完整报告见 `AUDIT-v0.2.0.md`。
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
