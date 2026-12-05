#!/usr/bin/env python3
"""往 Redis Cluster 灌键（验收前的数据准备，不是 loom 客户端能力的一部分）。

redis-cli --pipe / redis-benchmark 都不跟随 MOVED，只会把键写进入口节点负责的槽，
所以这里自己算 CRC16 槽位、按 CLUSTER NODES 的归属分组，再对每个主节点走一条 pipeline。

用法：
  REDIS_CLI=~/redissrc/redis-7.2.5/src/redis-cli REDIS_SEED_PORT=7000 \
    python3 scripts/redis-cluster-load.py 300000

参数：键数（默认 300000），键名 c:1 … c:N。
退出码：0 全部写入；1 有节点写入数不符。
"""
import socket
import subprocess
import sys
import os

CLI = os.environ.get("REDIS_CLI", "redis-cli")
SEED = int(os.environ.get("REDIS_SEED_PORT", "7000"))


def crc16(data):
    crc = 0
    for b in data:
        crc ^= b << 8
        for _ in range(8):
            crc = ((crc << 1) ^ 0x1021) & 0xFFFF if crc & 0x8000 else (crc << 1) & 0xFFFF
    return crc


def slot_owners(seed):
    """CLUSTER NODES → {slot: port}，只取在线主节点"""
    out = subprocess.run([CLI, "-p", str(seed), "cluster", "nodes"],
                         capture_output=True, text=True).stdout
    owners = {}
    for line in out.splitlines():
        f = line.split()
        if len(f) < 9 or "master" not in f[2] or "fail" in f[2]:
            continue
        port = int(f[1].split("@")[0].split(":")[1])
        for tok in f[8:]:
            if tok.startswith("["):
                continue
            lo, _, hi = tok.partition("-")
            for s in range(int(lo), int(hi or lo) + 1):
                owners[s] = port
    return owners


def main():
    n = int(sys.argv[1]) if len(sys.argv) > 1 else 300000
    owners = slot_owners(SEED)
    buckets = {}
    for i in range(1, n + 1):
        key = "c:%d" % i
        buckets.setdefault(owners[crc16(key.encode()) % 16384], []).append(key)

    total = 0
    bad = 0
    for port, keys in sorted(buckets.items()):
        payload = bytearray()
        for k in keys:
            kb = k.encode()
            payload += b"*3\r\n$3\r\nSET\r\n$%d\r\n%s\r\n$1\r\nv\r\n" % (len(kb), kb)
        s = socket.create_connection(("127.0.0.1", port))
        s.sendall(payload)
        s.shutdown(socket.SHUT_WR)
        resp = bytearray()
        while True:
            chunk = s.recv(1 << 20)
            if not chunk:
                break
            resp += chunk
        s.close()
        ok = resp.count(b"+OK\r\n")
        print("port %d keys=%d ok=%d" % (port, len(keys), ok))
        total += ok
        if ok != len(keys):
            bad += 1
    print("total ok=%d want=%d" % (total, n))
    sys.exit(1 if bad or total != n else 0)


main()
