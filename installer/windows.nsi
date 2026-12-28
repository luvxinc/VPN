; Moneypower VPN Server 的 Windows 安装程序，由 installer/build.sh 调用
Unicode true
!include "MUI2.nsh"
!include "x64.nsh"

!define NAME "Moneypower VPN Server"
!define SERVICE "MoneypowerVPNServer"   ; 和 server/service_windows.go 里的一致
!define PANEL "http://127.0.0.1:28080/"
!define UNINST "Software\Microsoft\Windows\CurrentVersion\Uninstall\MoneypowerVPNServer"

Name "${NAME} ${VERSION}"
OutFile "${OUT}"
InstallDir "$PROGRAMFILES64\${NAME}"
RequestExecutionLevel admin
SetCompressor /SOLID lzma
BrandingText "${NAME} ${VERSION}"
VIProductVersion "${VERSION}.0"
VIAddVersionKey "ProductName" "${NAME}"
VIAddVersionKey "FileDescription" "${NAME}"
VIAddVersionKey "FileVersion" "${VERSION}"
VIAddVersionKey "LegalCopyright" "Moneypower"

!define MUI_ICON "${SRC}/icon.ico"
!define MUI_UNICON "${SRC}/icon.ico"
!define MUI_WELCOMEPAGE_TEXT "装好以后，这台电脑就成了 VPN 服务器：朋友用你给的用户名和密码，经过这里访问互联网。$\r$\n$\r$\n· 安装完会打开浏览器，按提示做首次设置。$\r$\n· 服务会开机自动启动，不需要登录桌面。$\r$\n· 装过旧版的话，直接安装就是升级，账号和设置都会保留。$\r$\n· 朋友只能访问互联网，碰不到这台电脑和你局域网里的其他设备。"
!define MUI_FINISHPAGE_TITLE "装好了"
!define MUI_FINISHPAGE_TEXT "接下来在浏览器里完成首次设置，页面里有路由器和域名的图文教程。$\r$\n$\r$\n以后想打开管理面板，点桌面上的「${NAME}」，或者在这台电脑的浏览器里输入 ${PANEL}"
!define MUI_FINISHPAGE_RUN
!define MUI_FINISHPAGE_RUN_TEXT "打开设置页面"
!define MUI_FINISHPAGE_RUN_FUNCTION OpenPanel
!insertmacro MUI_PAGE_WELCOME
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_PAGE_FINISH
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "SimpChinese"

Function OpenPanel
  ExecShell "open" "${PANEL}"
FunctionEnd

Function .onInit
  ${IfNot} ${RunningX64}
    MessageBox MB_ICONSTOP "需要 64 位的 Windows 10 或更新版本。" /SD IDOK
    Abort
  ${EndIf}
  SetShellVarContext all
FunctionEnd

!macro Run CMD
  nsExec::ExecToLog '${CMD}'
  Pop $0
!macroend

