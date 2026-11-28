# loom 安全规格（只读守卫 · 写策略 · 凭据 · 审计）

- 状态：正式（Ratified）。安全相关实现（[08](08-implementation.md) §5）必须逐条落实；任何安全相关变更走 ADR + N12 文档同步。
- 覆盖需求：N4、N5、N7、N9、N13、N15、F7、F8、F10。
- 规范性语言：RFC 2119。

---

## 0. 威胁模型（简版）

> **信任边界声明**：插件进程以用户权限运行、持有真实凭据、有网络出口——**插件 = 持有凭据的不可信代码**。进程隔离挡的是崩溃，不是恶意；守卫与连接级只读拦截的是"经 loom 调用路径"的写，不干预插件自建 socket 直连（T8）。严格环境必须叠加服务端强制（DB 账号只读角色/ACL、SFTP chroot/jail）。

| 威胁 | 场景 | 防线 |
|---|---|---|
| T1 提示词诱导写操作 | Agent 被诱导执行 `DELETE/UPDATE/INSERT` | 宿主 AST 守卫拦截（N5）+ 连接级只读双保险 |
| T2 恶意/有缺陷插件 | 插件试图绕过守卫或泄露数据 | 进程隔离（F9/N6）；守卫在宿主不可绕过（N5）；插件不可感知判定**过程**（N5，结果以 `WriteAllowed` 布尔传递） |
| T3 中间人/日志泄漏凭据 | DSN/密码出现在日志、信封、审计 | 脱敏规则（N9/§3.3）；stdout 仅信封 |
| T4 配置文件被篡改 | 写策略被放宽、凭据被改 | 权限 0600；策略 fail-closed + 热重载守卫；校验失败拒绝启动 |
| T5 Agent 端滥用已授权写 | 运维授权后 Agent 疯狂写入 | 审计 + 策略按 instance 精细化（ADR-008）；每写放行审计 |
| T6 解析器差异导致守卫漏判 | 新 SQL 特性/解析器 bug 漏过写语句 | 回归语料 + fuzz（07）；连接级只读兜底（ADR-005） |
| T7 插件投毒/供应链 | 本地攻击者替换插件目录二进制，宿主发现即拉起 | index.json 记录 SHA-256，spawn 前校验（04 §2/§7）；`plugin_dirs` 需受信 |
| T8 插件直连写库 | 恶意插件不经 loom 调用路径，自建 socket 直连 DB 执行写 | **无法被守卫/连接级只读拦截** → 严格环境用 DB 账号只读角色/ACL（服务端强制，§3.4 从 SHOULD 升 MUST）；审计事后可查 |
| T9 环境/凭据面泄漏 | 插件进程读取宿主环境（`/proc/<pid>/environ`）拿到 `env:VAR` 凭据或策略路径 | 宿主以最小环境 spawn 插件（§3.2.M）；凭据引用优先 keyring/file; `LOOM_WRITE_POLICY` 不具名入插件环境 |

## 1. 只读守卫（宿主层，插件不可绕过/感知）

### 1.1 判定位置与流程（数据流见 02 §3）

宿主对**每一个**到达插件的命令先执行 Guard.Check。SQL 文本的取位以 manifest `guard.sqlParam` 声明为准（04 §3.5）：宿主从参数中取该键的字符串值作为待分类语句；**含 SQL 的能力未声明 `sqlParam`，或声明了但参数缺失/非字符串 ⇒ fail-closed 拒绝**（防参数改名走私；第三方插件必须声明才能被守卫正确分类）。

