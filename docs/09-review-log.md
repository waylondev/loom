# loom 评审日志

> 本文件记录对文档集（00–08）的三轮评审：每轮检查方式、发现的问题、决议与文档修订。目标：证明文档集"≥3 轮评审、逻辑自洽、可开工"。
> 原则：评审只读文档、不改代码；修订直接反映到 00–08 与 RTM。

---

## Round 1：lead 自我一致性走查

- 范围：00–08 + README 的 RTM；检查矛盾、遗漏、术语漂移、悬空引用。
- **方法**：逐文档通读 + 交叉 grep（exit code、`write_allowed`/`WriteAllowed`、服务名、环境变量、命令名、超时、锚点）。
- **发现并已修订**（修订直接落在文档）：
  1. 03：成功信封缺少 `exit_code` 字段 → 补 `exit_code: 0`；`exit_code` 字段表改为"所有信封必现"；恒等规则改为"进程退出码必等于信封 exit_code"。
  2. 03：退出码 4 未覆盖凭据错误 → 增加 `CREDENTIAL_NOT_FOUND`/`CREDENTIAL_VERSION_MISMATCH`；error.code 清单补 `PATH_VIOLATION`（exit 3）与 `CREDENTIAL_VERSION_MISMATCH`（exit 4）并标注各自退出码。
  3. 03：stdout 承诺自相矛盾（"或无输出"）→ 改为"恰好一个 JSON 信封；失败绝不静默"。
  4. 03：command 字段仅定义 `kind.capability`，未含自省命令 → 扩展定义（schema / schema.<svc> / schema.plugin.<plugin>）。
  5. 03：`--json` 标志语义矛盾（默认已信封又说兼容人类输出）→ 删除 `--json`；人类摘要仅经 `LOOM_HUMAN=1` 走 stderr。
  6. 03：schema 命令不支持 instance → 增加 `--instance` 选项并明确返回实时 policy；`output` 来源明确为 SDK 类型合成。
  7. 03/04：`(#)` 悬空锚点 → 指向具体文档。
  8. 01：N9 未覆盖 `file:` 引用、keyring 在无 tag 构建下的行为 → 补全；E8 记录 ADR-003 keyring 例外。
  9. 01：N8 补插件模块 import 审查（只 require SDK）。
  10. 02：ADR-005 补 5 点安全论证，与 05 §1.6 对齐。
  11. 04：configSchema 只定义入参、出参由 SDK 合成 → 与 03 §4.2 对齐；连接级只读引用从 §3 改为 §1.5；空闲回收措辞明确为"本版本不回收"。
  12. 05：PATH_VIOLATION 退出码从 2/4 统一为 3；`file:` 引用补环境变量展开；§3.3 标题去草稿标记。
  13. 05：`write_allowed` 大小写统一为协议字段 `write_allowed`/SDK 字段 `WriteAllowed`，语义统一为"宿主策略计算结果"。
  14. 06：本机 Go 版本标注 1.26.4。
  15. 08：`loom plugin list` → `loom status`（与 F11/04 §7 统一）；PATH_VIOLATION 映射细化（越界→3，参数非法→2）。
- **结论**：R1 通过，无未决矛盾。

---

## Round 2：对抗评审（双子代理）

- 评审员 A：安全评审员（威胁模型/守卫绕过/凭据/策略）
- 评审员 B：架构与契约评审员（进程模型/契约稳定性/跨平台/ADR）
- 方法：逐文档通读 + 交叉核对（N5/F8 vs ADR-005、03 vs 08 契约、02 vs 05 降级语义、分类器覆盖 vs 已知识别语法、进程模型 vs 接口签名、超时链路 vs net/rpc）。
- **两员结论**：均可修订者优先；核心设计骨架（宿主 AST 守卫 + 连接级只读双保险 + 进程隔离 + fail-closed 策略）获认可，但存在一批"字面一致、语义相斥"的跨文档冲突，**需先修订后方可开工**。

### A（安全）发现：6 高 + 11 中 + 10 低

#### 高

| # | 发现 | 决议（已落文档） |
|---|---|---|
| H1 | N5/F8"插件无法感知只读判定"与 `WriteAllowed` 经 RPC 直传插件自相矛盾 | N5/F8 重写为"插件不参与/不能影响判定；判定过程与输入不可见；判定结果以布尔 `WriteAllowed` 传达"；01 F8/N5、02 ADR-005 澄清、04 §4.1、05 §1.6、00 §4、README |
| H2 | 守卫不知道"哪个参数是 SQL"——第三方插件改名参数即可走私写语句 | 新增 manifest `guard.sqlParam` 声明（04 §3.5）；宿主按声明取 SQL 文本，未声明/非字符串 fail-closed（05 §1.1）；08 §2 Guard.Check 签名 + M2 走私测试 |
| H3 | SQL 分类表漏多条已验证写路径：SELECT INTO、MySQL `/*!` 可执行注释、FOR NO KEY UPDATE/KEY SHARE、ANALYZE、dblink/lo_* 副作用函数 | 05 §1.2 分类表补全（含写上下文行与副作用函数黑名单边界）；05 §5 fuzz/回归语料补反例；08 M2 验收加入新反例 |
| H4 | 策略 operations 细粒度未规定在守卫处强制（topics/paths 也未接线）——可能成装饰 | 05 §2.3 命令级二分 + §2.4 维度匹配强制（operations/topics/paths 全部宿主 guard 执行）；01 §6 R3；08 M5 维度强制验收 |
| H5 | ADR-003"自动降级为 file/env"与 N9/05"绝不降级"直接冲突（按 02 字面实现=明文回退） | ADR-003 正文改为"默认构建遇 `keyring:` 引用**必须明确报错**（CREDENTIAL_NOT_FOUND + 提示装 tag 版），绝不自动降级"；05 §3.5、01 N9 一致 |
| H6 | 信封 exit_code：03 承诺"所有信封必现"，08 结构体 `omitempty` 吃掉成功时 0 | 08 §2 `ExitCode int \`json:"exit_code"\``（永不 omitempty）；08 §4 注释 + golden 断言（06 §4） |