Section
  SetRegView 64
  DetailPrint "停止旧版本"
  !insertmacro Run 'net.exe stop ${SERVICE}'
  RMDir /r "$INSTDIR\client-base"
  SetOutPath "$INSTDIR"
  File "${SRC}/vpn-server.exe"
  File "${SRC}/hysteria.exe"
  File "${SRC}/icon.ico"
  File "${SRC}/NOTICE.txt"
  File /r "${SRC}/client-base"
  WriteUninstaller "$INSTDIR\uninstall.exe"

  ; 账号、证书、Token 都在这个目录里：只给系统、管理员和运行服务的低权限账号访问（用 SID，不受系统语言影响）
  CreateDirectory "$APPDATA\${NAME}"
  !insertmacro Run 'icacls.exe "$APPDATA\${NAME}" /inheritance:r /grant:r "*S-1-5-18:(OI)(CI)F" "*S-1-5-32-544:(OI)(CI)F" "*S-1-5-19:(OI)(CI)M"'

  DetailPrint "注册系统服务"
  !insertmacro Run 'sc.exe create ${SERVICE} binPath= "\"$INSTDIR\vpn-server.exe\" run --service --dir \"$APPDATA\${NAME}\"" start= auto obj= "NT AUTHORITY\LocalService" DisplayName= "${NAME}"'
  !insertmacro Run 'sc.exe config ${SERVICE} binPath= "\"$INSTDIR\vpn-server.exe\" run --service --dir \"$APPDATA\${NAME}\"" start= auto obj= "NT AUTHORITY\LocalService"'
  !insertmacro Run 'sc.exe failure ${SERVICE} reset= 86400 actions= restart/5000/restart/5000/restart/30000'
  !insertmacro Run 'sc.exe failureflag ${SERVICE} 1'

  DetailPrint "设置防火墙"
  ; 只放行转发程序的 UDP。另外禁止它主动连接内网地址：就算它自己的访问规则失效，朋友也碰不到局域网
  !insertmacro Run 'netsh.exe advfirewall firewall delete rule name="${NAME}"'
  !insertmacro Run 'netsh.exe advfirewall firewall delete rule name="${NAME} - block LAN"'
  !insertmacro Run 'netsh.exe advfirewall firewall delete rule name="${NAME} - panel"'
  !insertmacro Run 'netsh.exe advfirewall firewall add rule name="${NAME}" dir=in action=allow protocol=UDP program="$INSTDIR\hysteria.exe"'
  !insertmacro Run 'netsh.exe advfirewall firewall add rule name="${NAME} - block LAN" dir=out action=block program="$INSTDIR\hysteria.exe" remoteip=10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,169.254.0.0/16,100.64.0.0/10'
  ; 管理面板默认只听本机。在设置里允许局域网访问后，也只放行同一网段。
  ; 不写程序路径，因为自动更新后的新版本在数据目录里（见 server/update.go）
  !insertmacro Run 'netsh.exe advfirewall firewall add rule name="${NAME} - panel" dir=in action=allow protocol=TCP localport=28080 remoteip=localsubnet'

  DetailPrint "启动服务"
  !insertmacro Run 'net.exe start ${SERVICE}'

  WriteINIStr "$DESKTOP\${NAME}.url" "InternetShortcut" "URL" "${PANEL}"
  WriteINIStr "$DESKTOP\${NAME}.url" "InternetShortcut" "IconFile" "$INSTDIR\icon.ico"
  WriteINIStr "$DESKTOP\${NAME}.url" "InternetShortcut" "IconIndex" "0"
  CopyFiles /SILENT "$DESKTOP\${NAME}.url" "$SMPROGRAMS\${NAME}.url"

  WriteRegStr HKLM "${UNINST}" "DisplayName" "${NAME}"
  WriteRegStr HKLM "${UNINST}" "DisplayVersion" "${VERSION}"
  WriteRegStr HKLM "${UNINST}" "DisplayIcon" "$INSTDIR\icon.ico"
  WriteRegStr HKLM "${UNINST}" "Publisher" "Moneypower"
  WriteRegStr HKLM "${UNINST}" "UninstallString" '"$INSTDIR\uninstall.exe"'
  WriteRegDWORD HKLM "${UNINST}" "NoModify" 1
  WriteRegDWORD HKLM "${UNINST}" "NoRepair" 1
SectionEnd

Function un.onInit
  SetShellVarContext all
FunctionEnd

Section "Uninstall"
  SetRegView 64
  !insertmacro Run 'net.exe stop ${SERVICE}'
  !insertmacro Run 'sc.exe delete ${SERVICE}'
  !insertmacro Run 'netsh.exe advfirewall firewall delete rule name="${NAME}"'
  !insertmacro Run 'netsh.exe advfirewall firewall delete rule name="${NAME} - block LAN"'
  !insertmacro Run 'netsh.exe advfirewall firewall delete rule name="${NAME} - panel"'
  Delete "$DESKTOP\${NAME}.url"
  Delete "$SMPROGRAMS\${NAME}.url"
  RMDir /r "$INSTDIR\client-base"
  Delete "$INSTDIR\vpn-server.exe"
  Delete "$INSTDIR\hysteria.exe"
  Delete "$INSTDIR\icon.ico"
  Delete "$INSTDIR\NOTICE.txt"
  Delete "$INSTDIR\uninstall.exe"
  RMDir "$INSTDIR"
  DeleteRegKey HKLM "${UNINST}"
  RMDir /r "$APPDATA\${NAME}\app"
  MessageBox MB_YESNO|MB_ICONQUESTION|MB_DEFBUTTON2 "账号和设置也一起删除吗？$\r$\n选「否」会保留，以后重新安装还能接着用。" /SD IDNO IDNO keep
    RMDir /r "$APPDATA\${NAME}"
  keep:
SectionEnd
