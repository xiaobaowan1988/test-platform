#!/usr/bin/env bash
# Start MySQL, Redis, Elasticsearch and Kafka in Docker for the integration tests.
#   scripts/it-up.sh        start and wait until ready
#   scripts/it-up.sh down   remove the containers
# If Docker Hub rate-limits you: TP_IT_REGISTRY=mirror.gcr.io/library/ TP_IT_KAFKA_IMAGE=mirror.gcr.io/apache/kafka:3.8.0
set -euo pipefail
cd "$(dirname "$0")/.."
R="${TP_IT_REGISTRY:-}"
NAMES="tp-it-mysql tp-it-redis tp-it-es tp-it-kafka"

if [ "${1:-}" = "down" ]; then docker rm -f $NAMES >/dev/null 2>&1 || true; exit 0; fi
docker rm -f $NAMES >/dev/null 2>&1 || true

docker run -d --name tp-it-mysql --network host -e MYSQL_ALLOW_EMPTY_PASSWORD=yes \
  -v "$PWD/test/integration/schema.sql:/docker-entrypoint-initdb.d/schema.sql:ro" \
  "${R}mysql:8.0" --bind-address=127.0.0.1 >/dev/null
docker run -d --name tp-it-redis --network host "${R}redis:7" redis-server --requirepass rpass >/dev/null
docker run -d --name tp-it-es --network host -e discovery.type=single-node -e xpack.security.enabled=false \
  -e ES_JAVA_OPTS="-Xms512m -Xmx512m" "${R}elasticsearch:8.15.3" >/dev/null
docker run -d --name tp-it-kafka --network host \
  -e KAFKA_NODE_ID=1 -e KAFKA_PROCESS_ROLES=broker,controller \
  -e KAFKA_LISTENERS=PLAINTEXT://127.0.0.1:9092,CONTROLLER://127.0.0.1:9093 \
  -e KAFKA_ADVERTISED_LISTENERS=PLAINTEXT://127.0.0.1:9092 \
  -e KAFKA_CONTROLLER_LISTENER_NAMES=CONTROLLER \
  -e KAFKA_LISTENER_SECURITY_PROTOCOL_MAP=CONTROLLER:PLAINTEXT,PLAINTEXT:PLAINTEXT \
  -e KAFKA_CONTROLLER_QUORUM_VOTERS=1@127.0.0.1:9093 \
  -e KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR=1 -e KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR=1 \
  -e KAFKA_TRANSACTION_STATE_LOG_MIN_ISR=1 -e KAFKA_AUTO_CREATE_TOPICS_ENABLE=true \
  "${TP_IT_KAFKA_IMAGE:-apache/kafka:3.8.0}" >/dev/null

wait_for() { # name, command
  for _ in $(seq 1 90); do eval "$2" >/dev/null 2>&1 && { echo "ready: $1"; return; }; sleep 2; done
  echo "timeout waiting for $1" >&2; docker logs "$3" 2>&1 | tail -20 >&2; exit 1
}
wait_for mysql 'docker exec tp-it-mysql mysql -utp -ptppass -h127.0.0.1 trade -e "select 1 from orders limit 1"' tp-it-mysql
wait_for redis 'docker exec tp-it-redis redis-cli -a rpass ping | grep -q PONG' tp-it-redis
wait_for elasticsearch 'curl -sf localhost:9200' tp-it-es
wait_for kafka 'docker exec tp-it-kafka /opt/kafka/bin/kafka-topics.sh --bootstrap-server 127.0.0.1:9092 --list' tp-it-kafka