#### 中

| # | 发现 | 决议 |
|---|---|---|
| M1 | 恶意插件信任边界被高估（进程隔离挡崩溃不挡恶意；可自建 socket 直连写库） | 05 §0 信任边界声明 + T7/T8/T9；05 §3.4 服务端只读角色/ACL 升 MUST；05 §1.6.7 |
| M2 | 策略 paths 前缀通配段边界未定义；路径策略未接线到 guard | 05 §1.7 段边界定义（`*` 单段、`**` 多段、仅段尾）+ §2.4 paths 强制 + EvalSymlinks 后匹配 |
| M3 | 审计无防篡改（同用户可改/符号链接/写失败语义缺失） | 05 §4.2 prev_hash 链 + 拒符号链接目标 + 审计写失败拒绝写放行 + `loom audit verify`；01 N15 |
| M4 | 插件子进程继承宿主完整环境（env: 凭据/策略路径泄给插件） | 05 §3.2 环境最小化（exec.Cmd.Env 白名单）；08 M3 验收 `/proc/pid/environ` 断言 |
| M5 | 插件目录投毒/供应链：无完整性校验 | 05 §0 T7；index.json 记录 SHA-256，spawn 前校验（04 §2/§7、06 §3）；08 M4 验收 |
| M6 | Oracle 主防线（逐事务 READ ONLY）与自治事务副作用面未验证 | 05 §1.4 弱主防线+自治事务绕过说明；§1.2 副作用函数边界；08 M3 Oracle 专项测试 |
| M7 | stdout 物理保护不可强制（N1 依赖插件自律） | ADR-006 宿主接插件 stdout 独立管道 + 校验"恰一行 JSON"，非信封判 PLUGIN_CRASHED（05 §1.6.6、08 M1） |
| M8 | 热重载撤销写权限后既有可写连接不回收 | 05 §2 R6 撤销→命令级立即拒绝 + 通知插件重建只读连接；01 §6 R6；08 M5 验收 |
| M9 | R3"operations/topics/paths 缺省=全放行"是默认宽松方向 | 01/05 R3 改为**缺省拒绝**；宽泛授权需显式 `"*"`/`all` + 审计标记 |
| M10 | 守卫拒绝详情/审计里"语句摘要"可泄漏 SQL 内机密 | 05 §3.3 摘要截断（200 字符）+ 常见 secret 形态二次脱敏；08 M5 断言 |
| M11 | SFTP 远端符号链接：本地 EvalSymlinks 对远端路径无效 | 05 §1.7 如实声明本地校验=语法层，依赖服务端 chroot/jail；08 M3 注明 |

#### 低

1. 命名漂移：01 F8 "file-write" 连字符 → 统一 `file.write`（已修）。
2. Redis 拒绝清单显式补：`FCALL/DEBUG/SORT(STORE)/GETDEL/GETEX/XADD/MODULE/MONITOR/REPLICAOF/FAILOVER/SHUTDOWN/WAIT`（05 §1.3 已补）。
3. 分类表显式列 `ANALYZE`/`VACUUM`/`REINDEX`/`CLUSTER`（05 §1.2 已补）。
4. `loom schema` 暴露 `writable:true` 的侦察面 → 03 §4.2 注记（接受为设计权衡，威胁模型已注明）。
5. 资源上限缺位（行/字节/并发/单实例串行化）→ 05 §3.6 资源限制 + 08 M5 验收。
6. TOCTOU 窗口（root 校验与 open 之间）→ 05 §1.7 注明 + 插件侧 O_NOFOLLOW 建议。
7. Windows 0600 形同虚设、内联明文落盘 → 05 §3.1 Windows 内联明文告警（默认）+ 06 §5.4 已述。
8. `file:` 引用文件权限校验行为未定义 → 05 §3.1（非 0600 默认拒读，可配 strict_perms=false 告警）。
9. 写放行缺结果确认审计 → 05 §4 补 `write_result` 事件。
10. 威胁模型表仅 6 行漏 T7/T8/TOCTOU/符号链接/环境泄漏 → 05 §0 补 T7（投毒）、T8（直连写库）、T9（环境泄漏）。

### B（架构）发现：9 高 + 7 中 + 10 低

#### 高

| # | 发现 | 决议（已落文档） |
|---|---|---|
| H1 | exit_code omitempty 违反恒等规则（同 A-H6） | 同上：08 §2 去 omitempty + golden 断言（06 §4） |
| H2 | 写能力被策略拒绝的退出码两处矛盾（3 vs 4） | 二分定义：manifest 声明+接口已实现但策略未放行 → `READONLY_VIOLATION`(3)；能力未声明/写接口未实现/kind 不存在 → `SERVICE_NOT_AVAILABLE`(4)。同步 05 §2.3、03 §3.1/§7、ADR-005、01 N13 |
| H3 | WriteAllowed 与 F8/N5 语义冲突（同 A-H1） | 同上：N5 语义重写 |
| H4 | "可选方法"在 Go 接口中不存在——SDK 接口草案与 N13 矛盾 | 接口拆分：`DBQuery`+可选 `DBWrite`、`MQConsume`+可选 `MQPublish`、`FileRead`+可选 `FileWrite`（04 §4、08 §3）；`Serve(meta, impls)` 类型断言注册能力集（L5） |
| H5 | 进程模型 per-instance 连接路由未定义（04 §1 与 §6 矛盾） | 新增 **ADR-010 进程/instance 路由与超时取消粒度**：每 instance 独立 go-plugin 服务对象 + 请求携带 InstanceID + 宿主 deadline 重建 ctx + 强取消=进程粒度（02、04 §1/§4/§5/§6、08 §2/§3、01 N10、03 §7） |
| H6 | 超时取消链路在 net/rpc 下不可行（无 ctx 透传） | 同上 ADR-010：请求报文带 DeadlineUnixNano；SDK 端 WithDeadline 重建 ctx（软取消）；宿主宽限 2s 后关闭进程连接（硬取消，影响面=该进程，明示） |
| H7 | ADR-003 降级表述冲突（同 A-H5） | 同上：ADR-003 正文改"keyring: 引用即报错" |
| H8 | SDK stdout 重定向会掐断 go-plugin 握手 | ADR-006 + 04 §5.2：先捕获真实 fd1 交握手，后再重定向应用层 os.Stdout；08 M1 stdout 混沌测试 |
| H9 | 05 分类器使 db.write 规范上永远不可用（策略成死代码，M5 验收不可达） | 05 §1.2 写上下文分支：classifier 输出语句类型与策略 operations 比对（枚举词汇 INSERT/UPDATE/DELETE/MERGE）；DDL/FOR UPDATE/过程块/COPY 无论策略一律拒绝；08 M5 DDL 拒绝验收 + fuzz 语料 |

