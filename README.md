# Moneypower VPN

把自己的一台电脑（Mac 或 Windows，放在家里或公司都行）变成 VPN 服务器。朋友在 Windows 上用你给的**用户名和密码**登录，就能用你这条宽带的 IP 上网、打外服游戏。

- **装起来简单**：服务端是一个安装包，装完在网页里点几步就设置好；朋友那边解压就能用。
- **低延迟**：流量走 [Hysteria 2](https://github.com/apernet/hysteria)，基于 QUIC，原生转发 UDP，专门为丢包严重的跨国线路设计。
- **好管理**：网页面板里加人、改密码、停用、限流量、设到期；看每台设备的 IP、连接时间和流量，单独让某台设备下线。
- **只给互联网，不给内网**：朋友碰不到服务器本身，也碰不到你局域网里的任何设备。见[安全](#安全)。
- **掉线保护**：VPN 一断，客户端立刻关闭魔兽世界和战网，不让它们用真实 IP 重新连上去。见[打游戏与反作弊](#打游戏与反作弊)。
- **自动更新**：GitHub 上发布新版本后，服务端等没人在线时自己换上，朋友的客户端再跟着更新，都不用重新安装。见[自动更新](#自动更新)。

![朋友怎样连上来](server/web/guide/img/overview.svg)

**目录**：[安装服务端](#一安装服务端) · [路由器](#二在路由器上转发一个端口) · [Cloudflare 域名](#三用-cloudflare-设置域名) · [把客户端发给朋友](#四把客户端发给朋友) · [连不上怎么办](#朋友连不上时按顺序查) · [日常使用](#日常使用) · [安全](#安全) · [开发](#开发)

---

## 一、安装服务端

需要一台一直开着的电脑：macOS 12 或更新（Apple 芯片和 Intel 都行），或者 64 位的 Windows 10 / 11。

在 [Releases 页面](https://github.com/luvxinc/VPN/releases/latest) 下载：

| 系统 | 文件 | 第一次打开时 |
|---|---|---|
| Mac | `MoneypowerVPN-Server-版本-Mac.pkg` | 提示「无法验证开发者」：系统设置 → 隐私与安全性 → 往下找到「仍要打开」 |
| Windows | `MoneypowerVPN-Server-版本-Windows.exe` | 提示「Windows 已保护你的电脑」：点「更多信息」→「仍要运行」 |

出现这些提示，是因为安装包没有购买苹果或微软的签名证书。只从上面的 Releases 页面下载，不要用别处转发来的。

装完会自动打开浏览器，跟着做三步：

1. **管理员账号**：以后用它登录管理面板。
2. **连接地址**：朋友的客户端会连这里。填域名（推荐，见[第三节](#三用-cloudflare-设置域名)），或者直接用检测到的公网 IP。
3. **路由器**：页面会列出要填进路由器的值，照着填就行，见下一节。

安装包里没有任何人的服务器地址或域名，全部由你自己填，以后也可以在面板的「设置」里改。首次设置只能在装了服务端的这台电脑上做。

**别让这台电脑睡眠**：Mac 在 系统设置 → 能源（笔记本在 电池 → 选项）里打开「显示器关闭时防止自动进入睡眠」；Windows 在 设置 → 系统 → 电源 里把睡眠设成「从不」。

**升级**：直接装新版，账号和设置都会保留。

## 二、在路由器上转发一个端口

只需要一条规则，而且必须是 **UDP**：

| 协议 | 外部端口 | 内部 IP | 内部端口 | 来源 |
|---|---|---|---|---|
| UDP | 443 | 服务端电脑的局域网 IP（面板「设置」里会显示） | 443 | 不限（Any） |

![路由器端口转发](server/web/guide/img/router-forward.svg)

1. **固定局域网地址**：在路由器里给服务端电脑设「DHCP 保留 / 静态地址 / IP 预留」，否则重启后地址一变，转发就失效了。
2. **添加转发规则**：按上面的表填。各品牌的入口如下，不同型号的菜单名可能略有不同：

| 品牌 | 管理入口 | 位置 |
|---|---|---|
| UniFi | unifi.ui.com 或网关地址 | Settings → 搜索 “Port Forwarding” → Create |
| [TP-Link](https://www.tp-link.com/uk/support/faq/1379/) | tplinkwifi.net 或 192.168.0.1 | Advanced → NAT Forwarding → Port Forwarding 或 Virtual Servers |
| ASUS 华硕 | router.asus.com 或 192.168.50.1 | WAN → Virtual Server / Port Forwarding |
| Netgear 网件 | routerlogin.net 或 192.168.1.1 | Advanced → Advanced Setup → Port Forwarding / Port Triggering |
| [eero](https://support.eero.com/hc/en-us/articles/207908443) | eero App | Settings → Advanced networking（老版本叫 Network settings）→ Reservations & port forwarding |
| [Google Nest Wifi](https://support.google.com/googlenest/answer/6274503) | Google Home App | Wifi → Settings → Advanced Networking → Port management |
| [Xfinity 光猫一体机](https://www.xfinity.com/support/articles/xfi-port-forwarding) | Xfinity App | WiFi → View WiFi equipment → Advanced Settings → Port forwarding |
| [AT&T 光猫](https://www.att.com/support/smallbusiness/article/internet/KM1188700/) | 192.168.1.254 | 后面还接了自己的路由器时设直通：Firewall → IP Passthrough → Allocation Mode 选 Passthrough → Passthrough Mode 选 DHCPS-fixed，再选路由器的 MAC 地址 |
| 其他品牌 | 路由器背面标签上的地址 | 找「端口转发 / 端口映射 / 虚拟服务器」 |

3. **确认前面没有第二层路由**：在路由器状态页找到「WAN IP / 互联网 IP」，和面板「设置」里显示的公网 IP 比较。
   - 一样：没问题。
   - 不一样，WAN IP 以 192.168.x、10.x 或 172.16–31.x 开头：前面还有一层路由，通常是运营商的光猫。把光猫设成「桥接 / IP Passthrough（直通）」，或者在光猫上再做一次同样的转发，内部 IP 填路由器的 WAN IP。
   - 不一样，WAN IP 以 100.64–100.127 开头：运营商没有给你独立的公网 IP（CGNAT），端口转发不会生效，需要找运营商要公网 IP。

![看看有几层路由](server/web/guide/img/double-nat.svg)

> **不要**把管理面板的 28080 端口转发到外面。

## 三、用 Cloudflare 设置域名

宽带的公网 IP 会变。用域名的话，IP 变了朋友那边什么都不用动。你需要一个已经接入 Cloudflare 的域名，下面用 `example.com` 举例，朋友连接的地址是 `vpn.example.com`。

有两种做法，选一种：

- **自动**（推荐）：给服务端一个 Token，它会自己建好记录，IP 变了自己改。
- **手动**：自己加一条记录，以后 IP 变了自己改。

### 自动：拿一个 API Token

**第 1 步**　打开 [dash.cloudflare.com/profile/api-tokens](https://dash.cloudflare.com/profile/api-tokens)（右上角头像 → Settings → API credentials → API tokens），点「Create token」。

**第 2 步**　Token name 随便取，例如 `moneypower-vpn`。在 Policies 里点「Edit zone DNS」。

![创建 API Token](server/web/guide/img/cf-token-1.svg)

**第 3 步**　点这条策略右边的铅笔图标。第一行的三个下拉框依次选 **Include**、**Specific zone** 和你自己的域名。

**第 4 步**　展开「DNS & Zones」。DNS 一行的 Edit 已经勾好，再把 Zone 一行的 **Read** 勾上。其他都不要勾。

![限定域名和权限](server/web/guide/img/cf-token-2.svg)

**第 5 步**　点「Continue to summary」，核对只有你的那个域名、只有这两项权限，再点「Create token」。

**第 6 步**　复制显示出来的 Token，**它只显示这一次**。打开管理面板的「设置 → Cloudflare 自动更新」（首次设置时在第二步），粘贴进去，点「检查」。它会告诉你将要新建或修改哪一条记录，检查本身不会改任何东西。确认没错，勾上自动更新，保存。

![填进管理面板](server/web/guide/img/panel-cf.svg)

> **Token 相当于钥匙**，不要发给任何人，也不要截图。怀疑泄露了，就回到第 1 步的页面删掉它，重新建一个。

服务端每两分钟检查一次公网 IP，只会新建或修改你填的那一条 A 记录。如果这个名字已经被别的用途占用（例如已有 CNAME，或者开着代理），它会停下来告诉你，不会覆盖。

### 手动：自己加一条记录

1. 登录 [dash.cloudflare.com](https://dash.cloudflare.com/)，点进你的域名。
2. 在左侧选 DNS → Records，点「Add record」。
3. Type 选 **A**，Name 填 **vpn**，IPv4 address 填你的公网 IP（面板「设置」里有）。
4. 点一下 Proxy status 的橙色云朵，把它切换成灰色的 **DNS only**。
5. TTL 保持 Auto，点「Save」。

![添加域名记录](server/web/guide/img/cf-dns.svg)

> **最容易漏的是第 4 步。** 开着代理时，Cloudflare 只转发网页流量，VPN 连不上。

同样的图文教程在管理面板里也能看：`http://127.0.0.1:28080/guide/`。

## 四、把客户端发给朋友

1. 在管理面板点「添加用户」，设好用户名和密码。
2. 点「下载客户端」，得到 `MoneypowerVPN.zip`。它是服务端用你的地址生成的，所有朋友用同一个，里面不含任何账号。
3. 把压缩包、用户名、密码一起发给朋友。对方解压，运行 `MoneypowerVPN.exe`，登录就行。压缩包里有给对方看的 `使用说明.txt`。

**通用版客户端**：安装包旁边的 `MoneypowerVPN-Client-版本-Windows.zip` 不带任何服务器，谁都能用。第一次打开时把服务器地址粘贴进去就行；从面板下载的客户端也可以点「更改」换成别的服务器。地址在面板的「登录信息」里复制，长这样：

```
vpn.example.com#43位校验码
```

`#` 后面是服务器证书的校验码，不能省。服务器用的是自签证书，只有域名的话，客户端分不清连上的是真服务器还是中间人冒充的。保存的密码也和校验码绑定，换了服务器不会把旧密码发过去。

客户端只有 64 位 Windows 版。

## 朋友连不上时，按顺序查

1. 面板左上角是不是「服务正常」？
2. 路由器转发的内部 IP 和设置页显示的局域网 IP 是否一致？协议选的是 UDP 吗？很多人会误选 TCP。
3. 有没有两层路由或 CGNAT？按[第二节第 3 步](#二在路由器上转发一个端口)检查。
4. 域名是不是「DNS only」（灰色云朵）？域名指向的 IP 和设置页显示的公网 IP 是否一致？
5. 用手机关掉 Wi-Fi，走流量测试。在同一个 Wi-Fi 里测经常不准。
6. 让朋友确认用户名和密码，再看账号有没有过期、停用或用完流量。

---

## 日常使用

**让某台设备下线**：在面板里点那台设备右边的「让它下线」。它会断开，5 分钟内不能从同一个 IP 重连；想提前放行，就把这个用户停用再启用。想长期不让用，直接停用账号。

**从别的电脑打开管理面板**：默认只能在服务端电脑上打开。在「设置 → 管理面板访问范围」里可以放开给同一个局域网。

**忘了管理员密码**：在服务端电脑上运行下面的命令，它会打印一个新密码。

```bash
# Mac（用安装时登录的那个账号运行，第一条不要加 sudo）
D="/Library/Application Support/Moneypower VPN Server"
"$D/bin/vpn-server" passwd --dir "$D/data"
sudo launchctl kickstart -k system/com.moneypower.vpn-server
```

```bat
:: Windows（以管理员身份打开命令提示符）
"C:\Program Files\Moneypower VPN Server\vpn-server.exe" passwd --dir "C:\ProgramData\Moneypower VPN Server"
net stop MoneypowerVPNServer
net start MoneypowerVPNServer
```

**卸载**：Mac 双击 `/Library/Application Support/Moneypower VPN Server/uninstall.command`；Windows 在「设置 → 应用」里卸载。都会问你要不要保留账号和设置。

**备用客户端**：面板里每个用户的「登录信息」下面有一条标准的 `hysteria2://` 链接，可以导入 v2rayN 等第三方客户端（要开 TUN 模式才对游戏生效）。

## 自动更新

```
GitHub Releases ──每 5 分钟看一次──▶ 你的服务端 ──经 VPN 隧道──▶ 朋友的客户端
```

- **服务端**：发现新版本就下载好，等没人在线满一分钟再换上，几秒完成，不会打断正在玩的人。想马上换，在「设置 → 软件更新」里点「立即安装」。不想自动装，把那里的勾去掉，之后只提示。
- **客户端**：连上后在后台限速下载有变化的文件，断开或退出时自动装上；点「立即更新」则马上装，装好自动连回去。
- **装坏了会自己退回去**：新版服务端如果启动不了，会自动换回原来的版本，并在设置里说明。
- **只认我们的签名**：更新包用一把只存在开发机上的私钥签名，服务端核对通过才会运行。GitHub 账号就算被盗，也没法借它往你的电脑里装东西。
- **不需要管理员权限**：新版本放在数据目录里，不改动安装目录。转发程序 Hysteria 本身换版本时例外，设置里会提示重新运行一次安装包。

2.4.0 之前的版本没有这个功能，需要先手动装一次新的安装包，账号和设置都会保留。

## 安全

朋友登录后只能访问互联网。内网隔离分三层，互相兜底：

1. **访问规则**：转发程序只放行直接写成公网 IPv4 地址的目标。所有内网、本机、Tailscale 地址段、IPv6 地址，以及这条宽带自己的公网 IP（从内网访问它会打开路由器的管理页面），全部拒绝。目标写成域名的也一律拒绝，这样「让域名指向内网地址」的绕法行不通；客户端会先把域名解析成 IP。
2. **出站方式**：只用 IPv4 出站、只用公共 DNS，没有 IPv6 旁路，也查不到内网主机名。
3. **系统级限制**：Mac 上转发程序运行在沙箱里，连不上本机其他 TCP 服务，也读不到用户文件和账号数据。Windows 上以低权限的 LocalService 身份运行，防火墙禁止它主动连接内网地址。

`scripts/e2e_security.sh` 会用官方 Hysteria 客户端站在恶意用户的角度逐一尝试绕过，发布前必须全部拦住。

其他：

- 路由器只开放 UDP 443，公网上摸不到管理面板。
- Cloudflare Token 只保存在服务端电脑上，不会发回浏览器，也不会写进日志。
- 朋友的密码以明文存在服务端的 `users.json`（只有运行服务的账号能读），这样你才能随时在面板里查看并转告对方。管理员密码是加盐哈希。
- 客户端勾了「记住密码」时，密码用 Windows 的 DPAPI 加密保存，只有同一个 Windows 用户能解开。
- 连接记录（IP、时间、流量，不含访问内容）保留最近 500 条，删除用户时一并删除。
- 所有人的流量都从你的 IP 出去。只把账号给信得过的人。

## 打游戏与反作弊

设计上刻意避开了反作弊系统会检查的东西：

- **只用系统级虚拟网卡（TUN）**。不注入游戏进程，不 hook，不读写游戏内存，不改游戏文件。对游戏来说，它和公司 VPN、路由器是同一类东西。
- **不用任何按进程分流的功能**，转发时不查询流量属于哪个进程。这一条有自动化测试守着（`TestSingboxConfigShape`）。
- **不修改数据包内容**，只做加密转发。
- **默认「全局」模式**，DNS 也走隧道，IPv6 不会漏出去，游戏服务器从头到尾只看到同一个地址。

**掉线保护**：只有连上过 VPN 之后才生效，关闭的是魔兽世界（Forever、正式服、怀旧服、测试服，以及语音进程和启动器）和战网客户端。

| 情形 | 什么时候关闭游戏 | 会不会露出真实 IP |
|---|---|---|
| 用户点断开、退出、装更新，或者被管理员下线 | 先关游戏，再撤虚拟网卡 | 不会。用户自己点断开或退出时，会先问一句 |
| 网络或服务器不通 | 连续两次检测不通，最多约 16 秒 | 不会。这段时间虚拟网卡还在，游戏的流量出不去 |
| 转发程序意外退出 | 马上，测试里约 0.3 秒 | 这一瞬间有可能 |
| 整个客户端核心被强行结束（例如被杀毒软件） | 约 2 秒 | 这两秒内有可能 |

实现上就是按名字找到进程，再用系统标准接口结束它，和在任务管理器里点「结束任务」一样：只申请「结束进程」这一项权限，不启动 taskkill 或 PowerShell，平时不查看进程列表。服务端重启会让在线的人断线约半分钟，也会触发掉线保护，所以自动更新只在没人在线时进行。

使用建议：先连 VPN 再开战网和游戏；游戏中途不要断开或切换模式；打完先退游戏再断开。同一个账号的登录地在两国之间来回跳，容易触发账号安全验证。

这些做法是把风险降到最低，**不是保证**。暴雪没有公开承诺过使用 VPN 不会被处理，检测规则也不公开。

---

## 用了什么

转发流量的部分全部是成熟的开源软件，原样使用官方发布版，没有改动：

| 部分 | 用的是 |
|---|---|
| 服务端转发 | [Hysteria 2](https://github.com/apernet/hysteria) 官方版（MIT） |
| 客户端转发 | [sing-box](https://github.com/SagerNet/sing-box) 官方版（GPL-3.0，压缩包里附带许可证） |
| 国内分流规则 | [sing-geoip](https://github.com/SagerNet/sing-geoip)、[sing-geosite](https://github.com/SagerNet/sing-geosite) |
| 安装程序 | Mac 自带的 pkgbuild / productbuild，Windows 用 [NSIS](https://nsis.sourceforge.io/) |

本仓库自己写的只有两层，都不碰流量：

| 部分 | 做什么 |
|---|---|
| `server/` | 管理面板。启动和看护 Hysteria，通过它官方的认证接口回答「这个用户名密码能不能进」，通过官方的统计接口记流量、看在线、踢人。账号存在 JSON 文件里，没有数据库。 |
| `client/` | Windows 登录器。显示登录窗口，生成 sing-box 配置，启动和停止 sing-box，检查更新。 |

要写这两层，是因为成熟的面板（3x-ui、h-ui 等）不支持在 macOS 上原生运行，而现成的 Windows 客户端都是「粘贴链接」，没有用户名密码登录框。

## 开发

需要 macOS、Go、Python 3；打 Windows 程序还需要 `brew install makensis llvm`。

```bash
bash installer/build.sh     # 打两个系统的服务端安装包和通用版客户端，输出到 installer/dist/
bash scripts/deploy.sh      # 直接部署或更新到自己的 Mac（走 SSH），保留那台机器上已有的设置和账号
bash client/build.sh        # 只打客户端；需要 client/profile.json，deploy.sh 会自动取回
```

`deploy.sh` 从仓库根目录的 `.env`（不进仓库）读取：

```
VPN_SSH=用户@服务器地址
VPN_PUBLIC_HOST=vpn.example.com
```

**发布新版本**：改 `VERSION`，在 `CHANGELOG.md` 最上面加一条（会原样显示在客户端的更新提示里，所以写给用户看），再运行 `deploy.sh`。确认没问题后提交、推送，再运行：

```bash
bash scripts/publish.sh     # 打包、签名、发布到 GitHub Releases
```

所有装过服务端的电脑会在几分钟内发现它。只推送代码、不运行 `publish.sh`，不会触发更新，所以没写完的改动不会跑到别人的服务器上。

**签名私钥**在开发机的 `~/.config/moneypower-vpn/update.key`，不进仓库，请自己备份。丢了它，已经装好的服务端就收不到自动更新，只能重新运行安装包。如果你 fork 了这个项目，要用 `go run ./scripts/sign keygen 文件` 生成自己的一对，把公钥和仓库地址写进 `server/update.go`。

**测试**：

```bash
go test ./...
export HYSTERIA_BIN=/path/to/hysteria SINGBOX_BIN=/path/to/sing-box RULES_DIR=$PWD/client/vendor/rules
bash scripts/e2e.sh             # 登录、TCP/UDP 转发、流量统计、停用踢人、断开清理
bash scripts/e2e_setup.sh       # 全新安装 → 首次设置 → 自动建域名记录 → 朋友连接 → 改设置 → 异常恢复
bash scripts/e2e_update.sh      # 客户端自动更新
bash scripts/e2e_autoupdate.sh  # 服务端自动更新，包括伪造的、损坏的和起不来的更新
bash scripts/e2e_game.sh        # 填服务器地址登录，掉线时关闭游戏
bash scripts/e2e_security.sh    # 内网隔离；加 LAYER=sandbox 只测 macOS 沙箱这一层
```

```
server/              服务端（Go）
  web/index.html     管理面板和首次设置
  web/guide/         图文教程
client/              Windows 客户端（Go）
installer/           服务端安装包：mac/ 和 windows.nsi
scripts/             部署、版本信息、端到端测试
VERSION              版本号，服务端和客户端共用
CHANGELOG.md         更新记录和发布日期
```

仓库是公开的，服务器地址、证书、账号数据、Token、`.env` 都不能提交（见 `.gitignore`）。

## 已知限制

- **还没有在真实的 Windows 电脑上运行过**，客户端和服务端安装包都是。逻辑在 macOS 上用真实的 Hysteria 和 sing-box 跑通了端到端测试；Windows 安装包在 Wine 里验证了安装、升级、卸载、系统服务和首次设置，但 Hysteria 在 Wine 里启动不了，提权弹窗、虚拟网卡和防火墙规则也没法在 Wine 里验证。第一次给别人用之前，请先找一台 Windows 电脑实际试一次。
- 程序没有代码签名，第一次运行会被系统提醒，部分杀毒软件可能拦截。程序带有完整的版本信息和图标，不加壳、不开机自启、不常驻后台，这些能减少误报，但不能保证没有。要彻底解决，只能买代码签名证书，或者把误报提交给杀毒软件厂商。
- 「让它下线」在对方下一次收发数据时才生效，通常在 10 秒左右；对方直接断网或关机时，最多晚 40 秒左右才显示离线。
- 延迟取决于线路。家庭宽带到中国走的是普通线路，晚高峰会有丢包，软件改变不了物理线路。
