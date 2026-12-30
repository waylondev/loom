# 13 CLI 同类项目对比与取舍

> 这份文档回答两个问题：**别的 CLI 凭什么让 agent 好用**，以及**loom 为什么不全都抄**。
> 每条都给出「对方的做法 → loom 的现状 → 决策（采纳 / 已做 / 不做 + 理由）」，
> 不做的话也必须留下理由，否则下一轮 review 会把同一个想法再提一遍。

## 1. 对比对象

| 项目 | 形状 | 为什么值得看 |
|---|---|---|
| **GitHub CLI（`gh`）** | 手写命令 + 内置 `--json/--jq/--template` | 目前"给 agent 用"打磨得最细的一类：输出可投影、分页有上限、自带 SKILL.md |
| **restish** | 运行时把 OpenAPI 变成 CLI（不生成代码） | 与 loom 的 `http:raw` 是同一条路，它踩过的坑就是我们的坑 |
| **AWS CLI** | 数千命令的生成式 CLI | `--dry-run` / `--cli-input-json` / `--generate-cli-skeleton` 的老祖宗 |
| **kubectl** | 声明式资源 + `-o jsonpath` | `--dry-run=client\|server` 把"预演"做成了两档 |
| **mcp2cli**（2.4k★） | 运行时把 MCP / OpenAPI / GraphQL 变成 CLI，零 codegen | 与 loom 同一条路里做得最全的一个：完整 OAuth（授权码 + PKCE、令牌缓存、自动 refresh）、`--schema`、`--dry-run`、会话复用、按调用次数给工具排序 |
| **cli-printing-press**（5.2k★） | 一个 API 一个 CLI，靠 skills 驱动生成 + 本地 SQLite 镜像 | 另一条路：把接口烤成独立项目，复合查询靠镜像库回答 |
| **octo-cli**（0.9k★） | OpenAPI 内嵌进二进制、启动即注册命令树、单二进制 | 理念与 loom 最接近（metadata-driven、非交互、结构化输出），但它只服务自家 SaaS、无插件/多协议 |
| **open-connector / mcpo / cortex** | 连接器网关 / MCP↔OpenAPI 代理 / OpenAPI→typed SDK+MCP | 解决的是"目录 + 认证托管 + 多形态分发"，不是本地 CLI 契约 |

## 2. 逐项对比

| 能力 | 对方怎么做 | loom 现状 | 决策 |
|---|---|---|---|
| **字段投影** | `gh pr list --json number,title`（不带字段列表会打印全字段清单）；`restish -f` | 出参是完整 JSON 原文（ADR-088 不重排、不复制） | **不做**。代理侧本来就有 `jq`/`grep`；在宿主里嵌一个表达式求值器，等于让宿主承担"用户写对了没有"的判定，而它连 JSON 之外的协议都不认识。`--json` 的真正价值是"减少 token"，但减少 token 有更便宜的解法：`--max-bytes` 截断自述 + 出参形状固定 |
| **内置 `--jq`** | `gh` 自带 jq 引擎 | 同上 | **不做**（同上）。多一个依赖不如让调用方用它已有的 jq——loom 的 stdout 是标准 JSON，管道直接可用 |
| **`--template`** | `gh ... --template '{{range .}}{{.name}}{{"\n"}}{{end}}'` | 无 | **不做**。Go template 的报错对 agent 极不友好（错误信息指向模板而不是数据）；真需要排版，调用方自己写脚本 |
| **分页上限** | `gh -L/--limit`（默认 30）；AWS 自动翻页 | `--max-bytes` 限制响应体字节；spec 派生能力**不自动翻页** | **已做（不同口径）**。自动翻页要求解析响应体找 next——违反 I4「原文透传」。`--max-bytes` 是"体积上限"，翻页是"页数上限"，后者属于业务语义，由调用方按 spec 自己发下一页请求 |
| **请求预演** | `aws --dry-run`（服务端校验）；`kubectl --dry-run=client\|server` | `--dry-run`（ADR-135）：本地算出 method/URL/头名/body 字节，**不发网络** | **已做（client 档）**。不做 server 档：那需要目标系统支持，不是 CLI 能单方面给的 |
| **请求体从哪来** | `aws --cli-input-json file://x.json`；多数 CLI 只给 `--file` | `--body <文本>` 或 `--body -`（stdin，16 MiB 上限） | **已做**。管道是通用约定；`file://` 这类前缀是本项目特有语法，agent 要多记一条规则 |
| **命令骨架生成** | `aws --generate-cli-skeleton`（吐一份 JSON 模板让人填） | spec 已经给出 flag（`--help` + `loom schema` 就是骨架） | **不做**。骨架的全部内容是入参 schema，loom 已经把同一份 schema 用在 help、校验、`loom schema` 三处；再吐一份 JSON 模板等于第四个"事实源" |
| **人话说明** | `gh` 每个命令都有精心写的说明 | 0.7.0 起 spec 的 summary/description 进 `Short` 与 `loom schema`（ADR-136） | **已做** |
| **废弃标注** | `gh` 在 help 里写 deprecated | 声明 `deprecated` → `【已废弃】` 前缀、仍可调用 | **已做**（ADR-136） |
| **多协议接入** | restish 只做 OpenAPI；mcp2cli 做 OpenAPI+GraphQL+MCP | `http:raw`（OpenAPI/Swagger）、`grpc:raw`（反射/描述符集）、db/mq/file 等 13 个插件 | **已做**；GraphQL 未做——它不是声明式 schema（自省要发查询），与"一份 spec 长命令树"不同形，需要单独 ADR |
| **命令太多怎么办** | restish 按 OpenAPI tag 分组；`gh api` 只暴露一个万能命令 | 全平铺（1307 个能力 → 1307 个命令） | **不做分组**。用户已明确"命令太多本来就是这样"。真实用法是**查**不是读：`loom http --help | grep`、`loom schema`、声明文件用 `jq` 当索引；按 tag 分组反而要求 agent 先猜业务方怎么分组 |
| **MCP 桥** | `restish mcp serve`、`mcp2cli` 把同一份 spec 也当 MCP 工具 | 无 | **不做（当前）**。见下表「MCP 消费 / 暴露」一行：要做也应该是**独立项目**读同一份声明 |
| **任务形状 vs 接口 1:1** | Atlassian 的 Jira MCP v2 只用 5 个 task-shaped 工具覆盖 28,000+ 接口 | 严格 1:1：一个 operation 一个命令 | **不做 task-shaped 封装**。任务形状是**领域知识**（"把 issue 从 A 挪到 B"由几次调用组成），loom 的边界是协议与传输，把领域知识塞进驱动会让每个插件都要懂业务；这件事该发生在调用方或上层 agent |

