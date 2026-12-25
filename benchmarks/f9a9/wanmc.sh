#!/bin/bash
# Real Minecraft over the real WAN: bots (this machine, fcns-loadgen -role bot) -> ssh -L -> Gate -> test gateway
# (both on the VPS loopback) -> WireGuard -> lab pod at home (origin -> tee.py -> Paper).
# The VPS only connects outward; nothing of production changes; test processes are capped and watched.
# env: HOME_IP (home end of WireGuard) VPS (ssh target) KEY K (kubectl wrapper) POD OUT (result dir) BOTS (fcns-loadgen for this machine)
#      BIN (dir with gate and <build>/fcns-gateway, <build>/fcns-origin for rc1 ng src; static linux/amd64)
# Bots are b<line of results.jsonl>x<i>, so that each run starts with new players; the pod's ops.json must hold these names (level 4).
#      N (4 players) DUR (60 s) CONDS VARIANTS REPS REP0
# conditions: normal (everyone reconnects halfway: second half has a warm cache), outage (5 s without link), drop (20 -> 2 Mbit/s for 10 s),
#   gwkill / orkill (kill -9 of gateway / origin, started again after 2 s)
set -u
cd "$(dirname "$0")"
DUR=${DUR:-60}; LIFE=$((DUR+60)); N=${N:-4}; T='~/f9a9-tmp'
vps() { ssh -i "$KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ServerAliveInterval=15 "$VPS" "$@"; }
pod() { $K exec -i "$POD" -c net -- sh -c "$1"; }
podkill() { pod 'for p in /proc/[0-9]*; do case "$(tr "\0" " " < $p/cmdline 2>/dev/null)" in /lab/t/*|*tee.py\ 2561[2]*) kill -9 ${p#/proc/};; esac; done; tc qdisc del dev eth0 root 2>/dev/null; true'; }
vpskill() { vps "cd $T 2>/dev/null || exit 0; for f in *.pid; do [ -f \$f ] && kill \$(cat \$f) 2>/dev/null; done; rm -f *.pid; true"; }
tun=
cleanup() { [ -n "$tun" ] && kill $tun 2>/dev/null; vpskill; podkill; }
trap cleanup EXIT
mkdir -p "$OUT"; touch "$OUT/results.jsonl"
(umask 077; head -c 32 /dev/urandom | base64 > "$OUT/key")
pod 'mkdir -p /lab/t'
COPYFILE_DISABLE=1 tar --no-xattrs -C "$BIN" -cf - rc1/fcns-origin ng/fcns-origin src/fcns-origin | pod 'tar -C /lab/t -xf -'
pod 'umask 077; cat > /lab/t/key' < "$OUT/key"
vps "mkdir -p $T && chmod 700 $T"
COPYFILE_DISABLE=1 tar --no-xattrs -C "$BIN" -cf - gate rc1/fcns-gateway ng/fcns-gateway src/fcns-gateway | vps "tar -C $T -xf -"
(cd "$BIN" && shasum -a 256 gate */fcns-gateway) | vps "cd $T && sha256sum -c --quiet" || { echo "ABORT: transfer to the VPS"; exit 1; }
vps "umask 077; cat > $T/key" < "$OUT/key"
SECRET=$(pod 'cat /lab/vsecret')
ssh -i "$KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ServerAliveInterval=15 -o ExitOnForwardFailure=yes -N -L 25689:127.0.0.1:25689 "$VPS" & tun=$!
SHAPE='tc qdisc replace dev eth0 root tbf rate 20mbit burst 32kb latency 100ms'
CAP='systemd-run --user --scope --quiet -p MemoryMax=96M -p MemorySwapMax=0 -p CPUQuota=40% --'

run() {
  local v=$1 c=$2 id=$1-$2-r$3 b=src gy= oy= lives=1 back=127.0.0.1:25688
  case $v in
    raw) b= back=$HOME_IP:31816;;
    rc1) b=rc1;; ng-tcp) b=ng;; tcp) ;;
    quic*) gy="  transport: quic\n  quic_connections: 0\n  quic_addr: \"$HOME_IP:31811\"\n";;
    mux*) gy="  transport: quic\n  quic_connections: 1\n  quic_addr: \"$HOME_IP:31811\"\n";;
  esac
  case $v in *-ctl) gy="$gy  control_stream: true\n";; quic|mux) gy="$gy  control_stream: false\n";; esac
  [ "$b" = src ] && oy='  quic_listen: "0.0.0.0:17810"\n'
  [ "$c" = normal ] && lives=2
  podkill; vpskill
  vps "systemctl is-active --quiet fcns-gateway nginx && [ \$(awk '/MemAvailable/{print int(\$2/1024)}' /proc/meminfo) -ge 150 ]" || { echo "ABORT: VPS guard"; exit 1; }
  pod "cd /lab/t && rm -rf tee known *.log && printf 'origin:\n  listen: \"0.0.0.0:17810\"\n  target_addr: \"127.0.0.1:25612\"\n  auth_key_file: \"/lab/t/key\"\n  known_file: \"/lab/t/known\"\n$oy' > or.yaml
    nohup python3 /lab/tee.py 25612 25610 /lab/t/tee > tee.log 2>&1 &
    [ -n '$b' ] && nohup /lab/t/$b/fcns-origin -c /lab/t/or.yaml > origin.log 2>&1 &
    $SHAPE; sleep 1"
  vps "umask 077; cd $T && rm -rf cache *.log guard.tripped
    printf 'config:\n  bind: 127.0.0.1:25689\n  onlineMode: false\n  forwarding:\n    mode: velocity\n    velocitySecret: %s\n  servers:\n    main: $back\n  try: [main]\n  compression:\n    threshold: 256\n' '$SECRET' > config.yml
    printf 'gateway:\n  listen: \"127.0.0.1:25688\"\n  origin_addr: \"$HOME_IP:31815\"\n  auth_key_file: \"'\$PWD'/key\"\n${gy}cache:\n  dir: \"'\$PWD'/cache\"\n  max_bytes: 64MiB\n  min_free_bytes: 500MiB\n' > gw.yaml
    gwstart() { nohup $CAP timeout $LIFE ./$b/fcns-gateway -c gw.yaml >> gateway.log 2>&1 < /dev/null & echo \$! > gw.pid; }
    [ -n '$b' ] && gwstart
    nohup $CAP timeout $LIFE ./gate > gate.log 2>&1 < /dev/null & echo \$! > gate.pid
    # watchdog: end the test at the first sign of pressure on the production host
    nohup sh -c 'for i in \$(seq $((LIFE/5))); do sleep 5; if ! systemctl is-active --quiet fcns-gateway nginx || [ \$(awk \"/MemAvailable/{print int(\\\$2/1024)}\" /proc/meminfo) -lt 120 ]; then kill \$(cat *.pid) 2>/dev/null; echo tripped > guard.tripped; break; fi; done' > /dev/null 2>&1 < /dev/null & echo \$! > watch.pid
    sleep 1"
  "$BOTS" -role bot -connect 127.0.0.1:25689 -players "$N" -secs "$DUR" -lives $lives -stagger 1s -seq "$OUT" -name "b$(($(wc -l < "$OUT/results.jsonl")))x" > "$OUT/$id.bots" 2> "$OUT/$id.err" & local bots=$!
  sleep $((DUR*2/5))
  case $c in
    outage) pod "tc qdisc replace dev eth0 root netem loss 100%; sleep 5; $SHAPE";;
    drop) pod "tc qdisc replace dev eth0 root tbf rate 2mbit burst 32kb latency 100ms; sleep 10; $SHAPE";;
    gwkill) [ -n "$b" ] && vps "cd $T; pkill -9 -P \$(pgrep -P \$(cat gw.pid) || cat gw.pid) 2>/dev/null; kill -9 \$(pgrep -P \$(cat gw.pid)) \$(cat gw.pid) 2>/dev/null; sleep 2
        nohup $CAP timeout $LIFE ./$b/fcns-gateway -c gw.yaml >> gateway.log 2>&1 < /dev/null & echo \$! > gw.pid; sleep 1";;
    orkill) [ -n "$b" ] && pod "for p in /proc/[0-9]*; do case \"\$(tr '\0' ' ' < \$p/cmdline 2>/dev/null)\" in /lab/t/*/fcns-origin*) kill -9 \${p#/proc/};; esac; done; sleep 2
        nohup /lab/t/$b/fcns-origin -c /lab/t/or.yaml >> /lab/t/origin.log 2>&1 & sleep 1";;
  esac
  wait $bots; sleep 1
  pod 'tc -s -j qdisc show dev eth0; for p in /proc/[0-9]*; do case "$(tr "\0" " " < $p/cmdline 2>/dev/null)" in /lab/t/*/fcns-origin*) kill -USR1 ${p#/proc/}; awk "/VmHWM/{print \"or\",\$2}" $p/status;; esac; done; sleep .3; grep "stats dump" /lab/t/origin.log | tail -1' > "$OUT/$id.home"
  vps "cd $T; for n in gw gate; do [ -f \$n.pid ] || continue; p=\$(pgrep -P \$(cat \$n.pid) | head -1); [ -n \"\$p\" ] || p=\$(cat \$n.pid); echo \"\$n \$(awk '/VmHWM/{print \$2}' /proc/\$p/status) \$(awk '{print (\$14+\$15)}' /proc/\$p/stat)\"; [ \$n = gw ] && kill -USR1 \$p; done; ls guard.tripped 2>/dev/null; sleep .3; grep 'stats dump' gateway.log 2>/dev/null | tail -1" > "$OUT/$id.vps"
  vpskill
  pod 'cd /lab/t/tee && for p in /proc/[0-9]*; do case "$(tr "\0" " " < $p/cmdline 2>/dev/null)" in /lab/t/*/fcns-origin*) kill -9 ${p#/proc/};; esac; done; sleep 1; tar cf - .' > "$OUT/$id.tee.tar"
  python3 wanagg.py "$OUT" "$id" >> "$OUT/results.jsonl"; tail -1 "$OUT/results.jsonl"
}
for r in $(seq "${REP0:-0}" $((${REP0:-0}+${REPS:-1}-1))); do for c in ${CONDS:-normal outage drop gwkill orkill}; do
  for v in $(printf '%s\n' ${VARIANTS:-raw rc1 ng-tcp quic quic-ctl mux mux-ctl} | sort -R); do run $v $c $r; done; done; done
echo WANMC-END
