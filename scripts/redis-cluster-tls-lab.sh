#!/bin/bash
# 起一个 TLS + ACL 的 Redis Cluster（默认 3 主；REPLICAS=1 时 3 主 3 从），用于验证「真集群 + 传输加密 + 账号授权」这一层。
#
# 依赖：本地 redis-server / redis-cli 必须是带 TLS 的编译产物（make BUILD_TLS=yes），外加 openssl。
#   REDIS_SRC=~/redissrc/redis-7.2.5/src bash scripts/redis-cluster-tls-lab.sh
#
# 环境变量：
#   REDIS_SRC     redis 源码 src 目录（默认 ~/redissrc/redis-7.2.5/src）
#   CLUSTER_DIR   节点目录（默认 ~/rediscluster-tls/），证书也生成在这里
#   PORTS         节点端口（默认 3 主 "7300 7301 7302"；REPLICAS=1 时默认 6 个 7300-7305）
#   REPLICAS      每主几个从（默认 0；1 → 3 主 3 从，用于 TLS 下的故障转移验证）
#   MTLS          1 → 服务端 tls-auth-clients yes，并签发客户端证书 certs/client.crt|key
#   ACL_USER/ACL_PASS  只读账号（默认 loomro / ro-pass）
set -e
SRC=${REDIS_SRC:-$HOME/redissrc/redis-7.2.5/src}
CLI=$SRC/redis-cli
BASE=${CLUSTER_DIR:-$HOME/rediscluster-tls}
REPLICAS=${REPLICAS:-0}
if [ "$REPLICAS" = "1" ]; then PORTS=${PORTS:-"7300 7301 7302 7303 7304 7305"}; else PORTS=${PORTS:-"7300 7301 7302"}; fi
ACL_USER=${ACL_USER:-loomro}
ACL_PASS=${ACL_PASS:-ro-pass}
MTLS=${MTLS:-0}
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

# mTLS：客户端证书（服务端要求 tls-auth-clients yes 时，loom 用 tls_cert/tls_key 出示它）
if [ ! -f "$CERTS/client.crt" ]; then
  printf "extendedKeyUsage=clientAuth\n" > "$CERTS/client.cnf"
  openssl req -newkey rsa:2048 -nodes -keyout "$CERTS/client.key" -out "$CERTS/client.csr" \
    -subj "/CN=loom-client" >/dev/null 2>&1
  openssl x509 -req -in "$CERTS/client.csr" -CA "$CERTS/ca.crt" -CAkey "$CERTS/ca.key" \
    -CAcreateserial -out "$CERTS/client.crt" -days 2 -extfile "$CERTS/client.cnf" >/dev/null 2>&1
fi
AUTH_CLIENTS=no
if [ "$MTLS" = "1" ]; then AUTH_CLIENTS=yes; fi

for p in $PORTS; do
  rm -rf "$BASE/$p"; mkdir -p "$BASE/$p"
  cat > "$BASE/$p/redis.conf" <<EOF
port 0
tls-port $p
tls-cert-file $CERTS/srv.crt
tls-key-file $CERTS/srv.key
tls-ca-cert-file $CERTS/ca.crt
tls-auth-clients $AUTH_CLIENTS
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

TLSARGS="--tls --cacert $CERTS/ca.crt"
if [ "$MTLS" = "1" ]; then TLSARGS="$TLSARGS --cert $CERTS/client.crt --key $CERTS/client.key"; fi
ADDRI=""
for p in $PORTS; do ADDRI="$ADDRI 127.0.0.1:$p"; done
yes yes | $CLI $TLSARGS --cluster create $ADDRI \
  --cluster-replicas "$REPLICAS" --cluster-yes >/dev/null 2>&1 || true
sleep 2

# ACL 是 per-node 配置（不随集群传播），每个主节点都要建一遍
for p in $PORTS; do
  $CLI $TLSARGS -p "$p" ACL SETUSER "$ACL_USER" on ">$ACL_PASS" '~*' +@read +cluster +ping >/dev/null
done

# 权限不足的对照账号：只给数据读权限，不给 cluster/ping（集群客户端握手会因此被拒）
for p in $PORTS; do
  $CLI $TLSARGS -p "$p" ACL SETUSER "${ACL_USER}-min" on ">$ACL_PASS" '~*' +@read >/dev/null
done

echo "=== 拓扑"
$CLI $TLSARGS -p "$SEED" cluster nodes | awk '{print $2, $3, $4, $9}' | sort -k2
echo "=== 状态"
$CLI $TLSARGS -p "$SEED" cluster info | egrep 'cluster_state|cluster_known_nodes|cluster_size'
echo "=== ACL"
$CLI $TLSARGS -p "$SEED" ACL LIST | head -5
echo "certs: $CERTS"
echo "只读账号（含集群握手所需权限）：$ACL_USER / $ACL_PASS"
echo "只读账号（缺 cluster/ping，用于对照）：${ACL_USER}-min / $ACL_PASS"
