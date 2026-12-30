# loom 安全规格（授权模型 · 凭据 · 边界 · 审计）

> **授权模型一句话**：**loom 不做授权，目标系统做授权。**
> 能不能写由数据库账号（GRANT / RLS / 只读副本）、消息队列 ACL、SFTP chroot 决定。
> loom 只保证：请求完整送达、错误原样返回、凭据不泄露、路径不越出 instance root。

---

## 0. 威胁模型（简版）

| 威胁 | 对策 | 不做的事 |
|---|---|---|
| Agent 误删/误改数据 | **目标系统的账号权限**（只读角色 / ACL / 只读副本） | 不维护"允许的 SQL 动词表"，不写写策略引擎 |
| Agent 读到不该读的文件 | instance 的 `root` 边界（声明式）+ 服务端 chroot/jail | 不做内容级 DLP |
| Agent 拿到凭据明文 | 宿主内解析，只进 RPC 报文；插件 env 最小化 | 不做凭据轮转 |
| 恶意插件绕过宿主 | **不假设能防住**：插件与宿主同信任级；边界由目标系统与服务端 jail 提供 | 不假装"宿主评审能拦住恶意插件" |
| 插件二进制被静默篡改 | `loom plugin install` 登记 SHA-256 到 index.json；宿主 spawn 前校验，不符 → 拒绝拉起 | 不提供来源真实性（非签名，防的是意外/静默篡改） |
| 输出污染导致 agent 解析失败 | stdout 单行信封纪律 + 污染判定 | — |
| 事后追责 | 审计哈希链（可检测篡改） | 不承诺防删除（同权限者仍可删） |

**关键立场**：loom **不实现** SQL/Redis 分类器与写策略引擎，也不试图"拦住不该执行的语句"。
这不是省略，而是**在宿主做授权不可成立**（ADR-027）：

- **不完备**：`SELECT some_writing_function()`、动态 SQL、`COPY`、存储过程体，语义上都能写，词法分类器判不出来；
- **不可靠**：同一份分类逻辑要跟着每种方言演进，误判同时伤害安全与可用性（合法的 `CREATE TRIGGER … BEGIN … END` 会被块体内分号切断）；
- **重复**：目标系统已经有**完备且强制**的授权机制，攻击者绕过 loom 直连即可，防住的只是"守规矩的用户"。

保留的守卫只有两类：**传输纪律**（信封/stdout）与**声明式边界**（root/DSN/凭据可见性）。

---

## 1. 边界（声明式，不是规则引擎）

### 1.1 文件路径边界（`internal/pathroot`）

instance 的 `root` 定义该实例可达的文件树。所有 `file.*` 能力的目标路径必须先过归一化：

```
分隔符统一为 `/` → Clean（消解 `.`/`..`）→ 相对路径 join(root)
→ 段边界前缀判定 → 本地 root 存在时由标准库 `os.Root` 做真实层判定
```

- 越界 → `PATH_VIOLATION`(3)；`root`/`path` 缺失或格式非法 → `BAD_ARGUMENT`(2)。
- 归一化必须与平台无关（slash 语义）：远端 root（SFTP `/srv/uploads`）在 Windows 上不能被 `filepath.Abs` 拼成盘符路径。
- **真实层交给 `os.Root`（ADR-086）**：`os.OpenRoot(root)` + `rt.Lstat(rel)`，解析规则、符号链接跟随、越界拒绝、大小写与写法归一化全部来自标准库（chroot 式根句柄，与 runc/containerd 同语义），宿主不再自研解析链。判定映射：`nil` / `fs.ErrNotExist` → 在 root 内（写新文件的常态，库已逐段解析完毕）；`fs.ErrPermission` → 不属本函数职责（交给目标系统）；**其余一切（含库的 `path escapes from parent` 逃逸哨兵、符号链接环、非法名字）→ `PATH_VIOLATION`**，即不确定时拒绝（fail-closed）。
- **符号链接口径**：相对软链指向 root 内 → 放行；**root 内的绝对符号链接一律判越界**（绝对路径表达的是宿主机命名空间，不是 root 内的位置）。`Within` 只返回归一化后的逻辑路径，**不**把解析出的真实路径回写——由目标系统在 open 时自行解析。
- **已知边界**：远端 root 本机不存在 → 只做语法判定；远端符号链接由服务端在 open 时解析，
  宿主本地复核对其无效——远端安全依赖服务端 chroot/jail。

