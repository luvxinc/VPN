package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 内网隔离。朋友只能经隧道访问互联网，碰不到服务器本机、局域网和 Tailscale 网络。分三层，互相兜底：
//
//  1. Hysteria 的 ACL：只放行直接写成公网 IPv4 地址的目标（不接受域名），也拒绝这条宽带自己的公网 IP
//     （从内网访问自己的公网 IP，打开的是路由器的管理页面）。
//  2. Hysteria 只用 IPv4 出站、只用公共 DNS：没有 IPv6 旁路，也查不到内网主机名。
//  3. macOS 沙箱：即使前两层失效，转发进程也连不上本机的其他 TCP 服务（数据库、网站等），读不到用户文件。
//     UDP 靠前两层：Hysteria 用双栈 socket 发 UDP，沙箱认不出其中的本机地址。
//
// scripts/e2e_security.sh 会站在恶意用户的角度逐一尝试绕过。

// blockedCIDRs 是拒绝客户端访问的地址段。IPv6 只留下全球单播 2000::/3，其余全部拒绝。
var blockedCIDRs = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/24", "192.168.0.0/16", "198.18.0.0/15", "224.0.0.0/4", "240.0.0.0/4", // 后两个是组播和广播
	"::/3", "4000::/2", "8000::/1", // 含 ::、::1、IPv4 映射、NAT64、fc00::/7、fe80::/10、组播
	"2001::/32", "2002::/16", // Teredo 和 6to4：里面能藏 IPv4 内网地址
}

func ownIPsPath(dir string) string  { return filepath.Join(dir, "own_ips.txt") }
func sandboxPath(dir string) string { return filepath.Join(dir, "hysteria.sb") }

const ownIPsMax = 8 // 旧的公网 IP 也留几个，多拦几个地址没有坏处

func loadOwnIPs(dir string) []string {
	b, _ := os.ReadFile(ownIPsPath(dir))
	var out []string
	for _, f := range strings.Fields(string(b)) {
		if a, err := netip.ParseAddr(f); err == nil {
			out = append(out, a.String())
		}
	}
	return out
}

// addOwnIPs 把新发现的公网 IP 记下来，返回是否有变化。
func addOwnIPs(dir string, found []netip.Addr) (bool, error) {
	list := loadOwnIPs(dir)
	have := map[string]bool{}
	for _, ip := range list {
		have[ip] = true
	}
	changed := false
	for _, a := range found {
		if s := a.Unmap().String(); !have[s] {
			list, have[s], changed = append([]string{s}, list...), true, true
		}
	}
	if !changed {
		return false, nil
	}
	if len(list) > ownIPsMax {
		list = list[:ownIPsMax]
	}
	return true, writeFileAtomic(ownIPsPath(dir), []byte(strings.Join(list, "\n")+"\n"), 0o600)
}

// publicIP 查出这条宽带现在的公网 IPv4。
func publicIP(ctx context.Context) (netip.Addr, error) {
	if s := os.Getenv("VPN_TEST_PUBLIC_IP"); s != "" { // 只给端到端测试用
		return netip.ParseAddr(s)
	}
	client := &http.Client{Timeout: 8 * time.Second}
	for _, u := range []string{"https://1.1.1.1/cdn-cgi/trace", "https://api.ipify.org"} {
		req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if a, ok := parseOwnIP(string(b)); resp.StatusCode == http.StatusOK && ok && a.Is4() && isPublicIP(a) {
			return a, nil
		}
	}
	return netip.Addr{}, errors.New("查不到这条宽带的公网 IP，请检查这台电脑的网络")
}

// discoverOwnIPs 查出公网 IP，加上客户端连接用的域名指向的 IP。
func discoverOwnIPs(ctx context.Context, publicHost string) ([]netip.Addr, error) {
	ip, err := publicIP(ctx)
	if err != nil {
		return nil, err
	}
	out := []netip.Addr{ip}
	if publicHost != "" {
		if ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", publicHost); err == nil {
			out = append(out, ips...)
		}
	}
	return out, nil
}

// parseOwnIP 认两种回答：整个就是一个 IP，或者其中一行是 ip=...
func parseOwnIP(s string) (netip.Addr, bool) {
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		line = strings.TrimPrefix(strings.TrimSpace(line), "ip=")
		if a, err := netip.ParseAddr(line); err == nil {
			return a, true
		}
	}
	return netip.Addr{}, false
}

