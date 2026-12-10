#!/usr/bin/env bash
# 云主机（无 docker、无 root）就地拉起四个 db + kafka，供 loom 真机验证用。
# 幂等：已在监听的端口跳过。用法：bash start_backends.sh [--wait]
set -u
D=/home/user/backends
L=$D/logs
mkdir -p "$L"
up() { ss -lnt 2>/dev/null | grep -q ":$1"; }

# redis 7.2.5（源码构建产物已在机器上）
if ! up 6390; then
  "$D/../redissrc/redis-7.2.5/src/redis-server" --port 6390 --dir "$D/data/redis" \
    --daemonize yes --logfile "$L/redis.log" --save '' --appendonly no
fi

# mongo 7.0.14
if ! up 27018; then
  nohup "$D/bin/mongo/bin/mongod" --dbpath "$D/data/mongo" --port 27018 \
    --bind_ip 127.0.0.1 > "$L/mongo.log" 2>&1 &
fi

# mysql 8.0.40（缺 libaio，用解出来的私有库目录）
if ! up 3310; then
  MYSQLD="$D/bin/mysql-8.0.40-linux-glibc2.17-x86_64-minimal/bin/mysqld"
  nohup env LD_LIBRARY_PATH="$D/lib/lib/x86_64-linux-gnu" "$MYSQLD" \
    --datadir="$D/data/mysql" --port=3310 --bind-address=127.0.0.1 \
    --socket="$D/data/mysql/mysql.sock" --mysqlx=0 > "$L/mysql.log" 2>&1 &
fi

# postgres 16.4（源码编译装到 $D/pg）
if ! up 5433; then
  "$D/pg/bin/pg_ctl" -D "$D/data/pg" -l "$L/pg.log" \
    -o "-p 5433 -k /tmp -c listen_addresses=127.0.0.1" start
fi

# kafka 3.7.0 KRaft 单节点
if ! up 9092; then
  export JAVA_HOME=${JAVA_HOME:-/usr/lib/jvm/java-11-openjdk-amd64}
  nohup "$D/bin/kafka/bin/kafka-server-start.sh" "$D/kafka-kraft.properties" > "$L/kafka.log" 2>&1 &
fi

if [ "${1:-}" = "--wait" ]; then
  for p in 6390 27018 3310 5433 9092; do
    for i in $(seq 1 60); do up $p && break; sleep 1; done
    up $p && echo "$p up" || echo "$p FAILED（见 $L）"
  done
fi