| **交互式 OAuth（授权码 + PKCE）** | mcp2cli 起本地回调、写令牌缓存 `~/.cache/…`、自动 refresh；无 TTY 时退 3 并打印登录命令 | 只有 `oauth2`（`token_url`/`client_id`/`client_secret`/`scope`，client_credentials 形态），令牌只活在本次调用里 | **未做，待 ADR**。这条不是"拒绝"，而是与"一次调用一个进程、不跨调用留状态"直接冲突：要缓存就必然有一个会被读写的令牌文件。可行的折中是两条独立命令——`loom auth login -i <inst>`（一次性，写缓存，人工跑）与调用侧只读缓存、过期即失败（不自动 refresh，避免静默延长会话）；headless 时同样退 3 并打印登录命令。落点必须在 `http` 驱动，不动宿主 |
| **用量感知的命令排序** | mcp2cli `--list --top N --sort recent`，本地统计调用次数 | 无排序，命令树按声明顺序平铺 | **可做，但不必新增状态**：宿主已有审计哈希链（谁调了哪条能力逐条在链上），`audit stats` 从既有审计派生"最常用能力"即可，不引入第二份计数文件 |
| **一 API 一个 CLI** | cli-printing-press 给每个 API 生成独立项目 | 一个宿主 + 13 个插件，spec 是运行期数据 | **不做**。用户的真实诉求是"一个入口调所有系统"，不是"N 个仓库各自 install"; 每个 API 一份二进制还会把"同一份信封契约"复制成 N 份 |
| **连接器目录 / 托管 OAuth** | open-connector 1,000+ providers、托管认证 | 实例声明在 `config.yaml`，凭据走 provider 链，无服务端目录 | **不做（宿主层）**。目录是运营资产、托管认证要有人保管密钥；loom 的边界是本机声明与传输。真要接目录，应是外部工具生成 `config.yaml` |
| **MCP 消费 / 暴露** | mcpo 把 MCP 代理成 OpenAPI；cortex 出 typed SDK + MCP | 无 | **不做（同 MCP 桥）**。同一条理由：MCP 需要常驻与生命周期，与进程模型互斥 |

## 3. loom 不跟的三条界线

1. **不解析、不重排响应**（ADR-088/I4）：字段投影、`--jq`、自动翻页都要求懂响应体。
   一旦开了这个口，`http:raw` 就要懂 JSON，`mq:raw` 就要懂消息体，零号原则从这里开始塌。
2. **不做常驻**：一次调用一个进程是"无隐藏状态"的物理保证（令牌不跨调用复用、审计不过期）。
   任何需要 daemon 的能力（MCP serve、watcher、连接池）都不在宿主里做。
3. **不做领域封装**：能力名与形状来自上游（spec/描述符），宿主与驱动只搬运。
   觉得"这个接口组合起来应该是一条命令"的，是业务判断，不是协议判断。

