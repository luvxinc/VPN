package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// 首次设置和「设置」页面用的接口。保存后面板在进程内重启自己（一秒左右），
// Hysteria 只有在它的配置真的变了时才会重启，所以改 Cloudflare 设置不会让在线的人掉线。

func (c *Config) needsSetup() bool { return c.AdminPassHash == "" }

var hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// cleanHost 整理用户填的连接地址：域名或公网 IPv4。
func cleanHost(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	s = strings.TrimSuffix(strings.TrimSuffix(s, "/"), ".")
	if s == "" {
		return "", errors.New("请填写连接地址")
	}
	if a, err := netip.ParseAddr(s); err == nil {
		if !a.Is4() || !isPublicIP(a) {
			return "", errors.New("这不是公网 IPv4 地址，外面的人连不上")
		}
		return s, nil
	}
	labels := strings.Split(s, ".")
	for _, l := range labels {
		if !hostLabel.MatchString(l) {
			return "", errors.New("域名格式不对，应该像 vpn.example.com 这样")
		}
	}
	if len(labels) < 2 || len(s) > 253 || strings.Trim(labels[len(labels)-1], "0123456789") == "" {
		return "", errors.New("域名格式不对，应该像 vpn.example.com 这样")
	}
	return s, nil
}

func isPublicIP(a netip.Addr) bool {
	for _, n := range blockedCIDRs {
		if netip.MustParsePrefix(n).Contains(a) {
			return false
		}
	}
	return true
}

func isIP(s string) bool { _, err := netip.ParseAddr(s); return err == nil }

type networkInfo struct {
	LanIP    string `json:"lan_ip"`
	Gateway  string `json:"gateway"`
	PublicIP string `json:"public_ip"`
	OS       string `json:"os"`
}

func (a *Admin) network() networkInfo {
	n := networkInfo{Gateway: defaultGateway(), PublicIP: a.net.PublicIP(), OS: "mac"}
	if runtime.GOOS == "windows" {
		n.OS = "windows"
	}
	n.LanIP = lanIP()
	return n
}

// lanIP 是这台电脑上网时用的局域网地址。
func lanIP() string {
	if c, err := net.Dial("udp4", "1.1.1.1:53"); err == nil { // UDP 的 Dial 不发包，只是问系统会用哪个本机地址
		defer c.Close()
		if a := c.LocalAddr().(*net.UDPAddr); !a.IP.IsUnspecified() {
			return a.IP.String()
		}
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if p, ok := a.(*net.IPNet); ok && p.IP.To4() != nil && p.IP.IsPrivate() {
			return p.IP.String()
		}
	}
	return ""
}

// parseRoutePrint 从 Windows 的 route print 输出里找默认网关。系统语言不同表头也不同，所以只认数字列。
func parseRoutePrint(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) >= 4 && f[0] == "0.0.0.0" && f[1] == "0.0.0.0" && isIP(f[2]) {
			return f[2]
		}
	}
	return ""
}

// fromThisComputer：首次设置只能在服务器本机上做，免得局域网里别人抢先设了管理员。
// 同时核对 Host，防止恶意网页用 DNS 重绑定借用本机浏览器。
func fromThisComputer(r *http.Request) bool {
	ip := net.ParseIP(clientIP(r))
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return ip != nil && ip.IsLoopback() && (host == "127.0.0.1" || host == "localhost")
}

func (a *Admin) handleSetupInfo(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"needed": a.cfg.needsSetup(), "local": fromThisComputer(r), "network": nil}
	if a.cfg.needsSetup() && fromThisComputer(r) {
		out["network"] = a.network()
	}
	writeJSON(w, http.StatusOK, out)
}

// duringSetup 只在首次设置阶段、从本机访问时放行。
func (a *Admin) duringSetup(r *http.Request) bool {
	return a.cfg.needsSetup() && fromThisComputer(r) && r.Header.Get("X-VPN") == "1"
}

type cloudflareInput struct {
	Token      string `json:"token"`
	Auto       *bool  `json:"auto"`
	ClearToken bool   `json:"clear_token"`
}

type settingsInput struct {
	PublicHost *string          `json:"public_host"`
	PublicPort *int             `json:"public_port"`
	LanAccess  *bool            `json:"lan_access"`
	AutoUpdate *bool            `json:"auto_update"`
	Cloudflare *cloudflareInput `json:"cloudflare"`
}

