#!/usr/bin/env bash
# 构建 Windows 客户端：
#   client/dist/client-base/         底包：全部程序文件，不含连接信息。服务端用它生成只连自己的客户端
#   client/dist/MoneypowerVPN.zip    底包 + client/profile.json，可以直接发给朋友
#
#   bash client/build.sh             两样都做
#   bash client/build.sh --base      只做底包（打服务端安装包时用，不需要 profile.json）
#
# client/profile.json 是服务器地址和证书指纹，不进仓库。它由 scripts/deploy.sh 自动取回；
# 也可以手动生成：ssh <服务器> '~/vpn-server/bin/vpn-server profile --dir ~/vpn-server/data' > client/profile.json
set -euo pipefail
cd "$(dirname "$0")"

VERSION=$(python3 ../scripts/release.py version)
RELEASED=$(python3 ../scripts/release.py date)
EXE=MoneypowerVPN.exe
FOLDER="Moneypower VPN"
ZIP=dist/MoneypowerVPN.zip

# 官方 sing-box 发布包，版本和校验值固定，换版本时两处一起改。
SB_VERSION=1.14.5
SB_ZIP="sing-box-${SB_VERSION}-windows-amd64.zip"
SB_SHA256=b935f7b38bffcc1f600165e79e5d0c2d58b547942ac1b6cf61a27b5447c089e7
SB_URL="https://github.com/SagerNet/sing-box/releases/download/v${SB_VERSION}/${SB_ZIP}"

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

STAGE=dist/client-base/files
if [ "${1:-}" = "--base" ]; then rm -rf dist/client-base; else rm -rf dist; fi  # 只做底包时，别把已经打好的压缩包删掉
mkdir -p "$STAGE/rules"

echo "编译 ${EXE}（版本 ${VERSION}，${RELEASED}）..."
bash ../scripts/winres.sh rsrc_windows_amd64.syso "$EXE" "Moneypower VPN" "$VERSION"
trap 'rm -f rsrc_windows_amd64.syso' EXIT
( cd .. && GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath \
    -ldflags "-H=windowsgui -s -w -X main.version=$VERSION -X main.released=$RELEASED" -o "client/$STAGE/$EXE" ./client/ )

unzip -oqj "vendor/$SB_ZIP" '*/sing-box.exe' '*/libcronet.dll' -d "$STAGE"
unzip -pq "vendor/$SB_ZIP" '*/LICENSE' > "$STAGE/LICENSE-sing-box.txt"
cp vendor/rules/*.srs "$STAGE/rules/"
printf '%s（%s 发布）\n' "$VERSION" "$RELEASED" > "$STAGE/version.txt"

# 使用说明：带 BOM 的 UTF-8 + CRLF，Windows 记事本才能正常显示中文。
python3 - "$STAGE/使用说明.txt" "$VERSION" "$SB_VERSION" "$RELEASED" <<'EOF'
import sys
path, version, sb, released = sys.argv[1:5]
text = f"""Moneypower VPN {version} 使用说明（{released} 发布）

一、怎么用
1. 把整个 Moneypower VPN 文件夹解压到桌面或「文档」里
   （不要在压缩包里直接双击，也不要只拿出 MoneypowerVPN.exe）。
2. 双击 MoneypowerVPN.exe，输入管理员给你的用户名和密码，点「连接」。
   如果先问你服务器地址，把管理员发来的地址整段粘贴进去，点「保存」。
3. 系统会弹出「是否允许此应用对你的设备进行更改」，点「是」。
   这是因为要创建一块虚拟网卡，必须有管理员权限。
4. 看到「已连接」就好了。关闭窗口不会断开；想再打开界面，重新双击 MoneypowerVPN.exe。
5. 用完点「断开」，或者点右下角「退出程序」。

二、打游戏（暴雪战网等）请这样做
1. 线路模式选「全局」。
2. 先连上 VPN，看到「已连接」之后，再打开战网和游戏。
3. 游戏期间不要断开 VPN，也不要切换线路模式。
4. 打完先退出游戏和战网，再断开 VPN。
5. 不要和别的 VPN、加速器同时开。
6. VPN 掉线或断开时，程序会立刻关闭魔兽世界（包括 Forever、正式服和怀旧服）和战网，
   免得它们用你的真实地址重新连上去。重新连上 VPN 之后再打开游戏。
这样做是为了让游戏服务器从头到尾看到的都是同一个地址。
同一个账号的登录地在不同国家之间来回跳，容易触发账号安全验证。

三、更换服务器
点窗口上方服务器名字旁边的「更改」，粘贴管理员给你的服务器地址，点「保存」。
地址要完整，包括 # 后面的校验码：它用来确认连上的是真服务器，不是别人冒充的。

四、更新
不用管它：有新版本时会在后台慢慢下载，不影响打游戏；断开 VPN 或退出程序时自动安装。
想马上更新就点「立即更新」：VPN 会断开几秒再自动连回去，魔兽世界和战网会被关闭。

五、常见问题
- 第一次运行提示「Windows 已保护你的电脑」：点「更多信息」，再点「仍要运行」。
  这是因为程序没有购买代码签名证书，不是病毒。
- 杀毒软件（360、火绒等）拦截或删除了 sing-box.exe：把 Moneypower VPN 文件夹加入信任，重新解压一次。
- 提示「登录被服务器拒绝」：检查用户名密码有没有输错；没输错就联系管理员，
  可能是账号被停用、到期或者流量用完了。
- 提示「连不上服务器」：先确认自己能正常上网，过一会儿再试；一直不行请联系管理员。
- 连上以后国内网站变慢：这是「全局」模式的正常现象。不打游戏时可以换成「国内直连」。

六、这个程序做了什么、没做什么
- 它只在系统里加了一块虚拟网卡，把网络流量加密后转发到服务器，和公司用的 VPN 是同一类东西。
- 它不会读取、修改或注入任何游戏程序，也不会改动游戏文件和网络数据包的内容。
  唯一和游戏有关的动作，是 VPN 断开时关闭魔兽世界和战网，和你在任务管理器里点「结束任务」一样。
- 它不会开机自动运行。点「退出程序」之后，后台什么都不留。
- 转发流量的核心是开源软件 sing-box {sb}（未经修改的官方发布版），
  源代码见 https://github.com/SagerNet/sing-box ，许可证见 LICENSE-sing-box.txt。
"""
with open(path, "w", encoding="utf-8-sig", newline="\r\n") as f:
    f.write(text)
EOF

python3 ../scripts/release.py base dist/client-base "$EXE" "$FOLDER" "$(basename "$ZIP")"
echo "完成: client/dist/client-base（版本 ${VERSION}）"
if [ "${1:-}" = "--base" ]; then exit 0; fi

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

( cd .. && go run ./server publish --base client/dist/client-base --profile client/profile.json --out client/dist/release )
cp "dist/release/$(basename "$ZIP")" "$ZIP"

echo "完成: client/${ZIP}（$(du -h "$ZIP" | cut -f1 | tr -d ' ')）"
echo "压缩包内版本: $(unzip -p "$ZIP" "$FOLDER/version.txt")"
echo "压缩包内服务器: $(unzip -p "$ZIP" "$FOLDER/profile.json" | python3 -c 'import json,sys; p=json.load(sys.stdin); print(p["host"] + ":" + str(p["port"]))')"
