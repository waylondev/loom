# acceptance-pg.ps1 — PostgreSQL 客户端能力完整验收
#
# 用法：$env:NEON_DSN='postgres://...' ; pwsh scripts/acceptance-pg.ps1
# 判据沿用 AGENTS.md §7 门禁口径：能力完整度 / 结果形态 / 错误保真 / 协议恒等 / 边界如实
# 输出：每项 PASS / FAIL / WARN（WARN = 驱动或客户端语义缺失，非宿主缺陷，需如实记录）

$ErrorActionPreference = "Continue"
$LOOM = Join-Path (Split-Path -Parent $PSScriptRoot) "loom.exe"
$INST = "neon"
$TIMEOUT = "60s"

if (-not $env:NEON_DSN) { Write-Output "FAIL  未设置 NEON_DSN"; exit 2 }
if (-not (Test-Path $LOOM)) { Write-Output "FAIL  找不到 loom.exe: $LOOM"; exit 2 }

$script:pass = 0; $script:fail = 0; $script:warn = 0
$script:details = @()

function Run([string[]]$a) {
    $raw = & $LOOM @a 2>$null
    $code = $LASTEXITCODE
    $txt = ($raw | Out-String).Trim()
    $obj = $null
    try { $obj = $txt | ConvertFrom-Json } catch { }
    [pscustomobject]@{ text = $txt; code = $code; obj = $obj }
}

function Q([string]$sql) { Run @("db", "query", "--instance", $INST, "--sql", $sql, "--timeout", $TIMEOUT) }
function W([string]$sql) { Run @("db", "write", "--instance", $INST, "--sql", $sql, "--timeout", $TIMEOUT) }

function Check($name, $cond, $detail) {
    if ($cond) { $script:pass++; Write-Output ("PASS  {0,-42} {1}" -f $name, $detail) }
    else { $script:fail++; Write-Output ("FAIL  {0,-42} {1}" -f $name, $detail) }
}
function Note($name, $detail) { $script:warn++; Write-Output ("WARN  {0,-42} {1}" -f $name, $detail) }

Write-Output "== A 连接与失败语义 =="

$r = Q "SELECT 1 AS n"
Check "A1 基本连通" ($r.obj.ok -and $r.obj.result.rows[0][0] -eq 1) ("exit=" + $r.code)

$r = Q "SELECT version()"
Check "A2 服务端版本" ($r.obj.ok -and $r.obj.result.rows[0][0] -like "PostgreSQL 1*") ($r.obj.result.rows[0][0] -split " on ")[0]

# A3 坏地址：用临时实例指向不可达 host（不改用户配置）
$tmpCfg = Join-Path $env:TEMP "accept-pg-bad.yaml"
@"
version: 1
instances:
  bad:
    plugin: "db:postgres"
    config:
      dsn: "postgres://u:p@127.0.0.1:1/db?sslmode=disable&connect_timeout=3"
"@ | Set-Content $tmpCfg -Encoding utf8
$r = Run @("--config", $tmpCfg, "db", "query", "--instance", "bad", "--sql", "SELECT 1", "--timeout", "30s")
Check "A3 不可达地址可判错误" ((-not $r.obj.ok) -and $r.obj.error.code -ne $null -and $r.code -ne 0) ("code=" + $r.obj.error.code)

# A4 超时：语句执行时间远超 --timeout
$r = Run @("db", "query", "--instance", $INST, "--sql", "SELECT pg_sleep(8)", "--timeout", "3s")
Check "A4 超时可判（pg_sleep 8s / timeout 3s）" ((-not $r.obj.ok) -and $r.obj.error.code -match "TIMEOUT|timeout|CANCEL") ("code=" + $r.obj.error.code + " dur=" + $r.obj.metrics.duration_ms)

Write-Output "== B 完整能力：任意语句原样下发 =="

W "DROP VIEW IF EXISTS v_acct" | Out-Null
W "DROP TABLE IF EXISTS acct CASCADE" | Out-Null
W "DROP TABLE IF EXISTS wide CASCADE" | Out-Null
W "DROP SEQUENCE IF EXISTS s_seq" | Out-Null
W "DROP TYPE IF EXISTS mood" | Out-Null