### 1.2 连接边界（DSN）

instance 的 `dsn`（或结构化参数）决定能连到哪。loom 不做主机白名单、不做端口黑名单：
**能连哪里由你把什么 DSN 写给 loom 决定**。

### 1.3 能力边界（manifest）

插件 manifest 自述 `capabilities`。宿主只做一件事：能力**未声明**或**未实现** → `SERVICE_NOT_AVAILABLE`(4)。
这与权限无关：声明了就能调，能不能成由目标系统回答。

---

## 2. 传输纪律（不可协商）

1. **stdout 只允许一行 JSON 信封**；其他任何以非 `{` 开头的行 → `PLUGIN_CRASHED`。
2. **失败也必须是信封**，且 `exit_code` 与进程退出码恒等。
3. **人类可读信息只走 stderr**；正常路径 stderr 应为空（插件 debug 日志默认静默）。
4. **错误消息原样**：`error.message` 是驱动/协议/目标系统的原始报错文本，不截断、不改写、不加前缀；
   唯一例外是凭据密文替换为 `***`。定位靠信封 `instance`/`plugin`/`command`，分类靠 `error.code`。

> 为什么错误文本不能"包装得更友好"：agent 需要的是**可执行的信息**（原始错误码、约束名、列名、行号）。
> 加工后的"操作失败，请稍后重试"把所有可决策信息都删掉了。

---

## 3. 凭据安全

### 3.1 凭据引用语法（配置/instance 中）

| 形式 | 说明 | 示例 |
|---|---|---|
| `env:<VAR>` | 从环境变量读取 | `dsn: "env:PROD_PG_DSN"` |
| `file:<path>` | 从 0600 文件读取（首行去空白，支持 `$HOME`/`${VAR}` 展开） | `dsn: "file:$HOME/.secrets/pg_dsn"` |
| `keyring:<name>` | OS 钥匙串（`zalando/go-keyring`，服务名 `loom`） | `dsn: "keyring:prod-pg-dsn"` |
| 内联明文 | 允许，但仅限 0600 配置文件内 | `dsn: "postgres://..."` |

解析优先级按引用出现顺序求值；未找到 ⇒ `CREDENTIAL_NOT_FOUND`(4)，**不降级**。

- **`file:` 权限校验**：读取前校验 0600；非 0600 ⇒ 拒绝读取（fail-closed）；`credentials.strict_perms=false` 时降级为告警（Windows 恒为 best-effort）。
- **Windows 内联明文告警**：Windows 无真 0600，内联明文 DSN 默认告警，引导改用 `file:`/`keyring:`；`credentials.allow_inline_plaintext=true` 才静默。

### 3.1.1 写入面：`loom login`（ADR-141）

引用语法原本只有**读**（`Resolve`）。`loom login` 补上**写**：一句命令把实例声明写进 config、
把密钥写进 `keyring:`/`file:`，于是"登录一次、之后所有调用复用"在 loom 侧闭环。

- **只从标准输入读密钥**（`--secret <name>`；第二个及以后的密钥用 `--secret-file name=<文件>`）：argv 会进 shell history、`ps` 输出与 agent 日志，
  是"看得见的泄漏"。信封只报 `bytes`（长度），不报值——判断"贴对了吗"够用，且不落任何可读副本。
- **存处二选一**：`keyring`（默认，service `loom`，account `<id>-<name>`）或
  `file:<home>/secrets/<id>-<name>`（`--secret-store file`）。文件恒 0600、父目录 0700、临时文件 + rename。
  **Windows 上 0600 只映射到只读位**（`Mode().Perm()` 恒 0666），实际保护来自 NTFS ACL 与用户目录
  隔离，仓库里的权限断言只在 POSIX 上跑（CI 的 windows leg 跳过该断言，其余照验）——不假装它成立。
- **不自动降级**（ADR-003 同一条）：写不进钥匙串（服务器/容器/CI 无 Secret Service）⇒
  `SERVICE_NOT_AVAILABLE`(4) + 明确提示改用 `--secret-store file`；**不会**悄悄改成落盘。
