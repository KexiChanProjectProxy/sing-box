// SPDX-License-Identifier: GPL-2.0
//
// FakeTCP dataplane.
//
// A taken-over TCP connection carries datagrams that user space sends and
// receives on an ordinary connected UDP socket. The packets are the same
// length in both forms: the UDP payload holds TCP header bytes 8..doff*4
// (ack, data offset, flags, window, checksum, urgent pointer, options)
// followed by the segment payload, so the programs below only rewrite fields
// and never move data.
//
//   egress  (tc):  UDP -> TCP. The source port becomes the TCP port, seq comes
//                  from flow.snd_nxt, ack from flow.rcv_nxt, the timestamp
//                  option from the clock and flow.ts_recent, and the checksum
//                  is completed from the partial sum user space left in it.
//   ingress (xdp): TCP -> UDP. The destination port becomes the UDP port, seq
//                  is kept in the checksum and urgent pointer fields, and the
//                  UDP checksum is zero.
//
// User space owns flow.state, flow.rcv_nxt and flow.ts_recent; it advances
// the last two only for segments whose payload authenticates, so a segment
// made up off the path cannot move what this side acknowledges. The TCP
// header itself is not authenticated: one on the path can, but it can drop
// the packets as well.

#include <linux/bpf.h>
#include <linux/if_ether.h>
#include <linux/in.h>
#include <linux/ip.h>
#include <linux/ipv6.h>
#include <linux/pkt_cls.h>
#include <bpf/bpf_endian.h>
#include <bpf/bpf_helpers.h>

#define READ_ONCE(x) (*(volatile typeof(x) *)&(x))
#define WRITE_ONCE(x, v) (*(volatile typeof(x) *)&(x) = (v))

#define MAX_FLOWS 4096

#define FLOW_FREE 0
#define FLOW_HANDOVER 1
#define FLOW_ESTABLISHED 2
#define FLOW_CLOSING 3
#define FLOW_GUARD 4

#define FLOW_F_TIMESTAMPS 1

// Bits in the reserved nibble of TCP byte 12 that user space sets to instruct
// the egress program. They are cleared before the packet leaves.
#define INSTR_KEEPALIVE 1 // seq = snd_nxt - 1 and snd_nxt is not advanced

#define TCP_FLAG_FIN 0x01
#define TCP_FLAG_SYN 0x02
#define TCP_FLAG_RST 0x04

struct tuple {
	__u8 family; // 4 or 6
	__u8 pad[3];
	__be16 local_port;
	__be16 remote_port;
	__be32 local_addr[4];
	__be32 remote_addr[4];
};

struct flow {
	__u32 state;
	__u32 flags;
	__u32 snd_nxt;
	__u32 rcv_nxt;
	__u32 handover_rcv; // FLOW_HANDOVER: capture payload at or after this seq
	__u32 ts_recent;
	__u32 ts_offset; // TSval = ms(ktime) + ts_offset
	__be16 tcp_port;
	__be16 udp_port;
	__u64 rx_packets;
	__u64 rx_bytes;
	__u64 tx_packets;
	__u64 tx_bytes;
	__u64 rx_passed;
	__u64 kernel_dropped;
	__u64 tx_dropped;
	__u32 ts_seen; // last TSval seen on the tuple, authenticated or not
	__u32 pad;
};

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(map_flags, BPF_F_MMAPABLE);
	__uint(max_entries, MAX_FLOWS);
	__type(key, __u32);
	__type(value, struct flow);
} flows SEC(".maps");

// TCP tuple (as seen locally) -> flow id.
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, MAX_FLOWS);
	__type(key, struct tuple);
	__type(value, __u32);
} tcp_index SEC(".maps");

// UDP tuple (local UDP port, remote address and TCP port) -> flow id.
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, MAX_FLOWS);
	__type(key, struct tuple);
	__type(value, __u32);
} udp_index SEC(".maps");

// Address pair (ports zero) -> how many flows have it. A packet between the
// pair whose ports cannot be found may belong to a taken-over tuple, and is
// dropped rather than let reach its frozen socket.
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, MAX_FLOWS);
	__type(key, struct tuple);
	__type(value, __u32);
} pair_index SEC(".maps");

