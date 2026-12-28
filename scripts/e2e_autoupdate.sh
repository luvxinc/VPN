#!/usr/bin/env bash
# 服务端自动更新：GitHub 用本地假服务器，签名、下载、换版本、退回旧版和 Hysteria 都是真实的。
#   HYSTERIA_BIN=... bash scripts/e2e_autoupdate.sh
set -u
cd "$(dirname "$0")/.."
: "${HYSTERIA_BIN:?需要设置 HYSTERIA_BIN}"
W=$(mktemp -d); B=38880; HP=36725; SOCKS=38890; GH=38891; PIDS=(); PASS=0; FAIL=0; U=http://127.0.0.1:$B; D="$W/data"
check(){ if eval "$2"; then PASS=$((PASS+1)); echo "  ✓ $1"; else FAIL=$((FAIL+1)); echo "  ✗ $1"; fi; }
cleanup(){ for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null; done; sleep 0.5; pkill -9 -f "$W/" 2>/dev/null; rm -rf "$W"; }
trap cleanup EXIT
until_ok(){ for _ in $(seq 1 "${2:-60}"); do eval "$1" >/dev/null 2>&1 && return 0; sleep 0.25; done; return 1; }

mkdir -p "$W/app" "$W/gh"; go build -o "$W/sign" ./scripts/sign
PUB=$("$W/sign" keygen "$W/key"); "$W/sign" keygen "$W/otherkey" >/dev/null
HV=$("$HYSTERIA_BIN" version | sed -n 's/^Version:[[:space:]]*v//p')
build(){ go build -ldflags "-X main.version=$1 -X main.released=2027-01-01 -X main.updateKey=$PUB -X main.updateInterval=2s -X main.updateURL=http://127.0.0.1:$GH" -o "$2/vpn-server" ./server/
  mkdir -p "$2/client-base/files"; echo "exe $1" > "$2/client-base/files/A.exe"
  echo "{\"version\":\"$1\",\"released\":\"2027-01-01\",\"notes\":[\"n\"],\"exe\":\"A.exe\",\"folder\":\"VPN\",\"package\":\"P.zip\"}" > "$2/client-base/release.json"; }