- **地址里的明文口令**：`--set dsn=postgres://u:p@h/db`、MySQL 的 `u:p@tcp(h:3306)/db` 都会把口令
  原样写进 config（也进 shell history）。`login` 认 URI userinfo 与 `user:pass@tcp(`/`@unix(` 两种通用形态，**成功但给一句警告**（不拒绝：有人就是要这么写，
  且拒绝会把"口令错误"和"写法不合口味"混成同一类失败）。
- **拒绝的写入**：`env:`（由运行环境提供，写它等于改别人的环境）、空值与含换行的值（单行 secret 是唯一
  被支持的形态）、目标是符号链接的 `file:`（等于往 link 指向处写密）。
- **顺序**：先写密钥、再写 config（config 引用的 ref 必须此刻可取值），config 落地前先
  `config.Load` 校验临时文件再 rename——失败时原文件一个字节不动。
- **与运行时分离**：写入成功后调用链仍然只读；写入路径坏了不会让已经能用的实例变得不能用。

### 3.2 读取时机与传播

- 凭据在**宿主进程内解析**，只通过 RPC 传给插件连接参数（一次性），不缓存到磁盘。
- 插件收到的是**已解析的 DSN**，SDK 负责内存使用与 Close 后清零（best effort）。
- **插件环境最小化**：`exec.Cmd.Env` 只含白名单 + 握手 cookie；宿主环境（含 `LOOM_*`、
  `env:VAR` 引用的变量名）**不透传**——`/proc/<pid>/environ` 读不到任何凭据线索。
- **白名单只收"定位类"变量**（`PATH`/`TEMP`/`HOME`/`LANG`…）：缺了它们子进程找不到工具链与
  临时目录；而 `env:VAR` 凭据、`LOOM_*`、代理/证书变量一律不继承。业务参数（brokers、
  group、`tls_ca`、口令）只走 RPC 的 `ConnConfig`，**不借道环境变量**——否则同一份实例配置在
  不同 shell 下行为不同，且无法被 schema 自述。
- **代理为何不在白名单**：`HTTP(S)_PROXY`/`NO_PROXY` 只被 `net/http.Transport` 读取；Kafka /
  Redis / PG / SFTP 走裸 TCP（`net.Dialer`），驱动源码零处读取该变量。需要代理时由**插件**提供
  显式 SOCKS5 `DialFunc`（kafka-go `Dialer.DialFunc`、go-redis `Dialer`、pgx `DialFunc`），
  属驱动能力，不是宿主 env 开关。

### 3.3 脱敏

- 信封、stderr、审计中一律 `***` 替换密码/token；`loom config show` 默认不打印凭据（`--reveal` 才显示）。
- 审计里的语句摘要按 200 字符截断，并对常见 secret 形态（`sk-*`、`password=`、Bearer、JWT）二次脱敏。
- **载荷类入参不落原值**（ADR-098）：`params`（SQL 绑定参数）、`documents`/`update`（mongo 文档）、
  `value`（mq/cache 载荷）、`content`（file 写内容）在 `detail` 里只写 `<payload N bytes>`。
  为什么按**键名**而不是按取值形态：`params=["abc123"]` 里的 `abc123` 是不是密钥，宿主无从判断；
  而形态脱敏只认上面那几种前缀，认不出的一律明文落盘——审计文件又会被收集/上传。
  因此"值是数据而不是意图"的入参一律不记原值：宁可少一点取证信息，也不把任意凭据写进盘。
  取证仍然够用：`sql`/`command`/`key`/`path`/`collection` 这些"意图"字段照常记录。
- **例外说明**：错误消息本身不做脱敏（保留原文），除 DSN 口令外。因此**不要把密钥写进 SQL 字面量**。

### 3.4 最小权限（部署方职责，文档 MUST）

**MUST**（严格环境）/ SHOULD（一般环境）为 loom 使用**专用账号**，并按用途授予最小权限：

| 目标 | 做法 |
|---|---|
| PostgreSQL | 专用角色 + `GRANT SELECT`（只读）；需要写时单独角色；`ALTER ROLE … SET default_transaction_read_only = on` |
| MySQL / Oracle | 只读账号 / 只读 profile |
| Redis | `ACL SETUSER loom on >pwd ~pattern* +@read`（只读）或按命令授权 |
| SQLite | 文件系统权限（只读挂载 / 只读文件），或连接串 `PRAGMA query_only` |
| SFTP | 服务端 chroot/jail + 受限账号 |
| Kafka | topic / group 级 ACL |

