#!/usr/bin/env python3
"""Redis Cluster「双向 TLS（客户端证书）+ TLS 下的故障转移 + 翻页游标」验收。

只测 loom 这一侧的三件事，不测 Redis 怎么实现 TLS：
  1. tls_cert/tls_key 成对给出时能过 `tls-auth-clients yes` 的服务端；
  2. 不给证书 / 只给一半 / 不给 CA 三种错法都要可判（错误码 + 目标系统原文）；
  3. 集群在 TLS 下主节点硬挂之后，loom 靠一次调用内的拓扑重取恢复，期间错误可判；
  4. db.scan 的 next_node/next_cursor 回填即可翻完全库（不需要调用方自己推导换片）。

前置（实验室）：
  REDIS_SRC=~/redissrc/redis-7.2.5/src CLUSTER_DIR=~/rctls-mtls \
    PORTS="7600 7601 7602 7603 7604 7605" REPLICAS=1 MTLS=1 \
    bash scripts/redis-cluster-tls-lab.sh
前置（LOOM_HOME 实例）：
  rmt        客户端证书齐备
  rmt_nocert 只有 tls_ca
  rmt_half   只有 tls_cert
  rmt_noca   有证书、无 CA

用法：
  REDIS_CLI=~/redissrc/redis-7.2.5/src/redis-cli LOOM_BIN=./dist/loom \
    LOOM_HOME=~/loom-home-mtls TLS_DIR=~/rctls-mtls/certs REDIS_SEED_PORT=7600 \
    REDIS_PID_DIR=~/rctls-mtls python3 scripts/acceptance-redis-mtls.py
退出码：0 全通过；1 有用例失败。
"""
import json
import os
import subprocess
import sys
import time

LOOM = os.environ.get("LOOM_BIN", "./dist/loom")
LOOM_HOME = os.environ["LOOM_HOME"]
CLI = os.environ.get("REDIS_CLI", "redis-cli")
CERT_DIR = os.environ.get("TLS_DIR", os.path.expanduser("~/rctls-mtls/certs"))
SEED = int(os.environ.get("REDIS_SEED_PORT", "7600"))
PID_DIR = os.environ.get("REDIS_PID_DIR", os.path.dirname(CERT_DIR))
KILL_TIMEOUT = float(os.environ.get("FAILOVER_TIMEOUT", "40"))

env = dict(os.environ, LOOM_HOME=LOOM_HOME)
fails = []

CA = os.path.join(CERT_DIR, "ca.crt")
CC = os.path.join(CERT_DIR, "client.crt")
CK = os.path.join(CERT_DIR, "client.key")


def loom(*args):
    p = subprocess.run([LOOM, *args], capture_output=True, text=True, env=env)
    return json.loads(p.stdout), p.returncode


def rc(*args):
    p = subprocess.run([CLI, "--tls", "--cacert", CA, "--cert", CC, "--key", CK, *args],
                       capture_output=True, text=True)
    return p.stdout.strip()


def check(name, cond, detail=""):
    print(("PASS " if cond else "FAIL ") + name + (("  " + detail) if detail else ""))
    if not cond:
        fails.append(name)


def phase(t):
    print("\n=== " + t)


def err(d):
    return json.dumps(d.get("error"), ensure_ascii=False)


# ------------------------------------------------------------- 0. mTLS 正常路径
phase("0. mTLS：带客户端证书的读写")
d, code = loom("db", "query", "--instance", "rmt", "--sql", "PING")
check("PING 成功（服务端要求客户端证书）", d["ok"] and code == 0, err(d))
d, code = loom("db", "write", "--instance", "rmt", "--sql", "SET mtls:accept 1")
check("写成功", d["ok"] and code == 0, err(d))
d, _ = loom("db", "query", "--instance", "rmt", "--sql", "GET mtls:accept")
check("读回一致", d["ok"] and d["result"]["rows"][0][0] == "1", err(d))
d, _ = loom("db", "query", "--instance", "rmt", "--sql", "GET mtls:accept")
check("两次调用都成功（CLI 无隐藏状态，每次新建连接）", d["ok"] and d["result"]["rows"][0][0] == "1", err(d))

# ------------------------------------------------------------- 1. 错误形态
phase("1. 三种错法都要可判")
d, code = loom("db", "query", "--instance", "rmt_nocert", "--sql", "PING")
msg = (d["error"] or {}).get("message", "")
check("不给客户端证书 → exit 5 / CONNECT_FAILED", code == 5 and d["error"]["code"] == "CONNECT_FAILED", str(code))
check("原文来自 TLS 握手（certificate required）", "certificate required" in msg, msg)
check("没有把握手失败伪装成空结果", d["result"] is None)