$r = W @'
CREATE TABLE wide (
  id bigserial PRIMARY KEY,
  name text NOT NULL,
  bal numeric(14,2),
  qty int4,
  ok bool,
  tags text[],
  meta jsonb,
  uid uuid,
  created timestamptz,
  d date,
  iv interval,
  raw bytea,
  mood text
)
'@
Check "B1 DDL 建表（含 12 种类型）" ($r.obj.ok) ("affected=" + $r.obj.result.affected)

$r = W "CREATE UNIQUE INDEX ux_wide_name ON wide(name)"
Check "B2 唯一索引" ($r.obj.ok) ("exit=" + $r.code)

$r = W "CREATE VIEW v_acct AS SELECT id, name, bal FROM wide WHERE bal > 0"
Check "B3 视图" ($r.obj.ok) ("exit=" + $r.code)

$r = W "CREATE SEQUENCE s_seq START 100"
$r2 = Q "SELECT nextval('s_seq') AS v"
Check "B4 序列 + nextval" ($r.obj.ok -and $r2.obj.result.rows[0][0] -eq 100) ("nextval=" + $r2.obj.result.rows[0][0])

$r = W @'
CREATE OR REPLACE FUNCTION f_bump(p_id bigint) RETURNS numeric AS $$
BEGIN
  UPDATE wide SET bal = COALESCE(bal,0) + 1 WHERE id = p_id;
  RETURN 1;
END;
$$ LANGUAGE plpgsql
'@
Check "B5 函数（\$\$ 体内分号）" ($r.obj.ok) ("exit=" + $r.code)

$r = W @'
CREATE OR REPLACE FUNCTION trg_wide() RETURNS trigger AS $$
BEGIN
  NEW.mood := COALESCE(NEW.mood,'touched');
  RETURN NEW;
END;
$$ LANGUAGE plpgsql
'@
$r2 = W "CREATE TRIGGER tg_wide BEFORE INSERT ON wide FOR EACH ROW EXECUTE FUNCTION trg_wide()"
Check "B6 触发器（\$\$ 体 + EXECUTE FUNCTION）" ($r.obj.ok -and $r2.obj.ok) ("exit=" + $r2.code)

$r = W "ALTER TABLE wide ADD COLUMN note text"
$r2 = W "COMMENT ON COLUMN wide.note IS '备注'"
Check "B7 ALTER + COMMENT ON" ($r.obj.ok -and $r2.obj.ok) ("exit=" + $r2.code)

$r = W @'
INSERT INTO wide (name, bal, qty, ok, tags, meta, uid, created, d, iv, raw, mood)
VALUES ('n1', 12.34, 7, true, ARRAY['a','b'], '{"k":1}', '11111111-2222-3333-4444-555555555555', now(), '2026-01-02', '1 day', decode('00ff10','hex'), NULL)
'@
Check "B8 INSERT（含数组/jsonb/uuid/bytea）" ($r.obj.ok) ("affected=" + $r.obj.result.affected)

$r = W "INSERT INTO wide (name) VALUES ('m1'); INSERT INTO wide (name) VALUES ('m2'); UPDATE wide SET qty=1 WHERE name IN ('m1','m2')"
Check "B9 多语句 affected 累加" ($r.obj.result.affected -eq 4) ("affected=" + $r.obj.result.affected)

$r = W "BEGIN; INSERT INTO wide (name) VALUES ('commit_me'); COMMIT"
$r2 = Q "SELECT count(*) AS n FROM wide WHERE name='commit_me'"
Check "B10 显式事务 COMMIT 落盘" ($r.obj.ok -and $r2.obj.result.rows[0][0] -eq 1) ("count=" + $r2.obj.result.rows[0][0])

