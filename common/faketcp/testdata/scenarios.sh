#!/usr/bin/env bash
# Runs the faketcp PoC scenarios in the netns.sh topology, as root.
#   scenarios.sh <faketcp-poc binary> [scenario...]
set -uo pipefail
BIN=$1
shift
DIR=$(cd "$(dirname "$0")" && pwd)
NET=$DIR/netns.sh
LOG=$(mktemp)
SCENARIOS=${*:-ping up down lossy idle-timeout flush rst}

server_start() {
	ip netns exec fts "$BIN" -mode server -iface s0 -listen 10.71.2.2:9443 "$@" >$LOG 2>&1 &
	SERVER=$!
	sleep 0.5
}
server_stop() {
	kill $SERVER 2>/dev/null
	wait $SERVER 2>/dev/null
	sed 's/^/  server: /' $LOG
}
client() {
	ip netns exec ftc timeout 60 "$BIN" -mode client -iface c0 -server 10.71.2.2:9443 "$@" 2>&1 | sed 's/^/  client: /'
	return "${PIPESTATUS[0]}"
}
invalid() {
	ip netns exec ftr nft list counter inet ftr invalid | awk '/packets/ {print $2}'
}

for s in $SCENARIOS; do
	echo "=== $s"
	$NET up
	server_start
	case $s in
	ping) client -test ping -count 5 ;;
	up) client -test up -duration 5s ;;
	down) client -test down -duration 5s ;;
	lossy)
		# Loss and reordering between router and server: there is no
		# retransmission, and strict window tracking must still accept
		# every segment that arrives.
		$NET netem "delay 5ms 2ms loss 3% reorder 10% 50% limit 100000"
		client -test down -duration 5s
		client -test up -duration 5s
		;;
	idle-timeout)
		# Established entries expire after 5s: idling 12s with a probe every
		# 2s must keep the entry; idling without one must lose it.
		$NET short-timeout 5
		client -test idle -duration 12s -keepalive 2s -count 3
		echo "  with keepalive: exit $?"
		client -test idle -duration 12s -count 3
		echo "  without keepalive: exit $? (expect 1)"
		;;
	flush)
		# Conntrack loses its state mid-session (router reboot): with loose
		# pickup off, the next segments are invalid and dropped.
		(sleep 2 && $NET flush) &
		client -test idle -duration 4s -keepalive 1s -count 3
		echo "  after flush: exit $? (expect 1: state cannot be rebuilt without a SYN)"
		;;
	rst)
		# An RST injected towards the client is seen and ignored; the
		# session keeps working.
		(sleep 2 && ip netns exec ftr python3 "$DIR/inject_rst.py" c1) &
		client -test idle -duration 4s -keepalive 1s -count 3
		echo "  after rst: exit $?"
		;;
	esac
	echo "  router invalid packets: $(invalid)"
	server_stop
done
$NET down
