# VPN

把家里的 Mac 当服务器，让在中国的朋友用**用户名和密码**登录，以美国家庭宽带的 IP 上网和打美服游戏。

- **低延迟**：流量走 [Hysteria 2](https://github.com/apernet/hysteria)（基于 QUIC，原生转发 UDP，专门为丢包严重的跨国线路设计），在 Mac 上原生运行，不经过虚拟机。
- **用户名密码登录**：朋友在 Windows 上打开登录器，输入用户名和密码，点「连接」。
- **好管理**：网页面板里加人、删人、停用、限流量、设到期、看谁在线、踢下线。

## 用了什么

转发流量的部分全部是成熟的开源软件，原样使用官方发布版，没有改动：

| 部分 | 用的是 | 说明 |
|---|---|---|
| 服务端转发 | Hysteria 2 官方版 | 版本和校验值固定在 `scripts/deploy.sh` |
| 客户端转发 | sing-box 官方版 | 版本和校验值固定在 `client/build.sh` |
| 进程守护 | macOS 自带的 launchd | 开机自启、崩溃自动拉起 |

本仓库自己写的只有两层薄胶水，都不碰流量：

| 部分 | 做什么 |
|---|---|
| `server/`：管理面板 | 通过 Hysteria 官方的 HTTP 认证接口回答「这个用户名密码能不能进」，通过官方的 Traffic Stats API 记流量、看在线、踢人。账号存在一个 JSON 文件里，没有数据库。 |
| `client/`：Windows 登录器 | 显示登录窗口，按用户名密码生成 sing-box 配置，启动和停止 sing-box。 |

之所以要写这两层：成熟的面板（3x-ui、h-ui 等）不支持 macOS，放进虚拟机会让游戏流量多绕一层；而现成的 Windows 客户端都是「粘贴链接」，没有用户名密码登录框。

```
朋友的 Windows                              家里的 Mac
┌───────────────────────────┐              ┌──────────────────────────────────┐
│ VPN.exe（登录窗口）        │              │ Hysteria 2  ← UDP 443            │
│   └ sing-box（虚拟网卡）───┼── QUIC/UDP ──┼→   │  认证回调      流量统计      │
└───────────────────────────┘              │    ▼                ▲            │
                                           │ vpn-server（管理面板，:28080）    │
                                           └──────────────────────────────────┘
```

## 首次部署

在开发机上操作，需要装有 Go，并且能 SSH 到 Mac。

1. 在仓库根目录建一个 `.env`（不进仓库）：

   ```
   VPN_SSH=用户@服务器地址        # 走 Tailscale 就填 Tailscale 地址
   VPN_PUBLIC_HOST=家里的公网IP   # 或者一个指向家里的域名
   ```

2. 运行 `bash scripts/deploy.sh`。它会构建面板、上传官方 Hysteria、装成两个开机自启的服务、逐项检查是否真的起来了，然后打出客户端压缩包 `client/dist/VPN.zip`。

3. **在路由器上加一条端口转发**：UDP 443 → Mac 的局域网 IP 的 443。只需要这一条，而且必须是 UDP。

4. 管理员初始密码保存在 Mac 的 `~/vpn-server/data/ADMIN_PASSWORD.txt`，看完删掉这个文件，然后进面板改密码。

5. 打开管理面板：`http://<Mac 的局域网或 Tailscale 地址>:28080`。面板不对公网开放。

## 日常使用

**加一个朋友**：面板里点「添加用户」，把 `client/dist/VPN.zip` 连同用户名、密码发给对方。压缩包里有给对方看的 `使用说明.txt`。压缩包对所有人都一样，里面不含任何账号。

**更新**：改完代码再跑一次 `bash scripts/deploy.sh`。更新只重启面板，不重启 Hysteria，正在打游戏的人不会掉线。只改了客户端的话，运行 `cd client && bash build.sh` 重新打包。

**家里公网 IP 变了**：这会让所有客户端连不上。在 Mac 上改 `~/vpn-server/data/config.json` 里的 `public_host`，重跑 `deploy.sh`，把新的压缩包重新发给大家。想一劳永逸的话，给家里配一个动态域名，把 `public_host` 设成域名。

**忘了管理员密码**：在 Mac 上运行 `~/vpn-server/bin/vpn-server passwd --dir ~/vpn-server/data`，然后重跑 `deploy.sh`。

**卸载**：`bash scripts/deploy.sh --uninstall`（保留账号数据）。

**备用客户端**：面板里每个用户的「登录信息」下面有一条标准的 `hysteria2://` 链接，可以导入 v2rayN 等第三方客户端（要开 TUN 模式才对游戏生效）。自带的登录器在某台电脑上有问题时可以用它顶上。

## 打游戏与反作弊

设计上刻意避开了反作弊系统会检查的所有东西：

- **只用系统级虚拟网卡（TUN）**。不注入游戏进程，不 hook，不读写游戏内存，不改游戏文件。对游戏来说，它和公司 VPN、路由器是同一类东西。
- **不用任何按进程分流的功能**，所以 sing-box 连「查询游戏进程是谁」这种操作都不会做。这一条有自动化测试守着（`TestSingboxConfigShape`）。
- **不修改数据包内容**，只做加密转发。
- **出口是真实的家庭宽带 IP**，不是机房 IP。从社区反馈看，暴雪对 VPN 用户的限制主要针对商业 VPN 和机房 IP。
- **默认「全局」模式**，DNS 和 IPv6 也一并走隧道，游戏服务器从头到尾只看到同一个美国地址。

给朋友的使用建议（已写进 `使用说明.txt`）：先连 VPN 再开战网和游戏；游戏中途不要断开或切换模式；打完先退游戏再断开。同一个账号的登录地在中美之间来回跳，容易触发账号安全验证。

需要说清楚的是：这些做法是把风险降到最低，**不是保证**。暴雪没有公开承诺过使用 VPN 不会被处理，其检测规则也不公开。

## 安全

- 这个仓库是公开的，所以服务器地址、证书、账号数据、`.env` 都不在仓库里（见 `.gitignore`）。
- 管理面板只监听在家里的内网，路由器只转发 UDP 443，公网上摸不到面板。
- 朋友连上以后**访问不了**你家的局域网、Mac 本机的其他服务和 Tailscale 网络，由 Hysteria 的 ACL 拦截（`data/hysteria.yaml`）。
- VPN 用户的密码以明文存在 Mac 上的 `users.json`（权限 0600），和 Hysteria 自带的 userpass 方式一样。这样你才能随时在面板里查看并转告对方。管理员密码则是加盐哈希。
- 客户端勾了「记住密码」时，密码用 Windows 的 DPAPI 加密保存，只有同一个 Windows 用户能解开。
- 所有人的流量都从你家的 IP 出去。只把账号给信得过的人。

## 测试

```bash
go test ./...                     # 单元测试

# 用真实的 sing-box 校验客户端生成的配置
SINGBOX_BIN=/path/to/sing-box VPN_RULES_DIR=client/vendor/rules go test ./client/

# 端到端：在本机起真实的 Hysteria 2 + 面板 + 客户端，走完登录、TCP/UDP 转发、
# 流量统计、停用踢人、断开清理整条链路
HYSTERIA_BIN=/path/to/hysteria SINGBOX_BIN=/path/to/sing-box RULES_DIR=client/vendor/rules bash scripts/e2e.sh
```

## 已知限制

- **Windows 登录器还没有在真实的 Windows 电脑上运行过。** 它的逻辑在 macOS 上用真实的 Hysteria 和 sing-box 跑通了端到端测试，生成的配置也经 sing-box 校验通过；但提权弹窗、虚拟网卡、应用窗口这几处 Windows 专有的部分只是编译通过。第一次发给朋友之前，请先找一台 Windows 电脑实际试一次。
- 只提供 64 位 Intel/AMD 的 Windows 版本。
- 登录器没有代码签名，第一次运行会被 SmartScreen 提醒，部分国产杀毒软件可能拦截 sing-box。
- 「踢下线」在对方下一次收发数据时才生效；对没被停用的账号，客户端会自动重连，所以想让某人真的下线要先停用。
- 「同时在线设备上限」在对方网络切换后重连时可能有最多 30 秒的误判（旧连接还没超时）。
- 延迟取决于线路。家庭宽带到中国走的是普通线路，晚高峰会有丢包，软件改变不了物理线路。

## 目录

```
server/            管理面板（Go，标准库，无第三方依赖）
  web/index.html   面板页面
client/            Windows 登录器（Go，标准库）
  web/index.html   登录窗口
  build.sh         打包 client/dist/VPN.zip
scripts/
  deploy.sh        部署 / 更新 / 卸载
  e2e.sh           端到端测试
VERSION            版本号，服务端和客户端共用
```

## 第三方组件

- [Hysteria 2](https://github.com/apernet/hysteria)，MIT 许可。
- [sing-box](https://github.com/SagerNet/sing-box)，GPL-3.0 许可。客户端压缩包里附带的是未经修改的官方二进制和它的许可证文本。
- 国内分流规则集来自 [sing-geoip](https://github.com/SagerNet/sing-geoip) 和 [sing-geosite](https://github.com/SagerNet/sing-geosite)。