static __always_inline int seq_before(__u32 a, __u32 b)
{
	return (__s32)(a - b) < 0;
}

// Byte offsets inside the L4 header, shared by both forms.
#define L4_SPORT 0
#define L4_DPORT 2
#define L4_SEQ 4 // TCP seq; UDP length and checksum
#define L4_ACK 8
#define L4_OFF 12
#define L4_FLAGS 13
#define L4_CSUM 16
#define L4_URG 18
#define L4_TSOPT 20 // NOP NOP kind=8 len=10 TSval TSecr
#define TCP_MIN_LEN 20
#define TCP_TS_LEN 32

struct parsed {
	__u32 l3;
	__u32 l4;
	__u32 l4_len;
	__u8 family;
	__u8 proto;
	// opts is set for IPv4 with options, a first IPv4 fragment, or IPv6
	// with extension headers: the tuple is known, but the packet is never
	// rewritten.
	__u8 opts;
};

#define IPV6_EXT_MAX 6

// parse results below zero: not a packet this program cares about, or an IP
// packet of the addresses in t whose ports cannot be found (a fragment past
// the first, or IPv6 extension headers it does not walk).
#define PARSE_NONE -1
#define PARSE_HIDDEN -2

static __always_inline int ipv6_ext(__u8 next)
{
	return next == 0 || next == 43 || next == 44 || next == 50 || next == 51 ||
	       next == 60 || next == 135 || next == 139 || next == 140;
}

// parse handles Ethernet with IPv4 or IPv6.
static __always_inline int parse(void *data, void *data_end, struct parsed *p,
				 struct tuple *t, int ingress)
{
	struct ethhdr *eth = data;
	if ((void *)(eth + 1) > data_end)
		return PARSE_NONE;
	p->l3 = sizeof(*eth);
	if (eth->h_proto == bpf_htons(ETH_P_IP)) {
		struct iphdr *ip = data + p->l3;
		if ((void *)(ip + 1) > data_end)
			return PARSE_NONE;
		t->family = 4;
		if (ingress) {
			t->local_addr[0] = ip->daddr;
			t->remote_addr[0] = ip->saddr;
		} else {
			t->local_addr[0] = ip->saddr;
			t->remote_addr[0] = ip->daddr;
		}
		if (ip->ihl < 5)
			return PARSE_NONE;
		if (ip->frag_off & bpf_htons(0x1fff))
			return PARSE_HIDDEN;
		__u32 ihl = (ip->ihl & 0xf) * 4;
		p->opts = ihl != sizeof(*ip) || (ip->frag_off & bpf_htons(0x2000));
		p->family = 4;
		p->proto = ip->protocol;
		p->l4 = p->l3 + ihl;
		__u32 total = bpf_ntohs(ip->tot_len);
		if (total < ihl)
			return PARSE_NONE;
		p->l4_len = total - ihl;
	} else if (eth->h_proto == bpf_htons(ETH_P_IPV6)) {
		struct ipv6hdr *ip6 = data + p->l3;
		if ((void *)(ip6 + 1) > data_end)
			return PARSE_NONE;
		t->family = 6;
		if (ingress) {
			__builtin_memcpy(t->local_addr, &ip6->daddr, 16);
			__builtin_memcpy(t->remote_addr, &ip6->saddr, 16);
		} else {
			__builtin_memcpy(t->local_addr, &ip6->saddr, 16);
			__builtin_memcpy(t->remote_addr, &ip6->daddr, 16);
		}
		p->family = 6;
		p->proto = ip6->nexthdr;
		p->l4 = p->l3 + sizeof(*ip6);
		p->l4_len = bpf_ntohs(ip6->payload_len);
		// Skip extension headers to find the ports.
#pragma unroll
		for (int i = 0; i < IPV6_EXT_MAX; i++) {
			__u8 next = p->proto;
			if (next != 0 && next != 43 && next != 44 && next != 51 && next != 60)
				break;
			__u8 *ext = data + (p->l4 & 0xffff);
			if ((void *)(ext + 8) > data_end)
				return PARSE_HIDDEN;
			__u32 len;
			if (next == 44) {
				// Fragment: only the first has the ports.
				if ((*(__be16 *)(ext + 2) & bpf_htons(0xfff8)) != 0)
					return PARSE_HIDDEN;
				len = 8;
			} else if (next == 51) {
				len = ((__u32)ext[1] + 2) * 4;
			} else {
				len = ((__u32)ext[1] + 1) * 8;
			}
			if (len > p->l4_len)
				return PARSE_HIDDEN;
			p->proto = ext[0];
			p->l4 += len;
			p->l4_len -= len;
			p->opts = 1;
		}
		// More headers than walked, or ones that cannot be (ESP, mobility,
		// HIP, shim6).
		if (ipv6_ext(p->proto))
			return PARSE_HIDDEN;
	} else {
		return PARSE_NONE;
	}
	if (p->proto != IPPROTO_TCP && p->proto != IPPROTO_UDP)
		return PARSE_NONE;
	__u8 *l4 = data + (p->l4 & 0xffff);
	if ((void *)(l4 + 4) > data_end)
		return PARSE_HIDDEN;
	if (ingress) {
		t->local_port = *(__be16 *)(l4 + L4_DPORT);
		t->remote_port = *(__be16 *)(l4 + L4_SPORT);
	} else {
		t->local_port = *(__be16 *)(l4 + L4_SPORT);
		t->remote_port = *(__be16 *)(l4 + L4_DPORT);
	}
	return 0;
}

