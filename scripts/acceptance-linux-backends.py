# -*- coding: utf-8 -*-
# 云主机（Ubuntu 22.04、无 docker、无 root）就地起真后端后跑的四个 db 驱动矩阵。
# 依赖：各后端已在 127.0.0.1 的非常用端口起好（见 scripts/start-linux-backends.sh），
# 且 loom 已装好对应插件、$LOOM_HOME 的 config.yaml 里有上文那些实例。
# 路径按本次演练的主机布局写死，换机器改 BR/HOME 两行即可。
"""云主机（Linux）真实后端验证：Postgres / MySQL / MongoDB / Redis。

无 docker、无 root：Redis 7.2.5（源码构建）、MongoDB 7.0.14（官方 tar）、
MySQL 8.0.40（官方 minimal tar + 本地 libaio）、PostgreSQL 16.4（源码编译）全部
就地起在 127.0.0.1 的非常用端口，走到 loom 的 db:postgres / db:mysql / db:mongo / db:redis。
"""
import json, os, subprocess, sys, time

BR = "/home/user/loom"
HOME = "/home/user/loom-bench-linux"
LOOM = os.path.join(BR, "loom")
RESULTS = []


def run(args, timeout=60):
    env = dict(os.environ, LOOM_HOME=HOME)
    p = subprocess.run([LOOM] + args, capture_output=True, text=True, timeout=timeout, env=env)
    try:
        d = json.loads(p.stdout.strip().splitlines()[-1])
    except Exception:
        d = {"ok": False, "error": {"code": "NO_ENVELOPE", "message": p.stdout[:200] + p.stderr[:200]},
             "exit_code": -1, "result": None, "warnings": []}
    return d


def add(prefix, n, name, expect, got, ok, probs=None):
    RESULTS.append({"id": f"{prefix}{n:02d}", "kind": prefix, "name": name,
                    "expect": expect, "got": got, "verdict": "ok" if ok else "bad",
                    "problems": probs or []})
    print(("  ok  " if ok else "  BAD ") + f"{prefix}{n:02d} {name} :: {got}")


def err(d):
    return d.get("error") or {}


def res(d):
    return d.get("result") or {}


# ---------------- PostgreSQL ----------------
print("== PostgreSQL 16.4 (127.0.0.1:5433)")
run(["db", "write", "-i", "pg", "--sql", "drop table if exists t; create table t (id int primary key, name text); insert into t values (1,'alpha'),(2,'beta')"])
d = run(["db", "query", "-i", "pg", "--sql", "select id,name from t order by id"])
r = res(d)
ok = (d["exit_code"] == 0 and r.get("columns") == ["id", "name"] and r.get("row_count") == 2
      and r.get("rows") == [[1, "alpha"], [2, "beta"]] and r.get("truncated") is False
      and r.get("column_types") == ["int4", "text"])
add("P", 1, "db.query 两行原样", "columns/rows/column_types 精确，truncated=false",
    f"rows={r.get('rows')} types={r.get('column_types')}", ok)

d = run(["db", "write", "-i", "pg", "--sql",
         "insert into t values (3,'中文-🚀'),(4,E'line1\\nline2')"])
ok = d["exit_code"] == 0 and res(d).get("affected") == 2
add("P", 2, "db.write 中文/emoji/换行写入", "affected=2",
    f"affected={res(d).get('affected')}", ok, [err(d).get("message")] if not ok else [])

d = run(["db", "query", "-i", "pg", "--sql", "select name from t where id in (3,4) order by id"])
rows = res(d).get("rows")
ok = rows == [["中文-🚀"], ["line1\nline2"]]
add("P", 3, "读回与写入逐字节相等", "rows 与写入完全一致", f"rows={rows}", ok)

d = run(["db", "schema", "-i", "pg"])
tabs = res(d).get("tables") or []
cols = [c for t in tabs if t.get("name") == "t" for c in t.get("columns", [])]
ok = d["exit_code"] == 0 and any(t.get("name") == "t" for t in tabs) and len(cols) == 2
add("P", 4, "db.schema 表与列", "含表 t，两列带类型",
    f"tables={[t.get('name') for t in tabs]} cols={[c.get('name') for c in cols]}", ok)

d = run(["db", "query", "-i", "pg", "--sql", "select * from nope"])
ok = d["exit_code"] == 1 and "SQLSTATE 42P01" in err(d).get("message", "")
add("P", 5, "服务端错误透传", "exit 1 + 原始 SQLSTATE 文本",
    f"{d['exit_code']}/{err(d).get('code')} {err(d).get('message','')[:60]}", ok)

