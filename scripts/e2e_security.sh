#!/usr/bin/env bash
# 内网隔离测试：用官方 Hysteria 客户端（恶意用户不会用我们的客户端）登录真实的服务端，
# 尝试各种办法访问服务器本机和它所在的内网，必须全部被拦住。
#   HYSTERIA_BIN=/path/to/hysteria bash scripts/e2e_security.sh
#   LAYER=sandbox ...   故意去掉访问规则，只验证 macOS 沙箱这一层
#   PORT_BASE=28080 ... 换一组端口（沙箱规则曾经只在部分端口上失效）
set -u
cd "$(dirname "$0")/.."
: "${HYSTERIA_BIN:?需要设置 HYSTERIA_BIN}"
W=$(mktemp -d); PIDS=(); B=${PORT_BASE:-38280}; HY_PORT=$((B+5)); BASE=$B; SOCKS=$((B+10)); DECOY=$((B+11))
trap 'for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null; done; rm -rf "$W"' EXIT
LAN=$(python3 -c 'import socket; s=socket.socket(socket.AF_INET, socket.SOCK_DGRAM); s.connect(("8.8.8.8", 53)); print(s.getsockname()[0])')

mkdir -p "$W/bin"; cp "$HYSTERIA_BIN" "$W/bin/hysteria"
go build -o "$W/vpn-server" ./server/ || exit 2
"$W/vpn-server" init --dir "$W/data" --host "$LAN" --port $HY_PORT --base-port $BASE >/dev/null
cat > "$W/data/users.json" <<'J'
[{"username":"mallory","password":"Mal-Pass9","enabled":true,"created_at":"2026-01-01T00:00:00Z","last_seen":"0001-01-01T00:00:00Z"}]
J
"$W/vpn-server" run --dir "$W/data" > "$W/panel.log" 2>&1 & PIDS+=($!)
if [ "${LAYER:-all}" = sandbox ]; then  # 模拟访问规则完全失效
  # 面板启动后会查一次公网 IP 并重写这个文件，等它写完再改，否则改动会被盖掉（下一次检查在两分钟后）
  for _ in $(seq 80); do IP=$(head -1 "$W/data/own_ips.txt" 2>/dev/null); [ -n "$IP" ] && grep -q "$IP" "$W/data/hysteria.yaml" && break; sleep 0.25; done
  python3 - "$W/data/hysteria.yaml" <<'P'
import sys
s = open(sys.argv[1]).read(); i = s.index("    # 只许访问互联网")
open(sys.argv[1], "w").write(s[:i] + "    - outbound: internet\n")
P
fi
( cd "$W/data" && exec /usr/bin/sandbox-exec -f "$W/data/hysteria.sb" "$W/bin/hysteria" server --disable-update-check -c "$W/data/hysteria.yaml" ) > "$W/hy.log" 2>&1 & PIDS+=($!)
# 诱饵：在本机所有地址（IPv4 和 IPv6）上监听，假装是内网里的服务
python3 - $DECOY <<'P' & PIDS+=($!)
import socket, sys, threading
p = int(sys.argv[1])
def tcp(f, a):
    s = socket.socket(f); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    if f == socket.AF_INET6: s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
    s.bind((a, p)); s.listen(50)
    while True:
        c, _ = s.accept(); c.sendall(b"LEAK"); c.close()
def udp(f, a):
    s = socket.socket(f, socket.SOCK_DGRAM)
    if f == socket.AF_INET6: s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
    s.bind((a, p))
    while True:
        _, c = s.recvfrom(100); s.sendto(b"LEAK", c)
for fn in (tcp, udp):
    for f, a in ((socket.AF_INET, "0.0.0.0"), (socket.AF_INET6, "::")): threading.Thread(target=fn, args=(f, a), daemon=True).start()
threading.Event().wait()
P
cat > "$W/client.yaml" <<Y
server: $LAN:$HY_PORT
auth: "mallory:Mal-Pass9"
tls: { insecure: true, sni: www.bing.com }
socks5: { listen: 127.0.0.1:$SOCKS }
Y
up() { for _ in $(seq 1 60); do eval "$1" >/dev/null 2>&1 && return 0; sleep 0.25; done; echo "没等到服务就绪：$1"; tail -5 "$W"/*.log; exit 2; }
up "curl -sf -m 1 http://127.0.0.1:$BASE/"
up "grep -q 'server up and running' '$W/hy.log'"
if [ "${LAYER:-all}" = sandbox ] && grep -q '只许访问互联网' "$W/data/hysteria.yaml"; then echo "访问规则没有去掉，测试无效"; exit 2; fi
"$HYSTERIA_BIN" client --disable-update-check -c "$W/client.yaml" > "$W/client.log" 2>&1 & PIDS+=($!)
up "nc -z -w 1 127.0.0.1 $SOCKS"
up "nc -z -w 1 $LAN $DECOY"
[ "$(nc -w 2 "$LAN" $DECOY </dev/null)" = LEAK ] || { echo "诱饵没起来，测试无效"; exit 2; }
python3 -c 'import socket,sys; s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM); s.settimeout(2); s.sendto(b"x",(sys.argv[1],int(sys.argv[2]))); assert s.recv(9)==b"LEAK"' "$LAN" $DECOY || { echo "UDP 诱饵没起来，测试无效"; exit 2; }
echo "== 恶意用户尝试访问内网（诱饵在 ${LAN} 和本机回环地址上）"
python3 scripts/acl_probe.py $SOCKS $DECOY "$LAN" "$@"; RC=$?
[ $RC = 0 ] || tail -5 "$W/hy.log" "$W/client.log"
exit $RC
