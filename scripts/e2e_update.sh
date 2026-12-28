#!/usr/bin/env bash
# 自动更新的端到端测试：真实的 Hysteria 2 + 面板 + 旧版客户端，更新到新版并重新连上。
# 用法和 scripts/e2e.sh 相同；端口不同，两个脚本可以同时运行。
set -u
cd "$(dirname "$0")/.."
: "${HYSTERIA_BIN:?需要设置 HYSTERIA_BIN}"
: "${SINGBOX_BIN:?需要设置 SINGBOX_BIN}"

W=$(mktemp -d); HY_PORT=36713; BASE=38180; PIDS=(); CC=(); PASS=0; FAIL=0
check(){ if eval "$2"; then PASS=$((PASS+1)); echo "  ✓ $1"; else FAIL=$((FAIL+1)); echo "  ✗ $1"; fi; }
cleanup(){ for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null; done; pkill -f "$W/app" 2>/dev/null; rm -rf "$W"; }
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
cp -R "$W/app" "$W/app2"; cp -R "$W/app" "$W/app3"; cp -R "$W/app" "$W/app4"
LOGIN='{"username":"tom","password":"Tom:Pass9","mode":"global"}'
open_app() { VPN_APPDIR="$W/$1" VPN_DATADIR="$W/cd-$1" VPN_NO_TUN=1 VPN_NO_UI=1 "$W/$1/client" >> "$W/out-$1" 2>&1 & LAST=$!; PIDS+=($LAST); disown $LAST; }
cli() { local i; i=$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d["port"], d["token"])' "$W/cd-$1/instance.json" 2>/dev/null) || return 1
  curl -s -m 40 -H "X-Token: ${i#* }" -H 'Content-Type: application/json' -X "$2" "http://127.0.0.1:${i% *}$3" ${4:+-d "$4"}; }
get() { cli "$1" GET /api/state | python3 -c "import json,sys; d=json.load(sys.stdin); u=d.get('update') or {}; print($2)" 2>/dev/null; }
wait_for() { for _ in $(seq 1 "${4:-80}"); do [ "$(get "$1" "$2")" = "$3" ] && return 0; sleep 0.5; done; return 1; }
new() { [ "$(cat "$W/$1/rules/a.srs")$(cat "$W/$1/added.txt")$(cat "$W/$1/mine.txt")" = 新规则新增用户的文件 ]; }
gone() { for _ in $(seq 20); do kill -0 "$1" 2>/dev/null || return 0; sleep 0.25; done; return 1; }

echo "== 后台下载"
open_app app; P1=$LAST; open_app app2; P2=$LAST; open_app app3; P3=$LAST; open_app app4; P4=$LAST; sleep 1
for a in app app2 app3 app4; do cli $a POST /api/connect "$LOGIN" >/dev/null & CC+=($!); done; wait "${CC[@]}"
check "连上后自动发现新版本，带有更新内容" "wait_for app \"u.get('version'), len(u.get('notes',[]))>0\" \"9.9.9 True\""
check "没变的 sing-box 不用重新下载" "[ \"\$(get app \"u['size'] < 8000000\")\" = True ]"
T0=$SECONDS; check "不用点按钮，后台自己下载好（$(get app "u['size']//1024") KB）" "wait_for app \"u.get('phase')\" ready"
check "这时还是旧版，VPN 没断" "[ \"\$(get app \"d['version'], d['state']\")\" = \"1.0.0 connected\" ]"
for a in app2 app3 app4; do wait_for $a "u.get('phase')" ready; done

echo "== 点「立即更新」"
T0=$SECONDS; cli app POST /api/update '{}' >/dev/null
check "原来的窗口地址直接接上了新版本" "wait_for app \"d['version'], d['released']\" \"9.9.9 2027-01-05\""
check "自动连回去，不用重新输密码" "wait_for app \"d['state'], d['username']\" \"connected tom\""; echo "    从点下到重新连上共 $((SECONDS-T0)) 秒"
check "旧进程已退出，文件已换好，用户自己的文件没动" "gone $P1 && new app"
check "已是最新版，不再提示更新" "[ \"\$(get app \"d['update']\")\" = None ]"
check "临时文件已清理" "sleep 1.5; [ ! -e '$W/app/.moneypower-update' ]"
check "密码没有出现在命令行里" "! ps -axo args | grep -v grep | grep -q 'Tom:Pass9'"

echo "== 断开时自动安装"
cli app2 POST /api/disconnect '{}' >/dev/null
check "断开后自动换成新版" "wait_for app2 \"d['version'], d['state']\" \"9.9.9 idle\" && gone $P2 && new app2"

echo "== 退出时自动安装"
cli app3 POST /api/quit '{}' >/dev/null
check "退出后文件已经是新版，没有重新打开" "gone $P3 && new app3 && ! pgrep -f '$W/app3/' >/dev/null"

echo "== 没来得及安装就关机了"
pkill -9 -f "$W/app4/"; sleep 0.5; rm -f "$W/cd-app4/instance.json"; open_app app4
check "下次打开直接是新版" "wait_for app4 \"d['version']\" 9.9.9 && new app4"
cli app4 POST /api/connect "$LOGIN" >/dev/null
check "能正常连接" "[ \"\$(get app4 \"d['state']\")\" = connected ]"

for a in app app2 app4; do cli $a POST /api/quit '{}' >/dev/null; done; sleep 2
check "退出后没有残留进程" "! pgrep -f '$W/app' >/dev/null"

echo; echo "通过 $PASS 项，失败 $FAIL 项"
if [ "$FAIL" -gt 0 ]; then tail -5 "$W"/out-* "$W/panel.log" "$W/hy.log" "$W"/cd-*/run/core.log 2>/dev/null; exit 1; fi