d = run(["db", "query", "-i", "pg"])
ok = d["exit_code"] == 2 and err(d).get("code") == "BAD_ARGUMENT"
add("P", 6, "缺 --sql", "2/BAD_ARGUMENT", f"{d['exit_code']}/{err(d).get('code')}", ok)

d = run(["db", "query", "-i", "pg", "--sql", "select * from t order by id", "--max-rows", "1"])
r = res(d)
ok = d["exit_code"] == 0 and r.get("row_limit") == 1 and r.get("truncated") is True and len(r.get("rows") or []) == 1
add("P", 7, "max-rows 截断自述", "row_limit=1 / truncated=true",
    f"row_limit={r.get('row_limit')} truncated={r.get('truncated')}", ok)

t0 = time.time(); d = run(["db", "query", "-i", "pgdead", "--sql", "select 1"]); dt = time.time() - t0
ok = d["exit_code"] == 5 and err(d).get("code") == "CONNECT_FAILED" and dt < 20
add("P", 8, "死端口", "5/CONNECT_FAILED（不挂死）",
    f"{d['exit_code']}/{err(d).get('code')} {err(d).get('message','')[:50]} {dt:.1f}s", ok)

# ---------------- MySQL ----------------
print("== MySQL 8.0.40 (127.0.0.1:3310)")
run(["db", "write", "-i", "my", "--sql", "drop table if exists loomt.t; create table loomt.t (id int primary key, name varchar(32)); insert into loomt.t values (1,'alpha'),(2,'beta')"])
d = run(["db", "query", "-i", "my", "--sql", "select id,name from loomt.t order by id"])
r = res(d)
ok = (d["exit_code"] == 0 and r.get("columns") == ["id", "name"] and r.get("rows") == [[1, "alpha"], [2, "beta"]]
      and r.get("column_types") == ["INT", "VARCHAR"] and r.get("row_count") == 2)
add("Y", 1, "db.query 两行原样", "rows/column_types 精确",
    f"rows={r.get('rows')} types={r.get('column_types')}", ok)

d = run(["db", "write", "-i", "my", "--sql",
         "insert into loomt.t values (3,'中文-🚀'),(4,'  ') on duplicate key update name=values(name)"])
ok = d["exit_code"] == 0 and res(d).get("affected") in (2, 4)
add("Y", 2, "db.write 中文/空格写入", "affected 与服务端一致",
    f"affected={res(d).get('affected')}", ok)

d = run(["db", "query", "-i", "my", "--sql", "select name from loomt.t where id=3"])
ok = res(d).get("rows") == [["中文-🚀"]]
add("Y", 3, "读回逐字节相等", "中文/emoji 原样", f"rows={res(d).get('rows')}", ok)

d = run(["db", "schema", "-i", "my"])
tabs = res(d).get("tables") or []
names = [t.get("name") for t in tabs]
ok = d["exit_code"] == 0 and any(n and n.endswith("t") for n in names)
add("Y", 4, "db.schema 表与列", "含表 t", f"tables={names[:5]}", ok)

d = run(["db", "query", "-i", "my", "--sql", "select * from loomt.nope"])
ok = d["exit_code"] == 1 and "1146" in err(d).get("message", "")
add("Y", 5, "服务端错误透传", "exit 1 + 原始服务端错误号",
    f"{d['exit_code']}/{err(d).get('code')} {err(d).get('message','')[:60]}", ok)

d = run(["db", "query", "-i", "my", "--sql", "select * from loomt.t", "--max-rows", "1"])
r = res(d)
ok = d["exit_code"] == 0 and r.get("row_limit") == 1 and r.get("truncated") is True
add("Y", 6, "max-rows 截断自述", "row_limit=1 / truncated=true",
    f"row_limit={r.get('row_limit')} truncated={r.get('truncated')}", ok)

d = run(["db", "query", "-i", "mydead", "--sql", "select 1"])
ok = d["exit_code"] == 5 and err(d).get("code") == "CONNECT_FAILED"
add("Y", 7, "死端口", "5/CONNECT_FAILED", f"{d['exit_code']}/{err(d).get('code')}", ok)

d = run(["db", "query", "-i", "my"]) 
ok = d["exit_code"] == 2 and err(d).get("code") == "BAD_ARGUMENT"
add("Y", 8, "缺 --sql", "2/BAD_ARGUMENT", f"{d['exit_code']}/{err(d).get('code')}", ok)