```
Guard.Check(service, instance, params, dialect)
  ├─ 能力级：service 是写能力（manifest readOnly:false）
  │     → 策略匹配（§2）失败 → READONLY_VIOLATION(3)  【不进传输层】
  │     → 策略匹配成功 → 进入语句级（见下，operations 强制）
  ├─ db.query / db.write（语句取 guard.sqlParam，按 manifest guard.dialect 分派分类器，ADR-013）：
  │     ├─ dialect ∈ {generic, postgres, mysql, oracle}：SQL 语句级（db.schema 无 SQL 参数）：
  │     │     → splitter 按语句切分（支持多语句）→ 逐条 classifier（§1.2）
  │     │     ├─ db.query：任一语句非只读 → READONLY_VIOLATION(3)
  │     │     └─ db.write：classifier 输出每条语句类型 → 与策略 allow 条目的 operations 比对
  │     │           · 语句类型 ∈ operations → 放行；∉ operations → READONLY_VIOLATION(3)
  │     │           · 边界类/过程类语句（INSERT 之外的 DDL/COPY/FOR UPDATE/过程块）无论策略如何一律拒绝（§1.2 写上下文）
  │     └─ dialect = redis（db-redis）：
  │           → 入参按 **Redis 命令**逐行分类（§1.3）；白名单/拒绝表之外 → READONLY_VIOLATION(3)
  ├─ MQ：consume 只读（默认放行）；publish 走能力级策略（topics 匹配见 §2.4）
  └─ File：list/open 目标根内校验（§1.7）；write/delete 走能力级策略（paths 匹配见 §2.4）
```

**命令级二分（与 ADR-005、03 §3.2 一致）**：能力在 manifest 声明且接口已实现、但策略未放行 → `READONLY_VIOLATION`(3)（本流程，命令不进传输层）；能力未声明/写接口未实现/kind 不存在 → `SERVICE_NOT_AVAILABLE`(4)（宿主根本不装配该服务）。

### 1.2 SQL 分类器规则（PG/MySQL/Oracle）

> 分类器按 manifest `guard.dialect` 选择（ADR-013）：`generic` 为默认（SQL-92 公共面），`postgres`/`mysql`/`oracle` 允许按方言细化（MVP 先与 generic 一致，细化走后续 ADR）；`redis` 走 §1.3 命令白名单。

| 类别 | 判定 | 示例 |
|---|---|---|
| **只读放行（读上下文）** | SELECT（不含 FOR 各锁变体、不含 `SELECT ... INTO`）、SHOW/DESC、`EXPLAIN`（不含 `EXPLAIN ANALYZE <写>`）、`SET TRANSACTION READ ONLY`、安全的只读函数 | `SELECT a FROM t WHERE x=1`、`EXPLAIN SELECT ...` |
| **明确拒绝（读/写上下文都拒绝）** | 绕过守卫语义的语句：`GRANT`/`REVOKE`（DCL）、`CALL`/`DO`/`EXECUTE`（过程执行）、`LOCK`、`COPY`、`SET`/`USE`/`BEGIN`/`COMMIT`（会话与事务控制——**连接由宿主管理，调用方不得接管**） | `GRANT ALL ON t TO x` |
| **边界拒绝（读/写上下文都拒绝）** | `SELECT ... INTO`（PG 建表 / MySQL `OUTFILE|DUMPFILE` 服务端写文件 / Oracle PL/SQL 内写）、`SELECT ... FOR UPDATE / FOR SHARE / FOR NO KEY UPDATE / FOR KEY SHARE`（全部锁变体）、`WITH ... DELETE/INSERT/UPDATE`、`EXPLAIN ANALYZE <写>`、`COPY ... TO/FROM`、`ANALYZE`（写统计表，与 `EXPLAIN ANALYZE` 不同）、`VACUUM`/`REINDEX`/`CLUSTER`、PG 的 `pg_read_file`/`lo_*`、跨会话副作用函数（`dblink`/`dblink_exec`、Oracle `AUTONOMOUS_TRANSACTION` 函数——独立会话执行写，连接级只读拦不住） | `SELECT * INTO t2 FROM t`、`/*!50000 DELETE FROM t */` |
| **可执行注释（MySQL `/*! ... */`）** | 服务器会真实执行注释内语句——splitter 不得剥离后放行；剥注释后为空的 `/*! ... */` 视为写拒绝；分类器先把 `/*!` 注释内容并入语句再分类（H3） | `/*!50000 DELETE FROM t */` |
| **默认拒绝** | 无法分类的语句（fail-closed） | 自定义语法 |
| **过程性语句** | PL/pgSQL `DO $$ ... $$`、`CREATE FUNCTION`、`CALL`——**一律拒绝（读/写上下文都拒绝）** | `DO $$ BEGIN ... END $$` |
| **写上下文（db.write 唯一可写通道）** | `operations` 允许值 = **守卫写词表**（ADR-015：`guard.WriteOps()` 单一来源）；命中策略 allow 条目才放行。词表 = DML（`INSERT`/`UPDATE`/`DELETE`/`MERGE`）∪ **DDL 安全子集**（`CREATE`/`DROP`/`ALTER`/`TRUNCATE`/`RENAME`，ADR-023）∪ Redis 写命令。**非 SQL 方言（redis）的写命令同样进入策略词表**——`operations: [SET]` 即可放行 `db.write SET k v`（ADR-015） | `INSERT INTO t ...`（ops 含 INSERT 时放行）；`db.write "--sql SET k v"`（ops 含 SET 时放行） |
| **DDL 安全子集（ADR-023，修订 H9）** | 仅作用于 `TABLE`/`INDEX`/`VIEW`/`SEQUENCE` 的 DDL 可被策略放行（含 `IF [NOT] EXISTS`、`OR REPLACE`、`UNIQUE`、`TEMP` 修饰）。判定 = 首动词 ∈ {CREATE,DROP,ALTER,TRUNCATE,RENAME} ∧ 首个对象类型词 ∈ 白名单 ∧ 不含危险短语。**对象不在白名单 ⇒ 永久拒绝**（`FUNCTION`/`PROCEDURE`/`TRIGGER`/`EVENT`/`EXTENSION`/`DATABASE`/`SCHEMA`/`USER`/`ROLE`/`FOREIGN`/`TABLESPACE`），**危险短语 ⇒ 永久拒绝**（`OWNER TO`/`ROW LEVEL SECURITY`/`SECURITY DEFINER|INVOKER`/`SET SCHEMA`） | `CREATE TABLE t (...)`（ops 含 CREATE 时放行）；`CREATE FUNCTION f()`、`DROP DATABASE d`、`ALTER TABLE t OWNER TO u` 恒拒 |

