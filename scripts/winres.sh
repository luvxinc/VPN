#!/usr/bin/env bash
# 给 Windows 程序加上图标、版本信息和权限声明，go build 会自动把生成的 .syso 链接进去。
# 没有这些信息的程序在资源管理器里显示不出来历，也更容易被杀毒软件误报。
#
#   bash scripts/winres.sh 输出.syso 程序名.exe 产品名 版本号        需要 brew install llvm
set -euo pipefail
OUT=$1 EXE=$2 NAME=$3 VERSION=$4
RES=$(command -v llvm-windres || ls /opt/homebrew/opt/llvm*/bin/llvm-windres /usr/local/opt/llvm*/bin/llvm-windres 2>/dev/null | head -1 || true)
[ -n "$RES" ] || { echo "错误: 找不到 llvm-windres，先运行 brew install llvm。" >&2; exit 1; }
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
cp "$(dirname "$0")/../installer/assets/icon.ico" "$T/icon.ico"
cat > "$T/app.manifest" <<M
<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v3"><security><requestedPrivileges>
    <requestedExecutionLevel level="asInvoker" uiAccess="false"/>
  </requestedPrivileges></security></trustInfo>
  <compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1"><application>
    <supportedOS Id="{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"/>
  </application></compatibility>
  <application xmlns="urn:schemas-microsoft-com:asm.v3"><windowsSettings>
    <dpiAware xmlns="http://schemas.microsoft.com/SMI/2005/WindowsSettings">true</dpiAware>
  </windowsSettings></application>
</assembly>
M
cat > "$T/app.rc" <<R
1 ICON "icon.ico"
1 24 "app.manifest"
1 VERSIONINFO
FILEVERSION ${VERSION//./,},0
PRODUCTVERSION ${VERSION//./,},0
FILEOS 0x40004
FILETYPE 0x1
BEGIN
  BLOCK "StringFileInfo"
  BEGIN
    BLOCK "040904B0"
    BEGIN
      VALUE "CompanyName", "Moneypower"
      VALUE "FileDescription", "$NAME"
      VALUE "FileVersion", "$VERSION"
      VALUE "InternalName", "${EXE%.exe}"
      VALUE "LegalCopyright", "Moneypower"
      VALUE "OriginalFilename", "$EXE"
      VALUE "ProductName", "$NAME"
      VALUE "ProductVersion", "$VERSION"
    END
  END
  BLOCK "VarFileInfo"
  BEGIN
    VALUE "Translation", 0x409, 1200
  END
END
R
OUT=$(cd "$(dirname "$OUT")" && pwd)/$(basename "$OUT")
( cd "$T" && "$RES" --target=pe-x86-64 -O coff app.rc "$OUT" )
