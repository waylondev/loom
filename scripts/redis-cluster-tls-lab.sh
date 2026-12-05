#!/bin/bash
# 起一个 3 主 TLS + ACL 的 Redis Cluster，用于验证「真集群 + 传输加密 + 账号授权」这一层。
#
# 依赖：本地 redis-server / redis-cli 必须是带 TLS 的编译产物（make BUILD_TLS=yes），外加 openssl。
#   REDIS_SRC=~/redissrc/redis-7.2.5/src bash scripts/redis-cluster-tls-lab.sh
#
# 环境变量：
#   REDIS_SRC     redis 源码 src 目录（默认 ~/redissrc/redis-7.2.5/src）
#   CLUSTER_DIR   节点目录（默认 ~/rediscluster-tls/），证书也生成在这里
#   PORTS         三个主节点端口（默认 "7300 7301 7302"）
#   ACL_USER/ACL_PASS  只读账号（默认 loomro / ro-pass）
set -e
SRC=${REDIS_SRC:-$HOME/redissrc/redis-7.2.5/src}
CLI=$SRC/redis-cli
BASE=${CLUSTER_DIR:-$HOME/rediscluster-tls}
PORTS=${PORTS:-"7300 7301 7302"}
ACL_USER=${ACL_USER:-loomro}
ACL_PASS=${ACL_PASS:-ro-pass}
SEED=${PORTS%% *}

[ -x "$SRC/redis-server" ] || { echo "缺少 $SRC/redis-server" >&2; exit 1; }

for p in $PORTS; do
  [ -f "$BASE/$p/redis.pid" ] && kill "$(cat "$BASE/$p/redis.pid")" 2>/dev/null || true
done
sleep 1

CERTS=$BASE/certs
if [ ! -f "$CERTS/srv.crt" ]; then
  mkdir -p "$CERTS"
  printf "subjectAltName=DNS:localhost,IP:127.0.0.1\n" > "$CERTS/san.cnf"
  openssl req -x509 -newkey rsa:2048 -nodes -keyout "$CERTS/ca.key" -out "$CERTS/ca.crt" -days 2 \
    -subj "/CN=loom-test-ca" -addext "basicConstraints=critical,CA:TRUE" >/dev/null 2>&1
  openssl req -newkey rsa:2048 -nodes -keyout "$CERTS/srv.key" -out "$CERTS/srv.csr" \
    -subj "/CN=localhost" >/dev/null 2>&1
  openssl x509 -req -in "$CERTS/srv.csr" -CA "$CERTS/ca.crt" -CAkey "$CERTS/ca.key" \
    -CAcreateserial -out "$CERTS/srv.crt" -days 2 -extfile "$CERTS/san.cnf" >/dev/null 2>&1
fi

for p in $PORTS; do
  rm -rf "$BASE/$p"; mkdir -p "$BASE/$p"
  cat > "$BASE/$p/redis.conf" <<EOF
port 0
tls-port $p
tls-cert-file $CERTS/srv.crt
tls-key-file $CERTS/srv.key
tls-ca-cert-file $CERTS/ca.crt
tls-auth-clients no
tls-cluster yes
tls-replication yes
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

ADDRI=""
for p in $PORTS; do ADDRI="$ADDRI 127.0.0.1:$p"; done
yes yes | $CLI --tls --cacert "$CERTS/ca.crt" --cluster create $ADDRI \
  --cluster-replicas 0 --cluster-yes >/dev/null 2>&1 || true
sleep 2

# ACL 是 per-node 配置（不随集群传播），每个主节点都要建一遍
for p in $PORTS; do
  $CLI --tls --cacert "$CERTS/ca.crt" -p "$p" ACL SETUSER "$ACL_USER" on ">$ACL_PASS" '~*' +@read +cluster +ping >/dev/null
done

# 权限不足的对照账号：只给数据读权限，不给 cluster/ping（集群客户端握手会因此被拒）
for p in $PORTS; do
  $CLI --tls --cacert "$CERTS/ca.crt" -p "$p" ACL SETUSER "${ACL_USER}-min" on ">$ACL_PASS" '~*' +@read >/dev/null
done

echo "=== 拓扑"
$CLI --tls --cacert "$CERTS/ca.crt" -p "$SEED" cluster nodes | awk '{print $2, $3, $4, $9}' | sort -k2
echo "=== 状态"
$CLI --tls --cacert "$CERTS/ca.crt" -p "$SEED" cluster info | egrep 'cluster_state|cluster_known_nodes|cluster_size'
echo "=== ACL"
$CLI --tls --cacert "$CERTS/ca.crt" -p "$SEED" ACL LIST | head -5
echo "certs: $CERTS"
echo "只读账号（含集群握手所需权限）：$ACL_USER / $ACL_PASS"
echo "只读账号（缺 cluster/ping，用于对照）：${ACL_USER}-min / $ACL_PASS"