> **H9 修订（ADR-023）**：H9 原为「DDL 无论策略如何一律拒绝（避免写策略变死代码）」。该语义使 agent **无法建表**，
> 与"完整 CLI 客户端"目标冲突。现修订为：DDL 作为写词表子集，**默认仍只读**（无策略 ⇒ 全只读，R1 不变），
> **策略显式放行 `CREATE`/`DROP`/… 才可执行**，且受对象白名单与危险短语双重约束。
> H9 的原始意图（DDL 不得绕过 operations 词表）以"词表控制"方式保留。


> **fail-closed**：解析失败或无法确定语义的语句一律视为写，拒绝。剥注释的 splitter 必须保留 `/*!` 内容供分类（H3）。

> **副作用函数黑名单的边界**：函数副作用**无法静态穷尽**。黑名单（pg_read_file/lo_*/dblink 等）是防守面的一部分，但**不是完备防线**；对 PG/MySQL/Oracle 之外的函数、扩展语法与自治事务，唯一物理兜底是**连接级只读 + DB 账号只读角色/ACL**（§1.4/§3.4）。文档明示：本守卫的目标是拦截"已知写路径"，不是形式化证明。

### 1.3 Redis 白名单（db-redis 只读判定）

> 作用对象：`db.query` 能力的入参为**一条 Redis 命令**（如 `GET k`、`EVAL ...`），非 SQL；守卫生效链路：manifest `guard.dialect=redis`（ADR-013）→ `guard.Check` 对 `sqlParam` 指向的参数按行切分并对每行 `classifyRedis`（§1.2 的 SQL splitter 不适用于命令文法）。`db.schema` 能力（键列表/类型统计）由插件按只读指令实现，无需命令入参。

白名单命令（仅这些放行，其余拒绝）：`GET MGET EXISTS TYPE TTL PTTL SCAN HGETALL HKEYS HVALS HMGET HGET HLEN STRLEN LLEN SMEMBERS SCARD LRANGE ZRANGE ZRANGEBYSCORE ZSCORE ZCARD KEYS(限量) DBSIZE INFO CLIENT LIST` 等。**TTL/PTTL 属只读**（无副作用，ADR-015 修正：原实现误置写表，已移入读表——`db.query TTL k` 放行、`db.write TTL k` 拒绝）。

