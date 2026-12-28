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
if [ "$FAIL" -gt 0 ]; then  # 服务端没起来，后面的检查没有意义，不必空等
  tail -5 "$W/panel.log" "$W/hysteria.log"; exit 1
fi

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
probe_port() { lsof -nP -a -p "$(pgrep -f "$W/app/sing-box" | head -1)" -iTCP -sTCP:LISTEN 2>/dev/null | awk '/127.0.0.1/{split($9,a,":"); print a[2]}' | head -1; }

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
# 能不能经隧道访问内网，由 scripts/e2e_security.sh 用官方 Hysteria 客户端测试：我们的客户端会先在本地解析域名，
# 私有地址直接走用户自家的局域网，根本不进隧道，在这里测不出服务端拦没拦。

sleep 5
STATE=$(adm GET /api/state)
check "面板显示该用户在线" "echo '$STATE' | python3 -c \"import json,sys; u=json.load(sys.stdin)['users'][0]; sys.exit(0 if u['online']>=1 else 1)\""
check "面板记到了流量" "echo '$STATE' | python3 -c \"import json,sys; u=json.load(sys.stdin)['users'][0]; sys.exit(0 if u['used_up']+u['used_down']>0 else 1)\""

dev() { adm GET /api/state | python3 -c "import json,sys; d=[u for u in json.load(sys.stdin)['users'] if u['username']=='$1'][0]['devices']; print(d[0]['$2'] if d else '')"; }
check "面板列出了这台设备的 IP、连接时间和本次流量" "[ \"\$(dev tom ip)\" = 127.0.0.1 ] && [ -n \"\$(dev tom start)\" ] && [ \"\$(dev tom down)\" -gt 0 ]"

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

echo "== 管理员让一台设备下线（账号不停用）"
adm POST /api/users '{"username":"amy","password":"Amy-Pass9"}' >/dev/null
cli POST /api/connect '{"username":"amy","password":"Amy-Pass9","mode":"global"}' >/dev/null
for i in $(seq 1 10); do [ -n "$(dev amy id)" ] && break; sleep 1; done
adm POST /api/users/amy/kick "{\"id\":\"$(dev amy id)\"}" >/dev/null
for i in $(seq 1 25); do [ "$(state state)" = idle ] && break; sleep 1; done
check "设备下线，且没有自动连回来" "[ \"\$(state state)\" = idle ]"
check "客户端说明了原因" "state message | grep -q '下线'"
R=$(cli POST /api/connect '{"username":"amy","password":"Amy-Pass9","mode":"global"}')
check "短时间内手动重连也会被拒绝" "echo '$R' | grep -q 'error'"
adm POST /api/users/amy '{"enabled":true}' >/dev/null
cli POST /api/connect '{"username":"amy","password":"Amy-Pass9","mode":"global"}' >/dev/null
check "重新启用后立刻可以连接" "[ \"\$(state state)\" = connected ]"
check "连接记录里有刚才那次" "adm GET /api/users/amy/sessions | grep -q '127.0.0.1'"
cli POST /api/disconnect '{}' >/dev/null

echo "== 界面进程被强行结束"
cli POST /api/connect '{"username":"tom","password":"Tom:Pass9","mode":"global"}' >/dev/null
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
