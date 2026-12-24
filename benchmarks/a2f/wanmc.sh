#!/bin/bash
# Real-WAN Minecraft run. Mac (this script) runs bots -> ssh -L -> test gateway on the VPS loopback
# -> home lab pod (origin, tee, Paper). The VPS only connects outward; nothing of production changes.
# A Gate proxy in front of the test gateway (VPS loopback) does the Velocity forwarding Paper wants.
# env: HOME_IP (home end of the tunnel) VPS (ssh target) KEY K (kubectl wrapper) OUT (result dir)
#      DUR (bot seconds, 90) CONDS, VARIANTS, REPS (1; variant order shuffled), POD (gp), BIN (dir with fcns-gateway fcns-origin a2f-fcn gate, linux/amd64) MINEFLAYER
cd "$(dirname "$0")"
DUR=${DUR:-90}; LIFE=$((DUR+110)); POD=${POD:-gp}
vps() { ssh -i "$KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ServerAliveInterval=15 "$VPS" "$@"; }
pod() { $K exec -i $POD -c net -- sh -c "$1"; }
podkill() { pod 'for p in /proc/[0-9]*; do case "$(tr "\0" " " < $p/cmdline 2>/dev/null)" in /lab/f9a7/*|*tee.py\ 2561[2]*) kill ${p#/proc/};; esac; done; tc qdisc del dev eth0 root 2>/dev/null; true'; }
vpskill() { vps 'cd ~/f9a7-tmp 2>/dev/null || exit 0; for f in *.pid; do [ -f "$f" ] && kill $(cat $f) 2>/dev/null; done; true'; }
tun=
cleanup() { [ -n "$tun" ] && kill $tun 2>/dev/null; vpskill; podkill; }
trap cleanup EXIT
mkdir -p "$OUT"
head -c 24 /dev/urandom | base64 > "$OUT/key"; chmod 600 "$OUT/key"
pod 'mkdir -p /lab/f9a7'
for f in fcns-origin a2f-fcn; do pod "cat > /lab/f9a7/$f && chmod +x /lab/f9a7/$f" < "$BIN/$f"; done
pod 'cat > /lab/f9a7/key; chmod 600 /lab/f9a7/key' < "$OUT/key"
vps 'mkdir -p ~/f9a7-tmp'
COPYFILE_DISABLE=1 tar --no-xattrs -C "$BIN" -cf - fcns-gateway a2f-fcn gate | vps 'tar -C ~/f9a7-tmp -xf -'
vps 'umask 077; cat > ~/f9a7-tmp/key' < "$OUT/key"
{ printf 'config:\n  bind: 127.0.0.1:25689\n  onlineMode: false\n  forwarding:\n    mode: velocity\n    velocitySecret: '; pod 'cat /lab/vsecret'
  printf '\n  servers:\n    main: 127.0.0.1:25688\n  try: [main]\n  compression:\n    threshold: 256\n'; } | vps 'umask 077; cat > ~/f9a7-tmp/config.yml'
ssh -i "$KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ServerAliveInterval=15 -o ExitOnForwardFailure=yes -N -L 25689:127.0.0.1:25689 "$VPS" & tun=$!

# run VARIANT COND
run() {
  local v=$1 c=$2 id=$1-$2-r$3 cc=cubic side= side2= group=--group origin=$HOME_IP:31815 prio= penv= genv=
  case $v in
    tcp) ;;
    tcp-prio) prio=$HOME_IP:31816; penv='FCNS_PRIO_LISTEN=0.0.0.0:17811'; genv="FCNS_PRIO_ADDR=$prio";;
    mux*|adaptive) origin=127.0.0.1:17920; penv='FCNS_PRIO_LISTEN=127.0.0.1:17811'; genv='FCNS_PRIO_ADDR=127.0.0.1:17921 FCNS_MUX_TAG=1'
      case $v in
        mux) side=31811;;
        mux-bbr) side=31812 cc=bbr;;
        adaptive) side=31813 cc=adaptive;;
        mux-shared) side=31814 group= genv='FCNS_PRIO_ADDR=127.0.0.1:17921';;  # one connection for all: no tag
      esac;;
    quic-2) side=31817 side2=31818 origin=127.0.0.1:17920; penv='FCNS_PRIO_LISTEN=127.0.0.1:17811'; genv='FCNS_PRIO_ADDR=127.0.0.1:17921';;
  esac
  podkill; vpskill
  vps "systemctl is-active --quiet fcns-gateway nginx && [ \$(awk '/MemAvailable/{print int(\$2/1024)}' /proc/meminfo) -ge 150 ]" || { echo "ABORT: VPS guard"; exit 1; }
  pod "cd /lab/f9a7 && rm -rf tee known.fcsk && printf 'origin:\n  listen: \"0.0.0.0:17810\"\n  target_addr: \"127.0.0.1:25612\"\n  auth_key_file: \"/lab/f9a7/key\"\n  known_file: \"/lab/f9a7/known.fcsk\"\n' > or.yaml
    nohup python3 /lab/tee.py 25612 25610 /lab/f9a7/tee > tee.log 2>&1 &
    env $penv nohup /lab/f9a7/fcns-origin -c or.yaml > origin.log 2>&1 &
    s() { p=\$1; o=\$2; n=\$3; shift 3; A2F_NO_GSO=1 nohup /lab/f9a7/a2f-fcn server --listen 0.0.0.0:\$p --connect 127.0.0.1:\$o --cert /lab/f9a7/cert\$n.der --transport quic --cc $cc --crypto none \"\$@\" > side\$n.log 2>&1 & }
    if [ -n '$side2' ]; then s $side 17810 ''; s $side2 17811 2
    elif [ -n '$side' ]; then s $side 17810 '' --prio-connect 127.0.0.1:17811 --mux; fi
    tc qdisc add dev eth0 root tbf rate 20mbit burst 32kb latency 100ms; sleep 1"
  [ -n "$side" ] && pod 'cat /lab/f9a7/cert.der' | vps 'cat > ~/f9a7-tmp/cert.der'
  [ -n "$side2" ] && pod 'cat /lab/f9a7/cert2.der' | vps 'cat > ~/f9a7-tmp/cert2.der'
  vps "cd ~/f9a7-tmp && rm -rf cache && printf 'gateway:\n  listen: \"127.0.0.1:25688\"\n  origin_addr: \"$origin\"\n  auth_key_file: \"'\$PWD'/key\"\ncache:\n  dir: \"'\$PWD'/cache\"\n  max_bytes: 64MiB\n  min_free_bytes: 500MiB\n' > gw.yaml
    L='systemd-run --user --scope --quiet -p MemoryMax=96M -p MemorySwapMax=0 -p CPUQuota=40% --'
    if [ -n '$side2' ]; then
      nohup \$L timeout $LIFE ./a2f-fcn client --listen 127.0.0.1:17920 --connect $HOME_IP:$side --transport quic --cc $cc --crypto none --cert cert.der > side.log 2>&1 < /dev/null & echo \$! > side.pid
      nohup \$L timeout $LIFE ./a2f-fcn client --listen 127.0.0.1:17921 --connect $HOME_IP:$side2 --transport quic --cc $cc --crypto none --cert cert2.der > side2.log 2>&1 < /dev/null & echo \$! > side2.pid; sleep 1
    elif [ -n '$side' ]; then nohup \$L timeout $LIFE ./a2f-fcn client --listen 127.0.0.1:17920 --prio-listen 127.0.0.1:17921 --mux $group --connect $HOME_IP:$side --transport quic --cc $cc --crypto none --cert cert.der > side.log 2>&1 < /dev/null & echo \$! > side.pid; sleep 1; fi
    nohup env $genv \$L timeout $LIFE ./fcns-gateway -c gw.yaml > gateway.log 2>&1 < /dev/null & echo \$! > gw.pid
    nohup \$L timeout $LIFE ./gate > gate.log 2>&1 < /dev/null & echo \$! > gate.pid
    # watchdog: end the test at the first sign of pressure on the production host
    nohup sh -c 'for i in \$(seq $((LIFE/5))); do sleep 5; if ! systemctl is-active --quiet fcns-gateway nginx || [ \$(awk \"/MemAvailable/{print int(\\\$2/1024)}\" /proc/meminfo) -lt 120 ]; then kill \$(cat *.pid) 2>/dev/null; echo tripped > guard.tripped; break; fi; done' > /dev/null 2>&1 < /dev/null & echo \$! > watch.pid
    sleep 2"
  [ "$c" = outage ] && { sleep 40; pod 'tc qdisc replace dev eth0 root netem loss 100%'; sleep 5; pod 'tc qdisc replace dev eth0 root tbf rate 20mbit burst 32kb latency 100ms'; } &
  local pids=
  for i in 1 2; do CHAT=1 WALK=1 SEQ="$OUT/$id-$i.seq" node gclient.mjs 127.0.0.1 25689 $DUR "f${v//-/}${c:0:1}$i" > "$OUT/$id-$i.json" 2>"$OUT/$id-$i.err" & pids="$pids $!"; sleep 2; done
  wait $pids; sleep 3
  pod 'tc -s -j qdisc show dev eth0' > "$OUT/$id.tc"
  vps 'cd ~/f9a7-tmp; for n in gw side side2 gate; do [ -f $n.pid ] || continue; p=$(pgrep -P $(cat $n.pid) | head -1); [ -n "$p" ] && echo "$n $(awk "/VmHWM/{print \$2}" /proc/$p/status) $(awk "{print (\$14+\$15)}" /proc/$p/stat)"; done; ls guard.tripped 2>/dev/null; grep -ciE "error|warn" gateway.log' > "$OUT/$id.vps"
  vpskill; vps 'rm -f ~/f9a7-tmp/*.pid'
  for i in 1 2; do pod "cat /lab/f9a7/tee/tee-$i.json" > "$OUT/$id-$i.tee" 2>/dev/null; done
  echo "done $id"
}
for r in $(seq ${REPS:-1}); do for c in ${CONDS:-normal outage}; do
  for v in $(printf '%s\n' ${VARIANTS:-tcp tcp-prio mux mux-bbr mux-shared quic-2 adaptive} | sort -R); do run $v $c $r; done; done; done
echo WANMC-END