d, code = loom("db", "query", "--instance", "rmt_half", "--sql", "PING")
msg = (d["error"] or {}).get("message", "")
check("只给 tls_cert → exit 2 / BAD_ARGUMENT", code == 2 and d["error"]["code"] == "BAD_ARGUMENT", str(code))
check("报错点名缺 tls_key，不猜另一半", "tls_key" in msg, msg)

d, code = loom("db", "query", "--instance", "rmt_noca", "--sql", "PING")
msg = (d["error"] or {}).get("message", "")
check("有证书不信任 CA → exit 5 / CONNECT_FAILED", code == 5 and d["error"]["code"] == "CONNECT_FAILED", str(code))
check("原文是 x509 unknown authority", "x509" in msg and "unknown authority" in msg, msg)

# ------------------------------------------------------------- 2. 翻页契约
phase("2. db.scan 的 next_node/next_cursor 回填即可翻完")
for i in range(1, 7):
    loom("db", "write", "--instance", "rmt", "--sql", "SET mtscan:%d v%d" % (i, i))

seen, calls = [], 0
node, cursor = 0, 0
while calls < 60:
    d, _ = loom("db", "scan", "--instance", "rmt", "--node", str(node),
                "--cursor", str(cursor), "--count", "10")
    if not d["ok"]:
        check("db.scan 调用成功", False, err(d))
        break
    r = d["result"]
    calls += 1
    seen += r["keys"]
    node, cursor = r["next_node"], r["next_cursor"]
    if r["done"]:
        break
check("翻页在有限次内结束（next_* 可回填）", calls < 60, "calls=%d" % calls)
check("分片数 == 3", r["nodes"] == 3, str(r["nodes"]))
check("键无重复", len(seen) == len(set(seen)), "keys=%d unique=%d" % (len(seen), len(set(seen))))
check("扫到的键里包含刚写的 6 个", all("mtscan:%d" % i in seen for i in range(1, 7)),
      str(sorted(seen))[:120])

d, _ = loom("db", "schema", "--instance", "rmt")
schema_keys = {t["name"] for t in d["result"]["tables"]} if d["ok"] else set()
check("db.schema（逐分片 KEYS）与 db.scan 键集一致", schema_keys == set(seen),
      "schema=%d scan=%d" % (len(schema_keys), len(set(seen))))

# ------------------------------------------------------------- 3. TLS 下的故障转移
phase("3. TLS 集群：kill -9 主节点后一次调用内的拓扑重取")
key = "mtls:accept"
slot = int(rc("-p", str(SEED), "cluster", "keyslot", key))
owner = None
masters = {}
for line in rc("-p", str(SEED), "cluster", "nodes").splitlines():
    f = line.split()
    if len(f) < 9:
        continue
    addr, flags, slots = f[1].split("@")[0], f[2], f[8]
    if "master" not in flags or slots in ("", "-"):
        continue
    lo, _, hi = slots.partition("-")
    lo_i, hi_i = int(lo), int(hi or lo)
    masters[addr] = (lo_i, hi_i)
    if lo_i <= slot <= hi_i:
        owner = addr
check("找到该键所属主节点", owner is not None, "slot=%d owner=%s" % (slot, owner))

if owner:
    port = owner.rsplit(":", 1)[1]
    pidfile = os.path.join(PID_DIR, port, "redis.pid")
    try:
        pid = int(open(pidfile).read().strip())
        os.kill(pid, 9)
        check("已经 kill -9 主节点 %s" % owner, True, "pid=%d" % pid)
    except Exception as e:  # noqa: BLE001 - 记下真实原因即可
        check("已经 kill -9 主节点 %s" % owner, False, repr(e))

    t0 = time.time()
    recovered, errs = None, []
    while time.time() - t0 < KILL_TIMEOUT:
        d, _ = loom("db", "query", "--instance", "rmt", "--sql", "GET " + key)
        if d["ok"]:
            recovered = time.time() - t0
            value = d["result"]["rows"][0][0]
            break
        errs.append(((d["error"] or {}).get("code"), (d["error"] or {}).get("message", "")[:80]))
        time.sleep(1)
    check("故障后能在 %.0fs 内恢复" % KILL_TIMEOUT, recovered is not None,
          "%.1fs" % recovered if recovered is not None else str(errs[-3:]))
    if recovered is not None:
        check("恢复后读到原值（切换发生在从节点）", value == "1", repr(value))
        check("恢复耗时符合集群切换量级（5–30s）", 5 <= recovered <= 30, "%.1fs" % recovered)
    check("窗口期的错误全部是可判类别", all(c in ("CONNECT_FAILED", "TIMEOUT") for c, _ in errs),
          str({c for c, _ in errs}))
    if errs:
        check("窗口期错误是驱动原文（连接被拒），不是自造提示",
              any("connection refused" in m or "connect:" in m for _, m in errs), errs[0][1])

print("\n=== 汇总：%d 项失败" % len(fails))
for f in fails:
    print("  FAIL " + f)
sys.exit(1 if fails else 0)