**明确拒绝**（白名单语义之外即拒绝）：`SET DEL EXPIRE FLUSHALL FLUSHDB SAVE BGSAVE EVAL EVALSHA SCRIPT MULTI EXEC DISCARD SELECT CONFIG KEYS（如未限量）`、以及 `FCALL DEBUG SORT(整体写化，含无 STORE 变体) GETDEL GETEX XADD XREAD MODULE MONITOR REPLICAOF FAILOVER SHUTDOWN WAIT` 等——拒绝清单**显式含白名单读命令的可写变体**（如 `SORT ... STORE`），防实现退化误放行。

> **写命令与策略（ADR-015）**：`guard` 的 Redis 写命令表（`SET`/`DEL`/`EXPIRE`/`INCR`/`LPUSH`/`HSET`/`ZADD`/`SADD`/`XADD` 等，见 §1.3 拒绝清单反向）是写策略 `operations` 词表的一部分（单一来源 `guard.WriteOps()`）——策略 `operations: [SET]` 即可放行 `db.write SET k v`。此前的实现（写策略词表硬编码 SQL 四动词）导致 redis 写命令永远无法放行，属真实插件验证暴露的硬编码，ADR-015 已修正。

**白名单判定的实现说明**：
- `MULTI/EXEC` 事务内写无法逐条拦截 → 整体拒绝；`EVAL/SCRIPT` 脚本内写无法静态判定 → 整体拒绝；`FCALL`（Redis 7 函数）同理。
- `KEYS`/`SCAN` 属读但可能放大/泄露 → 默认放行但限 `count`，策略可收紧。
- `SORT` 整体按写命令处理（含无 `STORE` 变体；MVP 不做 `STORE` 变体参数级区分，fail-closed 更保守，无 `STORE` 放行细化走后续 ADR）。

> **ADR-013 接线现状**：`redisRead`/`redisWrite` 表 + `classifyRedis` 已在 `guard` 实现并经 M3 前单测（internal/guard TestRedisDialect*）；TTL/PTTL 归类修正与 SORT 整体写化由 ADR-015 记录并随 db-redis 插件接入验证。

### 1.4 Oracle 特例（ADR-002 限制）

Oracle 无成熟纯 Go 全语法解析器 → 采用**保守分词分类器**（识别顶层关键字：SELECT/WITH(仅 SELECT 形)/PLSQL 块拒绝）+ **连接级只读**（`SET TRANSACTION READ ONLY`）作为**弱主防线**。文档明示：① Oracle 守卫能力弱于 PG/MySQL，且 `SET TRANSACTION READ ONLY` 为**事务级**约束（须为事务首句），**带 `AUTONOMOUS_TRANSACTION` 的函数可绕过事务只读语义执行 DML**（§1.2 副作用函数边界）；② 环境要求严格时，**DB 账号自身只读角色/ACL 是唯一物理防线**（服务端强制，§3.4 MUST）；③ Oracle 专项集成测试列入 M3（08）。

### 1.5 连接级只读双保险（ADR-005）

| 引擎 | 机制 |
|---|---|
| PostgreSQL | 连接参数 `options=-c default_transaction_read_only=on`（或 `SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY`）；`WriteAllowed` 为 true 时才移除 |
| MySQL | `SET SESSION TRANSACTION READ ONLY` |
| Oracle | 会话 `SET TRANSACTION READ ONLY` |
| Redis | 连接只读副本（`READONLY`）/ ACL 用户 `+@read`（服务端强约束，不依赖客户端） |
| Kafka | 读 consumer 天然只读；`publish` 仅在 `WriteAllowed` 时配置 producer |
| SFTP | 文件系统层无法"只读"强约束 → 依赖 root 校验 + 策略（§1.7） |

> **引擎限定（评审 L7）**：连接级只读拦的是 **DML 写事务**，**不拦 DDL**——MySQL 的 `SET SESSION TRANSACTION READ ONLY` 不阻止 DDL（`CREATE/DROP/ALTER/TRUNCATE` 隐式提交）；Oracle `READ ONLY` 事务同样不拦 DDL。DDL 依赖**第一道 AST 防线**（§1.2 写上下文：DDL 不在写接口能力内，一律拒绝）。因此 MySQL/Oracle 的"DB 也会拒绝"仅对 DML 成立，文档与验收不得按 DDL 断言。