#### 中

| # | 发现 | 决议 |
|---|---|---|
| M1 | instance 必现规则对非服务命令未定义 | 03 §2.3 加豁免命令清单（version/status/plugin/audit/doctor/init/config/schema 无参），instance/plugin 输出空串 `""`；08 M1 验收 |
| M2 | 信号中断语义退出码自相矛盾 + CANCELLED 无映射 | 03 §3.1 加 CANCELLED→exit 1 行 + 中断语义注记（空闲 0/在途 1）；01 N14、06 §1 一致 |
| M3 | M2 验收依赖 M2 交付物之外（需要 db 插件/sdk testing） | 08 M2 交付显式增加 **guard-mock db 插件**（测试专用 fixture，非正式 kind）；08 §6 依赖序调整 |
| M4 | 单进程共享连接的并发/取消粒度与超时互斥未定义 | ADR-010 副作用面明示（同进程其他 instance 受影响）；05 §3.6 单 instance 串行化 + 并发上限 |
| M5 | 宿主保留 flag 与 configSchema 属性命名冲突 | ADR-009 加保留 flag 清单（`--instance/--timeout/--wait/--output/--help`）；consume 时限参数改 `--wait`（语义时限）使 `--timeout` 专属宿主命令超时；04 §3.6 冲突拒绝加载；08 ConsumeRequest.Wait |
| M6 | golden 归一化漏 metrics.duration_ms | 06 §4 golden 归一化必须置零/移除 duration_ms |
| M7 | host→sdk 依赖方向未声明（gob 线上类型漂移风险） | ADR-007 补"宿主 require loom-sdk（唯一共享类型源）"；08 §1 布局注明 |

#### 低

1. exit 3 行标签不含 PATH_VIOLATION → 03 §3.1 标签改"守卫拒绝（只读违规或路径越界）"。
2. file root 无示例出处 → 02 §4 补 `uploads` file-sftp instance 示例（root 属 instance config，04 §4.3 注明）。
3. 笔误/措辞：08 §7"毛衣改动"→"微调改动"；04 §3.4"子进程宿主"→"宿主进程"。
4. schema 不带 `--instance` 时 policy.writable 无定义 → 03 §4.1 定义省略行为（省略 policy 块与 writable）。
5. SDK 无法生成日志前缀（Serve 无元数据入参）→ Serve 签名加 `meta`（kind/driver/版本），04 §5、08 §3。
6. jsonschema v6 与 draft-07 兼容性未验证 → 07 §1 注记（M1 前实测，不兼容则换 xeipuuv v5/裁剪）。
7. 连接级只读对 MySQL/Oracle 不拦 DDL → 05 §1.5 引擎限定注记（DDL 依赖第一道 AST 防线）。
8. SIGPIPE 无信封静默退出违反 N1 → 03 §3.1 + 01 N14：捕获 SIGPIPE，信封写失败 stderr 告警+非零退出。
9. 08 退出码常量表不完整 → 08 §4 补 `ExitCancelled = ExitGeneric`（1）与 code→exit 全映射注释。
10. Windows 优雅退出触发面未写清（taskkill/服务停止不发 CTRL_C_EVENT）→ 06 §5.2 best-effort 注明。

### Round 2 修订执行

- 全部 H 级（A6 + B9 合并去重后共 8 项）、M 级（A11 + B7 合并去重后共 13 项）、低项（A10 + B10 合并去重后共 18 项）已在 01–08 + README 落地（2026-11-28）。合并项以 A 编号为准列档。
- 新增决策：**ADR-010**（进程/instance 路由 + 超时取消粒度，02 §5）；**ADR-009** 增补保留 flag + `--wait` 时限分离；**ADR-005** 增补退出码二分与 N5 澄清；**ADR-007** 增补 host→sdk 依赖方向。
- **结论**：R2 已修订完毕（所有【高】项 closed），文档集已自洽。进入 Round 3 就绪度核查。

---

## Round 3：实现就绪度核查

- 检查项与结果：

| # | 检查项 | 结果 |
|---|---|---|
| 1 | **验收标准可测性** | ✅ M1–M5 每个验收标准对应可执行断言（golden/语料/退出码/混沌测试/钩子），无"主观完成"型表述；跨阶段依赖已解除（M2 引入 guard-mock db 插件，不依赖 M3 真实 DB） |
| 2 | **选型事实复核** | ✅ 2026-11-28 联网复核：go-plugin v1.7.0（MIT）；jsonschema/v6 v6.0.3 支持 draft-7/6/4 + 2019-09/2020-12（BSD-2，L6 关闭）；go-ora v3.0.1（MPL-2.0）；go-redis v9（BSD-2）；paho.mqtt.golang（EPL-2.0 + EDL-1.0）；golangci-lint（**GPL-3.0，构建期工具不进产物**，已记录 07 §1 注记）；全部协议驱动纯 Go（N7/CGO=0 可达） |
| 3 | **M1 起步条件** | ✅ go.work 多模块（07 §2）、host 信封/退出码常量（08 §2/§4）、SDK Serve 签名 + stdout 握手（ADR-006/08 §3）、echo 插件 + golden 归一化（06 §4）、体积断言脚本（07 §3）齐备 |
| 4 | **跨文档一致性复查** | ✅ grep 验证：`write_allowed`/`WriteAllowed` 语义统一、exit_code 恒等、退出码 3/4 二分、`guard.sqlParam`、`--wait` 保留 flag、ADR-010 进程模型、R3 fail-closed 等全部跨 01–08 + README 一致 |
| 5 | **RTM 完整性** | ✅ README 矩阵每个 F/N 有实现引用与验收所在；新决策（ADR-009/010）已映射 |

