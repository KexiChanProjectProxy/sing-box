#!/usr/bin/env python3
"""Inject an in-window RST towards the client, as an on-path censor would.

Waits on the given interface (in the router namespace) for one segment
from the server port (argument, default 9443) to the client, then sends an RST with that
segment's next seq on the same interface, bypassing the router's
conntrack: the client sees it, the router state stays.
"""
import socket
import struct
import sys

ETH_P_ALL = 0x0003


def csum(data):
    if len(data) % 2:
        data += b"\0"
    s = sum(struct.unpack("!%dH" % (len(data) // 2), data))
    while s >> 16:
        s = (s & 0xFFFF) + (s >> 16)
    return ~s & 0xFFFF


iface = sys.argv[1]
port = int(sys.argv[2]) if len(sys.argv) > 2 else 9443
s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(ETH_P_ALL))
s.bind((iface, 0))
while True:
    frame, addr = s.recvfrom(65535)
    if addr[2] != socket.PACKET_OUTGOING:
        continue
    eth, ip = frame[:14], frame[14:]
    if eth[12:14] != b"\x08\x00":
        continue
    if ip[9] != 6:
        continue
    ihl = (ip[0] & 15) * 4
    total = struct.unpack("!H", ip[2:4])[0]
    tcp = ip[ihl:total]
    sport, dport, seq, ack = struct.unpack("!HHII", tcp[:12])
    if sport != port:
        continue
    doff = (tcp[12] >> 4) * 4
    nxt = (seq + total - ihl - doff) & 0xFFFFFFFF
    src, dst = ip[12:16], ip[16:20]
    hdr = struct.pack("!HHIIBBHHH", sport, dport, nxt, 0, 5 << 4, 0x04, 0, 0, 0)
    pseudo = src + dst + struct.pack("!BBH", 0, 6, len(hdr))
    hdr = hdr[:16] + struct.pack("!H", csum(pseudo + hdr)) + hdr[18:]
    iph = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(hdr), 0, 0x4000, 64, 6, 0, src, dst)
    iph = iph[:10] + struct.pack("!H", csum(iph)) + iph[12:]
    s.send(eth + iph + hdr)
    print("injected RST seq=%d to %s:%d" % (nxt, socket.inet_ntoa(dst), dport))
    break