### 1.6 安全论证（插件为何无法绕过 loom 调用路径）

1. **判定过程不可见**：插件收到的只有命令参数 + `WriteAllowed` 布尔；它看不到宿主 AST 判定过程，无法特判"哪条会被拦"来绕过。判定**结果**（布尔）必然可知——N5 语义是"不可感知过程与输入，不可影响结果"（01 §F8/N5）。
2. **接口隔离（N13）**：写方法是独立接口；宿主只对"策略放行的 instance+service"装配写路径。恶意插件即使实现 Write，宿主不暴露它时 Agent 也调不到（`SERVICE_NOT_AVAILABLE`）。
3. **连接级只读**：即便插件忽略 `WriteAllowed`、自己的 DB 驱动配置成可写，宿主 AST 在第一道防线已拦截所有语义写；第二道防线（DB 会话只读）对 DML 兜底（DDL 依赖第一道防线，见 §1.5 引擎限定）。
4. **manifest 只读能力**：`db.query` 只对应读接口；插件无法把写逻辑伪装成 `db.query` 的读返回（接口签名类型层面）。
5. **审计**：任何放行都有审计（N15）；恶意插件绕过会留下异常审计轨迹。
6. **stdout 信封唯一性兜底**：宿主把插件 stdout 接**独立管道**并校验"恰一行 JSON 报文"；非信封输出（插件恢复 os.Stdout 或直写 fd1 的残留）→ 判插件故障 `PLUGIN_CRASHED`（ADR-006）。
7. **信任边界（如实陈述）**：上述防线只覆盖"经 loom 调用路径"的写与"经插件返回路径"的数据。插件进程**以用户权限运行、持有真实凭据、有网络出口**，可自建 socket 直连写库（T8）、读宿主环境（T9）——这些**无法被守卫拦截**，必须靠服务端强制（§3.4）与部署隔离。

### 1.7 文件路径安全（file 插件）

- `root`（允许访问的根目录）是 **instance config 字段**（04 §4.3）；宿主 guard 对 List/Open/Write/Delete 的每个路径：绝对化 → 归一化（解析 `..`/符号链接 → `EvalSymlinks`/`filepath.Abs`+Clean）→ 校验在 root 内；越界 → `PATH_VIOLATION`(3)（守卫拒绝路径逃逸，语义与 READONLY_VIOLATION 同级，03 §3.2）。
- **策略 paths 段边界（§2.4）**：`/data/upload/*` 只匹配 `/data/upload/` 的**下一段**（`*` 不跨 `/`）；需要子树用 `/data/upload/**`（多段，仍仅段尾 `*`）。匹配在 `EvalSymlinks` 归一化**之后**执行。
- **远端符号链接（SFTP）**：`root/data/link → /srv/secret` 由**服务端在 open 时解析**，宿主的本地 `EvalSymlinks` 只解析**宿主机本地文件系统**，对远端路径不生效 → 远端符号链接**不受本地 root 校验约束**（M11）。本地校验降级为语法层（abs/clean/`..`）；**依赖服务端 chroot/jail/虚拟根**（§3.4 服务端强制）。
- **TOCTOU 窗口**：root 校验与插件实际 open 之间存在符号链接切换窗口 → 本地路径插件应 `O_NOFOLLOW`/以 fd 打开；文档明示该窗口为已知限制（低）。
- `WriteAllowed` 为 false 时，Write/Delete 一律拒绝（能力级策略）。

## 2. 写策略（fail-closed + 热重载）

**策略来源解析顺序**：环境变量 `LOOM_WRITE_POLICY`（若设置）→ 默认路径 `$LOOM_HOME/write-policy.yaml`（即 `~/.loom/write-policy.yaml`，若存在）→ 无文件 ⇒ 全只读（R1）。

