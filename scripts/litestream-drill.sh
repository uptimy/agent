#!/usr/bin/env bash
# Litestream drill: the agent runs with Litestream replicating its database
# to an S3-compatible server (Versity Gateway) while enough is written to
# make SQLite checkpoint its WAL many times over, and a snapshot is taken.
# Then the replica is restored and must match the database exactly, and the
# agent must start on it. Needs Docker and Go. Run from the repository root.
set -euo pipefail

LITESTREAM_IMAGE=${LITESTREAM_IMAGE:-litestream/litestream:0.5.18}
GATEWAY_IMAGE=versity/versitygw:v1.12.0
RUN_IMAGE=gcr.io/distroless/static-debian12:nonroot
name=uptimy-drill-$$
work=$(mktemp -d)

cleanup() {
  docker rm -f "$name-agent" "$name-litestream" "$name-s3" "$name-restored" >/dev/null 2>&1 || true
  docker volume rm "$name-data" >/dev/null 2>&1 || true
  docker network rm "$name" >/dev/null 2>&1 || true
  # Containers left files owned by their user; remove them as root.
  docker run --rm -v "$work:/w" --entrypoint sh "$LITESTREAM_IMAGE" -c 'rm -rf /w/*' >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

step() { printf '\n== %s\n' "$*"; }
# As the agent's user, so files SQLite creates stay the agent's.
sql() { docker run --rm --user 65532:65532 -v "$name-data:/data" -v "$work:/w" --entrypoint sqlite3 "$LITESTREAM_IMAGE" "$@"; }

step "build the agent"
GOOS=linux GOARCH=$(go env GOARCH) CGO_ENABLED=0 go build -o "$work/uptimy-agent" ./cmd/uptimy-agent
# Containers run as the agent's user (65532) and write here.
chmod 777 "$work" && chmod 755 "$work/uptimy-agent"

{
  echo "healthchecks:"
  for i in $(seq 1 20); do
    printf '  - name: tcp-%d\n    type: tcp\n    target: s3:7070\n    interval: 10s\n' "$i"
  done
} > "$work/monitors.yaml"

cat > "$work/litestream.yml" <<'EOF'
dbs:
  - path: /data/uptimy-agent.db
    replica:
      type: s3
      endpoint: http://s3:7070
      region: us-east-1
      bucket: drill
      path: agents/drill/litestream
      force-path-style: true
EOF
chmod 644 "$work/monitors.yaml" "$work/litestream.yml"
keys=(-e LITESTREAM_ACCESS_KEY_ID=testkey -e LITESTREAM_SECRET_ACCESS_KEY=testsecret)

step "start the gateway, the agent and Litestream"
docker network create "$name" >/dev/null
docker volume create "$name-data" >/dev/null
# The volume belongs to the agent's user, as in the chart (fsGroup 65532).
docker run --rm -v "$name-data:/data" --entrypoint chown "$LITESTREAM_IMAGE" 65532:65532 /data
docker run -d --name "$name-s3" --network "$name" --network-alias s3 \
  -e ROOT_ACCESS_KEY_ID=testkey -e ROOT_SECRET_ACCESS_KEY=testsecret \
  --entrypoint sh "$GATEWAY_IMAGE" -c 'mkdir -p /data/drill && exec versitygw posix /data' >/dev/null
docker run -d --name "$name-agent" --network "$name" -v "$name-data:/data" -v "$work:/w:ro" \
  -e DATA_DIR=/data -e MONITORS_FILE=/w/monitors.yaml -e SNAPSHOT_EVERY=10m \
  "$RUN_IMAGE" /w/uptimy-agent >/dev/null
for _ in $(seq 1 30); do
  docker exec "$name-agent" /w/uptimy-agent healthcheck >/dev/null 2>&1 && break
  sleep 1
done
docker exec "$name-agent" /w/uptimy-agent healthcheck
docker run -d --name "$name-litestream" --network "$name" --user 65532:65532 --read-only -v "$name-data:/data" \
  -v "$work/litestream.yml:/etc/litestream.yml:ro" "${keys[@]}" "$LITESTREAM_IMAGE" replicate >/dev/null

step "write while both run: checks, plus ~20 MB through SQLite's own autocheckpoints"
sleep 15
monitor=$(sql /data/uptimy-agent.db "SELECT min(id) FROM monitors")
for _ in $(seq 1 10); do
  sql -cmd ".timeout 5000" /data/uptimy-agent.db "
    WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 5000)
    INSERT INTO results (monitor_id, ts, ok, latency_ms, message, status)
    SELECT $monitor, unixepoch()*1000 - i, 1, 1, hex(randomblob(200)), 'up' FROM n;"
