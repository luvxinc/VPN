#!/usr/bin/env bash
# 打服务端安装包和通用版客户端，任何人都能用，不含你自己的服务器地址、域名和账号：
#   installer/dist/MoneypowerVPN-Server-版本-Mac.pkg       Apple 芯片和 Intel 通用
#   installer/dist/MoneypowerVPN-Server-版本-Windows.exe   Windows 10/11 64 位
#   installer/dist/MoneypowerVPN-Client-版本-Windows.zip   客户端，第一次打开时填服务器地址
#
#   bash installer/build.sh        需要 macOS、Go、Python 3 和 makensis（brew install makensis）
#
# 用的都是现成的工具：Mac 是系统自带的 pkgbuild/productbuild，Windows 是 NSIS。
set -euo pipefail
cd "$(dirname "$0")/.."

VERSION=$(python3 scripts/release.py version); RELEASED=$(python3 scripts/release.py date)
NAME="Moneypower VPN Server"; OUT=installer/dist; W=build/installer
HY_VERSION=2.14.0  # 和 scripts/deploy.sh 保持一致；校验值来自官方 hashes.txt
hy_sha() { case $1 in
  darwin-arm64) echo c68aa6677f15e572f997b346bcdf193b45a9dc9071b7e9555efffc8694c5ec05 ;;
  darwin-amd64) echo 37a3ef3649b5a8fd24799b285d413b1d38afa71e2c4c1d564efe3c3b65880efe ;;
  windows-amd64.exe) echo 6ee18e99f826670a249ad20400c536900cb6fb5369237e30768df9032ac92d80 ;;
esac; }
hysteria() {  # 平台 → 下载（如果还没有）、校验，输出文件路径
  local f="build/hysteria-$HY_VERSION-$1"
  if [ ! -f "$f" ]; then
    echo "下载 Hysteria $HY_VERSION $1 ..." >&2
    curl -fsSL -o "$f.part" "https://github.com/apernet/hysteria/releases/download/app%2Fv$HY_VERSION/hysteria-$1" && mv "$f.part" "$f"
  fi
  [ "$(shasum -a 256 "$f" | cut -d' ' -f1)" = "$(hy_sha "$1")" ] || { echo "错误: $f 校验值不对，删掉后重试。" >&2; exit 1; }
  echo "$f"
}
gobuild() { GOOS=$1 GOARCH=$2 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$VERSION -X main.released=$RELEASED" -o "$3" ./server/; }

bash client/build.sh --base
rm -rf "$W" "$OUT"; mkdir -p "$W" "$OUT"

echo "== Mac 安装包 $VERSION"
# 安装包只写自己的目录，不带 /Applications 等系统目录，否则安装时会改掉它们的权限；图标由 postinstall 放过去
D="$W/mac"; APP="$D/$NAME.app/Contents"
mkdir -p "$D/bin" "$APP/MacOS" "$APP/Resources"
gobuild darwin arm64 "$W/s-arm64"; gobuild darwin amd64 "$W/s-amd64"
lipo -create "$W/s-arm64" "$W/s-amd64" -output "$D/bin/vpn-server"
lipo -create "$(hysteria darwin-arm64)" "$(hysteria darwin-amd64)" -output "$D/bin/hysteria"
chmod 755 "$D/bin/vpn-server" "$D/bin/hysteria"
cp -R client/dist/client-base "$D/bin/client-base"
cp installer/mac/uninstall.command installer/NOTICE.txt "$D/"; chmod 755 "$D/uninstall.command"
# 「应用程序」里的图标：点它就用浏览器打开管理面板
cp installer/assets/icon.icns "$APP/Resources/"
printf '#!/bin/sh\nexec /usr/bin/open http://127.0.0.1:28080/\n' > "$APP/MacOS/open-panel"; chmod 755 "$APP/MacOS/open-panel"
cat > "$APP/Info.plist" <<P
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleIdentifier</key><string>com.moneypower.vpn-server.launcher</string>
  <key>CFBundleName</key><string>$NAME</string>
  <key>CFBundleExecutable</key><string>open-panel</string>
  <key>CFBundleIconFile</key><string>icon</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>$VERSION</string>
  <key>CFBundleVersion</key><string>$VERSION</string>
  <key>LSUIElement</key><true/>
</dict></plist>
P
pkgbuild --analyze --root "$W/mac" "$W/components.plist" >/dev/null
plutil -replace 0.BundleIsRelocatable -bool NO "$W/components.plist"  # 固定装在自己的目录，不要跟着旧副本跑
plutil -replace 0.BundleIsVersionChecked -bool NO "$W/components.plist"  # 允许重装同一个版本
mkdir -p "$W/scripts" "$W/res"
cp installer/mac/preinstall installer/mac/postinstall "$W/scripts/"; chmod 755 "$W/scripts/"*
xattr -cr "$W/mac" "$W/scripts"
COPYFILE_DISABLE=1 pkgbuild --root "$W/mac" --component-plist "$W/components.plist" --scripts "$W/scripts" --ownership recommended \
  --identifier com.moneypower.vpn-server --version "$VERSION" --install-location "/Library/Application Support/$NAME" "$W/server.pkg" >/dev/null
sed -e "s/@VERSION@/$VERSION/g" -e "s/@RELEASED@/$RELEASED/g" installer/mac/welcome.html > "$W/res/welcome.html"
cp installer/mac/conclusion.html "$W/res/"
sed "s/@VERSION@/$VERSION/g" installer/mac/distribution.xml > "$W/distribution.xml"
productbuild --distribution "$W/distribution.xml" --package-path "$W" --resources "$W/res" "$OUT/MoneypowerVPN-Server-$VERSION-Mac.pkg" >/dev/null

echo "== Windows 安装包 $VERSION"
mkdir -p "$W/win"
bash scripts/winres.sh server/rsrc_windows_amd64.syso vpn-server.exe "$NAME" "$VERSION"
gobuild windows amd64 "$W/win/vpn-server.exe"; rm -f server/rsrc_windows_amd64.syso
cp "$(hysteria windows-amd64.exe)" "$W/win/hysteria.exe"
cp -R client/dist/client-base "$W/win/client-base"
cp installer/NOTICE.txt installer/assets/icon.ico "$W/win/"
makensis -V2 -INPUTCHARSET UTF8 -DVERSION="$VERSION" -DSRC="$PWD/$W/win" -DOUT="$PWD/$OUT/MoneypowerVPN-Server-$VERSION-Windows.exe" installer/windows.nsi

echo "== 通用版客户端 ${VERSION}（不带服务器，由用户自己填地址）"
go run ./server publish --base client/dist/client-base --profile "" --out "$W/client"
cp "$W/client/MoneypowerVPN.zip" "$OUT/MoneypowerVPN-Client-$VERSION-Windows.zip"

echo; ls -lh "$OUT" | awk 'NR>1{print $5, $NF}'
