#!/usr/bin/env bash
# End-to-end tests of anytls faketcp with real sing-box processes, in the
# netns.sh topology, as root:
#
#   e2e.sh <sing-box binary> <udpbench binary> [scenario...]
#
# The client sing-box takes UDP on 127.0.0.1:5000 (a direct inbound) to the
# server's echo at 10.71.2.2:7 through an anytls outbound with faketcp.
set -uo pipefail
SB=$1
BENCH=$2
shift 2
DIR=$(cd "$(dirname "$0")" && pwd)
NET=$DIR/netns.sh
WORK=$(mktemp -d)
SCENARIOS=${*:-basic ipv6 flood lossy keepalive flush rst icmp udp udp6 lifetime close mtu renumber legacytc fallback}
# Where the client connects and where its UDP goes; ipv6 changes both.
SERVER=10.71.2.2
TARGET=10.71.2.2
PASS=0
FAIL=0
FAILED=""

openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
	-subj /CN=test -keyout "$WORK/key.pem" -out "$WORK/cert.pem" >/dev/null 2>&1

server_config() { # <faketcp enabled: true|false>
	cat >"$WORK/server.json" <<-EOF
		{
		  "log": {"level": "debug", "timestamp": true},
		  "inbounds": [{
		    "type": "anytls", "tag": "in", "listen": "::", "listen_port": 443,
		    "users": [{"name": "u", "password": "pw"}],
		    "tls": {"enabled": true, "certificate_path": "$WORK/cert.pem", "key_path": "$WORK/key.pem"},
		    "faketcp": {"enabled": $1}
		  }],
		  "outbounds": [{"type": "direct", "tag": "direct"}]
		}
	EOF
}

client_config() { # <extra faketcp options>
	cat >"$WORK/client.json" <<-EOF
		{
		  "log": {"level": "debug", "timestamp": true},
		  "inbounds": [{
		    "type": "direct", "tag": "udp-in", "listen": "127.0.0.1", "listen_port": 5000,
		    "network": "udp", "override_address": "$TARGET", "override_port": 7
		  }],
		  "outbounds": [{
		    "type": "anytls", "tag": "proxy", "server": "$SERVER", "server_port": 443, "password": "pw",
		    "tls": {"enabled": true, "server_name": "test", "insecure": true},
		    "faketcp": {"enabled": true, "heartbeat": "1s", "sessions": 2 $1}
		  }],
		  "route": {"final": "proxy"}
		}
	EOF
}

start() {
	ip netns exec fts "$BENCH" -mode echo -listen "[::]:7" &
	ECHO=$!
	ip netns exec fts env ${SB_ENV:-} "$SB" run -c "$WORK/server.json" >"$WORK/server.log" 2>&1 &
	SERVER=$!
	sleep 0.5
	ip netns exec ftc env ${SB_ENV:-} "$SB" run -c "$WORK/client.json" >"$WORK/client.log" 2>&1 &
	CLIENT=$!
	sleep 1
}

stop() {
	kill $CLIENT $SERVER $ECHO 2>/dev/null
	wait $CLIENT $SERVER $ECHO 2>/dev/null
}

bench() {
	ip netns exec ftc "$BENCH" -to 127.0.0.1:5000 "$@" 2>&1 | sed 's/^/    /'
	return "${PIPESTATUS[0]}"
}

invalid() {
	ip netns exec ftr nft list counter inet ftr invalid | awk '/packets/ {print $2}'
}

check() { # <description> <command...>
	local what=$1
	shift
	if "$@"; then
		echo "  ok: $what"
	else
		echo "  FAIL: $what"
		RESULT=1
	fi
}

