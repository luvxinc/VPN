#!/usr/bin/env bash
# 构建 Windows 客户端压缩包：client/dist/VPN.zip
#
#   cd client && bash build.sh
#
# 需要 client/profile.json（服务器地址和证书指纹，不进仓库）。它由 scripts/deploy.sh 自动取回；
# 也可以手动生成：ssh <服务器> '~/vpn-server/bin/vpn-server profile --dir ~/vpn-server/data' > client/profile.json
set -euo pipefail
cd "$(dirname "$0")"

VERSION=$(tr -d '[:space:]' < ../VERSION)

# 官方 sing-box 发布包，版本和校验值固定，换版本时两处一起改。
SB_VERSION=1.14.5
SB_ZIP="sing-box-${SB_VERSION}-windows-amd64.zip"
SB_SHA256=b935f7b38bffcc1f600165e79e5d0c2d58b547942ac1b6cf61a27b5447c089e7
SB_URL="https://github.com/SagerNet/sing-box/releases/download/v${SB_VERSION}/${SB_ZIP}"

if [ ! -f profile.json ]; then
  echo "错误: 缺少 client/profile.json。先运行 bash scripts/deploy.sh，或按本文件开头的说明手动生成。" >&2
  exit 1
fi

# profile.json 内容不完整的话，打出来的客户端一启动就报错，所以在这里先拦住。
python3 - profile.json <<'EOF2'
import json, sys
try:
    p = json.load(open(sys.argv[1]))
    missing = [k for k in ("host", "port", "sni", "pin_sha256", "me_url") if not p.get(k)]
except Exception as e:
    sys.exit(f"错误: client/profile.json 不是有效的 JSON（{e}）")
if missing:
    sys.exit("错误: client/profile.json 缺少字段: " + ", ".join(missing))
EOF2

mkdir -p vendor/rules
if [ ! -f "vendor/$SB_ZIP" ]; then
  echo "下载 $SB_ZIP ..."
  curl -fsSL -o "vendor/$SB_ZIP.part" "$SB_URL"
  mv "vendor/$SB_ZIP.part" "vendor/$SB_ZIP"
fi
GOT=$(shasum -a 256 "vendor/$SB_ZIP" | cut -d' ' -f1)
if [ "$GOT" != "$SB_SHA256" ]; then
  echo "错误: ${SB_ZIP} 校验值不对（期望 ${SB_SHA256}，实际 ${GOT}）。删掉 client/vendor/${SB_ZIP} 后重试。" >&2
  exit 1
fi

# 国内分流规则集（「国内直连」模式用）。超过 14 天就重新下载。
for name in geoip-cn geosite-cn; do
  f="vendor/rules/$name.srs"
  if [ ! -f "$f" ] || [ -n "$(find "$f" -mtime +14 2>/dev/null)" ]; then
    repo=sing-geoip; [ "$name" = geosite-cn ] && repo=sing-geosite
    echo "下载规则集 $name ..."
    curl -fsSL -o "$f.part" "https://raw.githubusercontent.com/SagerNet/$repo/rule-set/$name.srs"
    mv "$f.part" "$f"
  fi
done

STAGE=dist/VPN
rm -rf dist && mkdir -p "$STAGE/rules"

echo "编译 VPN.exe（版本 ${VERSION}）..."
( cd .. && GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath \
    -ldflags "-H=windowsgui -s -w -X main.version=$VERSION" -o "client/$STAGE/VPN.exe" ./client/ )

unzip -oqj "vendor/$SB_ZIP" '*/sing-box.exe' '*/libcronet.dll' -d "$STAGE"
unzip -pq "vendor/$SB_ZIP" '*/LICENSE' > "$STAGE/LICENSE-sing-box.txt"
cp vendor/rules/*.srs "$STAGE/rules/"
cp profile.json "$STAGE/profile.json"
printf '%s\n' "$VERSION" > "$STAGE/version.txt"

# 使用说明：带 BOM 的 UTF-8 + CRLF，Windows 记事本才能正常显示中文。
python3 - "$STAGE/使用说明.txt" "$VERSION" "$SB_VERSION" <<'EOF'
import sys
path, version, sb = sys.argv[1:4]
text = f"""VPN {version} 使用说明

一、怎么用
1. 把整个 VPN 文件夹解压出来（不要在压缩包里直接双击，也不要只拿出 VPN.exe）。
2. 双击 VPN.exe，输入管理员给你的用户名和密码，点「连接」。
3. 系统会弹出「是否允许此应用对你的设备进行更改」，点「是」。
   这是因为要创建一块虚拟网卡，必须有管理员权限。
4. 看到「已连接」就好了。关闭窗口不会断开；想再打开界面，重新双击 VPN.exe。
5. 用完点「断开」，或者点右下角「退出程序」。

二、打游戏（暴雪战网等）请这样做
1. 线路模式选「全局」。
2. 先连上 VPN，看到「已连接」之后，再打开战网和游戏。
3. 游戏期间不要断开 VPN，也不要切换线路模式。
4. 打完先退出游戏和战网，再断开 VPN。
5. 不要和别的 VPN、加速器同时开。
这样做是为了让游戏服务器从头到尾看到的都是同一个美国家庭宽带地址。
同一个账号的登录地在中国和美国之间来回跳，容易触发账号安全验证。

三、常见问题
- 第一次运行提示「Windows 已保护你的电脑」：点「更多信息」，再点「仍要运行」。
  这是因为程序没有购买代码签名证书，不是病毒。
- 杀毒软件（360、火绒等）拦截或删除了 sing-box.exe：把 VPN 文件夹加入信任，重新解压一次。
- 提示「登录被服务器拒绝」：检查用户名密码有没有输错；没输错就联系管理员，
  可能是账号被停用、到期或者流量用完了。
- 提示「连不上服务器」：先确认自己能正常上网，过一会儿再试；一直不行请联系管理员。
- 连上以后国内网站变慢：这是「全局」模式的正常现象。不打游戏时可以换成「国内直连」。

四、这个程序做了什么、没做什么
- 它只在系统里加了一块虚拟网卡，把网络流量加密后转发到服务器，和公司用的 VPN 是同一类东西。
- 它不会读取、修改或注入任何游戏程序，也不会改动游戏文件和网络数据包的内容。
- 转发流量的核心是开源软件 sing-box {sb}（未经修改的官方发布版），
  源代码见 https://github.com/SagerNet/sing-box ，许可证见 LICENSE-sing-box.txt。
"""
with open(path, "w", encoding="utf-8-sig", newline="\r\n") as f:
    f.write(text)
EOF

# 用 Python 打包：会给中文文件名打上 UTF-8 标记，Windows 资源管理器里不会乱码。
python3 - dist/VPN.zip dist <<'EOF'
import os, sys, zipfile
out, root = sys.argv[1:3]
with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED, compresslevel=9) as z:
    for base, _, files in os.walk(os.path.join(root, "VPN")):
        for name in sorted(files):
            full = os.path.join(base, name)
            z.write(full, os.path.relpath(full, root))
EOF

echo
echo "完成: client/dist/VPN.zip（$(du -h dist/VPN.zip | cut -f1)）"
echo "压缩包内版本号: $(unzip -p dist/VPN.zip VPN/version.txt)"
echo "压缩包内服务器: $(unzip -p dist/VPN.zip VPN/profile.json | python3 -c 'import json,sys; p=json.load(sys.stdin); print(p["host"] + ":" + str(p["port"]))')"
