#!/usr/bin/env bash
# 从开发机把服务端部署（或更新）到自己的 Mac，和安装包里的是同一套程序，只是保留了那台机器上已有的设置和账号。
# Windows 客户端也一起更新：服务端会用自己的地址生成新客户端，已经装好的客户端下次连上时会提示更新。
# （给别人装用 installer/build.sh 打的安装包。）
#
#   bash scripts/deploy.sh              部署 / 更新
#   bash scripts/deploy.sh --uninstall  停止并移除服务（保留账号数据）
#
# 配置写在仓库根目录的 .env 里（不进仓库）：
#   VPN_SSH=用户@服务器          必填，SSH 目标（走 Tailscale 就填 Tailscale 地址）
#   VPN_PUBLIC_HOST=1.2.3.4      首次部署必填，客户端连接的公网 IP 或域名
#   VPN_PUBLIC_PORT=443          可选，路由器对外的 UDP 端口
#   VPN_LISTEN_PORT=443          可选，Hysteria 在服务器上监听的 UDP 端口
#
# 注意：Tailscale SSH 不会把远端命令的退出码传回来（失败也返回 0），
# 所以这里不依赖退出码，而是让远端脚本在全部成功后打印一行标记，本地检查这行标记。
#
# 更新会让在线的人断线约半分钟，正在打的游戏也会被关闭，所以先看看有没有人在线。
set -euo pipefail
cd "$(dirname "$0")/.."

if [ -f .env ]; then set -a; . ./.env; set +a; fi
: "${VPN_SSH:?请在 .env 里设置 VPN_SSH=用户@服务器}"
VPN_PUBLIC_HOST=${VPN_PUBLIC_HOST:-}
VPN_PUBLIC_PORT=${VPN_PUBLIC_PORT:-443}
VPN_LISTEN_PORT=${VPN_LISTEN_PORT:-$VPN_PUBLIC_PORT}
VERSION=$(python3 scripts/release.py version)
RELEASED=$(python3 scripts/release.py date)

# 官方 Hysteria 发布版，版本和校验值固定。
HY_VERSION=2.14.0
HY_SHA_arm64=c68aa6677f15e572f997b346bcdf193b45a9dc9071b7e9555efffc8694c5ec05
HY_SHA_amd64=37a3ef3649b5a8fd24799b285d413b1d38afa71e2c4c1d564efe3c3b65880efe

SSH=(ssh -o BatchMode=yes -o ConnectTimeout=10 "$VPN_SSH")

if [ "${1:-}" = "--uninstall" ]; then
  "${SSH[@]}" bash -s <<'REMOTE'
set -u
DOMAIN="gui/$(id -u)"
for label in com.vpn.panel com.vpn.hysteria; do  # 2.2.0 以前 Hysteria 是单独的服务
  launchctl bootout "$DOMAIN/$label" 2>/dev/null && echo "已停止 $label"
  rm -f "$HOME/Library/LaunchAgents/$label.plist"
done
echo "服务已移除。账号数据仍在 ~/vpn-server/data，如不需要可手动删除。"
REMOTE
  exit 0
fi

echo "== 检查服务器"
case "$("${SSH[@]}" uname -sm)" in
  "Darwin arm64")  ARCH=arm64 ;;
  "Darwin x86_64") ARCH=amd64 ;;
  *) echo "错误: 服务器不是 macOS，这个脚本只支持 Mac。" >&2; exit 1 ;;
esac
HY_SHA_VAR="HY_SHA_$ARCH"; HY_SHA=${!HY_SHA_VAR}

echo "== 构建 vpn-server $VERSION (darwin/$ARCH)"
mkdir -p build
GOOS=darwin GOARCH=$ARCH CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -X main.version=$VERSION -X main.released=$RELEASED" -o build/vpn-server ./server/

HY_FILE="build/hysteria-$HY_VERSION-darwin-$ARCH"
if [ ! -f "$HY_FILE" ]; then
  echo "== 下载 Hysteria $HY_VERSION"
  curl -fsSL -o "$HY_FILE.part" "https://github.com/apernet/hysteria/releases/download/app%2Fv$HY_VERSION/hysteria-darwin-$ARCH"
  mv "$HY_FILE.part" "$HY_FILE"
fi
if [ "$(shasum -a 256 "$HY_FILE" | cut -d' ' -f1)" != "$HY_SHA" ]; then
  echo "错误: Hysteria 校验值不对，删掉 $HY_FILE 后重试。" >&2; exit 1
fi

bash client/build.sh --base

echo "== 上传"
SERVER_SHA=$(shasum -a 256 build/vpn-server | cut -d' ' -f1)
"${SSH[@]}" 'mkdir -p ~/vpn-server/bin ~/vpn-server/data ~/vpn-server/logs && chmod 700 ~/vpn-server/data'
scp -q -o BatchMode=yes build/vpn-server "$VPN_SSH:vpn-server/bin/vpn-server.new"
REMOTE_HY_SHA=$("${SSH[@]}" 'shasum -a 256 ~/vpn-server/bin/hysteria 2>/dev/null | cut -d" " -f1' || true)
if [ "$REMOTE_HY_SHA" != "$HY_SHA" ]; then
  scp -q -o BatchMode=yes "$HY_FILE" "$VPN_SSH:vpn-server/bin/hysteria.new"
