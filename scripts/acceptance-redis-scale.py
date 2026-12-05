#!/usr/bin/env python3
"""Redis 规模与「全挂」验收：大库 db.schema 的耗时/口径，以及整个集群不可用时的错误形态。

比拓扑验收更偏「在真实体量下还成立吗」，因此不设耗时阈值（阈值会变成自造规则），只对账口径；
耗时与输出字节打印出来给人和 agent 自己判断。

前置：
  1. bash scripts/redis-cluster-lab.sh          # 3 主 3 从
  2. python3 scripts/redis-cluster-load.py 300000
  3. LOOM_HOME 里有两个实例：
       rc —— cluster: "true" + 六个地址（集群）
       rs —— 单机实例（另一个 redis-server，用来对照「单机同口径」）
退出码：0 全通过；1 有用例失败。
"""
import json
import os
import subprocess
import sys
import time

CLI = os.environ.get("REDIS_CLI", "redis-cli")
LOOM = os.environ.get("LOOM_BIN", "./dist/loom")
LOOM_HOME = os.environ["LOOM_HOME"]
SEED = int(os.environ.get("REDIS_SEED_PORT", "7000"))
PID_DIR = os.environ.get("REDIS_PID_DIR")
WANT = int(os.environ.get("REDIS_KEYS", "300000"))

env = dict(os.environ, LOOM_HOME=LOOM_HOME)
fails = []


def rc(port, *args):
    return subprocess.run([CLI, "-p", str(port), *args],
                          capture_output=True, text=True).stdout.strip()


def loom(*args):
    t = time.time()
    p = subprocess.run([LOOM, *args], capture_output=True, text=True, env=env)
    return time.time() - t, json.loads(p.stdout), len(p.stdout)


def check(name, cond, detail=""):
    print(("PASS " if cond else "FAIL ") + name + (("  " + detail) if detail else ""))
    if not cond:
        fails.append(name)


def masters():
    out = []
    for line in rc(SEED, "cluster", "nodes").splitlines():
        f = line.split()
        if len(f) >= 9 and "master" in f[2] and "fail" not in f[2]:
            out.append(int(f[1].split("@")[0].split(":")[1]))
    return sorted(out)


def phase(title):
    print("\n=== " + title)


# ------------------------------------------------------------ 0. 数据规模
phase("0. 数据规模")
ms = masters()
dbsize = sum(int(rc(p, "dbsize")) for p in ms)
check("集群 %d 个主，dbsize 合计 = %d（灌库脚本口径）" % (len(ms), WANT),
      dbsize >= WANT, "dbsize=%d" % dbsize)

# ------------------------------------------------------------ 1. db.schema 大库
phase("1. db.schema 在 %d 键上的耗时与口径" % dbsize)
dt, d, out = loom("db", "schema", "--instance", "rc")
rows = len(d["result"]["tables"]) if d["ok"] else -1
print("  cluster  wall=%.2fs plugin=%sms stdout=%.1fMB rows=%d"
      % (dt, d["metrics"]["duration_ms"], out / 1048576, rows))
check("集群 db.schema 成功且行数 == dbsize 之和", d["ok"] and rows == dbsize,
      "%d vs %d" % (rows, dbsize))

rs_port = os.environ.get("STANDALONE_PORT")
rs_db = rc(int(rs_port), "dbsize") if rs_port else None
if rs_db is not None:
    dt, d2, out2 = loom("db", "schema", "--instance", "rs")
    rows2 = len(d2["result"]["tables"]) if d2["ok"] else -1
    print("  standalone(port %s) wall=%.2fs plugin=%sms stdout=%.1fMB rows=%d"
          % (rs_port, dt, d2["metrics"]["duration_ms"], out2 / 1048576, rows2))
    check("单机 db.schema 行数 == dbsize", d2["ok"] and rows2 == int(rs_db),
          "%d vs %s" % (rows2, rs_db))

# ------------------------------------------------------------ 2. db.scan 全量
phase("2. db.scan 全量遍历（count=1000）")
t0 = time.time()
keys, node, cursor, calls = set(), 0, 0, 0
err = None
while calls < 5000:
    dt, d, _ = loom("db", "scan", "--instance", "rc", "--node", str(node),
                    "--cursor", str(cursor), "--count", "1000")
    calls += 1
    if not d["ok"]:
        err = d["error"]
        break
    r = d["result"]
    keys.update(r["keys"])
    cursor = r["cursor"]
    if r["done"]:
        break
    if cursor == 0:
        node += 1
check("db.scan 扫完不报错", err is None, json.dumps(err, ensure_ascii=False))
print("  calls=%d keys=%d wall=%.1fs avg=%.3fs/call" % (calls, len(keys), time.time() - t0, (time.time() - t0) / calls))
check("扫到的键数 == dbsize 之和（无重无漏）", len(keys) == dbsize, "%d vs %d" % (len(keys), dbsize))

# ------------------------------------------------------------ 3. 全挂
phase("3. 全集群不可用（kill 所有节点）")
if not PID_DIR:
    print("  SKIP（未设 REDIS_PID_DIR）")
else:
    import glob
    for pf in glob.glob(os.path.join(PID_DIR, "*", "redis.pid")):
        try:
            os.kill(int(open(pf).read().strip()), 9)
        except (ProcessLookupError, ValueError):
            pass
    time.sleep(1)
    dt, d, _ = loom("db", "query", "--instance", "rc", "--sql", "GET c:1")
    msg = d["error"]["message"] if d["error"] else ""
    print("  wall=%.2fs exit=%d code=%s msg=%r" % (dt, d["exit_code"], d["error"]["code"] if d["error"] else None, msg))
    check("全挂时 exit_code=5 / CONNECT_FAILED", d["exit_code"] == 5 and not d["ok"]
          and d["error"]["code"] == "CONNECT_FAILED", d["error"]["code"] if d["error"] else "ok")
    check("错误是驱动原文（dial tcp … connection refused），不是自造提示",
          "dial tcp" in msg and "connection refused" in msg, msg)
    check("没有把「连不上」伪装成空结果", d["result"] is None, json.dumps(d["result"]))
    print("  恢复：bash scripts/redis-cluster-lab.sh")

print("\n=== 汇总：%d 项失败" % len(fails))
for f in fails:
    print("  FAIL " + f)
sys.exit(1 if fails else 0)