```yaml
# 默认路径或 LOOM_WRITE_POLICY=<path> 指向的文件
allow:
  - service: "db.write"            # 能力名（与 loom schema 一致）
    instance: "prod-pg"            # 可选；缺省=所有实例（审计标记宽泛）
    operations: ["INSERT", "UPDATE"]     # 语句/命令动词（ADR-015：认守卫写词表 WriteOps（SQL 四动词 ∪ redis 写命令）；缺省 deny）
    topics: []                     # MQ：主题通配（段尾 *；见 §2.4）
    paths: []                      # File：路径前缀通配（段尾 *；见 §2.4）
```

**兼容形态**：历史写法 `instances: <id>: allow: {...}` 与上述顶层 `allow:` 列表**等价**（解析后归一化为同一 `[]AllowEntry`）。同一文件混用两种形态时按条目累加，不做隐式覆盖。（02 ADR-019）

**规则 R1–R6（权威定义，01 §6 引用）**
- **R1** 空/无策略 ⇒ 全只读；解析失败 ⇒ **拒绝启动**（fail-closed）。
- **R2** flag 永不提权；`--force` 等未知 flag 直接拒绝（BAD_ARGUMENT）。
- **R3** `operations/topics/paths` 缺省 ⇒ **该条拒绝放行该维度**（fail-closed，缺省不等于全放行）；宽泛授权必须**显式**写 `"*"` 或 `all`，宿主在审计中标记"宽泛授权"。
- **R4** 通配符仅段尾 `*`（如 `events.test.*`、`/data/upload/*`）；`*` 不跨段（多段子树用 `**`，见 §2.4）。任意位置 `*` 非法（解析错误 ⇒ R1 拒绝启动）。
- **R5** 文件权限 0600，启动校验 + 审计（非 0600 ⇒ 告警并读入受约束——见 §3.1 同款语义；策略文件维度：不满足 ⇒ 拒绝启动或严格告警，二选一由配置 `policy.strict_perms` 决定，默认拒绝启动）。
- **R6** 热重载：文件变更 → 重新加载；加载失败保持上一有效版本 + 告警（绝不以空策略重启）。**撤销写授权后的连接回收（M8）**：策略变更移除某 instance 的写授权 → 宿主命令级守卫立即拒绝（不等待）；宿主通知该 instance 插件**重建只读连接**（或标记失效并拒绝复用），确保连接级兜底面在策略回退窗口内不残留可写连接。

**写放行合并语义**：实际可写 = manifest 写能力 ∩ 策略 allow 条目 ∩ instance 匹配 ∩ **维度匹配（operations/topics/paths 逐项 hit）**。任一缺失 ⇒ 拒绝。

### 2.3 命令级二分（与 ADR-005、03 §3.2 一致）

| 场景 | 判定 | 退出码 |
|---|---|---|
| 能力在 manifest 声明、接口已实现，但策略未放行（或无策略） | `READONLY_VIOLATION`（F7 旗舰场景；命令不进传输层） | 3 |
| 能力未声明 / 写接口未实现 / kind 不存在 | `SERVICE_NOT_AVAILABLE`（宿主根本不装配该服务） | 4 |

### 2.4 维度匹配强制（H4）

operations/topics/paths 的匹配**由宿主 guard 强制执行**，不是插件行为：

- **operations（db.write）**：classifier 输出每条语句/命令的动词（ADR-015：`guard.Result.Ops`；SQL = `INSERT/UPDATE/DELETE/MERGE`，redis = 命令名如 `SET/DEL`），必须命中策略条目 operations（允许值 = `guard.WriteOps()`，随方言联动）才放行；DDL 一律拒绝（不在 WriteOps 内）。
- **topics（mq.publish）**：目标 topic 与 allow 条目 topics 逐段通配匹配（段尾 `*`，不跨段）；未声明 topics 维度 ⇒ R3 拒绝。
- **paths（file.write/file.delete）**：目标路径 归一化后 与 allow 条目 paths 段边界匹配（`*` 单段、`**` 多段、仅段尾）；未声明 paths 维度 ⇒ R3 拒绝。

## 3. 凭据安全（N9）

### 3.1 凭据引用语法（配置/instance 中）

