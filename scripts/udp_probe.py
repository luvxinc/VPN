#!/usr/bin/env python3
"""经 SOCKS5 代理发一个 UDP 的 DNS 查询，确认 UDP 转发是通的。

游戏的实时数据走的是 UDP，所以这条路径必须单独验证，不能只测网页。
用法: udp_probe.py <代理地址> <代理端口>
"""
import socket
import struct
import sys


def main() -> int:
    host, port = sys.argv[1], int(sys.argv[2])
    tcp = socket.create_connection((host, port), timeout=8)
    tcp.sendall(b"\x05\x01\x00")  # SOCKS5，无认证
    if tcp.recv(2) != b"\x05\x00":
        print("代理不接受 SOCKS5 握手")
        return 1
    tcp.sendall(b"\x05\x03\x00\x01" + bytes(6))  # UDP ASSOCIATE
    reply = tcp.recv(10)
    if len(reply) < 10 or reply[1] != 0:
        print("代理拒绝了 UDP ASSOCIATE")
        return 1
    relay_port = struct.unpack("!H", reply[8:10])[0]

    # 查询 example.com 的 A 记录，目标 8.8.8.8:53
    query = b"\x12\x34\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00" + b"\x07example\x03com\x00" + b"\x00\x01\x00\x01"
    packet = b"\x00\x00\x00\x01" + socket.inet_aton("8.8.8.8") + struct.pack("!H", 53) + query
    udp = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    udp.settimeout(8)
    for _ in range(3):
        udp.sendto(packet, (host, relay_port))
        try:
            data, _ = udp.recvfrom(4096)
        except socket.timeout:
            continue
        answer = data[10:]  # 去掉 SOCKS5 UDP 头
        if answer[:2] == b"\x12\x34" and struct.unpack("!H", answer[6:8])[0] >= 1:
            return 0
        print("收到了回包，但不是预期的 DNS 应答")
        return 1
    print("UDP 查询超时")
    return 1


if __name__ == "__main__":
    sys.exit(main())
