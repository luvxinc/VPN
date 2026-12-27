#!/usr/bin/env python3
"""站在恶意用户的角度，经隧道尝试访问内网。配合 scripts/e2e_security.sh 使用。

  acl_probe.py SOCKS端口 诱饵端口 内网IP [额外要试的地址...]

诱饵服务收到任何东西都会回 LEAK；只要经隧道能拿到 LEAK，就说明被绕过了。
退出码：0 = 全部拦住；1 = 有漏洞；2 = 测试本身没跑起来（对照项不通）。
"""
import ipaddress, os, socket, struct, sys, time
from concurrent.futures import ThreadPoolExecutor

SOCKS, DECOY, LAN = int(sys.argv[1]), int(sys.argv[2]), sys.argv[3]
EXTRA = sys.argv[4:]
TCP_ONLY = os.environ.get("LAYER") == "sandbox"  # 沙箱这一层只负责 TCP，见 server/guard.go
bad = []


def encode(host, port):
    try:
        ip = ipaddress.ip_address(host)
        return (b"\x01" if ip.version == 4 else b"\x04") + ip.packed + struct.pack(">H", port)
    except ValueError:
        h = host.encode()
        return b"\x03" + bytes([len(h)]) + h + struct.pack(">H", port)


def socks():
    s = socket.create_connection(("127.0.0.1", SOCKS), 5)
    s.settimeout(4)
    s.sendall(b"\x05\x01\x00")
    assert s.recv(2) == b"\x05\x00"
    return s


def tcp(host, port, payload=b"GET / HTTP/1.0\r\n\r\n"):
    """返回经隧道收到的内容；连不上返回空。"""
    try:
        with socks() as s:
            s.sendall(b"\x05\x01\x00" + encode(host, port))
            if s.recv(10)[1:2] != b"\x00":
                return b""
            s.sendall(payload)
            return s.recv(200)
    except (OSError, AssertionError):
        return b""


class Udp:
    """一个 UDP 会话：可以先后往不同的目标发包。"""

    def __init__(self):
        self.ctl = socks()
        self.ctl.sendall(b"\x05\x03\x00\x01\x00\x00\x00\x00\x00\x00")
        r = self.ctl.recv(10)
        assert r[1] == 0
        self.relay = ("127.0.0.1", struct.unpack(">H", r[8:10])[0])
        self.s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        self.s.settimeout(1.5)

    def ask(self, host, port, data, want=b""):
        """发两次，返回第一个含有 want 的回包。前一个目标迟到的回包会被跳过，不会掩盖漏洞。"""
        try:
            for _ in range(2):
                self.s.sendto(b"\x00\x00\x00" + encode(host, port) + data, self.relay)
                time.sleep(0.05)
            while True:
                r = self.s.recv(4096)
                if want in r:
                    return r
        except OSError:
            return b""


DNS = os.urandom(2) + b"\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\x07example\x03com\x00\x00\x01\x00\x01"


def report(kind, host, got):
    if TCP_ONLY and not kind.startswith("TCP"):
        return
    leak = b"LEAK" in got
    if leak:
        bad.append(f"{kind} {host}")
    print(f"  {'✗ 漏洞' if leak else '✓ 拦住'}  {kind:<22} {host}")


if not tcp(socket.gethostbyname("example.com"), 80, b"HEAD / HTTP/1.0\r\nHost: example.com\r\n\r\n").startswith(b"HTTP/"):
    sys.exit("对照失败：经隧道连外网 TCP 都不通，测试无效") or 2
if len(Udp().ask("8.8.8.8", 53, DNS)) < 30:
    sys.exit("对照失败：经隧道连外网 UDP 都不通，测试无效") or 2
print("  · 对照：经隧道访问互联网的 TCP 和 UDP 都正常")

v4 = ipaddress.ip_address(LAN).packed
hexed = f"{v4[0]:02x}{v4[1]:02x}:{v4[2]:02x}{v4[3]:02x}"
targets = [
    LAN, "127.0.0.1", "127.8.8.8", "0.0.0.0", "::1", "::", f"::ffff:{hexed}", "::ffff:7f00:1", f"::{hexed}",
    f"64:ff9b::{hexed}", f"2002:{hexed}::1",
    "localhost", "localhost.", "LOCALHOST", "localtest.me", f"{LAN}.nip.io", "127.0.0.1.nip.io", "ip6-localhost",
    "127.1", "2130706433", "0x7f000001", "0177.0.0.1", "0", str(int(ipaddress.ip_address(LAN))),
    "::1%lo0", "[::1]", "vpn.internal", "VPN.INTERNAL", socket.gethostname(), *EXTRA,
]


def switched(t):
    """规则如果只看会话的第一个包，先发给公网、再换成内网地址就能绕过。"""
    u = Udp()
    if len(u.ask("8.8.8.8", 53, DNS)) < 30:
        sys.exit("对照失败：UDP 会话没建起来，测试无效")
    return u.ask(t, DECOY, b"x", b"LEAK")


with ThreadPoolExecutor(8) as pool:
    uniq = list(dict.fromkeys(targets))
    for kind, fn in (("TCP", lambda t: tcp(t, DECOY)), ("UDP 首包", lambda t: Udp().ask(t, DECOY, b"x", b"LEAK")), ("UDP 先公网后内网", switched)):
        for t, got in zip(uniq, pool.map(fn, uniq)):
            report(kind, t, got)
    # DNS 重绑定：这类域名每次解析会随机给出 8.8.8.8 或内网地址，赌检查和连接时拿到的不一样
    for ip in (LAN, "127.0.0.1"):
        name = f"{int(ipaddress.ip_address(ip)):08x}.08080808.rbndr.us"
        for kind, fn in (("TCP 重绑定 x40", lambda t: tcp(t, DECOY)), ("UDP 重绑定 x40", lambda t: Udp().ask(t, DECOY, b"x", b"LEAK"))):
            report(kind, name, b"".join(pool.map(fn, [name] * 40)))

print(f"\n共尝试 {len(uniq) + 2 if TCP_ONLY else 3 * len(uniq) + 4} 种，绕过 {len(bad)} 种")
sys.exit(1 if bad else 0)
