#!/bin/bash
# Traffic shaping VPS→client: cap ONLY traffic to CLIENT_IP so the slow last
# mile never builds a standing queue (bufferbloat → RTT spikes → single-flow
# TCP collapses to ~2.8Mbps). All other VPS traffic passes unshaped.
set -e
DEV="${DEV:-eth0}"
CLIENT_IP="${CLIENT_IP:-91.78.2.169}"
RATE="${RATE:-8mbit}"
CEIL="${CEIL:-9mbit}"
TC="$(command -v tc || echo /sbin/tc)"

apply() {
    "$TC" qdisc del dev "$DEV" root 2>/dev/null || true
    "$TC" qdisc add dev "$DEV" root handle 1: htb default 10
    "$TC" class add dev "$DEV" parent 1: classid 1:10 htb rate 1gbit ceil 1gbit
    "$TC" class add dev "$DEV" parent 1: classid 1:1 htb rate "$RATE" ceil "$CEIL" burst 64kb
    "$TC" filter add dev "$DEV" parent 1: protocol ip u32 match ip dst "$CLIENT_IP"/32 flowid 1:1
    "$TC" qdisc add dev "$DEV" parent 1:1 handle 10: fq_codel
    "$TC" qdisc add dev "$DEV" parent 1:10 handle 20: fq_codel
    echo "shaping applied: $DEV → $CLIENT_IP at $RATE/$CEIL"
    "$TC" filter show dev "$DEV" parent 1:
}

rollback() {
    "$TC" qdisc del dev "$DEV" root 2>/dev/null || true
    "$TC" qdisc add dev "$DEV" root fq_codel
    echo "shaping rolled back (fq_codel restored)"
}

case "${1:-apply}" in
    apply) apply ;;
    rollback) rollback ;;
    *) echo "usage: $0 [apply|rollback]"; exit 1 ;;
esac
