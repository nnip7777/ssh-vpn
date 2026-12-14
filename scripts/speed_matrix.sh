#!/bin/bash
# Channel speed matrix: VPS↔client only (no internet speedtest).
# Prereq: client connected, server control HTTP on127.0.0.1:9091.
#
# Modes:
#   tunnel — through VPN (SSH + channel balancing) to10.8.0.1:19999
#   raw    — direct TCP to public IP:19999 (no VPN, no SSH)
#
# Channel plan is set by client extra_ports (equal R/W split):
#  1 ch  : extra=[]
#   1+1   : extra=[2223]           →2 ports →1R+1W
#   2+2   : extra=[2223,2224,2225] →4 ports →2R+2W
#   4+4   : extra=[2223..2229]     →8 ports →4R+4W
#
# Encryption none: set security.encryption: none in BOTH server.yaml and
# client.yaml, restart BOTH, then run this script.
set -euo pipefail

CTL="${CTL:-http://127.0.0.1:9091/speedtest}"
CONNS="${CONNS:-4}"
BYTES="${BYTES:-16777216}" #16 MiB per direction per connection
LABEL="${LABEL:-run}"

run() {
  local target="$1"
  echo "=== ${LABEL} target=${target} conns=${CONNS} ==="
  curl -sS -m 120 -X POST "$CTL" \
    -H 'Content-Type: application/json' \
    -d "{\"target\":\"${target}\",\"conns\":${CONNS},\"bytes\":${BYTES}}" \
    | python3 -m json.tool 2>/dev/null || echo "(no json)"
  echo
}

case "${1:-all}" in
  tunnel) run tunnel ;;
  raw)    run raw ;;
  all)
    run raw
    run tunnel
    ;;
  *)
    echo "usage: $0 [tunnel|raw|all]"
    exit 1
    ;;
esac