fi

# 先传到旁边的目录；复制一份现有的，没变的文件（sing-box 占了大头）就不用重传。
"${SSH[@]}" 'cd ~/vpn-server/bin && rm -rf client-base.new && if [ -d client-base ]; then cp -Rc client-base client-base.new; else mkdir client-base.new; fi'
rsync -a --checksum --delete -e "ssh -o BatchMode=yes" client/dist/client-base/ "$VPN_SSH:vpn-server/bin/client-base.new/"
BASE_SHA=$(cd client/dist/client-base && find . -type f | LC_ALL=C sort | xargs -I{} shasum -a 256 {} | shasum -a 256 | cut -d' ' -f1)

echo "== 安装并启动"
REMOTE_LOG=$(mktemp)
"${SSH[@]}" PUBLIC_HOST="'$VPN_PUBLIC_HOST'" PUBLIC_PORT="$VPN_PUBLIC_PORT" LISTEN_PORT="$VPN_LISTEN_PORT" \
  SERVER_SHA="$SERVER_SHA" HY_SHA="$HY_SHA" BASE_SHA="$BASE_SHA" VERSION="$VERSION" bash -s <<'REMOTE' 2>&1 | grep -v '^# ' | tee "$REMOTE_LOG"
set -euo pipefail
D="$HOME/vpn-server"
DOMAIN="gui/$(id -u)"
AGENTS="$HOME/Library/LaunchAgents"

sha() { shasum -a 256 "$1" 2>/dev/null | cut -d' ' -f1; }
if [ "$(sha "$D/bin/vpn-server.new")" != "$SERVER_SHA" ]; then
  echo "错误: vpn-server 上传不完整（校验值不一致）。" >&2; exit 1
fi
if [ -f "$D/bin/hysteria.new" ]; then
  if [ "$(sha "$D/bin/hysteria.new")" != "$HY_SHA" ]; then
    echo "错误: hysteria 上传不完整（校验值不一致）。" >&2; rm -f "$D/bin/hysteria.new"; exit 1
  fi
  chmod +x "$D/bin/hysteria.new"; mv -f "$D/bin/hysteria.new" "$D/bin/hysteria"
fi
if [ "$(sha "$D/bin/hysteria")" != "$HY_SHA" ]; then
  echo "错误: 服务器上的 hysteria 不是预期的版本。" >&2; exit 1
fi
if [ "$(cd "$D/bin/client-base.new" && find . -type f | LC_ALL=C sort | xargs -I{} shasum -a 256 {} | shasum -a 256 | cut -d' ' -f1)" != "$BASE_SHA" ]; then
  echo "错误: 客户端底包上传不完整。" >&2; exit 1
fi
chmod +x "$D/bin/vpn-server.new"; mv -f "$D/bin/vpn-server.new" "$D/bin/vpn-server"
rm -rf "$D/bin/client-base"; mv "$D/bin/client-base.new" "$D/bin/client-base"

if [ ! -f "$D/data/config.json" ]; then
  if [ -z "$PUBLIC_HOST" ]; then
    echo "错误: 首次部署需要在 .env 里设置 VPN_PUBLIC_HOST（客户端连接的公网 IP 或域名）。" >&2; exit 1
  fi
  "$D/bin/vpn-server" init --dir "$D/data" --host "$PUBLIC_HOST" --port "$PUBLIC_PORT" --listen-port "$LISTEN_PORT" > "$D/data/ADMIN_PASSWORD.txt"
  chmod 600 "$D/data/ADMIN_PASSWORD.txt"
  echo "已初始化。管理员初始密码保存在服务器的 ~/vpn-server/data/ADMIN_PASSWORD.txt，看完请删除该文件。"
fi

# 服务启动前先生成好访问规则。查不到公网 IP 时宁可停下，也不用少一条规则的配置。
"$D/bin/vpn-server" render --dir "$D/data" >/dev/null || { echo "错误: 没能生成访问规则。" >&2; exit 1; }

write_plist() {  # label, 其余为程序和参数
  local label=$1; shift
  local tmp; tmp=$(mktemp)
  {
    echo '<?xml version="1.0" encoding="UTF-8"?>'
    echo '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">'
    echo '<plist version="1.0"><dict>'
    echo "  <key>Label</key><string>$label</string>"
    echo '  <key>ProgramArguments</key><array>'
    for a in "$@"; do echo "    <string>$a</string>"; done
    echo '  </array>'
    echo "  <key>WorkingDirectory</key><string>$D/data</string>"
    echo '  <key>EnvironmentVariables</key><dict><key>HYSTERIA_DISABLE_UPDATE_CHECK</key><string>1</string></dict>'
    echo '  <key>RunAtLoad</key><true/>'
    echo '  <key>KeepAlive</key><true/>'
    echo '  <key>ThrottleInterval</key><integer>5</integer>'
    echo "  <key>StandardOutPath</key><string>$D/logs/${label#com.vpn.}.log</string>"
    echo "  <key>StandardErrorPath</key><string>$D/logs/${label#com.vpn.}.log</string>"
    echo '</dict></plist>'
  } > "$tmp"
  if ! cmp -s "$tmp" "$AGENTS/$label.plist" 2>/dev/null; then
    launchctl bootout "$DOMAIN/$label" 2>/dev/null || true
    mkdir -p "$AGENTS"; mv -f "$tmp" "$AGENTS/$label.plist"
    return 0   # 有变化
  fi
  rm -f "$tmp"; return 1
}

