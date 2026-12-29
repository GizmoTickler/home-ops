#!/usr/bin/env bash
set -u
D="${D:-/config}"
H="${H:-10.255.255.42}"
U="${U:-varuntirumala}"
SSH_PORT="${SSH_PORT:-22}"
LOG="${LOG:-/state/uxg-bbr.log}"
PROM="${PROM:-/textfile/uxg_bbr.prom}"
LOCK="${LOCK:-/run/watchdogs/uxg-bbr-reconcile.lock}"
MUX="${MUX:-/run/watchdogs/uxg-bbr-ssh.sock}"
WANT_HOMENET="${WANT_HOMENET:-[10.53.53.53/32,10.123.123.0/24,10.255.255.0/24,192.168.0.0/16]}"

mkdir -p "$(dirname "$PROM")" "$(dirname "$LOG")" "$(dirname "$LOCK")"
SSH=(ssh -p "$SSH_PORT" -i "$D/id_ed25519" -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=5 -o ServerAliveCountMax=2 -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$D/known_hosts" -o ControlMaster=auto -o "ControlPath=$MUX" -o ControlPersist=15s "$U@$H")
log(){ echo "$(date -Is) $*" >> "$LOG"; }
exec 9>"$LOCK" && flock -n 9 || { log "WARN reconcile already running; skipping overlap"; exit 0; }
cleanup_mux() { ssh -O exit -p "$SSH_PORT" -o "ControlPath=$MUX" "$U@$H" >/dev/null 2>&1 || rm -f "$MUX"; }
trap cleanup_mux EXIT

write_prom() {
  local bbr_active="$1" mod_avail="$2" fqn="$3" krel="$4" cc="$5" dq="$6"
  local pdir now_ts s_krel s_cc s_dq tmp
  pdir=$(dirname "$PROM"); [ -d "$pdir" ] || return 0
  now_ts=$(date +%s)
  s_krel=$(printf "%s" "${krel:-unknown}" | tr -cd 'A-Za-z0-9_.+-'); [ -n "$s_krel" ] || s_krel="unknown"
  s_cc=$(printf "%s" "${cc:-unknown}" | tr -cd 'A-Za-z0-9_.+-'); [ -n "$s_cc" ] || s_cc="unknown"
  s_dq=$(printf "%s" "${dq:-unknown}" | tr -cd 'A-Za-z0-9_.+-'); [ -n "$s_dq" ] || s_dq="unknown"
  tmp=$(mktemp "$pdir/.uxg_bbr.XXXXXX") || return 0
  {
    printf "# HELP uxg_bbr_active 1 when UXG-Fiber has tcp_bbr, default_qdisc=fq, and >=4 eth6 fq queues active.\n"
    printf "# TYPE uxg_bbr_active gauge\n"
    printf "uxg_bbr_active %d\n" "$bbr_active"
    printf "# HELP uxg_bbr_module_available 1 when host has a prebuilt tcp_bbr.ko matching UXG kernel.\n"
    printf "# TYPE uxg_bbr_module_available gauge\n"
    printf "uxg_bbr_module_available %d\n" "$mod_avail"
    printf "# HELP uxg_bbr_fq_queues Number of fq qdisc queues attached to UXG eth6.\n"
    printf "# TYPE uxg_bbr_fq_queues gauge\n"
    printf "uxg_bbr_fq_queues %d\n" "$fqn"
    printf "# HELP uxg_bbr_info UXG-Fiber kernel and TCP stack congestion control info.\n"
    printf "# TYPE uxg_bbr_info gauge\n"
    printf 'uxg_bbr_info{kernel="%s",congestion_control="%s",default_qdisc="%s"} 1\n' "$s_krel" "$s_cc" "$s_dq"
    printf "# HELP uxg_bbr_last_check_timestamp_seconds Unix epoch of last uxg-bbr reconciler run.\n"
    printf "# TYPE uxg_bbr_last_check_timestamp_seconds gauge\n"
    printf "uxg_bbr_last_check_timestamp_seconds %d\n" "$now_ts"
  } > "$tmp" && chmod 644 "$tmp" && mv -f "$tmp" "$PROM" || rm -f "$tmp"
}

[ -r "$D/id_ed25519" ] && [ -r "$D/known_hosts" ] || { log "ERROR missing SSH key/known_hosts under $D"; write_prom 0 0 0 "unknown" "unknown" "unknown"; exit 1; }
KREL=$("${SSH[@]}" uname -r 2>/dev/null) || { log "ERROR ssh to $H failed"; write_prom 0 0 0 "unknown" "unknown" "unknown"; exit 1; }
MOD="$D/modules/$KREL/tcp_bbr.ko"
MOD_AVAIL=0; [ -f "$MOD" ] && MOD_AVAIL=1

read -r CC LOADED FQN DQ < <("${SSH[@]}" 'echo "$(cat /proc/sys/net/ipv4/tcp_congestion_control) $(grep -c "^tcp_bbr " /proc/modules) $(tc qdisc show dev eth6 | grep -c " fq ") $(cat /proc/sys/net/core/default_qdisc)"' 2>/dev/null)
if [ "${CC:-}" = bbr ] && [ "${LOADED:-0}" -ge 1 ] && [ "${FQN:-0}" -ge 4 ] && [ "${DQ:-}" = fq ]; then
  write_prom 1 "$MOD_AVAIL" "${FQN:-0}" "$KREL" "${CC:-unknown}" "${DQ:-unknown}"
  exit 0
fi
if [ "$MOD_AVAIL" -ne 1 ]; then
  log "WARN no tcp_bbr.ko for kernel $KREL (UXG on ${CC:-?})"
  write_prom 0 0 "${FQN:-0}" "$KREL" "${CC:-unknown}" "${DQ:-unknown}"
  exit 2
fi
SHA=$(sha256sum "$MOD" | cut -d' ' -f1)
RSHA=$("${SSH[@]}" "sha256sum /data/bbr/$KREL/tcp_bbr.ko 2>/dev/null | cut -d' ' -f1")
if [ "$RSHA" != "$SHA" ]; then
  "${SSH[@]}" "mkdir -p /data/bbr/$KREL && cat > /data/bbr/$KREL/tcp_bbr.ko.new && mv -f /data/bbr/$KREL/tcp_bbr.ko.new /data/bbr/$KREL/tcp_bbr.ko" < "$MOD" || {
    log "ERROR module push failed"; write_prom 0 1 "${FQN:-0}" "$KREL" "${CC:-unknown}" "${DQ:-unknown}"; exit 1;
  }
fi
OUT=$("${SSH[@]}" "set -e
grep -q '^tcp_bbr ' /proc/modules || insmod /data/bbr/$KREL/tcp_bbr.ko
grep -q '^sch_fq ' /proc/modules || modprobe sch_fq
echo fq > /proc/sys/net/core/default_qdisc
if [ \$(tc qdisc show dev eth6 | grep -c ' fq ') -lt 4 ]; then tc qdisc replace dev eth6 root handle 1: mq; fi
for q in 1 2 3 4; do tc qdisc replace dev eth6 parent 1:\$q fq limit 20000 flow_limit 2000; done
echo bbr > /proc/sys/net/ipv4/tcp_congestion_control
echo \"cc=\$(cat /proc/sys/net/ipv4/tcp_congestion_control) fq=\$(tc qdisc show dev eth6 | grep -c ' fq ')\"" 2>&1)
if [ $? -eq 0 ]; then
  log "APPLIED kernel=$KREL was=${CC:-?}/${LOADED:-0}/${FQN:-0} now: $OUT"
  read -r CC LOADED FQN DQ < <("${SSH[@]}" 'echo "$(cat /proc/sys/net/ipv4/tcp_congestion_control) $(grep -c "^tcp_bbr " /proc/modules) $(tc qdisc show dev eth6 | grep -c " fq ") $(cat /proc/sys/net/core/default_qdisc)"' 2>/dev/null)
  BBR_OK=0; [ "${CC:-}" = bbr ] && [ "${LOADED:-0}" -ge 1 ] && [ "${FQN:-0}" -ge 4 ] && [ "${DQ:-}" = fq ] && BBR_OK=1
  write_prom "$BBR_OK" 1 "${FQN:-0}" "$KREL" "${CC:-unknown}" "${DQ:-unknown}"
else
  log "ERROR apply failed: $OUT"
  write_prom 0 1 "${FQN:-0}" "$KREL" "${CC:-unknown}" "${DQ:-unknown}"
  exit 1
fi