$r = W "BEGIN; INSERT INTO wide (name) VALUES ('rollback_me'); ROLLBACK"
$r2 = Q "SELECT count(*) AS n FROM wide WHERE name='rollback_me'"
Check "B11 显式事务 ROLLBACK 生效" ($r.obj.ok -and $r2.obj.result.rows[0][0] -eq 0) ("affected=" + $r.obj.result.affected + " 净行=" + $r2.obj.result.rows[0][0])

$r = Q @'
WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c WHERE n < 5)
SELECT n, sum(n) OVER (ORDER BY n) AS running FROM c
'@
Check "B12 CTE 递归 + 窗口函数" ($r.obj.ok -and $r.obj.result.row_count -eq 5) ("rows=" + $r.obj.result.row_count)

$r = W "SET search_path TO public"
Check "B13 SET 会话参数可执行" ($r.obj.ok) ("exit=" + $r.code)

$r = W "ANALYZE wide"
Check "B14 维护语句 ANALYZE" ($r.obj.ok) ("exit=" + $r.code)

$r = W "VACUUM wide"
Check "B15 维护语句 VACUUM" ($r.obj.ok) ("exit=" + $r.code)

$r = W "SELECT f_bump(1)"
Check "B16 函数副作用（UPDATE 生效）" ($r.obj.ok) ("exit=" + $r.code)

$r = W "CREATE TYPE mood AS ENUM ('happy','sad')"
Check "B17 自定义类型 enum" ($r.obj.ok) ("exit=" + $r.code)

$r = W "COPY wide FROM STDIN"
if ($r.obj.ok) { Note "B18 COPY 语句" "意外成功 exit=" + $r.code }
else { Note "B18 COPY 语句" ("驱动/协议不支持: " + $r.obj.error.message) }

Write-Output "== C 结果形态与类型映射 =="

$r = Q "SELECT id,name,bal,qty,ok,tags,meta,uid,created,d,iv,raw,mood FROM wide WHERE name='n1'"
$row = $r.obj.result.rows[0]
Check "C1 columns/rows 形状" ($r.obj.ok -and $r.obj.result.columns.Count -eq 13) ("cols=" + ($r.obj.result.columns -join ","))
Write-Output ("      值形状: id={0} bal={1}({2}) ok={3} tags={4}({5}) meta={6}({7}) uid={8} created={9} raw={10}" -f `
        $row[0], $row[2], $row[2].GetType().Name, $row[4], $row[5], $row[5].GetType().Name, `
    $row[6], $row[6].GetType().Name, $row[7], $row[8], $row[10])

$r = Q "SELECT NULL::text AS a, NULL::int AS b"
Check "C2 NULL 保留为 null" ($null -eq $r.obj.result.rows[0][0] -and $null -eq $r.obj.result.rows[0][1]) ("[" + ($r.obj.result.rows[0] -join ",") + "]")

$r = Q "SELECT 2::int2 AS a, 2::int4 AS b, 2::int8 AS c, 1.5::float8 AS d, 0.1::numeric AS e"
$row = $r.obj.result.rows[0]
Check "C3 数值类型映射" ($row[0] -eq 2 -and $row[4] -eq "0.1") ("int2=" + $row[0] + " int8=" + $row[2] + " float=" + $row[3] + " numeric=" + $row[4] + "(" + $row[4].GetType().Name + ")")

$r = Q "SELECT true AS t, false AS f"
Check "C4 bool 映射" ($r.obj.result.rows[0][0] -eq $true -and $r.obj.result.rows[0][1] -eq $false) ("[" + ($r.obj.result.rows[0] -join ",") + "]")

$r = Q "SELECT '中文 😀 Тест' AS s"
Check "C5 Unicode 保真" ($r.obj.result.rows[0][0] -eq "中文 😀 Тест") ($r.obj.result.rows[0][0])

$r = Q @'
SELECT '{"a":[1,2],"b":"中文"}'::jsonb AS j
'@
$jv = $r.obj.result.rows[0][0]
Check "C6 jsonb 应是结构化 JSON" (($jv -is [System.Management.Automation.PSCustomObject]) -or ($jv -is [hashtable]) -or ($jv -is [System.Collections.IDictionary])) ("shape=" + $jv.GetType().Name + " value=" + $jv)

