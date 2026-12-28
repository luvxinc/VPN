#!/usr/bin/env bash
# 通用版客户端填地址登录，以及 VPN 掉线时关闭魔兽世界。服务端、客户端和转发都是真实的，游戏是一个假的 Wow.exe。
#   HYSTERIA_BIN=... SINGBOX_BIN=... RULES_DIR=... bash scripts/e2e_game.sh
set -u
cd "$(dirname "$0")/.."
: "${HYSTERIA_BIN:?需要设置 HYSTERIA_BIN}" "${SINGBOX_BIN:?需要设置 SINGBOX_BIN}" "${RULES_DIR:?需要设置 RULES_DIR}"
W=$(mktemp -d); HP=36722; B=38780; PIDS=(); PASS=0; FAIL=0; U=http://127.0.0.1:$B
check(){ if eval "$2"; then PASS=$((PASS+1)); echo "  ✓ $1"; else FAIL=$((FAIL+1)); echo "  ✗ $1"; fi; }
cleanup(){ pkill -CONT -f "$W/" 2>/dev/null; for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null; done; sleep 0.3; pkill -9 -f "$W/" 2>/dev/null; rm -rf "$W"; }
trap cleanup EXIT
until_ok(){ for _ in $(seq 1 "${2:-40}"); do eval "$1" >/dev/null 2>&1 && return 0; sleep 0.25; done; return 1; }

