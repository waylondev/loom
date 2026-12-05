#!/usr/bin/env python3
"""Redis Cluster「传输加密 + 账号授权」验收：TLS 握手、CA 校验失败原文、ACL 读权限与拒绝形态。

不测 Redis 自身怎么实现 TLS/ACL（那是目标系统的事），只测两件：
  1. loom 能不能用 rediss:// + 集群连上，并在证书不被信任时把原文透出来；
  2. 授权边界是不是由 Redis 决定、失败是否可判（AUTHORIZATION_FAILED）。

前置：
  bash scripts/redis-cluster-tls-lab.sh        # 3 主 TLS + ACL 账号
前置（LOOM_HOME 实例）：
  rct        默认用户，rediss:// 三地址 + cluster: "true" + tls_ca
  rct_noca   同上但**不给** tls_ca（应失败）
  rct_skip   同上但 tls: "skip-verify"（应成功）
  rct_ro     loomro/ro-pass（+@read +cluster +ping），写应被拒
  rct_ro_min loomro-min/ro-pass（+@read），连不上（集群握手命令无权限）

用法：
  REDIS_CLI=~/redissrc/redis-7.2.5/src/redis-cli LOOM_BIN=./dist/loom \
    LOOM_HOME=~/loom-home-rctls python3 scripts/acceptance-redis-tls-acl.py
退出码：0 全通过；1 有用例失败。
"""
import json
import os
import subprocess
import sys

LOOM = os.environ.get("LOOM_BIN", "./dist/loom")
LOOM_HOME = os.environ["LOOM_HOME"]
CLI = os.environ.get("REDIS_CLI", "redis-cli")
CERT_DIR = os.environ.get("TLS_DIR", os.path.expanduser("~/rediscluster-tls/certs"))
SEED = int(os.environ.get("REDIS_SEED_PORT", "7300"))

env = dict(os.environ, LOOM_HOME=LOOM_HOME)
fails = []


def loom(*args):
    p = subprocess.run([LOOM, *args], capture_output=True, text=True, env=env)
    return json.loads(p.stdout), p.returncode


def rc(*args):
    return subprocess.run([CLI, "--tls", "--cacert", os.path.join(CERT_DIR, "ca.crt"), *args],
                          capture_output=True, text=True).stdout.strip()


def check(name, cond, detail=""):
    print(("PASS " if cond else "FAIL ") + name + (("  " + detail) if detail else ""))
    if not cond:
        fails.append(name)


def phase(t):
    print("\n=== " + t)


# ------------------------------------------------------------- 0. TLS 正常路径
phase("0. TLS 集群：正常路径")
d, code = loom("db", "query", "--instance", "rct", "--sql", "SET tls 1")
check("rediss:// + tls_ca 能写", d["ok"] and d["exit_code"] == 0,
      json.dumps(d.get("error"), ensure_ascii=False))
d, _ = loom("db", "query", "--instance", "rct", "--sql", "GET tls")
check("读回一致", d["ok"] and d["result"]["rows"][0][0] == "1", json.dumps(d.get("error"), ensure_ascii=False))
d, _ = loom("db", "scan", "--instance", "rct", "--node", "0", "--count", "10")
check("TLS 集群 db.scan 仍按 3 个分片枚举", d["ok"] and d["result"]["nodes"] == 3,
      str(d["result"]["nodes"]) if d["ok"] else json.dumps(d.get("error"), ensure_ascii=False))

# ------------------------------------------------------------- 1. 证书校验失败
phase("1. 证书不被信任时的原文")
d, code = loom("db", "query", "--instance", "rct_noca", "--sql", "GET tls")
msg = d["error"]["message"] if d["error"] else ""
check("不给 tls_ca → exit 5 / CONNECT_FAILED", code == 5 and d["error"]["code"] == "CONNECT_FAILED", str(code))
check("错误是 x509 原文，不是自造提示",
      "x509" in msg and "certificate signed by unknown authority" in msg, msg)
check("没有把「连不上」伪装成空结果", d["result"] is None)

# ------------------------------------------------------------- 2. skip-verify
phase("2. tls: skip-verify")
d, code = loom("db", "query", "--instance", "rct_skip", "--sql", "GET tls")
check("skip-verify 能连上（明确选择的不校验）", d["ok"] and d["result"]["rows"][0][0] == "1",
      json.dumps(d.get("error"), ensure_ascii=False))

# ------------------------------------------------------------- 3. ACL 读账号
phase("3. ACL：只读账号能读、写被拒")
d, _ = loom("db", "query", "--instance", "rct_ro", "--sql", "GET tls")
check("只读账号读得到", d["ok"] and d["result"]["rows"][0][0] == "1", json.dumps(d.get("error"), ensure_ascii=False))
d, _ = loom("db", "scan", "--instance", "rct_ro", "--node", "0", "--count", "10")
check("只读账号 db.scan 可用", d["ok"], json.dumps(d.get("error"), ensure_ascii=False))
d, code = loom("db", "query", "--instance", "rct_ro", "--sql", "SET tls 2")
msg = d["error"]["message"] if d["error"] else ""
check("写被拒 → exit 7 / AUTHORIZATION_FAILED", code == 7 and d["error"]["code"] == "AUTHORIZATION_FAILED", str(code))
check("拒绝原因是 Redis 的 NOPERM 原文", "NOPERM" in msg and "'set'" in msg, msg)
d, _ = loom("db", "query", "--instance", "rct", "--sql", "GET tls")
check("写被拒后数据没被改动", d["ok"] and d["result"]["rows"][0][0] == "1")

# ------------------------------------------------------------- 4. 权限不足的账号
phase("4. ACL：权限不足（缺 cluster/ping）的账号")
d, code = loom("db", "query", "--instance", "rct_ro_min", "--sql", "GET tls")
msg = d["error"]["message"] if d["error"] else ""
check("连不上 → exit 5 / CONNECT_FAILED", code == 5 and d["error"]["code"] == "CONNECT_FAILED", str(code))
check("原文指出缺哪条命令权限（cluster 或 ping）",
      "NOPERM" in msg and ("cluster" in msg or "ping" in msg), msg)
print("  说明：集群客户端要发 CLUSTER SHARDS 与 PING，ACL 只给 +@read 不够（+cluster +ping 才是最小可用集）")

print("\n=== 汇总：%d 项失败" % len(fails))
for f in fails:
    print("  FAIL " + f)
sys.exit(1 if fails else 0)