| 形式 | 说明 | 示例 |
|---|---|---|
| `env:<VAR>` | 从环境变量读取 | `dsn: "env:PROD_PG_DSN"` |
| `file:<path>` | 从 0600 文件读取（首行去空白，含环境变量展开：`file:$HOME/.secrets/pg` 与 `file:${XDG_RUNTIME_DIR}/pg`）| `dsn: "file:$HOME/.secrets/pg_dsn"` |
| `keyring:<name>` | OS 钥匙串（`zalando/go-keyring`，服务名 `loom`；默认构建即支持，05 §3.5 / ADR-024） | `dsn: "keyring:prod-pg-dsn"` |
| 内联明文 | 允许，但仅限 0600 配置文件内 | `dsn: "postgres://..."` |

解析优先级：`env:` → `file:` → `keyring:` 按引用出现顺序求值；未找到 ⇒ `CREDENTIAL_NOT_FOUND`(4)（不让插件看到明文）。

- **`file:` 权限校验（低8）**：读取前校验 0600；非 0600 ⇒ **拒绝读取**并返回 `CREDENTIAL_NOT_FOUND`（fail-closed 默认）；若配置 `credentials.strict_perms=false` 则降级为告警并读取（Windows 上恒为 best-effort，见 06 §5.4）。
- **Windows 内联明文告警（低7）**：Windows 无真 0600，内联明文 DSN 即明文落盘 ⇒ 默认对内联明文告警，引导使用 `file:`/`keyring:`；`credentials.allow_inline_plaintext=true` 才静默。

### 3.2 读取时机与传播
- 凭据在**宿主进程内解析**，只通过 RPC 传给插件连接参数（一次性），不在任何地方缓存到磁盘。
- 插件侧收到的是**已解析的 DSN**（含密钥），SDK 负责在内存中使用并在 Close 后清零（best effort）。
- **插件环境最小化（M4/T9）**：宿主以 `exec.Cmd.Env` 构造**最小环境** spawn 插件——仅传 SDK/日志所需变量，**不透传宿主全部环境**；`LOOM_WRITE_POLICY`、引用凭据的环境变量（`env:VAR` 的 VAR 等）**不具名进入插件环境**（插件进程看不到 → `/proc/<pid>/environ` 读不到）。文档明示插件可见的环境面 = 宿主显式白名单。

### 3.3 脱敏（复用 §2.4）
- 信封、stderr、审计、错误消息中一律 `***` 替换密码/token；`loom config show` 默认不打印凭据（`--reveal` 才显示，且提示风险）。
- **语句摘要截断（M10）**：guard_deny 审计中的"语句摘要"默认截断至 200 字符，并对常见 secret 形态（`sk-*`、`password=`、Bearer token、JWT）二次脱敏；审计不含查询内机密列入 M5 断言。

### 3.4 双保险与最小权限

- **服务端强制（M1，T8 唯一物理防线）**：**MUST**（严格环境；SHOULD 于一般环境）为 DB 账号配置只读角色/ACL（PG `REVOKE` + `GRANT SELECT`、MySQL 只读账号、Oracle 只读 profile、Redis ACL `+@read`、SFTP chroot/jail、Kafka consumer 天然只读）——这是插件自建 socket 直连写库时**唯一**能拦截的防线（T8）。评估合规/高安全环境时由部署方保证。
- 即使有策略授权，DB 账号锁定为只读可把 `db.write` 的能力级放行降级为"不会真正写成"（运维可刻意为之）。

### 3.5 keyring 实现与降级（dbx 教训，ADR-003 / ADR-024）
- 凭据记录带 `version`；读取时不匹配版本 → 显式错误 `CREDENTIAL_VERSION_MISMATCH`（不静默失败、不猜测迁移）。
- **实现**：`keyring:<name>` 经 **`zalando/go-keyring`**（ADR-024：用成熟库，不自研系统凭据访问）读取，
  服务名固定 `loom`，`name` 作账号；默认构建即支持（Windows Credential Manager / macOS Keychain /
  Linux Secret Service），无需 build tag。
- 取不到（`keyring.ErrNotFound`）或后端不可用 → 明确报错 `CREDENTIAL_NOT_FOUND`(4)，
  **绝不降级为读取明文或环境变量**（fail-closed）。
