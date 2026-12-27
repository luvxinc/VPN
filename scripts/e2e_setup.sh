#!/usr/bin/env bash
# 模拟别人拿到安装包后的全过程：第一次启动 → 网页首次设置 → 自动建好 Cloudflare 记录 → 朋友连上 → 改设置 → 异常恢复。
# 用真实的 Hysteria，Cloudflare 用本地假服务器。  HYSTERIA_BIN=... bash scripts/e2e_setup.sh
set -u
cd "$(dirname "$0")/.."
: "${HYSTERIA_BIN:?需要设置 HYSTERIA_BIN}"
W=$(mktemp -d); B=38480; P1=36715; P2=36716; SOCKS=38490; CF=38491; PIDS=(); PASS=0; FAIL=0
check(){ if eval "$2"; then PASS=$((PASS+1)); echo "  ✓ $1"; else FAIL=$((FAIL+1)); echo "  ✗ $1"; fi; }
cleanup(){ for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null; done; sleep 0.5; pkill -f "$W/" 2>/dev/null; rm -rf "$W"; }
trap cleanup EXIT
until_ok(){ for _ in $(seq 1 "${2:-60}"); do eval "$1" >/dev/null 2>&1 && return 0; sleep 0.25; done; return 1; }

mkdir -p "$W/app/client-base/files"; go build -ldflags "-X main.version=1.0.0" -o "$W/app/vpn-server" ./server/ || exit 1
cp "$HYSTERIA_BIN" "$W/app/hysteria"; chmod +x "$W/app/hysteria"
echo exe > "$W/app/client-base/files/A.exe"
echo '{"version":"1.0.0","released":"2026-01-01","notes":[],"exe":"A.exe","folder":"VPN","package":"P.zip"}' > "$W/app/client-base/release.json"
python3 - $CF "$W/cf.json" <<'P' & PIDS+=($!)
import http.server, json, sys, urllib.parse as u
recs = [dict(id="r0", type="A", name="erp.example.com", content="203.0.113.1", proxied=True)]
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def out(self, ok, r):
        b = json.dumps(dict(success=ok, result=r, errors=[] if ok else [dict(code=1, message="no")])).encode()
        self.send_response(200 if ok else 403); self.send_header("Content-Length", str(len(b))); self.end_headers(); self.wfile.write(b)
    def go(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0)); p = u.urlparse(self.path); q = dict(u.parse_qsl(p.query))
        if self.headers.get("Authorization") != "Bearer cf-secret": return self.out(False, None)
        if p.path == "/zones": return self.out(True, [dict(id="z", name="example.com")] if q.get("name") == "example.com" else [])
        if self.command == "GET": return self.out(True, recs)
        if self.command == "POST": recs.append(dict(json.loads(body), id="r1"))
        else: [r.update(json.loads(body)) for r in recs if r["id"] == p.path.split("/")[-1]]
        json.dump(recs, open(sys.argv[2], "w")); self.out(True, recs[-1])
    do_GET = do_POST = do_PATCH = go
http.server.ThreadingHTTPServer(("127.0.0.1", int(sys.argv[1])), H).serve_forever()
P
VPN_TEST_CLOUDFLARE_URL=http://127.0.0.1:$CF VPN_TEST_PUBLIC_IP=203.0.113.8 "$W/app/vpn-server" run --dir "$W/data" --base-port $B > "$W/log" 2>&1 & SV=$!; PIDS+=($SV)
U=http://127.0.0.1:$B
api(){ curl -s -m 20 -b "$W/jar" -c "$W/jar" -H 'X-VPN: 1' -H 'Content-Type: application/json' -X "$1" "$U$2" ${3:+-d "$3"}; }
val(){ api GET "$1" | python3 -c "import json,sys; d=json.load(sys.stdin); print($2)" 2>/dev/null; }
hypid(){ pgrep -f "$W/app/hysteria server" | tail -1; }

echo "== 第一次启动"
check "网页提示需要首次设置" "until_ok '[ \"\$(val /api/setup \"d[\\\"needed\\\"], d[\\\"local\\\"]\")\" = \"True True\" ]'"
check "检测到局域网 IP、网关和公网 IP" "until_ok '[ \"\$(val /api/setup \"all(d[\\\"network\\\"][k] for k in (\\\"lan_ip\\\",\\\"gateway\\\",\\\"public_ip\\\"))\")\" = True ]'"
check "设置完成之前不开放 VPN 端口" "[ -z \"\$(hypid)\" ]"
check "管理面板只听本机" "! lsof -nP -a -p $SV -iTCP -sTCP:LISTEN | grep -q '\*:'"
check "教程可以打开" "curl -s -m 5 $U/guide/ | grep -q '</html>\|</title>'"

