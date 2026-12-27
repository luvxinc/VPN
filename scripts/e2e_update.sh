#!/usr/bin/env bash
# 自动更新的端到端测试：真实的 Hysteria 2 + 面板 + 旧版客户端，更新到新版并重新连上。
# 用法和 scripts/e2e.sh 相同；端口不同，两个脚本可以同时运行。
set -u
cd "$(dirname "$0")/.."
: "${HYSTERIA_BIN:?需要设置 HYSTERIA_BIN}"
: "${SINGBOX_BIN:?需要设置 SINGBOX_BIN}"

W=$(mktemp -d); HY_PORT=36713; BASE=38180; PIDS=(); PASS=0; FAIL=0
check(){ if eval "$2"; then PASS=$((PASS+1)); echo "  ✓ $1"; else FAIL=$((FAIL+1)); echo "  ✗ $1"; fi; }
cleanup(){ for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null; done; pkill -f "$W/app/" 2>/dev/null; rm -rf "$W"; }
trap cleanup EXIT

echo "== 准备：旧版 1.0.0 已安装，服务器上发布了 9.9.9"
mkdir -p "$W/app/rules" "$W/new/rules" "$W/data"
go build -o "$W/vpn-server" ./server/ || exit 1
go build -ldflags "-X main.version=1.0.0 -X main.released=2026-01-01" -o "$W/app/client" ./client/ || exit 1
go build -ldflags "-X main.version=9.9.9 -X main.released=2027-01-05" -o "$W/new/client" ./client/ || exit 1
"$W/vpn-server" init --dir "$W/data" --host 127.0.0.1 --port $HY_PORT --base-port $BASE >/dev/null
python3 - "$W/data/users.json" <<'EOF'
import json, sys
json.dump([dict(username="tom", password="Tom:Pass9", note="", enabled=True, created_at="2026-01-01T00:00:00Z", last_seen="0001-01-01T00:00:00Z")], open(sys.argv[1], "w"))
EOF
"$W/vpn-server" profile --dir "$W/data" > "$W/app/profile.json"
for d in app new; do cp "$SINGBOX_BIN" "$W/$d/sing-box"; done
echo 旧规则 > "$W/app/rules/a.srs"; echo 新规则 > "$W/new/rules/a.srs"; echo 新增 > "$W/new/added.txt"; echo 用户的文件 > "$W/app/mine.txt"
mkdir "$W/base"; mv "$W/new" "$W/base/files"
RELEASE_VERSION=9.9.9 python3 scripts/release.py base "$W/base" client VPN P.zip || exit 1
"$W/vpn-server" publish --base "$W/base" --profile "$W/app/profile.json" --out "$W/data/client" || exit 1
"$W/vpn-server" run --dir "$W/data" > "$W/panel.log" 2>&1 & PIDS+=($!)
( cd "$W/data" && exec "$HYSTERIA_BIN" server -c hysteria.yaml ) > "$W/hy.log" 2>&1 & PIDS+=($!)
sleep 2
VPN_APPDIR="$W/app" VPN_DATADIR="$W/cd" VPN_NO_TUN=1 VPN_NO_UI=1 "$W/app/client" > "$W/out" 2>&1 & PIDS+=($!); OLD=$!
sleep 1; UI=$(head -1 "$W/out"); T=${UI##*t=}; B=${UI%%/\?*}
cli() { curl -s -m 40 -H "X-Token: $T" -H 'Content-Type: application/json' -X "$1" "$B$2" ${3:+-d "$3"}; }
get() { cli GET /api/state | python3 -c "import json,sys; d=json.load(sys.stdin); u=d.get('update') or {}; print($1)" 2>/dev/null; }
wait_for() { for _ in $(seq 1 "$3"); do [ "$(get "$1")" = "$2" ] && return 0; sleep 0.5; done; return 1; }

echo "== 提示"
LOGIN='{"username":"tom","password":"Tom:Pass9","mode":"global"}'
cli POST /api/connect "$LOGIN" >/dev/null
check "旧版连上后自动发现新版本" "wait_for \"u.get('phase')\" available 20"
check "带有更新内容" "[ \"\$(get \"u['version'], len(u['notes'])>0\")\" = '9.9.9 True' ]"
check "没变的 sing-box 不用重新下载" "[ \"\$(get \"u['size'] < 8000000\")\" = True ]"

echo "== 更新"
cli POST /api/update '{}' >/dev/null
check "原来的窗口地址直接接上了新版本" "wait_for \"d['version']\" 9.9.9 80"
check "发布日期也换成新的" "[ \"\$(get \"d['released']\")\" = 2027-01-05 ]"
check "旧进程已退出" "! kill -0 $OLD 2>/dev/null"
check "文件已替换和新增" "[ \"\$(cat '$W/app/rules/a.srs')\$(cat '$W/app/added.txt')\" = 新规则新增 ]"
check "用户自己的文件没被动" "[ \"\$(cat '$W/app/mine.txt')\" = 用户的文件 ]"
check "临时文件已清理" "sleep 1.5; [ ! -e '$W/app/.moneypower-update' ]"
cli POST /api/connect "$LOGIN" >/dev/null
check "新版本能正常连接" "[ \"\$(get \"d['state']\")\" = connected ]"
check "已是最新版，不再提示更新" "[ \"\$(get \"d['update']\")\" = None ]"
cli POST /api/quit '{}' >/dev/null; sleep 1.5
check "退出后没有残留进程" "! pgrep -f '$W/app/' >/dev/null"

echo; echo "通过 $PASS 项，失败 $FAIL 项"
if [ "$FAIL" -gt 0 ]; then tail -5 "$W/out" "$W/panel.log" "$W/hy.log" "$W/cd/run/core.log" 2>/dev/null; exit 1; fi