# 2.2.0 以前 Hysteria 是单独的服务，现在由面板负责启动和看护
if [ -f "$AGENTS/com.vpn.hysteria.plist" ]; then
  launchctl bootout "$DOMAIN/com.vpn.hysteria" 2>/dev/null || true
  rm -f "$AGENTS/com.vpn.hysteria.plist"
fi
write_plist com.vpn.panel "$D/bin/vpn-server" run --dir "$D/data" || true
launchctl bootout "$DOMAIN/com.vpn.panel" 2>/dev/null || true
for _ in $(seq 20); do launchctl print "$DOMAIN/com.vpn.panel" >/dev/null 2>&1 || break; sleep 0.5; done
launchctl bootstrap "$DOMAIN" "$AGENTS/com.vpn.panel.plist"
LATEST="$D/data/client/latest.json"
for _ in $(seq 40); do
  if grep -q "\"version\": \"$VERSION\"" "$LATEST" 2>/dev/null && curl -s -o /dev/null -m 1 http://127.0.0.1:28080/; then break; fi; sleep 0.5
done
sleep 2

# 逐项确认真的起来了
FAIL=0
PORT=$(sed -n 's/.*"listen_port": *\([0-9]*\).*/\1/p' "$D/data/config.json")
ADMIN_PORT=$(sed -n 's/.*"admin_listen": *"[^"]*:\([0-9]*\)".*/\1/p' "$D/data/config.json")
if lsof -nP -iUDP:"$PORT" 2>/dev/null | grep -q hysteria; then echo "  ✓ Hysteria 正在监听 UDP $PORT"; else echo "  ✗ Hysteria 没有在监听 UDP $PORT"; FAIL=1; fi
if [ "$(curl -s -o /dev/null -m 5 -w '%{http_code}' "http://127.0.0.1:$ADMIN_PORT/")" = 200 ]; then echo "  ✓ 管理面板在 $ADMIN_PORT 端口正常响应"; else echo "  ✗ 管理面板没有响应"; FAIL=1; fi
# 用面板自己的密钥直接问一次 Hysteria 的统计接口，确认这条通道是通的
SECRET=$(sed -n 's/.*"stats_secret": *"\([^"]*\)".*/\1/p' "$D/data/config.json")
STATS=$(sed -n 's/.*"stats_url": *"\([^"]*\)".*/\1/p' "$D/data/config.json")
if [ "$(curl -s -o /dev/null -m 5 -w '%{http_code}' -H "Authorization: $SECRET" "$STATS/online")" = 200 ]; then echo "  ✓ Hysteria 统计接口正常（面板靠它记流量和踢人）"; else echo "  ✗ Hysteria 统计接口不通"; FAIL=1; fi
AUTH=$(sed -n 's/.*"auth_listen": *"\([^"]*\)".*/\1/p' "$D/data/config.json")
if curl -s -m 5 -X POST -d '{"addr":"deploy-check","auth":"x:y","tx":0}' "http://$AUTH/auth" | grep -q '"ok":false'; then echo "  ✓ 认证回调正常（未知用户被拒绝）"; else echo "  ✗ 认证回调没有按预期响应"; FAIL=1; fi
if grep -q "\"version\": \"$VERSION\"" "$LATEST" 2>/dev/null; then echo "  ✓ 客户端 $VERSION 已生成，装过旧版的朋友连上后会提示更新"; else echo "  ✗ 客户端没有生成"; FAIL=1; fi
echo "  版本: $("$D/bin/vpn-server" version)，Hysteria $("$D/bin/hysteria" version 2>/dev/null | awk '/^Version:/{print $2}')"
if [ "$FAIL" = 1 ]; then
  echo "---- hysteria.log"; tail -8 "$D/data/logs/hysteria.log" 2>/dev/null
  echo "---- panel.log"; tail -8 "$D/logs/panel.log" 2>/dev/null
  exit 1
fi
echo "__VPN_DEPLOY_OK__"
REMOTE
if ! grep -q '^__VPN_DEPLOY_OK__$' "$REMOTE_LOG"; then
  rm -f "$REMOTE_LOG"
  echo "错误: 服务端部署没有完成，见上面的输出。" >&2
  exit 1
fi
rm -f "$REMOTE_LOG"

echo "== 取回客户端连接信息并打包"
"${SSH[@]}" '~/vpn-server/bin/vpn-server profile --dir ~/vpn-server/data' 2>/dev/null > client/profile.json.part
mv client/profile.json.part client/profile.json
bash client/build.sh

echo "新朋友发 client/dist/MoneypowerVPN.zip，也可以从管理面板下载"
