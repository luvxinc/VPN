#!/usr/bin/env bash
# 端到端测试：在本机起一套真实的 Hysteria 2 + 面板 + 客户端，走完整条链路。
#
# 需要先准备好两个官方二进制（脚本不会自己下载）：
#   HYSTERIA_BIN=/path/to/hysteria  SINGBOX_BIN=/path/to/sing-box  RULES_DIR=/path/to/rules  bash scripts/e2e.sh
#
# 客户端以「不建虚拟网卡」的方式运行（建网卡需要管理员权限），其余路径和正式版完全一样：
# 登录、认证、TCP 和 UDP 转发、流量统计、踢人、断开、界面进程消失后的自动清理。
set -u
cd "$(dirname "$0")/.."

: "${HYSTERIA_BIN:?需要设置 HYSTERIA_BIN}"
: "${SINGBOX_BIN:?需要设置 SINGBOX_BIN}"
: "${RULES_DIR:?需要设置 RULES_DIR（放 geoip-cn.srs 和 geosite-cn.srs 的目录）}"

W=$(mktemp -d)
HY_PORT=36712; BASE=38080
ADMIN="http://127.0.0.1:$BASE"
PASS=0; FAIL=0
PIDS=()

ok()   { PASS=$((PASS+1)); echo "  ✓ $1"; }
bad()  { FAIL=$((FAIL+1)); echo "  ✗ $1"; }
check(){ if eval "$2"; then ok "$1"; else bad "$1"; fi; }
cleanup(){ for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null; done; pkill -f "$W/app/sing-box" 2>/dev/null; rm -rf "$W"; }
trap cleanup EXIT

echo "== 构建"
go build -ldflags "-X main.version=e2e" -o "$W/vpn-server" ./server/ || exit 1
go build -ldflags "-X main.version=e2e" -o "$W/vpn-client" ./client/ || exit 1

echo "== 启动服务端"
ADMIN_PW=$("$W/vpn-server" init --dir "$W/data" --host 127.0.0.1 --port $HY_PORT --base-port $BASE | sed -n 's/^管理员初始密码: //p')
python3 - "$W/data/config.json" <<'EOF'
import json, sys
p = sys.argv[1]; c = json.load(open(p)); c["poll_seconds"] = 2; json.dump(c, open(p, "w"))
EOF
# 测试环境里把伪装站点换成本地字符串，不依赖外网
python3 - "$W/data/hysteria.yaml" <<'EOF'
import re, sys
p = sys.argv[1]; s = open(p).read()
s = re.sub(r"masquerade:\n  type: proxy\n  proxy:\n    url: .*\n    rewriteHost: true\n", "masquerade:\n  type: string\n  string:\n    content: hello\n", s)
open(p, "w").write(s)
EOF
"$W/vpn-server" run --dir "$W/data" > "$W/panel.log" 2>&1 & PIDS+=($!)
( cd "$W/data" && exec "$HYSTERIA_BIN" server -c hysteria.yaml ) > "$W/hysteria.log" 2>&1 & PIDS+=($!)
sleep 2
check "Hysteria 已启动" "grep -q 'server up and running' '$W/hysteria.log'"
check "面板已启动" "grep -q '已启动' '$W/panel.log'"

# 管理接口
JAR="$W/cookies"
adm() { curl -s -b "$JAR" -c "$JAR" -H 'X-VPN: 1' -H 'Content-Type: application/json' -X "$1" "$ADMIN$2" ${3:+-d "$3"}; }
adm POST /api/login "{\"username\":\"admin\",\"password\":\"$ADMIN_PW\"}" >/dev/null
adm POST /api/users '{"username":"tom","password":"Tom:Pass9","note":"e2e"}' >/dev/null
check "面板里能看到新建的用户" "adm GET /api/state | grep -q '\"username\":\"tom\"'"

