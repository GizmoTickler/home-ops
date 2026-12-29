#!/usr/bin/env bash
set -u
WAN=${WAN:-eth6}
DEV=${DEV:-wanok0}
ADDR=${ADDR:-192.0.2.1/32}
TARGETS=(${TARGETS:-1.1.1.1 8.8.8.8 9.9.9.9})
INTERVAL=${INTERVAL:-2}
DOWN_AFTER=${DOWN_AFTER:-5}
UP_AFTER=${UP_AFTER:-15}
RUN=/run/wan-sentinel
FORCE=/run/wan-sentinel.force-down
mkdir -p "$RUN"
exec 8>"$RUN/lock"
flock -n 8 || exit 0
echo $$ > "$RUN/pid"
log() { logger -t wan-sentinel -- "$*"; }
sentinel_present() { ip -4 -o addr show dev "$DEV" 2>/dev/null | grep -q " ${ADDR%/*}/"; }
sentinel_up() {
  [ -e "/sys/class/net/$DEV" ] || ip link add "$DEV" type dummy || return 1
  echo 1 > "/proc/sys/net/ipv6/conf/$DEV/disable_ipv6" 2>/dev/null
  ip addr replace "$ADDR" dev "$DEV" && ip link set "$DEV" up
}
sentinel_down() { [ -e "/sys/class/net/$DEV" ] && ip link del "$DEV"; return 0; }
probe() {
  [ -e "$FORCE" ] && return 1
  ip -4 -o addr show dev "$WAN" 2>/dev/null | grep -q ' inet ' || return 2
  local pids=() t p ok=1
  for t in "${TARGETS[@]}"; do ping -n -q -c1 -W1 -I "$WAN" "$t" >/dev/null 2>&1 & pids+=($!); done
  for p in "${pids[@]}"; do wait "$p" && ok=0; done
  return $ok
}
if sentinel_present; then STATE=up; else STATE=down; fi
GOOD=0; BAD=0; TRANSITIONS=0; LAST_CHANGE=$(date +%s)
log "start pid=$$ state=$STATE wan=$WAN"
while :; do
  T0=$(date +%s)
  probe; RC=$?
  if [ $RC -eq 0 ]; then GOOD=$((GOOD + 1)); BAD=0; else BAD=$((BAD + 1)); GOOD=0; fi
  if [ "$STATE" = up ] && { [ $RC -eq 2 ] || [ $BAD -ge $DOWN_AFTER ]; }; then
    sentinel_down; STATE=down; TRANSITIONS=$((TRANSITIONS + 1)); LAST_CHANGE=$T0
  elif [ "$STATE" = down ] && [ $GOOD -ge $UP_AFTER ]; then
    sentinel_up && { STATE=up; TRANSITIONS=$((TRANSITIONS + 1)); LAST_CHANGE=$T0; }
  fi
  if [ "$STATE" = up ] && ! sentinel_present; then sentinel_up; fi
  if [ "$STATE" = down ] && [ -e "/sys/class/net/$DEV" ]; then sentinel_down; fi
  printf 'state=%s good=%d bad=%d transitions=%d last_change=%d heartbeat=%d force=%d\n' \
    "$STATE" "$GOOD" "$BAD" "$TRANSITIONS" "$LAST_CHANGE" "$(date +%s)" "$([ -e "$FORCE" ] && echo 1 || echo 0)" \
    > "$RUN/state.tmp" && mv -f "$RUN/state.tmp" "$RUN/state"
  SLEEP=$((INTERVAL - ($(date +%s) - T0)))
  [ $SLEEP -gt 0 ] && sleep "$SLEEP"
done