- **结论**：✅ **可开工**。三轮评审完成（R1 自我一致性全绿 → R2 对抗评审 H/M/L 全部修订落地 → R3 就绪度核查通过）。批准进入 Phase B（M1–M5 实现），依据 08-implementation.md；任何实现期偏离先走 ADR + N12 同步。

---

## Round 4：能力上限复核（2026-11-28）

- **触发**：验收时发现 `CREATE TABLE` 一律被拒、多语句 `affected` 失真、`CREATE TRIGGER … BEGIN …; … END` 被切分器截断。
  用户裁决：**"完整功能都要支持，驱动支持我们就要支持，但是不要自研扩展"**、**"不要强调 readonly 模式，这个完全依赖宿主机账号策略"**。
- 结论：不是三处 bug，而是**一层设计错误**——宿主把"授权"当成自己的职责，于是必须自建 SQL/Redis 分类器与写策略引擎，
  而分类器既判不准（`SELECT my_writing_func()`、动态 SQL、过程体）又必须跟方言演进，误判直接砍能力。
  目标系统（GRANT/RLS/ACL/chroot）已有更强且强制的授权，"同一事实两处表达"违反 DRY，且弱的那一处持续制造 bug。
- 决议：**ADR-027 废止宿主授权层**（删除 `internal/guard`、`internal/policy`、`WriteAllowed`、`Statements`、
  `READONLY_VIOLATION`、`POLICY_INVALID`、`write-policy.yaml`），保留声明式 `internal/pathroot`；
  **ADR-028 错误原文保真**；**ADR-029 规格驱动 + 借鉴成熟客户端**。
- 连带修订：
  - 01：F7 → 完整客户端能力；F8 → 声明式边界；N4 → 授权归目标系统；N5 → 双方都不判定；N13 → 能力声明二分；
    N15 → 审计降级为观测；**新增 N16（错误原样保真）/ N17（Library-First）**；§6 由"写策略语法"改为"授权模型（G1–G5）"。
  - 03：失败信封示例改用真实驱动报错；退出码表去掉 3=只读违规；schema 输出删除 `readonly`/`writable`/`policy`。
  - 04：manifest 去掉 `guard`/`readOnly`；`WriteRequest` 只留 `SQL`；`ConnConfig` 去掉 `WriteAllowed`；§10 改为整串下发 + 原文保真。
  - 05：整篇重写为"授权模型 · 凭据 · 边界 · 审计"。
  - 06：目录树与 env 去掉 `write-policy.yaml`/`LOOM_WRITE_POLICY`。
  - 08：模块布局删 `guard`/`policy` 增 `pathroot`；流程删除 L4 方言守卫；M2/M3/M5 验收改为完整客户端口径。
  - 09：02 中 ADR-002/005/013/015/019/022/023 标注"已被 ADR-027 废止"（保留决策史）。
  - 10：按新契约重写验证报告；`scripts/acceptance-db.sh` 重写为完整客户端验收。

---

## 变更记录（N12）

