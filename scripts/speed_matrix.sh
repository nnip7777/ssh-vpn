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
#
# Usage: speed_matrix.sh [tunnel|raw|all]   env: CONNS BYTES LABEL DIR
# DIR=down|up runs a single phase (default: both sequentially via separate calls).
set -euo pipefail

CTL="${CTL:-http://127.0.0.1:9091/speedtest}"
CONNS="${CONNS:-4}"
BYTES="${BYTES:-4194304}" #4 MiB per direction per connection
LABEL="${LABEL:-run}"
DIR="${DIR:-}" # empty = both in one call; down|up = single phase

run() {
  local target="$1"
  local dir="${2:-}"
  echo "=== ${LABEL} target=${target} conns=${CONNS} dir=${dir:-both} ==="
  local djson="\"dir\":\"${dir}\""
  if [ -z "$dir" ]; then djson="\"dir\":\"\""; fi
  curl -sS -m 320 -X POST "$CTL" \
    -H 'Content-Type: application/json' \
    -d "{\"target\":\"${target}\",\"conns\":${CONNS},\"bytes\":${BYTES},${djson}}" \
    | python3 -m json.tool 2>/dev/null || echo "(no json)"
  echo
}

run_split() {
  local target="$1"
  run "$target" down
  run "$target" up
}

case "${1:-all}" in
  tunnel)
    if [ -n "$DIR" ]; then run tunnel "$DIR"; else run_split tunnel; fi
    ;;
  raw)
    if [ -n "$DIR" ]; then run raw "$DIR"; else run_split raw; fi
    ;;
  all)
    if [ -n "$DIR" ]; then
      run raw "$DIR"
      run tunnel "$DIR"
    else
      run_split raw
      run_split tunnel
    fi
    ;;
  *)
    echo "usage: $0 [tunnel|raw|all]  (env: CONNS BYTES LABEL DIR=down|up)"
    exit 1
    ;;
esac