mkdir -p "$W/srv" "$W/app/rules" "$W/game"
go build -o "$W/srv/vpn-server" ./server/ && go build -o "$W/vpn-client" ./client/ || exit 1
printf 'package main\nimport "time"\nfunc main(){ time.Sleep(time.Hour) }\n' > "$W/game/main.go"; go build -o "$W/game/Wow.exe" "$W/game/main.go"; cp "$W/game/Wow.exe" "$W/game/Battle.net.exe"
cp "$HYSTERIA_BIN" "$W/srv/hysteria"; chmod +x "$W/srv/hysteria"; cp "$SINGBOX_BIN" "$W/app/sing-box"; cp "$RULES_DIR"/*.srs "$W/app/rules/"
PW=$("$W/srv/vpn-server" init --dir "$W/data" --host 127.0.0.1 --port $HP --base-port $B | sed -n 's/^管理员初始密码: //p')
"$W/srv/vpn-server" run --dir "$W/data" > "$W/panel.log" 2>&1 & PIDS+=($!)
adm(){ curl -s -m 10 -b "$W/jar" -c "$W/jar" -H 'X-VPN: 1' -H 'Content-Type: application/json' -X "$1" "$U$2" ${3:+-d "$3"}; }
until_ok "adm POST /api/login '{\"username\":\"admin\",\"password\":\"$PW\"}' | grep -q ok"
adm POST /api/users '{"username":"tom","password":"Tom-pass1"}' >/dev/null
until_ok "adm GET /api/state | grep -q '\"hysteria_ok\":true'" 80
ADDR=$(adm GET /api/state | python3 -c 'import json,sys; print(json.load(sys.stdin)["server"]["address"])')

VPN_TEST_GAME_DIR="$W/game" VPN_APPDIR="$W/app" VPN_DATADIR="$W/cd" VPN_NO_TUN=1 VPN_NO_UI=1 "$W/vpn-client" > "$W/ui" 2>&1 & PIDS+=($!)
until_ok "[ -s '$W/ui' ]"; UI=$(head -1 "$W/ui"); T=${UI##*t=}; C=${UI%%/\?*}
cli(){ curl -s -m 40 -H "X-Token: $T" -H 'Content-Type: application/json' -X POST "$C/api/$1" -d "$2"; }
st(){ curl -s -m 5 -H "X-Token: $T" "$C/api/state" | python3 -c "import json,sys; d=json.load(sys.stdin); print($1)"; }
login(){ cli connect '{"username":"tom","password":"Tom-pass1","mode":"global","remember":true}' >/dev/null; [ "$(st 'd["state"]')" = connected ]; }
play(){ "$W/game/Wow.exe" & GAME=$!; "$W/game/Battle.net.exe" & BNET=$!; PIDS+=($GAME $BNET); disown $GAME $BNET; sleep 0.2; }
alive(){ kill -0 "$GAME" 2>/dev/null || kill -0 "$BNET" 2>/dev/null; }  # 游戏和战网都关掉才算关闭
core(){ pgrep -f "$W/app/sing-box"; }

echo "== 通用版客户端：自己填服务器地址（${ADDR}）"
check "第一次打开时没有服务器" "[ \"\$(st 'd[\"server\"][\"host\"]')\" = '' ]"
check "没填服务器时登录会提示" "cli connect '{\"username\":\"tom\",\"password\":\"x\"}' | grep -q 服务器地址"
check "只填域名会说明缺校验码" "cli server '{\"address\":\"vpn.example.com\"}' | grep -q 校验码"
case "$ADDR" in *"#A"*) X=B;; *) X=A;; esac; BAD=$(echo "$ADDR" | sed -E "s/#./#$X/"); cli server "{\"address\":\"$BAD\"}" >/dev/null
check "校验码不对（冒充的服务器）连不上" "cli connect '{\"username\":\"tom\",\"password\":\"Tom-pass1\"}' | grep -q error"
check "在证书校验这一步就断开了，还没有发送密码" "grep -qiE 'certificate|public key|pin' '$W/cd/run/core.log'"
check "粘贴面板给的登录信息就能设好" "cli server '{\"address\":\"用户名：tom 服务器地址：${ADDR}（需要时填）\"}' | grep -q '\"custom\":true'"
play
cli connect '{"username":"tom","password":"wrong"}' >/dev/null
check "密码输错时不会动正在运行的游戏" alive
check "登录成功" login

echo "== VPN 掉线就关闭游戏"
check "游戏和战网开着时可以正常玩" "kill -0 $GAME && kill -0 $BNET"
T0=$(python3 -c 'import time; print(time.time())'); kill -9 $(core)
until_ok '! alive' 40 && MS=$(python3 -c "import time; print(int((time.time()-$T0)*1000))")
check "转发程序意外退出，游戏马上被关闭（测得 ${MS:-没关} 毫秒内）" "! alive && [ ${MS:-9999} -lt 1500 ]"
check "界面说明了时间" "until_ok '[ -n \"\$(st \"d[\\\"game_closed_at\\\"]\")\" ]'"
until_ok "[ \"\$(st 'd[\"state\"]')\" = idle ]"

check "重新连上" login
play; HY=$(pgrep -f "$W/srv/hysteria server" | tail -1); T0=$(date +%s); kill -STOP "$HY"
until_ok '! alive' 100; SEC=$(( $(date +%s)-T0 ))
check "服务器断网，游戏被关闭（${SEC} 秒）" "! alive && [ $SEC -le 20 ]"
check "这时虚拟网卡还在，继续等重连" "[ \"\$(st 'd[\"state\"]')\" = reconnecting ] && core >/dev/null"
kill -CONT "$HY"; check "网络恢复后自动连上" "until_ok '[ \"\$(st \"d[\\\"state\\\"]\")\" = connected ]' 120"

echo "== 主动断开"
play
check "游戏开着时点断开，会先问一句" "cli disconnect '{}' | grep -q game_running"
check "没同意之前，VPN 和游戏都不动" "alive && [ \"\$(st 'd[\"state\"]')\" = connected ]"
cli disconnect '{"close_game":true}' >/dev/null
check "同意后，游戏和 VPN 都关闭" "! alive && ! core >/dev/null"
check "自己断开的不算掉线" "[ -z \"\$(st 'd[\"game_closed_at\"]')\" ]"
play; sleep 1; check "没连 VPN 时不管游戏" alive
check "再次登录" login; adm POST /api/users/tom '{"enabled":false}' >/dev/null
check "账号被停用而断开时也关闭游戏" "until_ok '! alive' 80"

echo "== 守护进程和转发程序一起被杀毒软件结束"
adm POST /api/users/tom '{"enabled":true}' >/dev/null
until_ok "[ \"\$(st 'd[\"state\"]')\" = idle ]"; login; play
pkill -9 -f "$W/vpn-client --core"; T0=$(python3 -c 'import time; print(time.time())'); kill -9 $(core)
until_ok '! alive' 60; MS=$(python3 -c "import time; print(int((time.time()-$T0)*1000))")
check "界面进程兜底，关闭游戏（${MS} 毫秒内）" "! alive && [ $MS -lt 4000 ]"
check "说明了原因，并回到未连接" "until_ok '[ \"\$(st \"d[\\\"state\\\"]\")\" = idle ]' 60 && st 'd[\"message\"]' | grep -q 杀毒软件"

echo; echo "通过 $PASS 项，失败 $FAIL 项"; [ "$FAIL" = 0 ] || { tail -8 "$W/panel.log" "$W/cd/run/core.log" 2>/dev/null; exit 1; }