- 参考：[dbx #10188](https://github.com/t8y2/dbx/issues/10188)（CLI 读不到 Keychain 密钥）——我们的对策是版本化 + fail-closed + 可诊断。

### 3.6 资源限制（防 Agent 滥用放大）

- `db.query` `limit` 上限 10000 行；`file open` 默认截断（`maxBytes` 上限 1MB，可放宽至 16MB上限）；`mq.consume` `max-messages` 上限 1000 条。
- 宿主在 guard 层对上述参数**独立钳位**（不依赖插件自觉）。超出上限 → `BAD_ARGUMENT`(2)。
- 超时（N10）与并发串行化：宿主对同一 instance 的调用串行化（单连接语义）；跨 instance 并行数受宿主并发上限约束（默认 8）。

## 4. 审计日志（N15）

- **触发点**：① 每次 `READONLY_VIOLATION`（含 guard 拒绝详情：service/instance/语句摘要（截断脱敏，§3.3）/策略背景）；② 每次写放行（含策略条目）；③ 每次凭据加载（不含明文）；④ 每次写结果（`write_result`：放行的写调用的成功/失败，与 DB 实际状态对账，低）。
- **落点**：写 `~/.loom/audit.jsonl`（仅宿主可写；0600）；`loom audit [--since ...] [--filter ...]` 检索输出信封（审计内容本身敏感，但只向本机用户展示，不落 stdout 普通路径）。
- 审计记录字段：`ts`（RFC3339Nano）、`event`（`guard_deny`/`write_allow`/`credential_load`/`write_result`）、`service`、`instance`、`plugin`、`detail`（脱敏后的摘要）、`policy_ref`。
- 普通日志（slog）不承载审计；审计独立文件（F10/N15）。

### 4.2 完整性（M3）

- **prev_hash 哈希链**：每条记录含 `prev_hash`（上一条的 SHA-256）；`loom audit verify` 校验全链完整性。
- **拒绝符号链接目标**：审计文件写入前校验非符号链接（防重定向）。
- **写失败 fail-closed（M3）**：审计写失败（磁盘满/权限）时，**拒绝后续写放行**（`SERVICE_NOT_AVAILABLE`-类错误）——"每次写放行都有审计"不可靠时不允许放行；读操作不受影响。
- 恶意插件与宿主同权限时仍可删改（与宿主同信任级），哈希链的价值是**事后可检测**篡改，不是防删除。

## 5. 安全测试要求（纳入 08 验收）

1. **守卫回归语料**：正例（只读）、反例（各类写、SELECT INTO、`/*!` 可执行注释、FOR 全锁变体、ANALYZE、CTE 写、过程块、多语句、注释/大小写伪装）——CI 全量。
2. **fuzz**：splitter 与 classifier 模糊测试（Go native fuzz）；`/*!` 注释剥离与分类的 fuzz 用例。
3. **绕过攻击测试**：恶意插件（忽略 WriteAllowed、实现 Write 但不声明、`guard.sqlParam` 改名走私 SQL）→ 断言宿主仍拦截（READONLY_VIOLATION）或不暴露写服务（SERVICE_NOT_AVAILABLE）。
4. **连接级只读验证**：mock DB 记录收到的连接参数，断言 WriteAllowed=false 时包含只读参数；策略回退（R6）后断言插件重建只读连接。
5. **凭据脱敏断言**：在 DSN 中塞入 `secret123`，断言 stdout/stderr/审计均无该串；guard_deny 语句摘要含 `sk-***` 时也被脱敏截断。
6. **策略 fail-closed**：损坏策略文件 → 启动被拒（exit≠0，错误含 POLICY_INVALID）；R3 缺省维度拒绝；`*`/`all` 宽泛授权审计标记。
7. **审计完整性**：`loom audit verify` 检测到中间篡改；审计写失败拒绝写放行。
8. **stdout 混沌测试**：插件内各种 `fmt.Println` 不破坏握手（M1）与信封唯一性（ADR-006）；非 JSON stdout → PLUGIN_CRASHED。
9. **插件环境检查**：spawn 出的插件进程 `/proc/<pid>/environ` 不含 `env:VAR` 凭据与 `LOOM_WRITE_POLICY`（T9）。