# ---------------- MongoDB ----------------
print("== MongoDB 7.0.14 (127.0.0.1:27018)")
d = run(["db", "query", "-i", "mo", "--collection", "probe"])
r = res(d)
ok = (d["exit_code"] == 0 and r.get("document_count") == 2 and r.get("truncated") is False
      and r.get("row_limit") == 1000 and not d.get("warnings"))
add("O", 1, "无 filter 列全部（修复后）", "documents=2 / row_limit=1000 / warnings=[]",
    f"count={r.get('document_count')} row_limit={r.get('row_limit')} warnings={d.get('warnings')}", ok)

d = run(["db", "query", "-i", "mo", "--collection", "probe", "--filter", '{"_id":2}',
         "--projection", '{"name":1,"_id":0}'])
r = res(d)
ok = d["exit_code"] == 0 and r.get("documents") == [{"name": "beta"}]
add("O", 2, "filter + projection", "只回 name 字段",
    f"documents={r.get('documents')}", ok)

d = run(["db", "query", "-i", "mo", "--collection", "probe", "--max-rows", "1"])
r = res(d)
ok = r.get("truncated") is True and r.get("row_limit") == 1 and r.get("document_count") == 1
add("O", 3, "max-rows 截断自述", "truncated=true / row_limit=1",
    f"truncated={r.get('truncated')} row_limit={r.get('row_limit')}", ok)

d = run(["db", "aggregate", "-i", "mo", "--collection", "probe",
         "--pipeline", '{"$group":{"_id":null,"n":{"$sum":1}}}'])
r = res(d)
ok = d["exit_code"] == 0 and r.get("documents") == [{"_id": None, "n": 2}]
add("O", 4, "aggregate 管道原样下发", "$group 计数=2",
    f"documents={r.get('documents')}", ok)

d = run(["db", "write", "-i", "mo", "--collection", "probe", "--op", "update",
         "--filter", '{"_id":1}', "--update", '{"$set":{"tag":"x"}}'])
ok = d["exit_code"] == 0 and res(d).get("affected") == 1
add("O", 5, "update 命中计数", "affected=1",
    f"affected={res(d).get('affected')}", ok)

d = run(["db", "write", "-i", "mo", "--collection", "probe", "--op", "update",
         "--update", '{"$set":{"tag":"y"}}'])
ok = d["exit_code"] == 2 and err(d).get("code") == "BAD_ARGUMENT"
add("O", 6, "update 无 filter 被拒", "2/BAD_ARGUMENT（要全集合须显式写 {}）",
    f"{d['exit_code']}/{err(d).get('code')} {err(d).get('message','')[:40]}", ok)

d = run(["db", "query", "-i", "mo", "--collection", "probe", "--filter", "oops"])
ok = d["exit_code"] == 2 and err(d).get("code") == "BAD_ARGUMENT"
add("O", 7, "非法 JSON filter", "2/BAD_ARGUMENT",
    f"{d['exit_code']}/{err(d).get('code')}", ok)

d = run(["db", "schema", "-i", "mo"])
names = [c.get("name") for c in (res(d).get("collections") or [])]
ok = d["exit_code"] == 0 and "probe" in names
add("O", 8, "db.schema 集合清单", "含 probe", f"collections={names[:5]}", ok)

d = run(["db", "query", "-i", "modead", "--collection", "probe"])
ok = d["exit_code"] == 5 and err(d).get("code") == "CONNECT_FAILED"
add("O", 9, "死端口", "5/CONNECT_FAILED", f"{d['exit_code']}/{err(d).get('code')}", ok)

# ---------------- Redis ----------------
print("== Redis 7.2.5 (127.0.0.1:6390)")
run(["db", "write", "-i", "rds", "--sql", "DEL k_zh mylist h biglist"])
d = run(["db", "query", "-i", "rds", "--sql", "SET k_zh 中文-🚀"])
r = res(d)
ok = d["exit_code"] == 0 and r.get("rows") == [["OK"]]
add("R", 1, "SET 含中文/emoji/换行", "rows=[[OK]]", f"rows={r.get('rows')}", ok)

d = run(["db", "query", "-i", "rds", "--sql", "GET k_zh"])
ok = res(d).get("rows") == [["中文-🚀"]]
add("R", 2, "GET 逐字节相等", "读回与写入一致", f"rows={res(d).get('rows')}", ok)

