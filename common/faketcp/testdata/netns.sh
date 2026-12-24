#!/usr/bin/env bash
# Topology for the faketcp PoC, run as root:
#
#   ftc (10.71.1.2, veth c0) -- ftr (router: c1 10.71.1.1, s1 10.71.2.1) -- fts (10.71.2.2, veth s0)
#   with IPv6 fd71:1::2 -- fd71:1::1, fd71:2::1 -- fd71:2::2
#
# The router tracks TCP strictly (invalid packets are counted and dropped,
# be_liberal off) and masquerades the client, like a home gateway.
#
#   netns.sh up | down | stats | flush | short-timeout <seconds> | netem "<args>" | mtu <n>
set -euo pipefail

C=ftc R=ftr S=fts

up() {
	down 2>/dev/null || true
	ip netns add $C
	ip netns add $R
	ip netns add $S
	ip link add c0 netns $C type veth peer name c1 netns $R
	ip link add s0 netns $S type veth peer name s1 netns $R
	ip -n $C addr add 10.71.1.2/24 dev c0
	ip -n $R addr add 10.71.1.1/24 dev c1
	ip -n $R addr add 10.71.2.1/24 dev s1
	ip -n $S addr add 10.71.2.2/24 dev s0
	ip -n $C addr add fd71:1::2/64 dev c0 nodad
	ip -n $R addr add fd71:1::1/64 dev c1 nodad
	ip -n $R addr add fd71:2::1/64 dev s1 nodad
	ip -n $S addr add fd71:2::2/64 dev s0 nodad
	for ns in $C $R $S; do ip -n $ns link set lo up; done
	ip -n $C link set c0 up
	ip -n $R link set c1 up
	ip -n $R link set s1 up
	ip -n $S link set s0 up
	ip -n $C route add default via 10.71.1.1
	ip -n $S route add default via 10.71.2.1
	ip -n $C -6 route add default via fd71:1::1
	ip -n $S -6 route add default via fd71:2::1
	ip netns exec $R sysctl -qw net.ipv4.ip_forward=1
	ip netns exec $R sysctl -qw net.ipv6.conf.all.forwarding=1
	ip netns exec $C sysctl -qw net.ipv4.conf.c0.promote_secondaries=1
	ip netns exec $R sysctl -qw net.netfilter.nf_conntrack_tcp_be_liberal=0 2>/dev/null || modprobe nf_conntrack
	ip netns exec $R sysctl -qw net.netfilter.nf_conntrack_tcp_be_liberal=0
	ip netns exec $R sysctl -qw net.netfilter.nf_conntrack_tcp_loose=0
	# Router GRO would hand the client veth merged segments.
	for dev in c1 s1; do ip netns exec $R ethtool -K $dev gro off tso off gso off >/dev/null 2>&1 || true; done
	ip netns exec $R nft -f - <<-'EOF'
		table inet ftr {
			counter invalid {}
			chain forward {
				type filter hook forward priority 0; policy accept;
				ct state invalid counter name invalid drop
			}
			chain postrouting {
				type nat hook postrouting priority 100;
				oifname "s1" masquerade
			}
		}
	EOF
}

down() {
	for ns in $C $R $S; do ip netns del $ns 2>/dev/null || true; done
}

case "${1:-}" in
up) up ;;
down) down ;;
stats)
	ip netns exec $R nft list counter inet ftr invalid
	ip netns exec $R conntrack -L -p tcp 2>/dev/null || true
	;;
flush) ip netns exec $R conntrack -F ;;
short-timeout) ip netns exec $R sysctl -qw net.netfilter.nf_conntrack_tcp_timeout_established="$2" ;;
netem) ip netns exec $R tc qdisc replace dev s1 root netem $2 ;;
mtu) ip -n $R link set s1 mtu "$2"; ip -n $S link set s0 mtu "$2" ;;
renumber)
	# The client moves to another address on the same link.
	ip -n $C addr add 10.71.1.3/24 dev c0
	ip -n $C addr del 10.71.1.2/24 dev c0
	;;
*)
	echo "usage: $0 up|down|stats|flush|short-timeout <s>|netem '<args>'|mtu <n>" >&2
	exit 2
	;;
esac