| 日期 | 变更 | 影响文档/需求 |
|---|---|---|
| 2026-11-28 | 文档集初版（00–08 + README） | 全部 |
| 2026-11-28 | Round 2 对抗评审修订落地：N5/F8 语义重写、guard.sqlParam、分类器补全、operations 维度强制、退出码 3/4 二分、ADR-003 降级措辞、接口读写拆分、ADR-010、ADR-009 保留 flag/`--wait`、审计完整性、环境最小化、资源限制、stdout 握手、golden duration_ms、host→sdk 依赖方向等 | 01–08 + README（F5/F8/N4/N5/N9/N10/N13/N14/N15 + 全部 ADR） |
| 2026-11-28 | **M1 实现 + ADR-011**：宿主自研 go-plugin 兼容客户端（internal/runtime + sdk/client 零协议库）；实测空载 5.93MB <10MB（N3）。**M2 规划 + ADR-012**：新增 `plugins/db-file` 文件型嵌入式 SQL 库插件（modernc.org/sqlite 纯 Go CGO=0，真实落盘），走与 echo 相同的标准插件流程；sdk/plugin.Serve 支持 `"*"` 通配实例注册；db-file 取代 guard-mock 作为 M2 验收 fixture；M2 验收补 db-file 全链路/连接级只读/fail-closed/框架收敛项 | 02（ADR-011/012）、08（§1 布局、§2.1 标准流程、M1/M2 验收）、N3/N8/N13、M2 依赖序 |
| 2026-11-28 | **M1 实现期 bug 修复（本 span，单测抓出）**：① guard 分类器两处真实缺陷——EXPLAIN[ANALYZE] 检查作用于首 token 且用填充空格 Contains 永不命中 → 改 `containsWord` 词边界匹配；`FOR UPDATE/FOR SHARE/FOR NO KEY UPDATE/FOR KEY SHARE/SELECT INTO` 等句尾 marker 因带空格 Contains 漏判 → 词边界重写；补 guard 语料（正反例 + 走私拒绝码断言）。② policy 两处真实缺陷——R5 Windows 下文件恒 0666 导致严格模式拒所有策略 → 按 06 §5.4 best-effort 跳过（`runtime.GOOS` 门）；wildcardMatch 硬编码 `/` 分隔符使 topic `orders.*` 误匹配多段 → 分隔符参数化（topic 用 `.`、path 用 `/`），`*` 单段、`**` 多段、无通配全等；补 R1–R6 单测。③ audit 链断链 bug——lockedAppend 写 `compactJSON`（剥离 hash/prev_hash）导致 Verify 永远 mismatch → 改 mustMarshal 写完整记录；补 verify/tamper/symlink/fail-closed 单测 | 05 §1.1/§1.2/§2.4/§4.2、06 §5.4、08 M2（guard 语料、policy R1–R6、audit verify 验收已含）、N15 |
| 2026-11-28 | **M1 实现期补测试 + Windows 混沌修复**：新增宿主级集成测试（`internal/cli`）——golden 信封形状（version/echo/db.query）、豁免命令 instance/plugin 为空断言、混沌（LOOM_ECHO_CHAOS=1 stdout 污染 → PLUGIN_CRASHED exit 4）、db-file E2E；混沌修复——插件直写 fd1 在 Windows 静默失败 → 改 `fmt.Println` 走 go-plugin 捕获管道+mux 流（ADR-006 防线保持宿主侧独立校验） | 06 §4（golden）、08 M1（混沌测试）、ADR-006 |
| 2026-11-28 | **ADR-013 一切皆插件·守卫方言自述**：新增 manifest `guard.dialect`（generic/postgres/mysql/oracle/redis，缺省 generic fail-closed）；`guard.Check` 增加 dialect 参数并按之分派——`redis` 走 Redis 命令白名单分类器（05 §1.3 接线，M3 前单测先行）、SQL 方言先与 generic 一致（细化走后续 ADR）；`registry.Validate` 强制枚举合法值；db-file manifest 显式声明 `guard.dialect=generic`（行为不变）。目的：守卫文法不再由宿主猜测，与 ADR-012 "引擎是插件内部细节"对称，真正实现"一切皆插件、宿主零驱动"（新驱动如 oracle/postgres/mysql/redis/oceanbase 只需新增插件 + 自述方言，宿主零改动） | 02（ADR-013）、04（§3/§5/§8）、05（§1.1/§1.2/§1.3）、08（§2/§2.1/M2）、N8 |
| 2026-11-28 | **ADR-013 能力名机制化校验（①硬编码消除的机制层）**：`registry.Validate` 对 `capabilities` 从"已知 9 能力名枚举白名单"改为"格式 + kind 前缀归属"机制化校验——每能力名须为 `<kind>.<name>`（两段非空、仅 `[a-z0-9._-]`、`.` 恰好一个）且前缀等于 manifest `Kind`（防跨 kind 伪装）；新能力（nosql.query/cache.get 等）不再被枚举拒绝，加载即通过，宿主装配链路留待 ADR-014（注册表驱动，消除命令树/能力处理硬编码）。既有 manifest（db-file/echo）全部相容；新增 registry 单测（格式/前缀/新能力放行） | 02（ADR-013 §5）、04（§3 条款 7）、08（M2 验收）、N8 |
| 2026-11-28 | **ADR-015 写策略词表随方言机制化 + db-redis 真实插件接入（M3 验证驱动的硬编码消除）**：db-redis 插件验证暴露两处宿主枚举硬编码——①写策略 `operations` 词表硬编码 SQL 四动词 → redis 命令永远无法策略放行；②`redisWrite`/`redisRead` 双表同时含 `TTL`/`PTTL` → TTL/PTTL 被误判为写。决策：guard 导出 `guard.WriteOps()`（SQL 写动词 ∪ Redis 写命令，单一来源），`policy.validateOp` 改按此词表校验（`*`/`all` 宽泛保留，未知仍 fail-closed）；TTL/PTTL 移入读表；SORT 整体按写（无 STORE 放行细化留后续 ADR）。新增 `plugins/db-redis`（miniredis 内存服务端 + 插件内自研最小 RESP 客户端，RESP 线协议真实；manifest `guard.dialect=redis`）——E2E 实测：query GET/TTL/PTTL 放行、write SET 在策略 `operations:[SET]` 下放行（affected=1）、无策略 write 拒 3、query 发写命令拒 3、schema 返回键列表、连接级只读双保险；"新驱动 = 新增插件 + 自述方言，宿主零改动"在 redis 闭环。宿主 go.mod 零新增依赖（miniredis 仅插件 module）；新增 guard/policy/插件/cli E2E 单测 | 02（ADR-015）、04（§3 条款 6）、05（§1.2/§1.3/§2.2/§2.4）、08（M2/M3 验收）、README（能力表/M3） |
| 2026-11-28 | **M1+M2 基础收官 review（ADR-016 + 验收补齐 + 真实回归报告 + 去 H2 化）**：① **ADR-016** manifest 新增 `config_schemas`（capability → draft-07 入参 schema，插件自述；宿主 `loom schema` 合成 `properties`/`required`；`registry.Validate` 防幽灵 schema + JSON 合法校验，不声明向后兼容）；② `loom schema <svc>` 输出完整 draft-07（`$schema`/`title`/`type`/`properties`/`required`/`output`/`readonly`/`instances`，03 §4.2）；③ `loom status` 生命周期状态机 discovered→ready→error（04 §6/§7，含 version/sdk_compatible/capabilities/guard 汇总）；④ 新增 `Taskfile.yml` + `Makefile`（07 §2 build/test/lint/fuzz/golden/release）与 CI lint（gofmt+govulncheck）/fuzz-smoke（guard fuzz 60s）/db-redis 纳入（07 §3）；⑤ **docs/10-acceptance.md 真实回归报告**（非 mock）：宿主 5.96MB、三插件全部 validate 输出 config_schemas、schema/status/echo/db-file 读写/策略拒绝(3)/守卫拒绝(3)/db-redis SET 放行全链实测；⑥ 08 M1 验收 8 项全勾、M2 剩余 2 项（能力名校验、fuzz 进 CI）+ config_schemas 项勾选；⑦ **M2 去 H2 化**（用户 review 决议）：docs/code 注释中的 Java H2 提及全部移除/改写为现有实现正面表述（ADR-012 决策 2 重写为"引擎选型即现有实现"；db-file/db-redis 注释、M2 标题、README 同步；04/05 中"防走私"机制说明保留但去掉 H2 编号引用）；⑧ 插件独立性核对（见下"插件独立性"） | 02（ADR-012 决策 2 重写、ADR-016）、04（§3 条款 9）、05、08（M1/M2 验收）、09（本记录）、README、**新增 docs/10-acceptance.md** |
| 2026-11-28 | **M1/M2 基础加固 + M3 第一方插件落地（ADR-017/018/019/020）**：① **ADR-017** 插件错误码线协议编码——net/rpc 只传 error 文本导致 `CONNECT_FAILED`/`SERVICE_NOT_AVAILABLE`/`PATH_VIOLATION`/`READONLY_VIOLATION` 跨进程一律退化为 `GENERIC`（03 §3.1 的 code→exit 映射整体失效）；决策 `<CODE>: <message>` 文本即编码 + `types.DecodeWireError` 白名单还原，gob 消息体不变、第三方插件零改动。② **ADR-018** `ConnConfig.Params`——instance.config 标量与凭据解析值平面化进连接描述符（序列以 `,` 连接、嵌套 JSON），file 类补 `root`；插件从 `Params` 取 brokers/host/root，宿主对键名零语义，凭据值仍绝不进 `cmd.Env`（T9）。③ **ADR-019** 写策略 schema 以 05 §2 的顶层 `allow:` 列表为规范格式（旧 `instances:` 归一化兼容），R3/R4 校验前置到解析期。④ **ADR-020** 校验分层与错误优先级单调：`newSession`(L1) → 本地守卫(L2，只依赖 config) → `bind`(L3 registry/manifest) → 方言守卫+策略(L4) → `run`(L5 spawn/RPC/信封)；修掉"`--path` 越界却报 `PLUGIN_UNAVAILABLE`"的**安全信号被环境噪声掩盖**缺陷。⑤ **echo 旁路消除**——`echo.go` 原自行实现 locate→spawn→RPC→信封且不读 manifest，与 08 §2.1「四类能力共用唯一执行路径」及 M2「框架收敛」验收项直接冲突；改为使用 `session`（差异仅 `needConnect=false`，Connect 属能力族前置而非协议固定步骤），echo 自此需配置实例（ADR-008）。⑥ **UNKNOWN_INSTANCE exit 修正**——`envelope.CodeForExit` 缺失该码落 default→1，改按 03 §3.1 归 exit 2。⑦ **T9 环境最小化闭环**——`runtime.MinimalEnv` 白名单，`Spawn` 与 `registry.ReadManifest` 的 `validate` 子进程均不再继承宿主环境（`LOOM_WRITE_POLICY`/`LOOM_HOME`/凭据 env 不进插件）。⑧ **SDK 补齐**——`Plugin.Cancel` 软取消 + server 端 `Consume`/`Publish`/`List`/`Open`/`Delete`/`FileWrite` 路由（此前 client 有方法而 server 无路由）；per-instance cancel 表 + `newCtx` deadline 重建。⑨ **宿主路径守卫** `guard.PathWithinRoot`/`PolicyPath`（05 §1.7，slash 语义兼容远端 SFTP root 与本地 Windows 路径）。⑩ **M3 插件**：新增 `plugins/db-postgres`（pgx v5，`default_transaction_read_only=on` 连接级只读）、`plugins/mq-kafka`（kafka-go，一次性有界消费 + 写需策略）、`plugins/file-sftp`（pkg/sftp，host key pinning + root 内路径），三者独立 module、插件间零依赖，go.work/Taskfile/Makefile/CI 全部纳入。⑪ 新增回归：`internal/cli/hardening_test.go`（exit_code 恒等、信封字段集恒定、错误码跨 RPC 保真、POLICY_INVALID、规范策略格式 E2E、宿主路径越界、缺 root、UNKNOWN_INSTANCE、插件环境不泄漏）、`internal/runtime/env_test.go`（T9）、`internal/guard/filepath_test.go`、`sdk/types/types_test.go`（ADR-017 编解码） | 02（ADR-017/018/019/020）、04（§4.1 ConnConfig.Params、§6 错误码线协议）、05（§1.7 路径守卫、§2 策略 schema 规范格式、§3.2.M 环境最小化）、08（§2.1 L1–L5 分层流程、M3 验收勾选）、10（M3 验收补记）、README（M3 状态）、go.work/Taskfile/Makefile/ci.yml |
| 2026-11-28 | **M1/M2 加固续（本轮实测抓出，非计划内）**：① **`Plugin.Connect` 未按 kind 分派**——`sdk/plugin` 只查 db 实现集，导致 mq/file 插件在连接阶段返回 `UNKNOWN_INSTANCE: no db impl for instance …`，`file.*`/`mq.*` 在 CLI 层整体不可用（M3 三插件接入才暴露，此前无 file/mq 插件故未显形）；改为按 `meta.Kind` 分派 db/mq/file 实现集，04 §4.4 记录统一 Connect 语义与"连接型能力前置"定位。② **失败信封缺 instance/plugin 定位**——能力命令失败时两者为空串（03 §2.3 只对豁免命令要求留空），agent 无法判断该改哪个 instance；新增 `envelope.FailOn` 并用于整个 session 失败路径。③ **配置面与 02 §4 不符**——文档的映射形态 `instances: {id: {...}}`、裸写 `plugin: db-postgres`、内联凭据引用 `dsn: "env:VAR"` 三处实现均不支持（照文档写配置起不来）；现全部支持，数组形态与独立 `credentials:` 段向后兼容，凭据明文仍只进 RPC 报文（T9 不变）。④ **`cli.parseRef` 与 `config.ParsePluginRef` 重复实现**（ADR-007 DRY 违例）→ 收敛为一处，`:echo`（省略 kind）此前因返回空 kind 而在 session 比对时被误判，本次一并修正。⑤ 清理死代码（`instanceReqSrc`/`instReq` 旧 helper、`refError` 哨兵）。⑥ 新增回归 4 项：`TestFileMQConnectDispatch`、`TestFailureEnvelopeCarriesInstance`、`TestConfigDocShapeE2E`、`TestInlineCredentialRefE2E`；`internal/config` 新增 `config_test.go`（映射/数组形态、裸写引用、校验反例） | 04（§4.1 ConnConfig 表、§4.4 Connect 语义、§9 错误码保真）、05（§2 兼容形态）、08（M3 验收勾选）、10（第二轮报告 §7）、README（能力表/M3 状态）、Taskfile/Makefile/ci.yml |
| 2026-11-28 | **完整客户端能力 + 依赖选型治理（ADR-021/022/023/024，AGENTS §6 立规）**：① **ADR-021 补记**（上一轮代码已改、文档漏写，属过程缺陷）：配置面按 02 §4 归一——`instances` 映射形态、裸写 `plugin: db-postgres`、内联凭据引用（`dsn: "env:VAR"` / `brokers: ["env:X"]`）全部支持，数组形态向后兼容；凭据明文只进 RPC 报文（T9 不变）。② **ADR-022 写请求下发语句序列**：`types.WriteRequest` 新增 `Statements []string`，宿主把 `guard.SplitSQL` 切分并逐条过守卫/策略的**同一份序列**下发，插件按序执行、同一事务、累加 `affected`，为空时回退单串。修两个缺陷、同一根因：**判定集 ≠ 执行集**（宿主切分 vs 驱动二次切分，安全）与 **`affected` 失真**（实测 `INSERT a; INSERT b` 插 2 行报 1）。替代方案"插件内复制切分器"已否决（会有第二套规则）。③ **ADR-023 修订 H9：DDL 从"一律拒绝"到"安全子集 + 策略显式放行"**——DDL 首动词（CREATE/DROP/ALTER/TRUNCATE/RENAME）进入 `guard.WriteOps()` 写词表；`classifyDDL` 做对象白名单二次校验：仅 `TABLE`/`INDEX`/`VIEW`/`SEQUENCE` 可放行，`FUNCTION`/`PROCEDURE`/`TRIGGER`/`EVENT`/`EXTENSION`/`DATABASE`/`SCHEMA`/`USER`/`ROLE`/`FOREIGN`/`TABLESPACE` 永久拒绝，另加危险短语（`OWNER TO`/`ROW LEVEL SECURITY`/`SECURITY DEFINER|INVOKER`/`SET SCHEMA`）——用短语而非单词匹配，避免 `CREATE TABLE t (owner TEXT)` 列名误伤。**默认仍全只读（R1 不变）**，H9 原意图"DDL 不得绕过 operations 词表"以词表控制方式保留。理由：H9 使 agent 无法建表，与"完整 CLI 客户端"目标直接冲突。④ **ADR-024 依赖选型：非必要不自研**（用户指令）——**AGENTS.md §6** 立硬性契约：先找库 → 库须满足 CGO=0/体积<10MB/依赖方向 → 有库必须用 → 仅无库或库违约束时自研且必须 ADR + 登记否决候选；附**已批准库清单**（§6.2）与**自研登记表**（§6.3，含 go-plugin 客户端/SQL 分类器/splitter/策略/审计/凭据六项的必要性论证）。据此整改两处：**db-redis** 由「miniredis 自起空库 + 插件内自研 RESP 客户端」改为 **`redis/go-redis/v9`** 真连 `DSN`（实测旧实现配 `redis://192.0.2.99:6379` 仍返回 `ok:true`——DSN 被完全忽略，属"本地替代后端冒充真实客户端"）；**credentials `keyring:`** 由「默认构建明确不支持」改为 **`zalando/go-keyring`** 真实现（宿主体积 5.96→6.05MB，仍远低于 10MB；无自动降级语义保留）。⑤ **错误语义修正**：db-file 写语句执行失败（约束冲突/类型错误）由 `CONNECT_FAILED`(5) 改为 `GENERIC`(1)——语句错误报成连接错误会让 agent 按"重试连接"处理；同类约束写入 04 §9。⑥ **新增验收资产** `scripts/acceptance-db.sh`：以"完整 CLI 客户端"为口径的 29 项可执行验收（连接/DDL/DML/查询/原子性/安全/协议七组），逐条断言 exit_code、信封子串、**stdout 单行性**；支持 `sqlite`（零依赖）与 `redis`（`REDIS_DSN`）两模式。⑦ 测试更新：`internal/guard` 增 `TestDBWriteDDLPass`（14 条安全 DDL 放行，含列名撞 DCL 关键词）/`TestDBWriteDDLReject`（16 条越界 DDL 永久拒），`TestWriteOpsSingleSource` 改为断言 DDL 在写词表；`plugins/db-redis` 全量重写为真连（DSN 缺失/不可达/引号/Statements/键名为 `value` 语义） | AGENTS（§4 Library-First）、02（ADR-021~024）、04（§4.1 WriteRequest 表、§9 错误语义、§10 驱动实现要求）、05（§1.2 分类器表重写 + H9 修订说明、§3.5 keyring、§3.1 表）、08（M3 两项验收改写）、09（本条）、10（第三轮验收）、README（能力表）、scripts/acceptance-db.sh（新增） |
| 2026-11-28 | **AGENTS.md 重构为自足契约 + 文档去耦合 + 两处实现缺陷（本轮实测抓出）**：① **AGENTS.md 重写**（用户 review 决议：契约不得是 docs 的镜像）——原文件把 `docs/08 §4`/`docs/02`/`docs/09` 当权威指针，且缺设计理念。新版结构：§1 **设计理念**（KISS/DRY/SOLID/高内聚/低耦合/高扩展/组合优于自研，每条附"本项目含义"与"违反征兆"+ 冲突裁决序 正确>简单>一致>完备）→ §2 分层与依赖方向 → §3 **不变量 I1–I10**（原 H2/H8/H9/T9 等文档编号标识全部改写为语义化不变量，不再引用文档章节）→ §4 **Library-First：不自研任何客户端** → §5 代码品味（薄包装三映射、错误只处理一次、无全局状态、YAGNI、抽象门槛、导出面最小）→ §6 门禁 → §7 变更治理 → §8 语言。**删除**旧 §6.3「自研登记表」——它把自研合法化，与"不要自研任何客户端"冲突；改为 §4.1 客户端定义（理解对方 wire 协议即客户端，手写即拒绝）+ §4.2 判定顺序 + §4.3 **唯一例外并附实测依据**。② **例外依据实测**：新建 `dist/sizeprobe`，只 import `hashicorp/go-plugin` 客户端的空程序 `CGO_ENABLED=0 -s -w` = **10.66MB**，单这一条依赖已越过 I9 的 10MB 门禁本身——故宿主侧 wire 兼容层（复用 yamux + `net/rpc`，仅编码协议常量与流序）是数学上必需，非偏好；并写明退出条件（上游出现无 gRPC 依赖的轻量客户端即整体删除）。③ **README 重写**：补设计理念骨架表（与 AGENTS 对齐、不复制细节）、补齐"安全默认≠能力上限"与"不自研客户端"两条最易误解项、quickstart 改为可照抄跑通的顺序（`init` 先建 home+plugins 目录 → 放插件 → 写配置 → 只读查询 → 策略授权 → 建表/插入/查询），并修正三处事实偏差（体积 5.96→6.05MB、配置样例由数组形态改为规范 `kind:driver` 映射形态、"0600"限定为"非 Windows 平台"）。④ **`loom init` 信封诚实性修复**——配置已存在时仍报 `created:true`（与 `warnings` 自相矛盾，agent 无法判断是否新建）；改为真实反映，且写盘失败时不置 true。⑤ **`loom init` 模板去文档耦合**——生成注释原为「实例定义见 docs/02-architecture.md §4」（把内部文档章节号写进用户产物），改为自描述的字段说明。⑥ **stderr 噪音消除**——每次调用都向 stderr 打印 2~4 行 go-plugin 内部 hclog 调试行（`{"@level":"debug","@message":"plugin address"…}`、`plugin server: accept tcp … use of closed network connection`），对使用者纯噪音；`sdk/plugin.Serve` 挂 `hclog.NewNullLogger()`（只关日志，不动 stdout，握手行仍在 stdout，H8 语义不变）。实测修复后正常路径 stderr **完全为空**。⑦ **未改动但已量化记录**：db-file 单次查询信封内 ~530ms、挂钟 ~1.4s，其中 `journal_mode(WAL)` 每次建连都执行是主要成本；属优化项，另案处理（不擅自改语义）。 | AGENTS（全文件重写）、README（全文件重写）、09（本条）、internal/cli/misc.go、sdk/plugin/serve.go、sdk/go.mod |
| 2026-11-28 | **Round 4 废止宿主授权层（ADR-027/028/029）**：删除 `internal/guard`（分类器/splitter）与 `internal/policy`（写策略），`filepath.go` 提炼为 `internal/pathroot`；删除 `ConnConfig.WriteAllowed`、`WriteRequest.Statements`、`guard.sqlParam`/`guard.dialect`、`READONLY_VIOLATION`/`POLICY_INVALID`、`write-policy.yaml`/`LOOM_WRITE_POLICY`；`db query`/`db write` 退化为结果形态选择器。错误 `message` 改为目标系统原文（宿主 `typesMsg()` 剥离 `<CODE>: ` 前缀，插件去掉名字前缀与 `write failed:` 包装）。manifest 去掉 `guard`，`loom schema` 去掉 `readonly`（授权不是宿主概念）。插件全部去掉 `writeAllowed`：db-file/db-postgres 一次 `Exec` 整串下发（PG 用 simple protocol）、db-redis 官方 go-redis 按行、mq-kafka/file-sftp 无插件内授权拒绝。新增 N16/N17 与 01 §6 授权模型 G1–G5；02 中 7 条 ADR 标注废止 | 00/01/02/03/04/05/06/08/09/10 + docs/README + AGENTS + scripts/acceptance-db.sh；需求 F2/F3/F7/F8/F10/N1/N3/N4/N5/N13/N15（+N16/N17） |
| 2026-11-28 | **Round 4 收尾：错误包装边界 + 空数组归一化点修正（实测抓出）**：① **ADR-028 边界补充**——宿主自身错误此前仍带 `load config failed: ` / `read manifest failed: ` / `open audit store failed: ` / `read audit failed: ` 动宾前缀（`session.go`/`misc.go`/`schema.go`/`status.go`/`plugin.go`/`auditcmd.go` 共 8 处），与"message 只承载错误本身"冲突：这些前缀只表达"失败了"，而 `command`/`instance`/`plugin`/`error.code` 已说明谁、哪一步、哪一类。全部去除；同时明确**保留**两类前缀（判据写入 ADR-028）：指明"哪个 instance / 哪个文件 / 哪个 flag"的定位前缀（`instance "app": missing dsn`、`parse config cfg.yaml: …`、`--timeout invalid: …`）与 `warnings[]` 内前缀（无 code 字段，前缀是唯一定位来源）。② **`config show` 缺配置静默**——`loadConfig` 对 `os.ErrNotExist` 宽容返回空配置（设计如此），但未告知 agent，导致"配置为空"与"配置文件不存在"不可区分；改为成功信封 + `warnings:["config file not found: <path>"]`。③ **ADR-030 归一化点修正（原决策覆盖不全）**——`NormalizeJSON` 原挂 `sdk/client.call`（跨进程解码点），**只覆盖插件结果**；宿主本地构造的结果不经解码，实测 `config show` 返回 `"instances":null`（`config.File.Instances` 为 nil slice），同类风险含 `status`/`schema`/`audit list`。决策上移到**信封写出点** `envelope.normalize`（所有结果唯一汇聚处），`NormalizeJSON` 递归扩展至 struct 字段 / 切片元素 / map value（新增 12 层深度上限防自引用）；原"否决方案 ①（any 需枚举类型）"理由不成立，反射可处理 any。④ **result 构造纪律**——struct 值装进 `any` 后不可寻址，nil 切片补不成 `[]`；`redactConfig` 改为返回 `*configView`，纪律写入 ADR-030。⑤ 新增回归 `TestLocalErrorsNotWrapped`（8 个禁用前缀 + `config show` 必须带 not-found warning）、`TestEnvelopeArraysNeverNull`（本地路径 `config.show`/`status` 不出现 null 数组） | 02（ADR-028 边界表、ADR-030 修订节）、03（§2.2 message 注）、AGENTS（I4 补宿主自身错误）、09（本条）、10（§7 缺陷表 +2）、internal/cli（session/misc/schema/status/plugin/auditcmd/configcmd）、internal/envelope/envelope.go、sdk/types/types.go |
