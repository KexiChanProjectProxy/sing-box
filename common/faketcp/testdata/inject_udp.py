#!/usr/bin/env python3
# Sends real UDP datagrams, shaped like the RSTs the ingress program hands a
# flow's UDP socket, from server:port to a host's UDP ports, as one who
# guessed or learned them could:
#
#   inject_udp.py <to> <server> <port> <local port>... (run as root)
import socket
import struct
import sys


def main():
    to, server, port = sys.argv[1], sys.argv[2], int(sys.argv[3])
    sock = socket.socket(socket.AF_INET, socket.SOCK_RAW, socket.IPPROTO_RAW)
    # TCP header bytes 8..20: ack, data offset 5, RST|ACK, window, seq.
    payload = struct.pack("!IBBHI", 0, 0x50, 0x14, 0xFFFF, 0)
    for local_port in map(int, sys.argv[4:]):
        udp = struct.pack("!HHHH", port, local_port, 8 + len(payload), 0) + payload
        ip = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(udp), 0, 0x4000, 64, 17, 0,
                         socket.inet_aton(server), socket.inet_aton(to))
        for _ in range(5):
            sock.sendto(ip + udp, (to, 0))
    print("sent forged UDP to ports", sys.argv[4:])


main()
