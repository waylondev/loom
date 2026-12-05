#!/usr/bin/env python3
"""Redis Cluster「拓扑会变」验收：主从切换、槽迁移中的 ASK、迁移后的全量一致性。

loom 只当被测客户端（每次调用都是独立进程，不缓存拓扑）；控制面用 redis-cli 直接操纵集群。
所以这里验的是「客户端跟不跟得上真实拓扑变化」，而不是「loom 会不会自己管集群」。

前置：
  1. bash scripts/redis-cluster-lab.sh    # 3 主 3 从，7000-7005
  2. LOOM_HOME 里有两个实例：
       rc      —— cluster: "true" + 六个地址的 DSN（集群客户端）
       rc_old  —— 只给 127.0.0.1:7000 的单机实例（用来证明「漏配 cluster」只看到 MOVED）

用法：
  REDIS_CLI=~/redissrc/redis-7.2.5/src/redis-cli LOOM_BIN=./dist/loom \
    LOOM_HOME=~/loom-home-redis REDIS_PID_DIR=~/rediscluster-lab \
    python3 scripts/acceptance-redis-topology.py

  额外环境变量：
    REDIS_SEED_PORT   入口端口（默认 7000），与 lab 脚本的 PORTS 首项一致
    REDIS_SLAVES      期望的从节点数（默认 3）
    REDIS_PID_DIR     各节点目录（lab 脚本的 CLUSTER_DIR）；设了才会跑「kill 主节点」那一节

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
SLAVES = int(os.environ.get("REDIS_SLAVES", "3"))

env = dict(os.environ, LOOM_HOME=LOOM_HOME)
fails = []


def rc(port, *args):
    return subprocess.run([CLI, "-p", str(port), *args],
                          capture_output=True, text=True).stdout.strip()


def loom(*args):
    out = subprocess.run([LOOM, *args], capture_output=True, text=True, env=env)
    return json.loads(out.stdout)


def check(name, cond, detail=""):
    print(("PASS " if cond else "FAIL ") + name + (("  " + detail) if detail else ""))
    if not cond:
        fails.append(name)


def nodes(port=SEED):
    """CLUSTER NODES → [{port, flags, master_id, slots}]"""
    out = []
    for line in rc(port, "cluster", "nodes").splitlines():
        f = line.split()
        if len(f) < 8:
            continue
        out.append({
            "id": f[0],
            "port": int(f[1].split("@")[0].split(":")[1]),
            "flags": f[2],
            "master_id": f[3],
            "slots": f[8:],
        })
    return out


def masters():
    return sorted(n["port"] for n in nodes() if "master" in n["flags"] and "fail" not in n["flags"])


def owner_of(slot):
    for n in nodes():
        if "master" not in n["flags"] or "fail" in n["flags"]:
            continue
        for tok in n["slots"]:
            if tok.startswith("["):
                continue  # 迁移中的 slot 标记为 [N->-id]
            lo, _, hi = tok.partition("-")
            if int(lo) <= slot <= int(hi or lo):
                return n["port"]
    return None


def scan_all():
    keys, node, cursor = set(), 0, 0
    for _ in range(500):
        d = loom("db", "scan", "--instance", "rc", "--node", str(node),
                 "--cursor", str(cursor), "--count", "100")
        if not d["ok"]:
            return None, d["error"]
        r = d["result"]
        keys.update(r["keys"])
        cursor = r["cursor"]
        if r["done"]:
            break
        if cursor == 0:
            node += 1
    return keys, None


def phase(title):
    print("\n=== " + title)


# ---------------------------------------------------------------- 0. 基线
phase("0. 基线与拓扑")
check("3 个主节点", len(masters()) == 3, str(masters()))
check("从节点数 = %d" % SLAVES,
      sum(1 for n in nodes() if "slave" in n["flags"]) == SLAVES)
d = loom("db", "write", "--instance", "rc", "--sql", "SET base k")
check("集群可写", d["ok"], json.dumps(d.get("error"), ensure_ascii=False))

# ---------------------------------------------------------------- 1. 主从切换
phase("1. 主从切换（CLUSTER FAILOVER，原主仍在线）")
old = masters()[0]
oldid = [n["id"] for n in nodes() if n["port"] == old][0]
replicas = [n["port"] for n in nodes() if "slave" in n["flags"] and n["master_id"] == oldid]
check("找到 %d 的从节点" % old, bool(replicas), str(replicas))
if replicas:
    replica = replicas[0]
    print("  " + rc(replica, "cluster", "failover"))
    now = masters()
    for _ in range(30):
        time.sleep(1)
        now = masters()
        if replica in now and old not in now:
            break
    check("从 %d 升主、原主 %d 降从" % (replica, old), replica in now and old not in now, str(now))
    d = loom("db", "query", "--instance", "rc", "--sql", "GET base")
    check("切换后仍读得到", d["ok"] and d["result"]["rows"][0][0] == "k",
          json.dumps(d.get("error"), ensure_ascii=False))
    d = loom("db", "write", "--instance", "rc", "--sql", "SET after-failover 1")
    check("切换后仍写得进", d["ok"], json.dumps(d.get("error"), ensure_ascii=False))
    d = loom("db", "scan", "--instance", "rc", "--node", "0", "--count", "10")
    check("db.scan 仍按 3 个分片枚举", d["ok"] and d["result"]["nodes"] == 3,
          str(d["result"]["nodes"]) if d["ok"] else json.dumps(d["error"], ensure_ascii=False))
    d = loom("db", "query", "--instance", "rc_old", "--sql", "GET base")
    check("直连降级节点 → MOVED 原文（不装饰）",
          (not d["ok"]) and "MOVED" in d["error"]["message"],
          d["error"]["message"] if not d["ok"] else "ok=true")

# ---------------------------------------------------------------- 2. 槽迁移与 ASK
phase("2. 槽迁移中的 ASK 重定向")
for k in ("{mig}a", "{mig}b"):
    d = loom("db", "write", "--instance", "rc", "--sql", "SET " + k + " mv")
    check("准备同槽键 " + k, d["ok"], json.dumps(d.get("error"), ensure_ascii=False))
slot = int(rc(SEED, "cluster", "keyslot", "{mig}a"))
src = owner_of(slot)
dst = [m for m in masters() if m != src][0]
print("  slot=%d src=%d dst=%d" % (slot, src, dst))
srcid = [n["id"] for n in nodes() if n["port"] == src][0]
dstid = [n["id"] for n in nodes() if n["port"] == dst][0]
print("  " + rc(dst, "cluster", "setslot", str(slot), "importing", srcid))
print("  " + rc(src, "cluster", "setslot", str(slot), "migrating", dstid))
print("  " + rc(src, "migrate", "127.0.0.1", str(dst), "{mig}a", "0", "5000"))
raw = rc(src, "get", "{mig}a")
check("源节点对已迁走的键回 ASK", raw.startswith("ASK"), raw.replace("\n", " "))
d = loom("db", "query", "--instance", "rc", "--sql", "GET {mig}a")
check("loom 跟随 ASK 读到已迁走的键", d["ok"] and d["result"]["rows"][0][0] == "mv",
      json.dumps(d.get("error"), ensure_ascii=False))
d = loom("db", "query", "--instance", "rc", "--sql", "GET {mig}b")
check("同槽未迁走的键仍由源节点服务", d["ok"] and d["result"]["rows"][0][0] == "mv",
      json.dumps(d.get("error"), ensure_ascii=False))
# 迁移窗口内同槽多键会被服务端拒绝（多个 key 正在 rehash）：成功或多键原文透出，二者皆可，
# 不允许被包装成「键不存在」之类自造错误。
d = loom("db", "query", "--instance", "rc", "--sql", "MGET {mig}a {mig}b")
msg = "" if d["ok"] else d["error"]["message"]
check("迁移窗口内同槽 MGET：成功或 TRYAGAIN/MOVED 原文",
      d["ok"] or "TRYAGAIN" in msg or "MOVED" in msg, msg)
print("  " + rc(src, "migrate", "127.0.0.1", str(dst), "{mig}b", "0", "5000"))
left = rc(src, "cluster", "countkeysinslot", str(slot))
check("槽内已无残留键（先搬完再改归属）", left == "0", left)
for p in masters():
    rc(p, "cluster", "setslot", str(slot), "node", dstid)
time.sleep(2)
check("槽归属已切到 %d" % dst, owner_of(slot) == dst, str(owner_of(slot)))
for k in ("{mig}a", "{mig}b"):
    d = loom("db", "query", "--instance", "rc", "--sql", "GET " + k)
    check("迁移完成后 " + k + " 可读", d["ok"] and d["result"]["rows"][0][0] == "mv",
          json.dumps(d.get("error"), ensure_ascii=False))

# ---------------------------------------------------------------- 3. 全量一致性
phase("3. 全量遍历与 dbsize 对账")
keys, err = scan_all()
check("db.scan 扫完不报错", err is None, json.dumps(err, ensure_ascii=False))
if keys is not None:
    total = sum(int(rc(p, "dbsize")) for p in masters())
    check("扫到的键数 == 各主节点 dbsize 之和", len(keys) == total,
          "scan=%d dbsize=%d" % (len(keys), total))
    d = loom("db", "schema", "--instance", "rc")
    names = sorted(x["name"] for x in d["result"]["tables"]) if d["ok"] else []
    check("db.schema 与 db.scan 键集合一致", d["ok"] and sorted(keys) == names,
          "%d vs %d" % (len(names), len(keys)) if d["ok"] else json.dumps(d["error"], ensure_ascii=False))

# ---------------------------------------------------------------- 4. 硬故障
phase("4. 硬故障：kill 掉主节点后的自动切主")
pid_dir = os.environ.get("REDIS_PID_DIR")
if not pid_dir:
    print("  SKIP（未设 REDIS_PID_DIR，lab 脚本的 CLUSTER_DIR 就是它）")
else:
    # 挑一个还带从节点的主，杀掉它的进程（不是 CLUSTER FAILOVER，是进程消失）
    victim = None
    for m in masters():
        mid = [n["id"] for n in nodes() if n["port"] == m][0]
        if any("slave" in n["flags"] and n["master_id"] == mid for n in nodes()):
            victim = m
            break
    check("找到可杀的主节点", victim is not None, str(victim))
    if victim:
        pidfile = os.path.join(pid_dir, str(victim), "redis.pid")
        pid = int(open(pidfile).read().strip())
        os.kill(pid, 9)
        print("  kill -9 %d (port %d)" % (pid, victim))
        t0 = time.time()
        while time.time() - t0 < 40:
            time.sleep(1)
            if victim not in masters() and len(masters()) == 3:
                break
        check("从节点在 40s 内接管（耗时 %.0fs）" % (time.time() - t0),
              victim not in masters() and len(masters()) == 3, str(masters()))
        d = loom("db", "write", "--instance", "rc", "--sql", "SET after-kill 1")
        check("切主后仍写得进", d["ok"], json.dumps(d.get("error"), ensure_ascii=False))
        d = loom("db", "query", "--instance", "rc", "--sql", "GET after-kill")
        check("切主后仍读得到", d["ok"] and d["result"]["rows"][0][0] == "1",
              json.dumps(d.get("error"), ensure_ascii=False))
        d = loom("db", "scan", "--instance", "rc", "--node", "0", "--count", "10")
        check("db.scan 仍按 3 个分片枚举", d["ok"] and d["result"]["nodes"] == 3,
              str(d["result"]["nodes"]) if d["ok"] else json.dumps(d["error"], ensure_ascii=False))
        keys, err = scan_all()
        check("db.scan 全量仍能扫完", err is None, json.dumps(err, ensure_ascii=False))
        if keys is not None:
            total = sum(int(rc(m, "dbsize")) for m in masters())
            check("扫到的键数 == 各主节点 dbsize 之和", len(keys) == total,
                  "scan=%d dbsize=%d" % (len(keys), total))

print("\n=== 汇总：%d 项失败" % len(fails))
for f in fails:
    print("  FAIL " + f)
sys.exit(1 if fails else 0)
