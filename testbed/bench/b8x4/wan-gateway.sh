#!/bin/bash
# Runs fcns-gateway on the WAN host in the foreground (its log goes to stderr)
# and forwards SIGUSR1 (stats dump) and SIGTERM to it. Used by run.mjs in WAN
# mode in place of the local gateway binary. Arguments are ignored.
# env: WAN_HOST (user@host), WAN_KEY (identity file); the host key must
# already be in known_hosts.
set -u
ssh_vps() {
	ssh -F /dev/null -i "$WAN_KEY" -o IdentitiesOnly=yes -o IdentityAgent=none \
		-o BatchMode=yes -o StrictHostKeyChecking=yes -o ServerAliveInterval=15 "$WAN_HOST" "$@"
}
ssh_vps 'exec "$HOME/fcns-wan/fcns-gateway" -c "$HOME/fcns-wan/gateway.yaml"' &
c=$!
trap 'ssh_vps "pkill -USR1 -x fcns-gateway" </dev/null' USR1
trap 'ssh_vps "pkill -TERM -x fcns-gateway" </dev/null' TERM INT
while kill -0 "$c" 2>/dev/null; do wait "$c"; done