// renderFiles 重新生成 Hysteria 的配置和沙箱规则，返回内容是否有变化（有变化就需要重启 Hysteria）。
func renderFiles(dir string, c *Config) (changed bool, err error) {
	for path, content := range map[string]string{
		hyPath(dir):      renderHysteriaConfig(dir, c),
		sandboxPath(dir): renderSandbox(dir, c),
	} {
		if old, _ := os.ReadFile(path); bytes.Equal(old, []byte(content)) {
			continue
		}
		if err := writeFileAtomic(path, []byte(content), 0o600); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

// renderSandbox 生成 sandbox-exec 的规则。后面的规则优先。
func renderSandbox(dir string, c *Config) string {
	abs := func(p string) string {
		if a, err := filepath.Abs(p); err == nil {
			p = a
		}
		if r, err := filepath.EvalSymlinks(p); err == nil { // 沙箱按真实路径匹配
			p = r
		}
		return p
	}
	d := abs(dir)
	return fmt.Sprintf(`;; 由 vpn-server 生成。限制 Hysteria 进程：就算它的访问规则被绕过，也碰不到本机的其他服务和文件。
(version 1)
(allow default)

;; 注意顺序：unix-socket 的规则必须写在端口规则前面。写在后面时，macOS 会让下面放行的端口失效
;; （多数端口号都会中招，表现为所有人都登录不了）。
(deny network-outbound (remote unix-socket))
(allow network-outbound (literal "/private/var/run/mDNSResponder"))

;; 本机的服务里，只允许它连面板的认证回调和账号查询
(deny network-outbound (remote ip "localhost:*"))
(allow network-outbound (remote ip "localhost:%s") (remote ip "localhost:%s"))

;; 用户文件和面板的数据（账号、Token 等）都不许读，只能读自己的配置和证书；什么都不许写
(deny file-read-data file-write* (subpath "/Users") (subpath "/Volumes") (subpath "%s"))
(allow file-read-data (literal "%s") (literal "%s") (literal "%s") (literal "%s") (subpath "%s"))

;; 不许启动任何其他程序
(deny process-exec*)
(allow process-exec* (regex #"/hysteria$"))
`, portOf(c.AuthListen), portOf(c.UserAPIListen),
		d, d, filepath.Join(d, "hysteria.yaml"), filepath.Join(d, "cert.pem"), filepath.Join(d, "key.pem"),
		filepath.Join(filepath.Dir(d), "bin"))
}

// NetWatch 定期检查公网 IP。变了就更新访问规则并重启 Hysteria，开了自动更新的话再去改域名记录。
// 公网 IP 一变，所有人的连接本来就断了，所以这次重启不会额外影响谁。
type NetWatch struct {
	mu sync.Mutex
	ip string
	cf cfStatus
}

type cfStatus struct {
	HasToken  bool   `json:"has_token"`
	Auto      bool   `json:"auto"`
	State     string `json:"state"` // off / pending / ok / error
	Message   string `json:"message"`
	DNSIP     string `json:"dns_ip"`
	CheckedAt string `json:"checked_at"`
}

// Cloudflare 返回给页面看的状态。只说有没有 Token，不返回 Token 本身。
func (n *NetWatch) Cloudflare(c *Config) cfStatus {
	n.mu.Lock()
	defer n.mu.Unlock()
	st := n.cf
	st.HasToken, st.Auto = c.CloudflareToken != "", c.CloudflareAuto
	if !st.Auto {
		return cfStatus{HasToken: st.HasToken, State: "off"}
	}
	if st.State == "" {
		st.State = "pending"
	}
	return st
}

func (n *NetWatch) PublicIP() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.ip
}

// Run 每两分钟检查一次，直到 ctx 结束。
func (n *NetWatch) Run(ctx context.Context, dir string, c *Config, sup *Supervisor) {
	n.mu.Lock()
	n.cf = cfStatus{} // 设置刚改过，之前的结果不算数
	n.mu.Unlock()
	t := time.NewTicker(2 * time.Minute)
	defer t.Stop()
	for {
		n.check(ctx, dir, c, sup)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (n *NetWatch) check(ctx context.Context, dir string, c *Config, sup *Supervisor) {
	found, err := discoverOwnIPs(ctx, c.PublicHost)
	if err != nil {
		if ctx.Err() == nil && c.CloudflareAuto {
			n.setCloudflare(cfStatus{State: "error", Message: err.Error()})
		}
		return
	}
	ip := found[0].String()
	n.mu.Lock()
	n.ip = ip
	n.mu.Unlock()
	if c.needsSetup() {
		return
	}
	if _, err := addOwnIPs(dir, found); err != nil {
		log.Printf("保存公网 IP 失败: %v", err)
	}
	if changed, err := renderFiles(dir, c); err != nil {
		log.Printf("更新 Hysteria 配置失败: %v", err)
	} else if changed {
		log.Printf("访问规则有变化（公网 IP: %s）", strings.Join(loadOwnIPs(dir), " "))
		sup.Restart()
	}
	if c.CloudflareAuto {
		n.updateDNS(ctx, c, ip)
	}
}

func (n *NetWatch) updateDNS(ctx context.Context, c *Config, ip string) {
	plan, err := cfMakePlan(ctx, c.CloudflareToken, c.PublicHost, ip)
	if err == nil && plan.Action != "none" {
		if err = cfApply(ctx, c.CloudflareToken, c.PublicHost, plan); err == nil {
			log.Printf("Cloudflare：%s 现在指向 %s", c.PublicHost, ip)
		}
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		n.setCloudflare(cfStatus{State: "error", Message: err.Error()})
		return
	}
	n.setCloudflare(cfStatus{State: "ok", DNSIP: ip})
}

func (n *NetWatch) setCloudflare(st cfStatus) {
	st.CheckedAt = time.Now().UTC().Format(time.RFC3339)
	n.mu.Lock()
	defer n.mu.Unlock()
	if st.State == "error" && n.cf.Message != st.Message {
		log.Printf("Cloudflare 自动更新失败: %s", st.Message)
	}
	n.cf = st
}