release(){  # 版本 目录 [私钥] [Hysteria 版本]
  rm -rf "$W/tmp"; mkdir "$W/tmp"; (cd "$2" && zip -qr "$W/tmp/s.zip" vpn-server client-base)
  python3 - "$1" "$W/tmp" "$2/vpn-server" "${4:-$HV}" <<'P'
import hashlib, json, os, sys
v, d, b, hy = sys.argv[1:]; h = lambda p: hashlib.sha256(open(p, "rb").read()).hexdigest()
json.dump(dict(version=v, released="2027-01-01", notes=["更新内容"], hysteria=hy, assets=dict(darwin=dict(name="s.zip", size=os.path.getsize(d+"/s.zip"), sha256=h(d+"/s.zip"), binary=h(b)))), open(d+"/update.json", "w"))
P
  "$W/sign" sign "${3:-$W/key}" "$W/tmp/update.json" > "$W/tmp/update.json.sig"; cp "$W/tmp"/* "$W/gh/"; }
for v in 1.1.0 1.2.0 1.4.0; do mkdir "$W/$v"; done
build 1.0.0 "$W/app" & build 1.1.0 "$W/1.1.0" & build 1.2.0 "$W/1.2.0" & build 1.4.0 "$W/1.4.0" & wait
mkdir "$W/1.3.0"; printf '#!/bin/sh\necho broken; exit 3\n' > "$W/1.3.0/vpn-server"; chmod +x "$W/1.3.0/vpn-server"; cp -R "$W/1.1.0/client-base" "$W/1.3.0/"
cp "$HYSTERIA_BIN" "$W/app/hysteria"; chmod +x "$W/app/hysteria"
python3 -m http.server $GH --bind 127.0.0.1 -d "$W/gh" >/dev/null 2>&1 & PIDS+=($!)

PW=$("$W/app/vpn-server" init --dir "$D" --host 127.0.0.1 --port $HP --base-port $B | sed -n 's/^管理员初始密码: //p')
"$W/app/vpn-server" run --dir "$D" > "$W/log" 2>&1 & BASE=$!; PIDS+=($BASE); disown $BASE
api(){ curl -s -m 10 -b "$W/jar" -c "$W/jar" -H 'X-VPN: 1' -H 'Content-Type: application/json' -X "$1" "$U$2" ${3:+-d "$3"}; }
login(){ until_ok "api POST /api/login '{\"username\":\"admin\",\"password\":\"$PW\"}' | grep -q ok" 100; }
val(){ api GET /api/state | python3 -c "import json,sys; s=json.load(sys.stdin)['server']; u=s['update']; print($1)" 2>/dev/null; }
is(){ until_ok "[ \"\$(val \"$1\")\" = '$2' ]" "${3:-60}"; }
runs(){ until_ok "login && [ \"\$(val \"s['version']\")\" = $1 ]" 60; }
login; api POST /api/users '{"username":"tom","password":"Tom-pass1"}' >/dev/null
printf 'server: 127.0.0.1:%s\nauth: "tom:Tom-pass1"\ntls: { insecure: true, sni: www.bing.com }\nsocks5: { listen: 127.0.0.1:%s }\n' $HP $SOCKS > "$W/c.yaml"
connect(){ "$HYSTERIA_BIN" client --disable-update-check -c "$W/c.yaml" > "$W/c.log" 2>&1 & C=$!; PIDS+=($C); disown $C; until_ok "nc -z 127.0.0.1 $SOCKS" 80
  until_ok "[ \"\$(curl -s -m 8 --socks5 127.0.0.1:$SOCKS -o /dev/null -w '%{http_code}' https://1.1.1.1/cdn-cgi/trace)\" = 200 ]" 20; }
is "s['hysteria_ok']" True

echo "== 有人在线时不打扰"
check "GitHub 上还没有版本时只是提示检查失败" "is \"u['state']\" error"
check "朋友连上" connect; is "s['online_total']" 1
release 1.1.0 "$W/1.1.0"
check "发现新版并下载好，等着" "is \"u['state']+u['version']\" waiting1.1.0"
sleep 5; check "有人在线就不换" "[ \"\$(val \"s['version']\")\" = 1.0.0 ]"
kill $C
check "人走了以后自动换成 1.1.0" "runs 1.1.0"
check "账号还在，Hysteria 正常，用的还是安装目录里的那份" "is \"s['hysteria_ok']\" True 80 && api GET /api/state | grep -q '\"username\":\"tom\"' && pgrep -f '$W/app/hysteria server' >/dev/null"
check "朋友的客户端也跟着换成新版" "is \"s['client']['version']\" 1.1.0"
check "朋友还能连上" connect

echo "== 冒充的和坏的更新"
release 1.2.0 "$W/1.2.0" "$W/otherkey"
check "不是我们签名的，拒绝" "is \"'签名' in u['error']\" True && [ ! -e '$D/app/1.2.0' ]"
release 1.2.0 "$W/1.2.0"; is "u['state']" waiting; printf x >> "$D/app/1.2.0/vpn-server"
kill $C; sleep 4
check "下载后被改动过的程序不会运行，重新下载一份好的再装" "runs 1.2.0 && grep -q '1.2.0 不完整或者被改动过' '$W/log'"
release 1.3.0 "$W/1.3.0"
check "新版起不来，试几次后退回 1.2.0" "until_ok '[ -e \"$D/app/1.3.0/failed\" ]' 120 && runs 1.2.0"
check "面板说明了情况，也不再反复重试" "is \"u['state']+str('没有成功' in u['error'])\" manualTrue"

echo "== 管理员可以自己决定"
api POST /api/settings '{"auto_update":false}' >/dev/null; login; release 1.4.0 "$W/1.4.0"
check "关掉自动安装后只提示" "is \"u['state']+u['version']\" available1.4.0 && sleep 3 && [ ! -e '$D/app/1.4.0' ]"
connect; api POST /api/update '{"install":true}' >/dev/null
check "点「立即安装」马上换上，有人在线也换" "runs 1.4.0"
check "旧版本清理掉了" "until_ok '[ \"\$(ls \"$D/app\")\" = 1.4.0 ]'"
kill $C 2>/dev/null; release 1.5.0 "$W/1.4.0" "$W/key" 9.9.9; api POST /api/settings '{"auto_update":true}' >/dev/null; login
check "换了 Hysteria 版本时，提示重新运行安装包" "is \"u['state']+u['version']\" manual1.5.0"

echo "== 停止和异常"
kill -9 "$BASE"; check "主程序被强行结束，新版本和 Hysteria 也跟着退出" "until_ok '! pgrep -f \"$W/(app|data)/\"' 60"
"$W/app/vpn-server" run --dir "$D" >> "$W/log" 2>&1 & BASE=$!; PIDS+=($BASE); disown $BASE
check "重新启动后直接是新版本" "runs 1.4.0"
kill $BASE; check "正常停止后没有残留进程" "until_ok '! pgrep -f \"$W/(app|data)/\"' 60"

echo; echo "通过 $PASS 项，失败 $FAIL 项"
if [ "$FAIL" -gt 0 ]; then tail -40 "$W/log"; exit 1; fi