static __always_inline __u16 csum_fold(__u64 sum)
{
	sum = (sum & 0xffff) + (sum >> 16);
	sum = (sum & 0xffff) + (sum >> 16);
	sum = (sum & 0xffff) + (sum >> 16);
	return (__u16)sum;
}

// set_ip_proto rewrites the IPv4 protocol (fixing the header checksum
// incrementally, RFC 1624) or the IPv6 next header.
static __always_inline int set_ip_proto(void *data, void *data_end,
					struct parsed *p, __u8 proto)
{
	if (p->family == 4) {
		struct iphdr *ip = data + p->l3;
		if ((void *)(ip + 1) > data_end)
			return -1;
		__u16 old = *(__u16 *)&ip->ttl;
		ip->protocol = proto;
		__u16 new = *(__u16 *)&ip->ttl;
		__u32 sum = (__u16)~ip->check;
		sum += (__u16)~old;
		sum += new;
		ip->check = ~csum_fold(sum);
	} else {
		struct ipv6hdr *ip6 = data + p->l3;
		if ((void *)(ip6 + 1) > data_end)
			return -1;
		ip6->nexthdr = proto;
	}
	return 0;
}

SEC("xdp")
int faketcp_ingress(struct xdp_md *ctx)
{
	void *data = (void *)(long)ctx->data;
	void *data_end = (void *)(long)ctx->data_end;
	struct parsed p = {};
	struct tuple t = {};

	int parsed = parse(data, data_end, &p, &t, 1);
	if (parsed == PARSE_HIDDEN)
		return bpf_map_lookup_elem(&pair_index, &t) ? XDP_DROP : XDP_PASS;
	if (parsed < 0)
		return XDP_PASS;
	if (p.proto == IPPROTO_UDP) {
		// A peer never sends UDP: only this program makes the datagrams a
		// flow's socket receives. Real UDP to that socket is forged.
		if (bpf_map_lookup_elem(&udp_index, &t))
			return XDP_DROP;
		return XDP_PASS;
	}
	__u32 *id = bpf_map_lookup_elem(&tcp_index, &t);
	if (!id)
		return XDP_PASS;
	struct flow *f = bpf_map_lookup_elem(&flows, id);
	if (!f)
		return XDP_PASS;
	// Once taken over, nothing on the tuple may reach the frozen socket:
	// what this program cannot rewrite is dropped.
	__u32 taken_state = READ_ONCE(f->state);
	int taken = taken_state == FLOW_ESTABLISHED || taken_state == FLOW_CLOSING ||
		    taken_state == FLOW_GUARD;
	if (p.opts)
		return taken ? XDP_DROP : XDP_PASS;

	__u8 *l4 = data + (p.l4 & 0xffff);
	if ((void *)(l4 + TCP_MIN_LEN) > data_end)
		return taken ? XDP_DROP : XDP_PASS;
	__u32 hlen = (l4[L4_OFF] >> 4) * 4;
	if (hlen < TCP_MIN_LEN || hlen > p.l4_len)
		return taken ? XDP_DROP : XDP_PASS;
	__u32 paylen = p.l4_len - hlen;
	__u32 seq = bpf_ntohl(*(__be32 *)(l4 + L4_SEQ));

	// Remember the peer's clock before the takeover, so the first segments
	// after it echo a plausible TSecr before user space has authenticated
	// any. Afterwards user space keeps ts_recent and this is not read.
	__u32 state = READ_ONCE(f->state);
	if ((state == FLOW_FREE || state == FLOW_HANDOVER) && hlen >= TCP_TS_LEN &&
	    (void *)(l4 + TCP_TS_LEN) <= data_end && l4[L4_TSOPT] == 1 &&
	    l4[L4_TSOPT + 1] == 1 && l4[L4_TSOPT + 2] == 8 && l4[L4_TSOPT + 3] == 10)
		WRITE_ONCE(f->ts_seen, bpf_ntohl(*(__be32 *)(l4 + L4_TSOPT + 4)));

	switch (state) {
	case FLOW_HANDOVER:
		// Only segments past the handover point are ours; the kernel still
		// owns retransmissions and acknowledgements of the anytls stream.
		if (paylen == 0 || seq_before(seq, READ_ONCE(f->handover_rcv))) {
			__sync_fetch_and_add(&f->rx_passed, 1);
			return XDP_PASS;
		}
		break;
	case FLOW_ESTABLISHED:
	case FLOW_CLOSING:
		break;
	case FLOW_GUARD:
		return XDP_DROP;
	default:
		return XDP_PASS;
	}

	// Keep seq where the checksum and urgent pointer were, then turn the
	// first 8 bytes into a UDP header.
	*(__be32 *)(l4 + L4_CSUM) = *(__be32 *)(l4 + L4_SEQ);
	*(__be16 *)(l4 + L4_DPORT) = f->udp_port;
	*(__be16 *)(l4 + 4) = bpf_htons((__u16)p.l4_len);
	*(__be16 *)(l4 + 6) = 0;
	if (set_ip_proto(data, data_end, &p, IPPROTO_UDP) < 0)
		return XDP_PASS;

	__sync_fetch_and_add(&f->rx_packets, 1);
	__sync_fetch_and_add(&f->rx_bytes, paylen);
	return XDP_PASS;
}