$r = Q "SELECT '11111111-2222-3333-4444-555555555555'::uuid AS u"
$uv = [string]$r.obj.result.rows[0][0]
Check "C7 uuid 应为字符串" ($uv -eq "11111111-2222-3333-4444-555555555555") ("type=" + $r.obj.result.rows[0][0].GetType().Name + " value=" + $uv)

$r = Q "SELECT '2026-01-02 03:04:05+00'::timestamptz AS t, '2026-01-02'::date AS d, '2 days 03:00:00'::interval AS i"
$iv = $r.obj.result.rows[0][2]
Check "C8 时间类型映射（interval 应为 '2 days 03:00:00' 文本）" (($iv -is [string]) -and ($iv -match "day")) ("ts=" + $r.obj.result.rows[0][0] + " date=" + $r.obj.result.rows[0][1] + " interval=" + $iv + "(" + $iv.GetType().Name + ")")

$r = Q "SELECT ARRAY[1,2,3] AS a, ARRAY['x','y'] AS b"
$av = $r.obj.result.rows[0][0]
Check "C9 数组应为 JSON 数组" ($av -is [System.Array]) ("int[]=" + $av + "(" + $av.GetType().Name + ")")

$r = Q "SELECT decode('00ff10','hex') AS raw"
$v = [string]$r.obj.result.rows[0][0]
$isB64 = $false
try { $isB64 = ([Convert]::FromBase64String($v)).Length -eq 3 } catch { $isB64 = $false }
Check "C10 bytea 应为 base64（不损坏）" $isB64 ("type=" + $r.obj.result.rows[0][0].GetType().Name + " value=[" + $v + "]")

$r = Q "SELECT 1 AS n WHERE false"
Check "C11 空结果集 rows=[]" ($r.obj.ok -and $r.obj.result.rows.Count -eq 0 -and $r.obj.result.row_count -eq 0) ("rows=" + $r.obj.result.rows.Count)

$r = Q "SELECT 1 AS a; SELECT 2 AS b, 3 AS c"
if ($r.obj.ok) { Check "C12 多语句 SELECT 只返回首个结果集（语义需文档化）" ($r.obj.result.columns -join "," -eq "a") ("columns=" + ($r.obj.result.columns -join ",") + " rows=" + $r.obj.result.row_count) }
else { Check "C12 多语句 SELECT" $false ("error=" + $r.obj.error.message) }

Write-Output "== D 自省 =="

$r = Run @("db", "schema", "--instance", $INST, "--timeout", $TIMEOUT)
$width = ($r.obj.result.tables | Where-Object { $_.name -eq "wide" })
$viewT = ($r.obj.result.tables | Where-Object { $_.name -eq "v_acct" })
Check "D1 表列自省（原生类型名）" ($width.columns.Count -eq 14) ("cols=" + $width.columns.Count + " 例=" + $width.columns[2].name + ":" + $width.columns[2].type)
Check "D2 视图出现在自省里" ($viewT -ne $null) ("kind=" + $viewT.kind + " cols=" + $viewT.columns.Count)

Write-Output "== E 错误保真 =="

$r = Q "SELECT * FROM no_such_table_xyz"
Check "E1 未定义表" ((-not $r.obj.ok) -and $r.code -eq 1) ($r.obj.error.message)

$r = W "INSERT INTO wide (name) VALUES (NULL)"
Check "E2 NOT NULL 违约可判" ((-not $r.obj.ok) -and $r.code -eq 1) ($r.obj.error.message)

$r = W "INSERT INTO wide (name) VALUES ('n1')"
Check "E3 唯一键冲突" ((-not $r.obj.ok) -and ($r.obj.error.message -match "23505|duplicate")) ($r.obj.error.message)

$r = Q "SELECT 'abc'::int AS bad"
Check "E4 类型转换错误" ((-not $r.obj.ok) -and ($r.obj.error.message -match "22P02|invalid input syntax")) ($r.obj.error.message)

