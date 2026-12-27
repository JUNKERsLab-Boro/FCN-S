#!/bin/bash
# Soak with real Paper over the real WAN. Pod at home: Paper (with Geyser and Floodgate) <- tee.py chain <- origin. VPS: test gateway and bots,
# loopback only, capped, watched. Both sides run and log on their own: this machine may sleep or lose its connection.
#   soak.sh start | status | stop | collect
# env: HOME_IP VPS KEY K POD; SECS (default 15300 = 4 h 15 min) N (8) NAME (bot name prefix, operators on the server) OUT (collect: directory)
# The pod has /lab/srv (Paper, offline mode, no proxy forwarding), /lab/tee.py and /lab/bin/fcns-origin; the VPS gets BIN/fcns-gateway and BIN/fcns-loadgen.
set -u
SECS=${SECS:-15300}; N=${N:-8}; NAME=${NAME:-s0x}; LIFE=$((SECS+60)); T='~/f9a10-soak'
vps() { ssh -i "$KEY" -o IdentitiesOnly=yes -o BatchMode=yes "$VPS" "$@"; }
pod() { $K exec -i "$POD" -c net -- sh -c "$1"; }
CAP() { echo "systemd-run --user --scope --quiet -p MemoryMax=$1M -p MemorySwapMax=0 -p CPUQuota=$2% --"; }
case $1 in
start)
  vps "systemctl is-active --quiet fcns-gateway nginx && [ \$(awk '/MemAvailable/{print int(\$2/1024)}' /proc/meminfo) -ge 200 ] && mkdir -p $T/seq && chmod 700 $T" || { echo 'ABORT: VPS guard'; exit 1; }
  COPYFILE_DISABLE=1 tar --no-xattrs -C "$BIN" -cf - fcns-gateway fcns-loadgen | vps "tar -C $T -xf -"
  (cd "$BIN" && shasum -a 256 fcns-gateway fcns-loadgen) | vps "cd $T && sha256sum -c --quiet" || { echo 'ABORT: transfer'; exit 1; }
  pod 'umask 077; mkdir -p /lab/soak/tee; [ -f /lab/soak/key ] || head -c 32 /dev/urandom | base64 > /lab/soak/key; cat /lab/soak/key' | vps "umask 077; cat > $T/key"
  pod "cd /lab/soak && rm -rf tee known *.log && mkdir tee && printf 'origin:\n  listen: \"0.0.0.0:17810\"\n  quic_listen: \"0.0.0.0:17810\"\n  target_addr: \"127.0.0.1:25612\"\n  auth_key_file: \"/lab/soak/key\"\n  known_file: \"/lab/soak/known\"\n' > o.yaml
    setsid nohup python3 /lab/tee.py 25612 25610 /lab/soak/tee chain > tee.log 2>&1 < /dev/null &
    cd /lab/soak; setsid nohup /lab/bin/fcns-origin -c o.yaml > origin.log 2>&1 < /dev/null & echo \$! > or.pid
    tc qdisc replace dev eth0 root tbf rate 20mbit burst 32kb latency 100ms
    setsid nohup sh -c 'while sleep 30; do p=\$(pgrep -f \"^/lab/bin/fcns-origin\" | head -1); [ -n \"\$p\" ] || { echo \"\$(date +%s) died\"; continue; }; kill -USR1 \$p; echo \"\$(date +%s) \$(awk \"/VmRSS/{print \\\$2}\" /proc/\$p/status) \$(ls /proc/\$p/fd | wc -l) \$(awk \"{print \\\$14+\\\$15}\" /proc/\$p/stat)\"; done' > proc.log 2>&1 < /dev/null & sleep 1; pgrep -f \"^/lab/bin/fcns-origin\" || echo ORIGIN-MISSING"
  vps "umask 077; cd $T && rm -rf cache *.log *.out seq tripped && mkdir seq
    printf 'gateway:\n  listen: \"127.0.0.1:25688\"\n  origin_addr: \"$HOME_IP:31815\"\n  transport: quic\n  quic_addr: \"$HOME_IP:31811\"\n  auth_key_file: \"'\$PWD'/key\"\ncache:\n  dir: \"'\$PWD'/cache\"\n  max_bytes: 128MiB\n  min_free_bytes: 500MiB\n' > gw.yaml
    nohup $(CAP 130 40) timeout $LIFE ./fcns-gateway -c gw.yaml > gateway.log 2>&1 < /dev/null & echo \$! > gw.pid
    sleep 1; date +%s > t0
    nohup $(CAP 64 40) timeout $LIFE ./fcns-loadgen -role bot -connect 127.0.0.1:25688 -players $N -secs $SECS -stagger 2s -chain -seq seq -name $NAME > bots.out 2> bots.log < /dev/null & echo \$! > bots.pid
    nohup sh -c 'n=0; while sleep 15; do n=\$((n+1)); m=\$(awk \"/MemAvailable/{print int(\\\$2/1024)}\" /proc/meminfo); p=\$(pgrep -f \"^./fcns-gateway -c gw.yaml\" | tail -1)
      [ -n \"\$p\" ] || { echo \"\$(date +%s) died\"; break; }
      echo \"\$(date +%s) \$m \$(awk \"/VmRSS/{print \\\$2}\" /proc/\$p/status) \$(ls /proc/\$p/fd | wc -l) \$(awk \"{print \\\$14+\\\$15}\" /proc/\$p/stat) \$(ss -tnH state established \"( sport = :25688 )\" | wc -l)\"
      [ \$((n%4)) = 0 ] && kill -USR1 \$p
      if ! systemctl is-active --quiet fcns-gateway nginx || [ \$m -lt 110 ]; then kill \$(cat gw.pid bots.pid); echo \"\$(date +%s) \$m\" > tripped; break; fi; done' > proc.log 2>&1 < /dev/null & echo \$! > watch.pid; sleep 25; tail -1 proc.log"
  ;;
status)
  vps "cd $T; ls tripped 2>/dev/null; echo \"\$(( \$(date +%s) - \$(cat t0) )) s: epoch free gwRSS fd cpu online\"; tail -1 proc.log; awk 'NF==6 && \$6<$N{c++} END{print c+0, \"samples with fewer than $N online\"}' proc.log; cat bots.log; wc -l < bots.out; grep 'stats dump' gateway.log | tail -1 | grep -o 'QuicSessions[^,]*\|QuicDials[^,]*\|TcpFallbacks[^,]*\|QuicOutages[^,]*\|Corrupt[^,]*\|DeltaFails[^,]*\|RefHits[^,]*\|RefMisses[^,]*\|Goroutines[^,]*' | tr '\n' ' '"
  pod 'tail -1 /lab/soak/proc.log; grep -c died /lab/soak/proc.log; cat /lab/soak/tee.log | tail -3; tail -1 /lab/srv/logs/latest.log';;
collect)
  mkdir -p "$OUT"; vps "cd $T && tar -czf - --exclude=key --exclude=cache --exclude='fcns-*' ." | tar -xzf - -C "$OUT"
  mkdir -p "$OUT/home"; pod 'cd /lab/soak && tar -czf - --exclude=key --exclude=known .' | tar -xzf - -C "$OUT/home";;
stop)
  vps "cd $T 2>/dev/null && kill \$(cat watch.pid bots.pid gw.pid) 2>/dev/null; true"
  pod 'pkill -f "^/lab/bin/fcns-origin"; pkill -f "tee.py 25612"; pkill -f "while sleep 30"; tc qdisc del dev eth0 root 2>/dev/null; true';;
esac
