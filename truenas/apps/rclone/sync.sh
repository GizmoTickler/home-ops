#!/bin/sh
set -eu

umask 077
RUNTIME_CONF="/tmp/rclone.conf"
cp /config/rclone.conf "$RUNTIME_CONF"
chmod 0600 "$RUNTIME_CONF"

rclone rcd \
  --rc-addr=127.0.0.1:5572 \
  --rc-no-auth \
  --config="$RUNTIME_CONF" &
RCD_PID=$!
SLEEP_PID=""

cleanup() {
  [ -n "$SLEEP_PID" ] && kill "$SLEEP_PID" 2>/dev/null || true
  kill "$RCD_PID" 2>/dev/null || true
  wait "$RCD_PID" 2>/dev/null || true
}
trap 'cleanup; exit 0' TERM INT

while :; do
  if ! kill -0 "$RCD_PID" 2>/dev/null; then
    echo "rclone rcd exited unexpectedly" >&2
    exit 1
  fi
  h=$(date +%H)
  m=$(date +%M)
  s=$(date +%S)
  secs_today=$(( (${h#0} * 3600) + (${m#0} * 60) + ${s#0} ))
  sleep_secs=$(( 86400 - secs_today ))
  if [ "$sleep_secs" -le 0 ]; then
    sleep_secs=86400
  fi
  sleep "$sleep_secs" &
  SLEEP_PID=$!
  wait "$SLEEP_PID" || true
  if ! kill -0 "$RCD_PID" 2>/dev/null; then
    echo "rclone rcd exited while waiting for scheduled sync" >&2
    exit 1
  fi
  echo "$(date -Iseconds) starting rclone copy /data -> ${RCLONE_DEST:-gdrive:/seaweedfs-nas01}"
  if ! rclone copy /data "${RCLONE_DEST:-gdrive:/seaweedfs-nas01}" \
    --config="$RUNTIME_CONF" \
    --exclude="/config/**" \
    --transfers="${RCLONE_TRANSFERS:-4}" \
    --stats=1m \
    --stats-log-level=NOTICE; then
    echo "$(date -Iseconds) rclone copy failed (will retry next 00:00 cycle)" >&2
  else
    echo "$(date -Iseconds) rclone copy completed"
  fi
done
