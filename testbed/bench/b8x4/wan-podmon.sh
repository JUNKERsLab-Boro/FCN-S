#!/bin/bash
# One line per 10 s: time, pods of the test namespace, the test node, the production Minecraft pod.
# env: K8S_KUBECONFIG, K8S_NS, K8S_NODE
kc() { kubectl ${K8S_KUBECONFIG:+--kubeconfig "$K8S_KUBECONFIG"} ${K8S_KUBECONFIG:+--request-timeout=15s} "$@" 2>/dev/null; }
while :; do
	pods=$(kc -n "$K8S_NS" top pod --no-headers | tr -s ' ' | tr '\n' ';')
	node=$(kc top node "$K8S_NODE" --no-headers | tr -s ' ')
	prod=$(kc -n hexbox-mc-prod top pod hexbox-mc-0 --no-headers | tr -s ' ')
	echo "$(date +%s) $pods | $node PROD $prod"
	sleep 10
done