// apply 校验并写进 c。出错时 c 可能改了一半，所以调用方要传副本。
func (in *settingsInput) apply(c *Config) error {
	if in.PublicHost != nil {
		h, err := cleanHost(*in.PublicHost)
		if err != nil {
			return err
		}
		c.PublicHost = h
	}
	if in.PublicPort != nil {
		if *in.PublicPort < 1 || *in.PublicPort > 65535 {
			return errors.New("端口应该在 1 到 65535 之间")
		}
		if c.ListenPort == c.PublicPort { // 本机端口平时和对外端口一致；单独改过的就不动它
			c.ListenPort = *in.PublicPort
		}
		c.PublicPort = *in.PublicPort
	}
	if in.LanAccess != nil {
		c.AdminListen = "127.0.0.1:" + portOf(c.AdminListen)
		if *in.LanAccess {
			c.AdminListen = ":" + portOf(c.AdminListen)
		}
	}
	if in.AutoUpdate != nil {
		c.NoAutoUpdate = !*in.AutoUpdate
	}
	if cf := in.Cloudflare; cf != nil {
		if cf.ClearToken {
			c.CloudflareToken, c.CloudflareAuto = "", false
		}
		if t := strings.TrimSpace(cf.Token); t != "" {
			c.CloudflareToken = t
		}
		if cf.Auto != nil {
			c.CloudflareAuto = *cf.Auto
		}
	}
	if c.CloudflareAuto && c.CloudflareToken == "" {
		return errors.New("开启自动更新需要先填写 API Token")
	}
	if c.CloudflareAuto && isIP(c.PublicHost) {
		if in.Cloudflare != nil && in.Cloudflare.Auto != nil && *in.Cloudflare.Auto {
			return errors.New("自动更新需要用域名作为连接地址")
		}
		c.CloudflareAuto = false // 换成直接用 IP 了，自动更新也就没有意义
	}
	return nil
}

// save 保存新配置并让面板重启自己。
func (a *Admin) save(w http.ResponseWriter, c Config) {
	if err := saveConfig(a.dir, &c); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"restarting": true})
	time.AfterFunc(300*time.Millisecond, a.reload) // 让这个响应先发出去
}

func (a *Admin) handleSetup(w http.ResponseWriter, r *http.Request) {
	if !a.duringSetup(r) {
		writeErr(w, http.StatusForbidden, "只能在服务端电脑上完成首次设置")
		return
	}
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
		settingsInput
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	c := *a.cfg
	c.AdminUser = strings.TrimSpace(in.Username)
	if err := validateUsername(c.AdminUser); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(in.Password) < 8 {
		writeErr(w, http.StatusBadRequest, "密码至少 8 位")
		return
	}
	if in.PublicHost == nil {
		writeErr(w, http.StatusBadRequest, "请填写连接地址")
		return
	}
	if err := in.settingsInput.apply(&c); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	c.AdminPassHash = hashPassword(in.Password)
	log.Printf("首次设置完成，连接地址 %s", c.PublicHost)
	a.save(w, c)
}

func (a *Admin) handleSettings(w http.ResponseWriter, r *http.Request) {
	c := a.cfg
	writeJSON(w, http.StatusOK, map[string]any{
		"public_host": c.PublicHost, "public_port": c.PublicPort,
		"lan_access":  !strings.HasPrefix(c.AdminListen, "127."),
		"auto_update": !c.NoAutoUpdate, "version": version, "released": released, "update": a.updater.Status(),
		"network": a.network(), "cloudflare": a.net.Cloudflare(c),
	})
}

func (a *Admin) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	var in settingsInput
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	c := *a.cfg
	if err := in.apply(&c); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if c == *a.cfg {
		writeJSON(w, http.StatusOK, map[string]any{"restarting": false})
		return
	}
	log.Printf("设置已修改")
	a.save(w, c)
}

// handleCloudflareCheck 告诉用户保存后会改什么。只查询，不改动。
func (a *Admin) handleCloudflareCheck(w http.ResponseWriter, r *http.Request) {
	if !a.duringSetup(r) {
		a.authed(a.cloudflareCheck)(w, r)
		return
	}
	a.cloudflareCheck(w, r)
}

func (a *Admin) cloudflareCheck(w http.ResponseWriter, r *http.Request) {
	var in struct{ Host, Token string }
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	host, err := cleanHost(in.Host)
	if err == nil && isIP(host) {
		err = errors.New("自动更新需要用域名作为连接地址")
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	token := strings.TrimSpace(in.Token)
	if token == "" {
		token = a.cfg.CloudflareToken
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	ip, err := publicIP(ctx)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	plan, err := cfMakePlan(ctx, token, host, ip.String())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, plan)
}