**这就是"默认只读"的实现方式**，也是唯一权威的实现方式。

### 3.5 keyring 实现（dbx 教训，ADR-003 / ADR-024）

- 凭据记录带 `version`；不匹配 → `CREDENTIAL_VERSION_MISMATCH`（不静默迁移）。
- 实现：`zalando/go-keyring`，服务名固定 `loom`，`name` 作账号；默认构建即支持
  （Windows Credential Manager / macOS Keychain / Linux Secret Service），无需 build tag。
- 取不到（`ErrNotFound`）或后端不可用 → `CREDENTIAL_NOT_FOUND`(4)，**绝不降级**为读明文或环境变量。

### 3.6 资源限制（防 agent 放大）

| 参数 | 上限 | 执行位置 |
|---|---|---|
| `db.query` 结果行数 | **不设**——要限制行数就写进 SQL 的 `LIMIT`；宿主既不截断也不改写（ADR-032） | 目标系统 |
| `file open --max-bytes` | 1..16 MiB，默认 1 MiB（**单块**上限，非能力上界） | 宿主（参数形状）+ 插件（读取长度） |
| `file open --offset` | ≥0（配合 `trunc` 翻页读完任意大小文件，ADR-033） | 宿主（参数形状）+ 插件（交给库 `Seek`） |
| `mq consume --max-messages` | 1..1000 | 宿主（参数形状） |
| `mq publish --value` | ≤1 MiB | 宿主（参数形状）+ 插件 |
| 命令超时 | 默认 30s（`--timeout`） | 宿主（ctx deadline）→ SDK 重建可取消 ctx |

这些是**参数形状校验**（`BAD_ARGUMENT`），不是权限判定。

---

## 4. 审计日志

- **触发点**：① 每次凭据加载（`credential_load`，只记键名不含明文）；② 每次写调用与其结果
  （`write_invoke` / `write_result`，成功记 `ok`，失败含驱动原始错误文本）；③ 声明式边界拒绝
  （`boundary_deny`，如 `PATH_VIOLATION`）；④ **每次非写能力调用与其结果**（`invoke` / `invoke_result`，
  ADR-054——读调用同样是事后追责要回答的问题，不能只记写）。
- **落点**：`~/.loom/audit.jsonl`（仅宿主可写；0600）；`loom audit [--limit ...]` 检索。
- **审计是采样，不是账本（ADR-114）**：跨进程追加锁最多等 3s（ADR-112），等不到就跳过该条记录
  并在信封 `warnings` 里告知。锁争用极端时覆盖率会明显下降——hpvs_fs 上 150 并发 `echo` 实测
  **143/300 条（约 48%）**，91 个信封带跳过告警。因此审计只保证"尽力而为、且缺口可见"：
  **按审计做用量/计费统计会系统性偏低**；账本级数字请取目标系统自己的计数
  （`affected`、`total_changes()`、`CommandComplete`）。缺口可用
  `loom audit verify [--since 2h]` 的 `pairing{attempt,result,attempt_only,result_only}` 与
  `loom doctor` 的 `audit.pairing`（最近 24h）核对。
- **字段**：`version`、`time`（RFC3339Nano）、`event`、`instance`、`plugin`、`command`、`detail`（脱敏摘要）、
  `duration_ms`、`exit_code`、`prev_hash`、`hash`。
  - `duration_ms` / `exit_code` **只出现在结果事件**（`write_result` / `invoke_result`）：前者只算能力调用本身
    （不含拉起进程与建连），后者与信封的 `exit_code` 同源映射。两项用"缺失 ≠ 0"的形态（ADR-054），
    因此历史审计文件（无这两项）在升级后仍能通过 `loom audit verify`。
- **脱敏**：`detail` 由审计层统一脱敏——200 字符截断 + 常见 secret 形态（`sk-*`、`password=`、`Bearer`、JWT）替换为 `***`；
  载荷类入参（`params`/`documents`/`update`/`value`/`content`）只记长度，不记原值（ADR-098）。
- 普通日志（slog）不承载审计；审计独立文件。

### 4.2 完整性

