#!/bin/sh
# Kernel-level mobile network emulation for Linux CI runners (needs NET_ADMIN).
# Complements internal/netsim (which emulates loss *effects* in user space).
#   sudo deploy/netem/netem.sh lo 4g-typ   # apply
#   sudo deploy/netem/netem.sh lo off      # remove
set -eu
dev=${1:?interface}; profile=${2:?profile}
tc qdisc del dev "$dev" root 2>/dev/null || true
case "$profile" in
  4g-good) tc qdisc add dev "$dev" root netem delay 25ms 8ms distribution normal loss 0.2% rate 12mbit ;;
  4g-typ)  tc qdisc add dev "$dev" root netem delay 45ms 15ms distribution normal loss 1% rate 5mbit ;;
  4g-poor) tc qdisc add dev "$dev" root netem delay 90ms 40ms distribution normal loss 3% rate 1500kbit ;;
  3g-edge) tc qdisc add dev "$dev" root netem delay 200ms 75ms distribution normal loss 5% rate 384kbit ;;
  off) ;;
  *) echo "unknown profile" >&2; exit 2 ;;
esac
