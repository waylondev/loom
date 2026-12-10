# -*- coding: utf-8 -*-
# 云主机（Ubuntu 22.04、无 docker、无 root）就地起真后端后跑的Kafka矩阵。
# 依赖：各后端已在 127.0.0.1 的非常用端口起好（见 scripts/start-linux-backends.sh），
# 且 loom 已装好对应插件、$LOOM_HOME 的 config.yaml 里有上文那些实例。
# 路径按本次演练的主机布局写死，换机器改 BR/HOME 两行即可。
"""Kafka（KRaft 单节点，127.0.0.1:9092）真实用例。"""
import base64, json, os, subprocess, time

BR = "/home/user/loom"; HOME = "/home/user/loom-bench-linux"; LOOM = os.path.join(BR, "loom")
ITEMS = []


def run(args, timeout=90):
    env = dict(os.environ, LOOM_HOME=HOME)
    p = subprocess.run([LOOM] + args, capture_output=True, text=True, timeout=timeout, env=env)
    try:
        return json.loads(p.stdout.strip().splitlines()[-1])
    except Exception:
        return {"ok": False, "error": {"code": "NO_ENVELOPE", "message": (p.stdout + p.stderr)[:200]},
                "exit_code": -1, "result": None, "warnings": []}


def add(n, name, expect, got, ok):
    ITEMS.append({"id": f"K{n:02d}", "name": name, "expect": expect, "got": got, "ok": ok})
    print(("  ok  " if ok else "  BAD ") + f"K{n:02d} {name} :: {got}")


def e(d):
    return d.get("error") or {}


def r(d):
    return d.get("result") or {}


topic = "loom-linux-" + time.strftime("%H%M%S")
payload = "中文-🚀-line1\nline2"

d = run(["mq", "publish", "-i", "kfk", "--topic", topic, "--value", payload])
p = r(d)
ok = d["exit_code"] == 0 and "partition" in p and "offset" in p
add(1, "publish 返回 partition/offset", "exit 0 + 两个字段", f"{p}", ok)

d = run(["mq", "consume", "-i", "kfk", "--topic", topic, "--group", "g1",
         "--max-messages", "1", "--wait", "5s"])
msgs = r(d).get("messages")
# consume 出参的 value 是 base64（二进制安全，schema 已声明），判据先解码再比对
got = base64.b64decode(msgs[0]["value"]).decode("utf-8") if msgs and "value" in msgs[0] else None
ok = d["exit_code"] == 0 and len(msgs or []) == 1 and got == payload
add(2, "consume 取回，载荷逐字节相等", "1 条，中文/emoji/换行原样",
    f"n={len(msgs or [])} value={repr(got)}", ok)

d = run(["mq", "consume", "-i", "kfk", "--topic", topic + "-none", "--group", "g1",
         "--max-messages", "1", "--wait", "3s"])
ok = d["exit_code"] == 0 and r(d).get("messages") == []
add(3, "空窗不给错误", "messages=[] + exit 0", f"messages={r(d).get('messages')}", ok)

d = run(["mq", "partitions", "-i", "kfk", "--topic", topic])
parts = r(d).get("partitions")
ok = d["exit_code"] == 0 and isinstance(parts, list) and len(parts) == 2
add(4, "partitions 两分区", "2 个分区带 leader", f"partitions={parts}", ok)

d = run(["mq", "offsets", "-i", "kfk", "--topic", topic])
ok = d["exit_code"] == 0 and r(d).get("offsets") is not None
add(5, "offsets 每分区水位", "按分区给最早/最新", f"offsets={str(r(d).get('offsets'))[:90]}", ok)

d = run(["mq", "groups", "-i", "kfk", "--group", "g1", "--topic", topic])
ok = d["exit_code"] == 0
add(6, "groups 组状态", "exit 0", f"result={str(r(d))[:90]}", ok)

d = run(["mq", "publish", "-i", "kfk", "--topic", topic, "--key", "k1", "--value", "with-key"])
ok = d["exit_code"] == 0 and r(d).get("partition") is not None
add(7, "带 key 发布", "有 partition（按 key 定分区）", f"{r(d)}", ok)

# 大载荷单独一个 topic：和 K01/K07 混在同一 topic 时，组消费会先给出最早那条小消息，
# 断言"拿到的是 16 KB 那条"就变成依赖分区/顺序的碰运气
big = "x" * 16384
bigtopic = topic + "-big"
d = run(["mq", "publish", "-i", "kfk", "--topic", bigtopic, "--value", big])
ok = d["exit_code"] == 0
add(8, "16 KB 载荷", "exit 0", f"{r(d)}", ok)
d = run(["mq", "consume", "-i", "kfk", "--topic", bigtopic, "--group", "g2",
         "--max-messages", "1", "--wait", "5s"])
mv0 = (r(d).get("messages") or [{}])[0].get("value")
mv = base64.b64decode(mv0) if isinstance(mv0, str) else None
ok = isinstance(mv, bytes) and len(mv) == 16384
add(9, "16 KB 载荷往返完整", "长度 16384", f"len={len(mv) if isinstance(mv,bytes) else None}", ok)

d = run(["mq", "publish", "-i", "kfk", "--topic", topic])
ok = d["exit_code"] == 2 and e(d).get("code") == "BAD_ARGUMENT"
add(10, "缺 --value", "2/BAD_ARGUMENT", f"{d['exit_code']}/{e(d).get('code')}", ok)

d = run(["mq", "consume", "-i", "kfk", "--topic", topic, "--wait", "bogus"])
ok = d["exit_code"] == 2 and e(d).get("code") == "BAD_ARGUMENT"
add(11, "非法 --wait", "2/BAD_ARGUMENT", f"{d['exit_code']}/{e(d).get('code')} {e(d).get('message','')[:40]}", ok)

# 死 broker：换个实例指向 5999
d2 = run(["mq", "publish", "-i", "kfkdead", "--topic", "t", "--value", "x"], timeout=60)
ok = d2["exit_code"] == 5 and e(d2).get("code") == "CONNECT_FAILED"
add(12, "死 broker", "5/CONNECT_FAILED", f"{d2['exit_code']}/{e(d2).get('code')} {e(d2).get('message','')[:50]}", ok)

total = len(ITEMS); passed = sum(1 for i in ITEMS if i["ok"])
json.dump({"generated": time.strftime("%Y-%m-%dT%H:%M:%S%z"), "total": total, "passed": passed,
           "items": ITEMS}, open("/home/user/loom-bench/kafka_probe.json", "w"), ensure_ascii=False, indent=1)
print(f"=== kafka {passed}/{total} ===")
