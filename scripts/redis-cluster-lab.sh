#!/bin/bash
# 起一个 3 主 3 从的 Redis Cluster（7000-7005），用于「拓扑会变」的验收（主从切换 / 槽迁移）。
#
# 不依赖 docker 与 apt：只要求本地有 redis-server / redis-cli（源码编译即可）。
#   REDIS_SRC=/path/to/redis-7.2.5/src bash scripts/redis-cluster-lab.sh
# 完成后用 scripts/acceptance-redis-topology.py 跑验收。
set -e
SRC=${REDIS_SRC:-$HOME/redissrc/redis-7.2.5/src}
CLI=$SRC/redis-cli
BASE=${CLUSTER_DIR:-$HOME/rediscluster-lab}
PORTS=${PORTS:-"7000 7001 7002 7003 7004 7005"}

[ -x "$SRC/redis-server" ] || { echo "缺少 $SRC/redis-server（用 REDIS_SRC 指向源码编译产物的 src 目录）" >&2; exit 1; }

# 先停掉本目录里残留的节点，避免端口与旧 nodes.conf 冲突
for p in $PORTS; do
  [ -f "$BASE/$p/redis.pid" ] && kill "$(cat "$BASE/$p/redis.pid")" 2>/dev/null || true
done
sleep 1

rm -rf "$BASE"; mkdir -p "$BASE"
for p in $PORTS; do
  mkdir -p "$BASE/$p"
  cat > "$BASE/$p/redis.conf" <<EOF
port $p
bind 127.0.0.1
protected-mode no
cluster-enabled yes
cluster-config-file nodes.conf
cluster-node-timeout 5000
appendonly no
save ""
daemonize yes
dir $BASE/$p
pidfile $BASE/$p/redis.pid
logfile $BASE/$p/redis.log
EOF
  "$SRC/redis-server" "$BASE/$p/redis.conf"
done
sleep 1

# 3 主 3 从：redis-cli 按顺序取前三个建主，其余作副本
ADDRI="127.0.0.1:7000"
for p in 7001 7002 7003 7004 7005; do ADDRI="$ADDRI 127.0.0.1:$p"; done
yes yes | $CLI --cluster create $ADDRI --cluster-replicas 1 >/dev/null 2>&1 || true
sleep 3

echo "=== 拓扑"
$CLI -p 7000 cluster nodes | awk '{print $2, $3, $4, $9}' | sort -k2
echo "=== 状态"
$CLI -p 7000 cluster info | egrep 'cluster_state|cluster_known_nodes|cluster_size'