echo "== 首次设置"
check "先检查 Cloudflare，告诉用户会改什么" "api POST /api/cloudflare/check '{\"host\":\"vpn.example.com\",\"token\":\"cf-secret\"}' | grep -q '\"action\":\"create\"'"
check "检查时没有改动任何记录" "[ ! -e '$W/cf.json' ]"
api POST /api/setup "{\"username\":\"boss\",\"password\":\"Boss-pass1\",\"public_host\":\"vpn.example.com\",\"public_port\":$P1,\"lan_access\":false,\"cloudflare\":{\"token\":\"cf-secret\",\"auto\":true}}" >/dev/null
check "设置完自动可以登录" "until_ok 'api POST /api/login \"{\\\"username\\\":\\\"boss\\\",\\\"password\\\":\\\"Boss-pass1\\\"}\" | grep -q ok'"
check "Hysteria 自动启动" "until_ok '[ \"\$(val /api/state \"d[\\\"server\\\"][\\\"hysteria_ok\\\"]\")\" = True ]' 100"
check "域名记录自动建好，代理是关的" "until_ok 'python3 -c \"import json; r=json.load(open(\\\"$W/cf.json\\\"))[1]; assert (r[\\\"name\\\"],r[\\\"content\\\"],r[\\\"proxied\\\"])==(\\\"vpn.example.com\\\",\\\"203.0.113.8\\\",False)\"'"
check "别的域名记录没动" "python3 -c \"import json; assert json.load(open('$W/cf.json'))[0]==dict(id='r0',type='A',name='erp.example.com',content='203.0.113.1',proxied=True)\""
check "页面拿不到 Token" "! api GET /api/settings | grep -q cf-secret"
check "生成了只连自己的客户端" "until_ok 'api GET /api/client/package > \"$W/P.zip\"; unzip -p \"$W/P.zip\" VPN/profile.json | grep -q vpn.example.com'"

echo "== 朋友连接"
api POST /api/users '{"username":"tom","password":"Tom-pass1"}' >/dev/null
printf 'server: 127.0.0.1:%s\nauth: "tom:Tom-pass1"\ntls: { insecure: true, sni: www.bing.com }\nsocks5: { listen: 127.0.0.1:%s }\n' $P1 $SOCKS > "$W/c1.yaml"
"$HYSTERIA_BIN" client --disable-update-check -c "$W/c1.yaml" > "$W/c1.log" 2>&1 & C1=$!; PIDS+=($C1)
web(){ [ "$(curl -s -m 10 --socks5 127.0.0.1:$SOCKS -o /dev/null -w '%{http_code}' https://1.1.1.1/cdn-cgi/trace)" = 200 ]; }
check "登录后能上网" "until_ok 'nc -z 127.0.0.1 $SOCKS'; web"
check "碰不到服务器的管理面板" "! curl -s -m 5 --socks5 127.0.0.1:$SOCKS $U/ | grep -q html"

echo "== 改设置"
H1=$(hypid); api POST /api/settings '{"lan_access":true}' >/dev/null; sleep 1.5
check "改完不用重新登录" "until_ok '[ \"\$(val /api/settings \"d[\\\"lan_access\\\"]\")\" = True ]'"
check "改无关设置时在线的人不掉线" "[ \"\$(hypid)\" = '$H1' ] && web"
kill $C1; api POST /api/settings "{\"public_port\":$P2}" >/dev/null
sed "s/$P1/$P2/" "$W/c1.yaml" > "$W/c2.yaml"
check "改端口后 Hysteria 换到新端口" "until_ok 'lsof -nP -iUDP:$P2 | grep -q hysteria'"
"$HYSTERIA_BIN" client --disable-update-check -c "$W/c2.yaml" > "$W/c2.log" 2>&1 & PIDS+=($!)
check "用新端口能连上" "until_ok 'nc -z 127.0.0.1 $SOCKS'; web"

echo "== 异常恢复"
H2=$(hypid); kill -9 "$H2"
check "Hysteria 意外退出后自动重启" "until_ok '[ -n \"\$(hypid)\" ] && [ \"\$(hypid)\" != $H2 ]' && until_ok web 60"
kill $SV; check "停止服务后没有残留进程" "until_ok '! pgrep -f \"$W/app/\"' 40"

echo; echo "通过 $PASS 项，失败 $FAIL 项"
if [ "$FAIL" -gt 0 ]; then tail -15 "$W/log"; tail -4 "$W/data/logs/hysteria.log" "$W/c1.log" "$W/c2.log" 2>/dev/null; exit 1; fi
