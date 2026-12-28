#!/bin/bash
# 双击运行，按提示输入这台 Mac 的密码。
echo "将停止并移除 Moneypower VPN Server。"
read -r -p "账号和设置也一起删除吗？输入 yes 删除，直接回车保留：" WIPE
sudo /bin/bash -s "$WIPE" <<'R'
launchctl bootout system/com.moneypower.vpn-server 2>/dev/null
rm -f /Library/LaunchDaemons/com.moneypower.vpn-server.plist
rm -rf "/Applications/Moneypower VPN Server.app"
D="/Library/Application Support/Moneypower VPN Server"
if [ "$1" = yes ]; then rm -rf "$D"; else rm -rf "$D/bin" "$D/data/app" "$D/NOTICE.txt" "$D/uninstall.command"; fi
pkgutil --forget com.moneypower.vpn-server >/dev/null 2>&1
echo "已移除。"
R