- **prev_hash 哈希链**：每条记录含上一条的 SHA-256；`loom audit verify` 校验全链。
- **拒绝符号链接目标**：写入前校验非符号链接（防重定向）。
- 恶意插件与宿主同权限时仍可删改；哈希链的价值是**事后可检测**，不是防删除。

### 4.3 导出与保留（ADR-058）

**归属划分**：loom 负责**写对**与**导全**，外部工具负责**留存、轮转、汇聚**。宿主不实现保留策略。

- **导出（已实现）**：`loom audit export --out <path>` 产出审计链的**逐字节副本**（不裁剪、不过滤、
  不重排、不重签），副本 `0600`、临时文件 + `rename` 原子落盘。信封 `result` 自证：

  | 字段 | 含义 |
  |---|---|
  | `path` / `source` | 副本路径 / 原件路径 |
  | `records` / `bytes` | 记录条数、字节数 |
  | `sha256` | 副本内容的 SHA-256（跨机器核对用） |
  | `first_hash` / `last_hash` | 副本链头/链尾记录 hash |
  | `chain_valid` / `chain_bad_line` | 原件链是否有效，断在第几行 |

  副本可脱离原路径用 `loom audit verify`（临时 home 指向副本）重放校验——这是"留存证据"的判据。
  `--out` 缺失 → `USAGE`；`--out` 等于审计文件本身 → `USAGE`（否则 `rename` 会替换原件、自己销毁证据）。
- **不做时间窗过滤**：过滤会让副本的 `prev_hash` 断在窗口边界，副本从此无法自证。要"只看某段时间"
  请用 `jq`/`grep` 读副本或原件，原件不动。
- **OTel / 远端汇聚**：**不在宿主内置**（宿主不变成网络客户端、不引入 exporter 配置与凭据）。
  推荐接法：外部采集器读 `audit export` 的副本，转发到日志系统或 OTel Collector。
- **保留策略：明确不实现**（ADR-058）。`audit.jsonl` 只追加、无上限，**磁盘管理是使用者责任**：
  由 logrotate / Vector / Filebeat 之一在"已导出且校验通过"之后切分、压缩、删除旧段。
  删段会断链，因此删掉的段必须连同导出副本一起归档——`verify` 只在段内连续时成立。
  **这是设计选择而非缺口**（此前 05 写作"轮转未实现"，容易被读成待办）。
- **用量视图（ADR-139）**：`loom audit stats [--top N] [--since ...]` 从既有链实时派生
  "哪几条能力最常被调、失败多少、按 `exit_code` 的失败分布"。**只读、零新增状态**：不落第二份计数文件、
  不在写路径上累加、删掉本命令不影响任何已有行为。口径与上面"审计是采样"一致——输出里
  `chain_verified:false` 与一条 `note` 明说"这些数是下界、不是账本"，`--top` 截断配
  `commands_total`/`commands_truncated` 自述。要证明链完好仍另跑 `audit verify`。

- **粒度**：每次能力调用固定 2 条（入口 + 结果），读也记（ADR-054）；审计体积是调用量的 2 倍，
  估算容量按"2 × 调用次数"算，不要按"2 × 写次数"。

---

## 5. 安全测试要求（纳入 08 验收）

1. **信封纪律**：stdout 单行、字段集恒定、`exit_code` 恒等、失败也是信封。
2. **错误保真**：驱动原始报错在跨进程后逐字保留（含错误码/约束名/行号），不被包装。
3. **路径边界**：`../`、绝对路径、软链逃逸、跨 root 前缀（`/a/bc` vs `/a/b`）全部 `PATH_VIOLATION`；
   缺 root → `BAD_ARGUMENT`。
4. **凭据**：缺失/坏权限/后端不可用 → `CREDENTIAL_NOT_FOUND`（不降级）；DSN 中塞 `secret123`，
   断言 stdout/stderr/审计无该串。
5. **环境最小化**：插件侧 dump env，断言无 `LOOM_*`、无 `env:VAR` 变量名与值。
6. **能力二分**：未声明能力 → `SERVICE_NOT_AVAILABLE`；声明但插件未实现 → 同一个码。
7. **stdout 混沌**：插件各种 `fmt.Println` 不破坏握手；非 JSON stdout → `PLUGIN_CRASHED`。
8. **审计完整性**：`loom audit verify` 检出中间篡改；符号链接审计文件被拒。