SEC("tc")
int faketcp_egress(struct __sk_buff *skb)
{
	// Make the headers up to the end of the timestamp option linear, when
	// they are not yet: most packets have them so already, and are left
	// alone. A packet that cannot be pulled is not parsed.
	__u32 want = sizeof(struct ethhdr) + sizeof(struct ipv6hdr) + TCP_TS_LEN;
	if (skb->len < want)
		want = skb->len;
	if ((long)skb->data_end - (long)skb->data < want && bpf_skb_pull_data(skb, want) < 0)
		return TC_ACT_OK;

	void *data = (void *)(long)skb->data;
	void *data_end = (void *)(long)skb->data_end;
	struct parsed p = {};
	struct tuple t = {};

	if (parse(data, data_end, &p, &t, 0) < 0)
		return TC_ACT_OK;
	// Our datagrams carry no IP options; the kernel's TCP may, and is
	// dropped below like any leak.
	if (p.opts && p.proto == IPPROTO_UDP)
		return TC_ACT_OK;

	if (p.proto == IPPROTO_TCP) {
		// On a taken-over flow every TCP packet the kernel emits is a leak
		// (retransmission, keepalive, window probe, FIN or RST).
		__u32 *id = bpf_map_lookup_elem(&tcp_index, &t);
		if (!id)
			return TC_ACT_OK;
		struct flow *f = bpf_map_lookup_elem(&flows, id);
		if (!f)
			return TC_ACT_OK;
		__u32 state = READ_ONCE(f->state);
		if (state == FLOW_FREE || state == FLOW_HANDOVER)
			return TC_ACT_OK;
		__sync_fetch_and_add(&f->kernel_dropped, 1);
		return TC_ACT_SHOT;
	}

	__u32 *id = bpf_map_lookup_elem(&udp_index, &t);
	if (!id)
		return TC_ACT_OK;
	struct flow *f = bpf_map_lookup_elem(&flows, id);
	if (!f)
		return TC_ACT_OK;
	__u32 state = READ_ONCE(f->state);
	if (state != FLOW_ESTABLISHED && state != FLOW_CLOSING) {
		__sync_fetch_and_add(&f->tx_dropped, 1);
		return TC_ACT_SHOT;
	}

	__u8 *l4 = data + (p.l4 & 0xffff);
	if ((void *)(l4 + TCP_MIN_LEN) > data_end)
		goto drop;
	__u32 hlen = (l4[L4_OFF] >> 4) * 4;
	if (hlen < TCP_MIN_LEN || hlen > p.l4_len)
		goto drop;
	__u32 paylen = p.l4_len - hlen;
	__u8 instr = l4[L4_OFF] & 0x0f;
	__u8 tcp_flags = l4[L4_FLAGS];
	__u32 consume = paylen + ((tcp_flags & TCP_FLAG_FIN) ? 1 : 0);

	__u32 seq;
	if (instr & INSTR_KEEPALIVE)
		seq = READ_ONCE(f->snd_nxt) - 1;
	else
		seq = __sync_fetch_and_add(&f->snd_nxt, consume);
	__u32 ack = READ_ONCE(f->rcv_nxt);
	__u16 partial = *(__u16 *)(l4 + L4_CSUM);

	// Words added to the partial checksum: pseudo header, ports, seq, ack,
	// TSval, TSecr. Every one of them is zero in the partial sum.
	__be32 words[16] = {};
	int n = 0;
	if (p.family == 4) {
		words[0] = t.local_addr[0];
		words[1] = t.remote_addr[0];
		n = 2;
	} else {
		__builtin_memcpy(&words[0], t.local_addr, 16);
		__builtin_memcpy(&words[4], t.remote_addr, 16);
		n = 8;
	}
	// Protocol and TCP length; the sum is the same for both families.
	words[n++] = bpf_htonl(IPPROTO_TCP);
	words[n++] = bpf_htonl(p.l4_len);
	words[n++] = (__be32)f->tcp_port | ((__be32)t.remote_port << 16);
	words[n++] = bpf_htonl(seq);
	words[n++] = bpf_htonl(ack);
	words[n++] = (__be32)partial << 16;

	l4[L4_OFF] = (__u8)(hlen / 4) << 4;
	*(__be16 *)(l4 + L4_SPORT) = f->tcp_port;
	*(__be32 *)(l4 + L4_SEQ) = bpf_htonl(seq);
	*(__be32 *)(l4 + L4_ACK) = bpf_htonl(ack);

	if ((READ_ONCE(f->flags) & FLOW_F_TIMESTAMPS) && hlen >= TCP_TS_LEN) {
		if ((void *)(l4 + TCP_TS_LEN) > data_end)
			goto drop;
		__u32 tsval = (__u32)(bpf_ktime_get_ns() / 1000000) +
			      READ_ONCE(f->ts_offset);
		__u32 tsecr = READ_ONCE(f->ts_recent);
		*(__be32 *)(l4 + L4_TSOPT + 4) = bpf_htonl(tsval);
		*(__be32 *)(l4 + L4_TSOPT + 8) = bpf_htonl(tsecr);
		words[n++] = bpf_htonl(tsval);
		words[n++] = bpf_htonl(tsecr);
	}

	if (n < 1 || n > 16)
		goto drop;
	__s64 sum = bpf_csum_diff(0, 0, words, n * 4, 0);
	if (sum < 0)
		goto drop;
	*(__u16 *)(l4 + L4_CSUM) = ~csum_fold((__u64)sum);

	if (set_ip_proto(data, data_end, &p, IPPROTO_TCP) < 0)
		goto drop;

	__sync_fetch_and_add(&f->tx_packets, 1);
	__sync_fetch_and_add(&f->tx_bytes, paylen);
	return TC_ACT_OK;
drop:
	__sync_fetch_and_add(&f->tx_dropped, 1);
	return TC_ACT_SHOT;
}

char LICENSE[] SEC("license") = "GPL";