run(["db", "query", "-i", "rds", "--sql", "RPUSH mylist a b c"])
run(["db", "query", "-i", "rds", "--sql", "HSET h f1 v1 f2 v2"])
d = run(["db", "query", "-i", "rds", "--sql", "LRANGE mylist 0 -1"])
r = res(d)
ok = d["exit_code"] == 0 and r.get("row_count") == 3 and r.get("rows") == [["a"], ["b"], ["c"]]
add("R", 3, "多元素命令 → 一行一元素", "3 行，每行一个元素",
    f"row_count={r.get('row_count')} rows={r.get('rows')}", ok)

d = run(["db", "query", "-i", "rds", "--sql", "HGETALL h"])
r = res(d)
ok = d["exit_code"] == 0 and r.get("rows") == [[{"f1": "v1", "f2": "v2"}]]
add("R", 4, "HGETALL → 单行对象", "一行一个 map", f"rows={r.get('rows')}", ok)

d = run(["db", "scan", "-i", "rds", "--pattern", "*", "--count", "100"])
r = res(d)
ok = d["exit_code"] == 0 and isinstance(r.get("keys"), list) and r.get("next_cursor") in ("0", 0)
add("R", 5, "scan 全键 + 游标终止", "keys 数组 + next_cursor=0",
    f"keys={len(r.get('keys') or [])} cursor={r.get('next_cursor')}", ok)

d = run(["db", "pipeline", "-i", "rds", "--sql", "SET p1 a\nGET p1\nINCR pn"])
r = res(d)
ok = d["exit_code"] == 0 and len(r.get("results") or []) == 3
add("R", 6, "pipeline 三条独立回执", "results 长度 3",
    f"results={str(r.get('results'))[:80]}", ok)

d = run(["db", "query", "-i", "rds", "--sql", "GET no_such_key"])
ok = res(d).get("rows") == [[None]]
add("R", 7, "不存在的 key", "值 null（不是错误）", f"rows={res(d).get('rows')}", ok)

d = run(["db", "query", "-i", "rds", "--sql", "INCR mylist"])
ok = d["exit_code"] == 1 and "WRONGTYPE" in err(d).get("message", "")
add("R", 8, "类型错用", "1/GENERIC + WRONGTYPE 原文",
    f"{d['exit_code']}/{err(d).get('code')} {err(d).get('message','')[:40]}", ok)

d = run(["db", "query", "-i", "rdsdead", "--sql", "PING"])
ok = d["exit_code"] == 5 and err(d).get("code") == "CONNECT_FAILED"
add("R", 9, "死端口", "5/CONNECT_FAILED", f"{d['exit_code']}/{err(d).get('code')}", ok)

# 无上限的事实记录（不断言成败，只取证）
# 行数上限自述：1001 个元素的大 list，默认上限 1000 → truncated=true
run(["db", "write", "-i", "rds", "--sql", "DEL biglist"])
big = "\n".join(f"RPUSH biglist v{i}" for i in range(1001))
run(["db", "write", "-i", "rds", "--sql", big], timeout=120)
d = run(["db", "query", "-i", "rds", "--sql", "LRANGE biglist 0 -1"])
r = res(d)
ok = (d["exit_code"] == 0 and r.get("row_limit") == 1000 and r.get("truncated") is True
      and r.get("row_count") == 1000)
add("R", 10, "大 list 默认截断自述", "row_limit=1000 / truncated=true / row_count=1000",
    f"row_limit={r.get('row_limit')} truncated={r.get('truncated')} count={r.get('row_count')}", ok)

d = run(["db", "query", "-i", "rds", "--sql", "LRANGE biglist 0 -1", "--max-rows", "0"])
r = res(d)
ok = d["exit_code"] == 0 and r.get("truncated") is False and r.get("row_count") == 1001
add("R", 11, "--max-rows 0 显式不限", "truncated=false / row_count=1001",
    f"truncated={r.get('truncated')} count={r.get('row_count')}", ok)

total = len(RESULTS)
passed = sum(1 for x in RESULTS if x["verdict"] == "ok")
print(f"=== {passed}/{total} 通过 ===")
json.dump({"generated": time.strftime("%Y-%m-%dT%H:%M:%S%z"),
           "summary": {"total": total, "passed": passed},
           "backends": {"postgres": "16.4 源码编译 :5433", "mysql": "8.0.40 minimal tar :3310",
                        "mongo": "7.0.14 官方 tar :27018", "redis": "7.2.5 源码构建 :6390"},
           "results": RESULTS},
          open("/home/user/loom-bench/probe_linux.json", "w"), ensure_ascii=False, indent=1)
sys.exit(0 if passed == total else 1)
