#!/usr/bin/env bash
# 把 VERSION 里的版本发布到 GitHub Releases。发布之后：
#   所有装过服务端的电脑几分钟内会发现它，等没人在线时自动换上；朋友的客户端下次连上时提示更新。
#
#   bash scripts/publish.sh            打包、签名、发布（要求代码已经提交并推送）
#   bash scripts/publish.sh --local    只打包和签名，放在 build/publish/，不发布
#
# 签名私钥默认在 ~/.config/moneypower-vpn/update.key，只保存在开发机上，请自己备份：
# 丢了它，已经装好的服务端就不会再接受自动更新，只能重新运行安装包。
set -euo pipefail
cd "$(dirname "$0")/.."
KEY=${UPDATE_KEY:-$HOME/.config/moneypower-vpn/update.key}
VERSION=$(python3 scripts/release.py version); TAG="v$VERSION"; P=build/publish
die() { echo "错误: $*" >&2; exit 1; }

[ -f "$KEY" ] || die "找不到签名私钥 $KEY"
grep -qF "\"$(go run ./scripts/sign pubkey "$KEY")\"" server/update.go || die "签名私钥和 server/update.go 里的 updateKey 不是一对"
if [ "${1:-}" != "--local" ]; then
  [ -z "$(git status --porcelain)" ] || die "还有没提交的改动"
  git fetch -q origin main; [ "$(git rev-parse HEAD)" = "$(git rev-parse origin/main)" ] || die "还没有推送到 GitHub 的 main"
  ! gh release view "$TAG" >/dev/null 2>&1 || die "$TAG 已经发布过了。改 VERSION 和 CHANGELOG.md 再发布新版本"
fi

bash installer/build.sh
rm -rf "$P"; mkdir -p "$P"
W=build/installer
cp installer/dist/* "$P/"
pack() {  # 平台 程序所在目录 程序名
  local z="$PWD/$P/vpn-server-$1.zip"
  (cd "$2" && zip -qr -X "$z" "$3" client-base)
}
pack darwin "$W/mac/bin" vpn-server
pack windows "$W/win" vpn-server.exe
python3 - "$P" "$W" "$(sed -n 's/^HY_VERSION=\([0-9.]*\).*/\1/p' installer/build.sh)" <<'PY'
import hashlib, json, os, sys
sys.path.insert(0, "scripts")
from release import release
out, work, hysteria = sys.argv[1:]
sha = lambda p: hashlib.sha256(open(p, "rb").read()).hexdigest()
version, released, notes = release()
assets = {}
for goos, binary in (("darwin", f"{work}/mac/bin/vpn-server"), ("windows", f"{work}/win/vpn-server.exe")):
    z = f"{out}/vpn-server-{goos}.zip"
    assets[goos] = dict(name=os.path.basename(z), size=os.path.getsize(z), sha256=sha(z), binary=sha(binary))
with open(f"{out}/update.json", "w", encoding="utf-8") as f:
    json.dump(dict(version=version, released=released, notes=notes, hysteria=hysteria, assets=assets), f, ensure_ascii=False, indent=1)
with open("build/release-notes.md", "w", encoding="utf-8") as f:
    f.write("\n".join(f"- {n}" for n in notes) + f"""

**第一次安装**：服务端下载 `MoneypowerVPN-Server-{version}-Mac.pkg` 或 `-Windows.exe`；朋友的电脑用 `MoneypowerVPN-Client-{version}-Windows.zip`，或者从你自己的管理面板下载（已经填好服务器地址）。

已经装过的会自动更新，不用重新下载。`update.json` 和 `vpn-server-*.zip` 是给自动更新用的。
""")
PY
go run ./scripts/sign sign "$KEY" "$P/update.json" > "$P/update.json.sig"

# 发布出去的东西任何人都能下载：确认里面没有自己服务器的地址，也没有签名私钥
python3 - "$P" "$W/mac" "$W/win" "$KEY" <<'PY'
import os, sys, zipfile
out, *dirs, key = sys.argv[1:]
secrets = {"签名私钥": open(key, "rb").read().strip()}
for line in open(".env", encoding="utf-8") if os.path.exists(".env") else []:
    k, _, v = line.strip().partition("=")
    if k in ("VPN_SSH", "VPN_PUBLIC_HOST"):
        for part in {v, *v.split("@")}:
            if len(part) >= 6:
                secrets[k + " 的一部分 " + str(len(secrets))] = part.encode()
def contents():
    for d in dirs:
        for root, _, names in os.walk(d):
            for n in names:
                yield os.path.join(root, n), open(os.path.join(root, n), "rb").read()
    for n in os.listdir(out):
        path = os.path.join(out, n)
        yield path, open(path, "rb").read()
        if n.endswith(".zip"):
            z = zipfile.ZipFile(path)
            for e in z.namelist():
                yield f"{n}/{e}", z.read(e)
checked = 0
for name, data in contents():
    checked += 1
    for what, s in secrets.items():
        if s in data:
            sys.exit(f"错误: {name} 里有{what}，已停止发布")
    if name.endswith("profile.json"):
        sys.exit(f"错误: {name} 是某台服务器的连接信息，已停止发布")
print(f"  已检查 {checked} 个文件，没有服务器地址和私钥")
PY
ls -lh "$P" | awk 'NR>1{print "  " $5, $NF}'
if [ "${1:-}" = "--local" ]; then exit 0; fi

gh release create "$TAG" "$P"/* --target "$(git rev-parse HEAD)" --title "Moneypower VPN $VERSION" --notes-file build/release-notes.md --latest
echo "已发布 $TAG"
