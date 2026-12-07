#!/bin/bash
# Runs fcns-origin inside the test pod (kubectl exec, foreground; its log goes
# to stderr) and forwards SIGUSR1 / SIGTERM. Used by run.mjs in WAN+k8s mode in
# place of the local origin binary. Arguments are ignored.
# env: K8S_KUBECONFIG, K8S_NS, K8S_POD
set -u
kx() { kubectl --kubeconfig "$K8S_KUBECONFIG" --request-timeout=30s -n "$K8S_NS" exec "$K8S_POD" -- "$@"; }
kx /work/fcns-origin -c /work/origin.yaml </dev/null &
c=$!
trap 'kx pkill -USR1 -x fcns-origin </dev/null' USR1
trap 'kx pkill -TERM -x fcns-origin </dev/null' TERM INT
while kill -0 "$c" 2>/dev/null; do wait "$c"; done