for s in $SCENARIOS; do
	echo "=== $s"
	$NET up
	RESULT=0
	SERVER=10.71.2.2
	TARGET=10.71.2.2
	SB_ENV=
	server_config true
	client_config ""
	case $s in
	basic)
		start
		check "ping over faketcp" bench -mode ping -count 10
		check "server took a session over" grep -q "faketcp: session from" "$WORK/server.log"
		check "client did not fall back" bash -c "! grep -q 'faketcp unavailable' $WORK/client.log"
		;;
	ipv6)
		SERVER=fd71:2::2
		TARGET=fd71:2::2
		client_config ""
		start
		check "ping over faketcp on IPv6" bench -mode ping -count 10
		check "flood on IPv6" bench -mode flood -size 1200 -duration 3s -rate 300 -min-delivery 0.98
		check "server took an IPv6 session over" grep -q "faketcp: session from \[fd71" "$WORK/server.log"
		;;
	mtu)
		# The router-server link drops to MTU 1280: the router answers our
		# 1500-byte segments with "fragmentation needed", the client
		# learns the path MTU, and only datagrams that no longer fit are
		# lost.
		start
		check "1200-byte datagrams before" bench -mode flood -size 1200 -duration 1s -rate 50 -min-delivery 0.98
		$NET mtu 1280
		bench -mode flood -size 1200 -duration 1s -rate 50 >/dev/null
		check "1100-byte datagrams after" bench -mode flood -size 1100 -duration 2s -rate 50 -min-delivery 0.98
		check "1300-byte datagrams are dropped, not stalling the flow" bench -mode flood -size 1300 -duration 1s -rate 20 -min-delivery 0 -max-delivery 0
		check "small datagrams still flow" bench -mode ping -count 3
		;;
	renumber)
		# The client's address changes: its sessions' 4-tuples are gone,
		# and it replaces them at once instead of waiting for heartbeats.
		start
		(sleep 3 && $NET renumber) &
		check "short outage when the address changes" bench -mode watch -duration 10s -interval 20ms -max-gap 2s -min-delivery 0.7
		check "client replaced its sessions" grep -q "replacing sessions" "$WORK/client.log"
		;;
	legacytc)
		# The clsact attachment older kernels use, forced here.
		SB_ENV=SING_BOX_FAKETCP_LEGACY_TC=1
		start
		check "egress filter is a clsact one" bash -c "ip netns exec ftc tc filter show dev c0 egress | grep -q faketcp_egress"
		check "ping over faketcp" bench -mode ping -count 5
		check "flood" bench -mode flood -size 1200 -duration 3s -rate 300 -min-delivery 0.98
		stop
		check "filter removed on exit" bash -c "! ip netns exec ftc tc filter show dev c0 egress | grep -q faketcp_egress"
		start
		;;
	flood)
		start
		check "500 Mbit/s each way without loss" bench -mode flood -size 1200 -duration 5s -rate 500 -min-delivery 0.98
		echo "  saturation (informational):"
		bench -mode flood -size 1200 -duration 5s
		;;
	lossy)
		$NET netem "delay 5ms 2ms loss 3% reorder 10% 50%"
		start
		check "lossy path delivers ~97% each way" bench -mode watch -duration 10s -interval 10ms -min-delivery 0.9
		;;
	keepalive)
		# Established entries expire after 5s; heartbeats every 1s keep them.
		$NET short-timeout 5
		start
		bench -mode ping -count 2 >/dev/null
		sleep 12
		check "session alive after 12s idle" bench -mode ping -count 5
		;;
	flush)
		# The router loses its state: both sessions die (no SYN, no state),
		# the client notices within DeadAfter and dials new ones.
		start
		(sleep 3 && $NET flush >/dev/null 2>&1) &
		check "flow recovers after state loss" bench -mode watch -duration 15s -interval 50ms -max-gap 9s -min-delivery 0.4
		check "client saw sessions die" grep -q "faketcp: session closed" "$WORK/client.log"
		;;
	rst)
		# An injected RST to the client is ignored while the path works.
		start
		(sleep 2 && ip netns exec ftr python3 "$DIR/inject_rst.py" c1 443) &
		check "no outage from an injected RST" bench -mode watch -duration 6s -interval 20ms -max-gap 500ms
		check "client logged the reset" grep -q "reset received" "$WORK/client.log"
		;;
	icmp)
		# Spoofed ICMP port-unreachable messages about the client's UDP
		# sockets surface as ECONNREFUSED there; they must not end sessions.
		start
		bench -mode ping -count 2 >/dev/null
		PORTS=$(ip netns exec ftc ss -Hun state established dst 10.71.2.2:443 | awk '{split($3, a, ":"); print a[length(a)]}')
		check "client has faketcp UDP sockets" test -n "$PORTS"
		(sleep 2 && ip netns exec ftr python3 "$DIR/inject_icmp.py" 10.71.1.2 10.71.2.2 443 $PORTS >/dev/null) &
		check "no outage from spoofed ICMP" bench -mode watch -duration 6s -interval 20ms -max-gap 500ms
		check "no session ended" bash -c "! grep -q 'faketcp: session closed' $WORK/client.log"
		;;
	udp)
		# Real UDP to a flow's UDP socket, made to look like an RST, is
		# dropped before it reaches the session.
		start
		bench -mode ping -count 2 >/dev/null
		PORTS=$(ip netns exec ftc ss -Hun state established dst 10.71.2.2:443 | awk '{split($3, a, ":"); print a[length(a)]}')
		check "client has faketcp UDP sockets" test -n "$PORTS"
		(sleep 2 && ip netns exec ftr python3 "$DIR/inject_udp.py" 10.71.1.2 10.71.2.2 443 $PORTS >/dev/null) &
		check "no outage from forged UDP" bench -mode watch -duration 5s -interval 20ms -max-gap 500ms
		check "session saw no reset" bash -c "! grep -q 'reset received' $WORK/client.log"
		;;
	udp6)
		# The same over IPv6, hidden behind more extension headers than the
		# ingress program walks: it cannot find the ports, and drops the
		# packet because its addresses are a flow's.
		SERVER=fd71:2::2
		TARGET=fd71:2::2
		client_config ""
		start
		bench -mode ping -count 2 >/dev/null
		PORTS=$(ip netns exec ftc ss -Hun state established dst '[fd71:2::2]:443' | awk '{n = split($3, a, ":"); print a[n]}')
		check "client has faketcp UDP sockets" test -n "$PORTS"
		MAC=$(ip netns exec ftc cat /sys/class/net/c0/address)
		(sleep 2 && ip netns exec ftr python3 "$DIR/inject_udp6.py" c1 "$MAC" fd71:1::2 fd71:2::2 443 $PORTS >/dev/null) &
		check "no outage from hidden forged UDP" bench -mode watch -duration 5s -interval 20ms -max-gap 500ms
		check "session saw no reset" bash -c "! grep -q 'reset received' $WORK/client.log"
		;;
	lifetime)
		# Sessions are replaced every ~3s, the new one opened first.
		client_config ', "max_lifetime": "3s"'
		start
		check "no outage across replacements" bench -mode watch -duration 12s -interval 20ms -max-gap 500ms -min-delivery 0.97
		;;
	close)
		start
		bench -mode ping -count 2 >/dev/null
		kill $CLIENT
		wait $CLIENT 2>/dev/null
		sleep 2
		check "server saw a graceful close" grep -q "closed by the peer" "$WORK/server.log"
		check "router state left ESTABLISHED" bash -c "! ip netns exec ftr conntrack -L -p tcp --dport 443 2>/dev/null | grep -q ESTABLISHED"
		;;
	fallback)
		# The server does not offer faketcp: UDP goes over anytls streams.
		server_config false
		start
		check "ping over the fallback" bench -mode ping -count 5
		check "client fell back" grep -q "faketcp unavailable" "$WORK/client.log"
		;;
	esac
	# After a state loss the dead sessions' segments are invalid, as expected.
	if [ $s != flush ]; then
		check "router saw no invalid packets" test "$(invalid)" = 0
	fi
	stop
	if [ $RESULT = 0 ]; then
		PASS=$((PASS + 1))
	else
		FAIL=$((FAIL + 1))
		FAILED="$FAILED $s"
		echo "  --- client log (tail)"
		tail -n 25 "$WORK/client.log" | sed 's/^/    /'
		echo "  --- server log (tail)"
		tail -n 25 "$WORK/server.log" | sed 's/^/    /'
	fi
done
$NET down
echo "=== $PASS passed, $FAIL failed${FAILED:+:$FAILED}"
rm -rf "$WORK"
[ $FAIL = 0 ]
