#!/bin/bash
# Runs fcns-origin inside the test pod (kubectl exec, foreground; its log goes
# to stderr). Signals cannot be sent to it from another exec session in the
# pod (AppArmor), so SIGUSR1 / SIGTERM sent to this script become lines on the
# stdin of one exec session, whose shell signals the origin itself.
# Used by run.mjs in WAN+k8s mode in place of the local origin binary.
# env: K8S_KUBECONFIG, K8S_NS, K8S_POD
set -u
fifo=$(mktemp -u "${TMPDIR:-/tmp}/fcns-origin-ctl.XXXXXX")
mkfifo "$fifo"
trap 'rm -f "$fifo"' EXIT
exec 9<>"$fifo"
kubectl ${K8S_KUBECONFIG:+--kubeconfig "$K8S_KUBECONFIG"} ${K8S_KUBECONFIG:+--request-timeout=0} -n "$K8S_NS" exec -i "$K8S_POD" -- sh -c '/work/fcns-origin -c /work/origin.yaml & p=$!; while read c; do case $c in usr1) kill -USR1 $p;; term) kill -TERM $p; wait $p; exit 0;; esac; done; kill -TERM $p; wait $p' <&9 &
c=$!
trap 'echo usr1 >&9' USR1
trap 'echo term >&9' TERM INT
while kill -0 "$c" 2>/dev/null; do wait "$c"; done
