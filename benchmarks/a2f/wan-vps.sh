#!/bin/bash
# Runs on the VPS from the test directory: REPS rounds over the variants, random order, each process
# limited by systemd scopes, stopping at the first sign of pressure on the production host.
# usage: wan-vps.sh HOME_IP NODEPORT_BASE REPS
cd "$(dirname "$0")"; HOME_IP=$1; BASE=$2; REPS=$3
VARIANTS=(tcp quic bbr bbrkick adapt)
flags() { case $1 in tcp) echo "--transport tcp";; quic) echo "--transport quic";; bbr) echo "--transport quic --cc bbr";;
  bbrkick) echo "--transport quic --cc bbr --kick";; adapt) echo "--transport quic --cc adaptive";; esac; }
LIMIT=(systemd-run --user --scope --quiet -p MemoryMax=96M -p MemorySwapMax=0 -p CPUQuota=30% --)
mem() { awk '/MemAvailable/{print int($2/1024)}' /proc/meminfo; }
swap() { awk '/SwapTotal/{t=$2}/SwapFree/{f=$2}END{print int((t-f)/1024)}' /proc/meminfo; }
SWAP0=$(swap)
guard() {
  local m=$(mem) s=$(swap) l=$(cut -d' ' -f1 /proc/loadavg)
  echo "guard $(date +%s) mem=${m}MiB swap=${s}MiB load=$l" >&2
  [ "$m" -ge 150 ] && [ $((s - SWAP0)) -lt 50 ] && awk -v l="$l" 'BEGIN{exit !(l<1.0)}' &&
    systemctl is-active --quiet fcns-gateway nginx && ping -c2 -W2 -q "$HOME_IP" >/dev/null
}
pid=; trap '[ -n "$pid" ] && kill "$pid" 2>/dev/null' EXIT
for ((r = 0; r < REPS; r++)); do
  for v in $(printf '%s\n' "${VARIANTS[@]}" | shuf); do
    guard || { echo "ABORT: guard failed" >&2; exit 1; }
    i=0; for x in "${VARIANTS[@]}"; do [ "$x" = "$v" ] && break; i=$((i+1)); done
    "${LIMIT[@]}" ./a2f-fcn client --listen 127.0.0.1:19200 --connect "$HOME_IP:$((BASE+i))" $(flags $v) --crypto none --cert cert$i.der 2>>side.log & pid=$!
    sleep 0.5
    "${LIMIT[@]}" python3 wan.py client "$v" 19200 "$r"
    kill $pid; wait $pid 2>/dev/null; pid=
    sleep 2
  done
done
