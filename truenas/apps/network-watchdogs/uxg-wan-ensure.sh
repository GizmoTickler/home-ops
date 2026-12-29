#!/usr/bin/env bash
set -u
D="${D:-/config}"
K="${K:-/config}"
H="${H:-10.255.255.42}"
U="${U:-varuntirumala}"
SSH_PORT="${SSH_PORT:-22}"
LOG="${LOG:-/state/uxg-wan-health.log}"
PROM="${PROM:-/textfile/uxg_wan_health.prom}"
LOCK="${LOCK:-/run/watchdogs/uxg-wan-health.lock}"
RDIR=/data/wan-sentinel
STALE="${STALE:-20}"

mkdir -p "$(dirname "$PROM")" "$(dirname "$LOG")" "$(dirname "$LOCK")"
SSH=(ssh -p "$SSH_PORT" -i "$K/id_ed25519" -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=5 -o ServerAliveCountMax=2 -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$K/known_hosts" "$U@$H")
log(){ echo "$(date -Is) $*" >> "$LOG"; }
exec 9>"$LOCK" && flock -n 9 || exit 0

write_prom() {
  local pdir tmp; pdir=$(dirname "$PROM"); [ -d "$pdir" ] || return 0
  tmp=$(mktemp "$pdir/.uxg_wan_health.XXXXXX") || return 0
  {
    echo "# HELP edge_wan_sentinel_running 1 when the UXG wan-sentinel loop is running with a fresh heartbeat."
    echo "# TYPE edge_wan_sentinel_running gauge"
    echo "edge_wan_sentinel_running{device=\"uxg-fiber\"} $1"
    echo "# HELP edge_wan_healthy 1 when the UXG wan-sentinel considers the Frontier WAN healthy (sentinel present)."
    echo "# TYPE edge_wan_healthy gauge"
    echo "edge_wan_healthy{device=\"uxg-fiber\"} $2"
    echo "# HELP edge_wan_sentinel_transitions_total WAN up/down transitions since the sentinel loop started."
    echo "# TYPE edge_wan_sentinel_transitions_total counter"
    echo "edge_wan_sentinel_transitions_total{device=\"uxg-fiber\"} $3"
    echo "# HELP edge_wan_sentinel_last_change_timestamp_seconds Unix time of the last WAN state change."
    echo "# TYPE edge_wan_sentinel_last_change_timestamp_seconds gauge"
    echo "edge_wan_sentinel_last_change_timestamp_seconds{device=\"uxg-fiber\"} $4"
    echo "# HELP edge_bgp_default_originated 1 when the UXG is advertising 0.0.0.0/0 to SC01."
    echo "# TYPE edge_bgp_default_originated gauge"
    echo "edge_bgp_default_originated{device=\"uxg-fiber\"} $5"
    echo "# HELP edge_wan_sentinel_force_down 1 when the manual drain flag /run/wan-sentinel.force-down is set."
    echo "# TYPE edge_wan_sentinel_force_down gauge"
    echo "edge_wan_sentinel_force_down{device=\"uxg-fiber\"} $6"
    echo "# HELP edge_wan_sentinel_last_check_timestamp_seconds Unix time of the last ensure.sh run."
    echo "# TYPE edge_wan_sentinel_last_check_timestamp_seconds gauge"
    echo "edge_wan_sentinel_last_check_timestamp_seconds $(date +%s)"
  } > "$tmp" && chmod 644 "$tmp" && mv -f "$tmp" "$PROM" || rm -f "$tmp"
}

SRC="$D/wan-sentinel.sh"
[ -f "$SRC" ] || { log "ERROR missing $SRC"; exit 1; }
[ -r "$K/id_ed25519" ] && [ -r "$K/known_hosts" ] || { log "ERROR missing SSH key/known_hosts under $K"; write_prom 0 0 0 0 0 0; exit 1; }
SHA=$(sha256sum "$SRC" | cut -d' ' -f1)

OUT=$("${SSH[@]}" "bash -s" <<REMOTE 2>/dev/null
sha=\$(sha256sum $RDIR/wan-sentinel.sh 2>/dev/null | cut -d' ' -f1)
pid=\$(cat /run/wan-sentinel/pid 2>/dev/null)
alive=0
[ -n "\$pid" ] && kill -0 "\$pid" 2>/dev/null && grep -q wan-sentinel /proc/\$pid/cmdline 2>/dev/null && alive=1
. <(sed 's/^/S_/; s/ / S_/g' /run/wan-sentinel/state 2>/dev/null) 2>/dev/null
now=\$(date +%s)
age=\$(( now - \${S_heartbeat:-0} ))
dflt=0
vtysh -c 'show bgp ipv4 unicast neighbors 10.255.255.45 advertised-routes' 2>/dev/null | grep -q 'Originating default network' && dflt=1
echo "sha=\${sha:-none} alive=\$alive age=\$age state=\${S_state:-none} transitions=\${S_transitions:-0} last_change=\${S_last_change:-0} force=\${S_force:-0} dflt=\$dflt"
REMOTE
) || { log "ERROR ssh to $H failed"; write_prom 0 0 0 0 0 0; exit 1; }
for kv in $OUT; do
  k=${kv%%=*}; v=${kv#*=}
  case "$k" in sha|alive|age|state|transitions|last_change|force|dflt) ;; *) continue ;; esac
  [[ "$v" =~ ^[A-Za-z0-9-]+$ ]] && printf -v "R_$k" '%s' "$v"
done
[ -n "${R_sha:-}" ] || { log "ERROR empty status from $H: $OUT"; write_prom 0 0 0 0 0 0; exit 1; }

RESTART=0
if [ "${R_sha:-none}" != "$SHA" ]; then
  "${SSH[@]}" "mkdir -p $RDIR && cat > $RDIR/wan-sentinel.sh.new && chmod 755 $RDIR/wan-sentinel.sh.new && mv -f $RDIR/wan-sentinel.sh.new $RDIR/wan-sentinel.sh" < "$SRC" \
    || { log "ERROR push failed"; write_prom 0 0 0 0 "${R_dflt:-0}" 0; exit 1; }
  log "PUSHED wan-sentinel.sh sha=$SHA (was ${R_sha:-none})"
  RESTART=1
fi
if [ "${R_alive:-0}" -ne 1 ] || [ "${R_age:-999}" -gt "$STALE" ]; then RESTART=1; fi

if [ $RESTART -eq 1 ]; then
  "${SSH[@]}" "pid=\$(cat /run/wan-sentinel/pid 2>/dev/null); [ -n \"\$pid\" ] && grep -q wan-sentinel /proc/\$pid/cmdline 2>/dev/null && kill \$pid && sleep 1; setsid nohup $RDIR/wan-sentinel.sh >/dev/null 2>&1 </dev/null & sleep 3; cat /run/wan-sentinel/pid" >/dev/null 2>&1
  log "STARTED wan-sentinel (was alive=${R_alive:-0} heartbeat_age=${R_age:-?} state=${R_state:-none})"
fi

RUNNING=0; [ "${R_alive:-0}" -eq 1 ] && [ "${R_age:-999}" -le "$STALE" ] && [ $RESTART -eq 0 ] && RUNNING=1
HEALTHY=0; [ "${R_state:-}" = up ] && HEALTHY=1
write_prom "$RUNNING" "$HEALTHY" "${R_transitions:-0}" "${R_last_change:-0}" "${R_dflt:-0}" "${R_force:-0}"
exit 0