$r = Q "SELECT no_such_func_xyz()"
Check "E5 未定义函数" ((-not $r.obj.ok) -and ($r.obj.error.message -match "42883|does not exist")) ($r.obj.error.message)

$r = Q "SELEC 1"
Check "E6 语法错误原文" ((-not $r.obj.ok) -and ($r.obj.error.message -match "syntax error|42601|语法错误")) ($r.obj.error.message)
# 注：服务端 lc_messages 可能是中文（本机 Windows 实例即如此），断言不能只认英文原文；
# I4 要的是"服务端原文不被改写"，不是"原文必须是英文"。

Write-Output "== F 协议与边界 =="

$r = Q "SELECT 1 AS n"
$lines = ($r.text -split "`n").Count
Check "F1 stdout 单行信封" ($lines -eq 1) ("lines=" + $lines)

Check "F2 失败时 exit_code 恒等" ($r.code -eq $r.obj.exit_code) ("proc=" + $r.code + " env=" + $r.obj.exit_code)

$bad = Q "SELECT * FROM no_such_table_xyz"
Check "F3 失败带 instance/plugin 定位" ($bad.obj.instance -eq $INST -and $bad.obj.plugin -eq "db-postgres") ("instance=" + $bad.obj.instance + " plugin=" + $bad.obj.plugin)

$r = Run @("db", "query", "--instance", $INST)
Check "F4 缺 --sql 报 BAD_ARGUMENT" ((-not $r.obj.ok) -and $r.obj.error.code -eq "BAD_ARGUMENT") ("code=" + $r.obj.error.code)

$r = Q "SELECT g, repeat('x',200) AS pad FROM generate_series(1,2000) g"
Check "F5 大结果集 2000 行" ($r.obj.ok -and $r.obj.result.row_count -eq 2000) ("rows=" + $r.obj.result.row_count + " 信封字节≈" + $r.text.Length)

$r = Q ("SELECT 1 AS n /*" + ("x" * 20000) + "*/")
Check "F6 超长 SQL（20KB 注释）" ($r.obj.ok) ("exit=" + $r.code + " 语句字节≈" + (20000 + 30))

$jobs = 1..3 | ForEach-Object {
    Start-Job -ScriptBlock {
        param($loom, $inst, $dsn, $i)
        $env:NEON_DSN = $dsn
        $out = & $loom db write --instance $inst --sql "INSERT INTO wide (name) VALUES ('conc_$i')" --timeout 60s 2>$null
        $ok = $false
        try { $ok = ($out | ConvertFrom-Json).ok } catch { }
        [pscustomobject]@{ i = $i; ok = $ok }
    } -ArgumentList $LOOM, $INST, $env:NEON_DSN, $_
}
$null = Wait-Job $jobs -Timeout 120
$res = $jobs | Receive-Job
$jobs | Remove-Job -Force
Check "F7 3 进程并发写" (@($res | Where-Object { $_.ok }).Count -eq 3) ("成功=" + @($res | Where-Object { $_.ok }).Count + "/3")

$r = Q "SELECT current_schema() AS s, current_setting('search_path') AS sp"
if ($env:NEON_DSN -match "-pooler") {
    # 托管池（PgBouncer / Neon -pooler）会把不同客户端复用到同一后端连接，会话状态因此"泄漏"。
    # 这不是 loom 保留了会话，需用直连端点断言。
    Note "F8 会话状态（pooler 端点无法断言）" ("schema=" + $r.obj.result.rows[0][0] + " 说明：-pooler 池化复用后端连接，状态会跨客户端泄漏；直连端点才反映宿主行为")
}
else {
    Check "F8 直连：每请求独立会话（SET 不保留）" ($r.obj.result.rows[0][0] -eq "public") ("schema=" + $r.obj.result.rows[0][0])
}

Write-Output ""
Write-Output ("== 汇总: PASS={0} FAIL={1} WARN={2} ==" -f $script:pass, $script:fail, $script:warn)
if ($script:fail -gt 0) { exit 1 } else { exit 0 }