## 4. 已采纳的清单（截至 0.7.0）

| 需求 | 落点 |
|---|---|
| 一份 spec → 命令树（OpenAPI 2/3，含 `$ref`、参数合并、命名冲突消歧） | ADR-125 / 126 / 133 / 134 |
| 认证多样性（none/basic/bearer/自定义头/query/oauth2 client_credentials/Jenkins crumb/mTLS/代理） | `docs/12` §6 |
| 请求预演 `--dry-run`、管道请求体 `--body -` | ADR-135 |
| 人话说明与废弃标注 | ADR-136 |
| 出参两态（响应态 / 预演态）与 `required` 收窄 | ADR-135 |
| 多协议（gRPC 服务端流有界采集） | ADR-132 |
| 请求体三形态（原文 / urlencoded / multipart，含同名多文件段） | ADR-138（`http:raw` 0.8.1） |
| 用量视图 `loom audit stats`（从审计链派生，零新增状态） | ADR-139 |
| 索引视图过滤 `loom schema --filter`（上千条能力可查，截断自述） | ADR-140 |

## 5. 还没做、有真实价值的（按性价比排序）

1. **GraphQL 驱动**：自省查询拿类型系统 → 声明。与 OpenAPI 不同形，需要单独 ADR；价值在
   GitHub/SpaceX 这类只有 GraphQL 的系统。难度：查询构造与变量绑定要进驱动。
2. ~~能力索引的过滤视图~~ **已做（ADR-140，0.7.0）**：`loom schema --filter upload`——过滤的是**索引视图**
   （结构化 JSON），不是 help 的显示行；不是按 tag 分组成子命令（§2 已否决）。`matched_total` /
   `truncated` 自述截断，无匹配是 `ok:true` + warning 而不是错误。实测 1317 能力实例见 09 §8.108。
3. **spec 漂移的自动对账**：`instanceKeys` 手工枚举、`spec_sha256` 手工粘贴；可以做
   `loom doctor --check-spec` 列出"声明与磁盘 spec 不一致"的实例。属于可用性，不是能力面。
4. ~~`loom audit stats`（最常用能力排行）~~ **已做（ADR-139，0.7.0）**：从既有审计哈希链派生，
   零新增状态；输出带 `chain_verified:false` 与"采样下界"的 note。读数见 09 §8.106。
5. ~~交互式 OAuth（授权码 + PKCE）~~ **已做（ADR-143，`http:raw` 0.9.0）**：`start` / `finish` / `status` /
   `logout` 四动作，落点在 `http` 驱动（宿主仍然不认识 OAuth）；`client_auth` 三值 body/basic/none 都在
   真对端上验过（09 §8.113，38 条断言）。

## 6. 明确不做的两件（薄包装的边界，2026-12-30）

这两条能力上"看起来有价值"，但都要宿主替插件解释语义或替 agent 做编排，等于把薄包装变成平台，
与 §3 三条界线正面冲突，因此**不做**，也不要再提：

1. **出参公共骨架 `items` / `count` / `truncated` / `next`**：谁来定义"一条 item"就是谁来懂这个协议。
   `http:raw` 的 `body` 是原文、`db.query` 的 `rows` 是行集、`mq` 的 `messages` 是消息体——把它们
   硬塞进同一个键名下，宿主就得开始判定"哪些字段算一条、下一批从哪来"，即 §3 第 1 条第 2 句。
   分页/截断已经**逐驱动、按各自协议**声明（`db.query.max_rows`/`truncated`、`file.open.max_bytes`/
   `trunc`、`schema --filter` 的 `matched_total`/`truncated`，ADR-061/140），各说各的真话即可。
2. **多实例扇出 `-i a,b`**：一条能力命令 = 一次调用 = 一个实例，这是"结果归属唯一"的前提
   （信封里 `instance` 只是**一个**字符串，审计链一条记录也只对应一次调用）。要跨实例并发，
   是 **agent 侧**用并发工具并行调 N 次、自己合并——那属于编排，不属于协议层。宿主一旦做扇出，
   还得决定"全部成功才算成功吗、部分失败怎么放进 `ok`"，这是业务判断（§3 第 3 条）。

## 7. "优势"怎么被验证（可重跑，不是体感）

对外说优势之前，先在本地把它变成读数：`scripts/bench-agent-surface.sh` 在同一台机器、同一个真 HTTP 对端上，
把 loom 与 `curl` / `curl+jq` / `gh` / `redis-cli` 各跑一遍，只报**字节与码**（发现要读多少字节、返回多大、
404 是数据还是错误、连不上有没有错误码、一个二进制覆盖几个 kind），不换算 token、不打分。
读数与"它没证明什么"的边界见 `docs/09` §8.115。脚本末段会输出一段 JSON 自述，可直接贴进 README / PR / release notes。