done

step "a snapshot while Litestream replicates: restart the agent with none kept"
docker run --rm --user 65532:65532 -v "$name-data:/data" --entrypoint rm "$LITESTREAM_IMAGE" -rf /data/snapshots
docker restart -t 30 "$name-agent" >/dev/null
for _ in $(seq 1 30); do
  docker exec "$name-agent" /w/uptimy-agent healthcheck >/dev/null 2>&1 && break
  sleep 1
done
snapshot=""
for _ in $(seq 1 30); do
  snapshot=$(docker run --rm --user 65532:65532 -v "$name-data:/data" --entrypoint ls "$LITESTREAM_IMAGE" /data/snapshots 2>/dev/null \
    | grep '^uptimy-agent-.*\.db$' || true)
  [ -n "$snapshot" ] && break
  sleep 1
done
[ -n "$snapshot" ] || { echo "no snapshot was taken while Litestream ran" >&2; exit 1; }
echo "took $snapshot"
sleep 20

step "stop the agent, let Litestream catch up, stop it"
docker stop -t 30 "$name-agent" >/dev/null
sleep 5
docker stop -t 30 "$name-litestream" >/dev/null
docker logs "$name-litestream" 2>&1 | tail -5
if docker logs "$name-litestream" 2>&1 | grep -Ei 'level=error|panic'; then
  echo "Litestream logged errors" >&2
  exit 1
fi

step "restore the replica and compare"
docker run --rm --network "$name" --user 65532:65532 --read-only -v "$work:/w" \
  -v "$work/litestream.yml:/etc/litestream.yml:ro" "${keys[@]}" "$LITESTREAM_IMAGE" \
  restore -o /w/restored.db /data/uptimy-agent.db
counts="SELECT (SELECT count(*) FROM monitors), (SELECT count(*) FROM results), (SELECT count(*) FROM notifiers), (SELECT max(ts) FROM results)"
live=$(sql /data/uptimy-agent.db "$counts")
restored=$(sql /w/restored.db "$counts")
check=$(sql /w/restored.db "PRAGMA integrity_check")
echo "live:     $live"
echo "restored: $restored"
echo "integrity: $check"
[ "$check" = ok ] || { echo "the restored database is damaged" >&2; exit 1; }
[ "$live" = "$restored" ] || { echo "the restored database differs from the live one" >&2; exit 1; }
# Every row of every table, not only the counts.
live_dump=$(sql /data/uptimy-agent.db .dump)
restored_dump=$(sql /w/restored.db .dump)
[ -n "$live_dump" ] || { echo "dumping the live database gave nothing" >&2; exit 1; }
[ "$live_dump" = "$restored_dump" ] || { echo "the restored database's contents differ from the live one" >&2; exit 1; }
[ "$(echo "$restored" | cut -d'|' -f2)" -gt 50000 ] || { echo "too few results replicated" >&2; exit 1; }

step "the agent starts on the restored database"
docker run --rm -v "$work:/w" -e DATA_DIR=/w/fresh "$RUN_IMAGE" /w/uptimy-agent restore /w/restored.db
docker run -d --name "$name-restored" -v "$work:/w" -e DATA_DIR=/w/fresh "$RUN_IMAGE" /w/uptimy-agent >/dev/null
for _ in $(seq 1 30); do
  docker exec "$name-restored" /w/uptimy-agent healthcheck >/dev/null 2>&1 && break
  sleep 1
done
docker exec "$name-restored" /w/uptimy-agent healthcheck
echo "drill passed"