echo "== 启动客户端"
mkdir -p "$W/app/rules"
cp "$SINGBOX_BIN" "$W/app/sing-box"; cp "$RULES_DIR"/*.srs "$W/app/rules/"
"$W/vpn-server" profile --dir "$W/data" > "$W/app/profile.json"
start_client() {
  VPN_APPDIR="$W/app" VPN_DATADIR="$W/clientdata" VPN_NO_TUN=1 VPN_NO_UI=1 "$W/vpn-client" > "$W/client.out" 2>&1 &
  CLIENT_PID=$!; PIDS+=($CLIENT_PID); sleep 1
  UI=$(head -1 "$W/client.out"); TOKEN=${UI##*t=}; UIBASE=${UI%%/\?*}
}
start_client
cli() { curl -s -m 40 -H "X-Token: $TOKEN" -H 'Content-Type: application/json' -X "$1" "$UIBASE$2" ${3:+-d "$3"}; }
state() { cli GET /api/state | python3 -c "import json,sys; print(json.load(sys.stdin).get('$1'))"; }
probe_port() { lsof -nP -a -c sing-box -iTCP -sTCP:LISTEN 2>/dev/null | awk '/127.0.0.1/{split($9,a,":"); print a[2]}' | head -1; }

echo "== 登录"
R=$(cli POST /api/connect '{"username":"tom","password":"wrong","mode":"global"}')
echo "    提示原文: $R"
check "密码错误时给出明确的拒绝提示" "echo '$R' | grep -q '拒绝\|不对'"
check "密码错误后没有残留的 sing-box" "! pgrep -f '$W/app/sing-box' >/dev/null"

R=$(cli POST /api/connect '{"username":"nobody","password":"x","mode":"global"}')
check "不存在的用户被拒绝" "echo '$R' | grep -q 'error'"

R=$(cli POST /api/connect '{"username":"tom","password":"Tom:Pass9","mode":"split","remember":true}')
check "正确的用户名密码能连上（密码里带冒号）" "[ \"\$(state state)\" = connected ]"
check "客户端显示了账号信息" "echo '$R' | grep -q 'used_bytes'"
check "含密码的配置文件在启动后被删除" "sleep 5; [ ! -e '$W/clientdata/run/config.json' ]"

PP=$(probe_port)
echo "== 经隧道的流量（本机代理端口 ${PP}）"
check "TCP：经隧道访问外网" "curl -s -m 15 -x http://127.0.0.1:$PP -o /dev/null -w '%{http_code}' https://www.gstatic.com/generate_204 | grep -q 204"
check "UDP：经隧道做 DNS 查询（游戏走的就是 UDP）" "python3 scripts/udp_probe.py 127.0.0.1 $PP"
# 客户端自己会把私有 IP 直连（那是用户自家的局域网），所以要用「解析到私有地址的域名」才能把请求送进隧道，
# 由服务端的 ACL 来拒绝。localtest.me 固定解析到 127.0.0.1。
if [ "$(python3 -c 'import socket; print(socket.gethostbyname("localtest.me"))' 2>/dev/null)" = 127.0.0.1 ]; then
  check "对照：不经隧道时这个地址确实能打开管理面板" "curl -s -m 6 http://localtest.me:$BASE/ | grep -q 'VPN 管理'"
  check "经隧道访问不到服务器本机的管理面板（ACL 拦截）" "! curl -s -m 8 -x http://127.0.0.1:$PP http://localtest.me:$BASE/ | grep -q 'VPN 管理'"
  check "服务端日志记录了这次拦截" "grep -q 'localtest.me' '$W/hysteria.log'"
else
  echo "  - 跳过 ACL 拦截检查：localtest.me 无法解析"
fi

sleep 5
STATE=$(adm GET /api/state)
check "面板显示该用户在线" "echo '$STATE' | python3 -c \"import json,sys; u=json.load(sys.stdin)['users'][0]; sys.exit(0 if u['online']>=1 else 1)\""
check "面板记到了流量" "echo '$STATE' | python3 -c \"import json,sys; u=json.load(sys.stdin)['users'][0]; sys.exit(0 if u['used_up']+u['used_down']>0 else 1)\""

echo "== 管理员停用账号"
adm POST /api/users/tom '{"enabled":false}' >/dev/null
for i in $(seq 1 20); do [ "$(state state)" = idle ] && break; sleep 1; done
check "停用后客户端自动断开" "[ \"\$(state state)\" = idle ]"
check "客户端说明了原因" "state message | grep -q '停用'"
check "停用后 sing-box 已退出" "! pgrep -f '$W/app/sing-box' >/dev/null"
R=$(cli POST /api/connect '{"username":"tom","use_saved":true,"mode":"global","remember":true}')
check "停用的账号连不上" "echo '$R' | grep -q 'error'"
adm POST /api/users/tom '{"enabled":true}' >/dev/null

echo "== 用保存的密码重连，然后手动断开"
cli POST /api/connect '{"username":"tom","use_saved":true,"mode":"global","remember":true}' >/dev/null
check "记住的密码可以直接登录" "[ \"\$(state state)\" = connected ]"
cli POST /api/disconnect '{}' >/dev/null
check "断开后状态回到未连接" "[ \"\$(state state)\" = idle ]"
check "断开后 sing-box 已退出" "! pgrep -f '$W/app/sing-box' >/dev/null"

echo "== 界面进程被强行结束"
cli POST /api/connect '{"username":"tom","use_saved":true,"mode":"global","remember":true}' >/dev/null
check "再次连上" "pgrep -f '$W/app/sing-box' >/dev/null"
kill -9 "$CLIENT_PID" 2>/dev/null; wait "$CLIENT_PID" 2>/dev/null
for i in $(seq 1 35); do pgrep -f "$W/app/sing-box" >/dev/null || break; sleep 1; done
check "界面进程消失后，核心在半分钟内自行退出" "! pgrep -f '$W/app/sing-box' >/dev/null"

echo
echo "通过 $PASS 项，失败 $FAIL 项"
if [ "$FAIL" -gt 0 ]; then
  echo "---- client core.log"; tail -15 "$W/clientdata/run/core.log" 2>/dev/null
  echo "---- panel.log"; tail -15 "$W/panel.log"
  echo "---- hysteria.log"; tail -15 "$W/hysteria.log"
  exit 1
fi
