package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Profile 是服务器的连接信息，不含任何账号。来自打包进客户端的 profile.json，或者用户填的服务器地址。
type Profile struct {
	Name      string `json:"name"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	SNI       string `json:"sni"`
	PinSHA256 string `json:"pin_sha256"`
	MeURL     string `json:"me_url"`
}

// loadProfile 读取客户端自带的服务器。通用版客户端没有自带服务器，返回 nil，由用户在界面里填地址。
func loadProfile(appDir string) (*Profile, error) {
	b, err := os.ReadFile(filepath.Join(appDir, "profile.json"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("无法读取 profile.json：%w", err)
	}
	var p Profile
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("profile.json 格式错误：%w", err)
	}
	if p.Host == "" || p.Port == 0 || p.SNI == "" || p.PinSHA256 == "" || p.MeURL == "" {
		return nil, errors.New("profile.json 内容不完整")
	}
	return &p, nil
}

// 路由模式。
const (
	modeGlobal = "global" // 全部流量走隧道：出口 IP 始终一致，打游戏用这个
	modeSplit  = "split"  // 国内网站直连，其余走隧道
)

type sbOptions struct {
	Mode      string
	ProbePort int    // 本机回环上的探测用代理端口
	RulesDir  string // 国内分流规则集所在目录（split 模式用）
	NoTUN     bool   // 仅开发/测试用：不建虚拟网卡
	TunName   string // 虚拟网卡名；空则由 sing-box 自己取
}

// buildSingboxConfig 生成 sing-box 的配置。
//
// 这里只用系统级的虚拟网卡（TUN）接管流量，刻意不使用任何按进程分流的规则：
// 那样 sing-box 才完全不需要去查询或打开游戏进程，对反作弊来说和一块普通网卡没有区别。
func buildSingboxConfig(p *Profile, username, password string, o sbOptions) map[string]any {
	split := o.Mode == modeSplit

	dnsRules := []any{}
	routeRules := []any{
		map[string]any{"action": "sniff"},
		map[string]any{"protocol": "dns", "action": "hijack-dns"},
		// 账号信息接口：虚拟域名，必须走隧道，由服务端转到面板
		map[string]any{"domain": []string{internalHostOf(p.MeURL)}, "outbound": "proxy"},
		// 服务端只接受 IP 地址，不接受域名（防止有人借域名访问服务器的内网），所以在这边先解析好
		map[string]any{"action": "resolve", "strategy": "ipv4_only"},
		// 局域网（打印机、NAS、路由器后台）永远直连
		map[string]any{"ip_is_private": true, "outbound": "direct"},
	}
	ruleSets := []any{}
	if split {
		dnsRules = append(dnsRules, map[string]any{"rule_set": "geosite-cn", "server": "dns-direct"})
		routeRules = append(routeRules, map[string]any{"rule_set": []string{"geosite-cn", "geoip-cn"}, "outbound": "direct"})
		for _, tag := range []string{"geosite-cn", "geoip-cn"} {
			ruleSets = append(ruleSets, map[string]any{
				"type": "local", "tag": tag, "format": "binary",
				"path": filepath.Join(o.RulesDir, tag+".srs"),
			})
		}
	}

	inbounds := []any{
		map[string]any{"type": "mixed", "tag": "probe-in", "listen": "127.0.0.1", "listen_port": o.ProbePort},
	}
	if !o.NoTUN {
		tun := map[string]any{
			"type":         "tun",
			"tag":          "tun-in",
			"address":      []string{"172.19.0.1/30", "fdfe:dcba:9876::1/126"},
			"mtu":          1500,
			"auto_route":   true,
			"strict_route": true, // 防止 DNS 和 IPv6 绕过隧道泄露真实位置
			"stack":        "mixed",
		}
		if o.TunName != "" {
			tun["interface_name"] = o.TunName
		}
		inbounds = append(inbounds, tun)
	}

	route := map[string]any{
		"rules":                   routeRules,
		"final":                   "proxy",
		"default_domain_resolver": "dns-direct",
	}
	if !o.NoTUN {
		// 开了虚拟网卡后，sing-box 自己发出去的包必须绑在真实网卡上，否则会被虚拟网卡再接管一次，形成回环。
		route["auto_detect_interface"] = true
	}
	if len(ruleSets) > 0 {
		route["rule_set"] = ruleSets
	}

	return map[string]any{
		"log": map[string]any{"level": "warn", "timestamp": true},
		"dns": map[string]any{
			"servers": []any{
				// 默认的解析走隧道：拿到的是美国视角的结果，也不会被污染
				map[string]any{"type": "udp", "tag": "dns-remote", "server": "8.8.8.8", "detour": "proxy"},
				// 国内解析：只用于解析服务器地址，以及 split 模式下的国内域名
				map[string]any{"type": "udp", "tag": "dns-direct", "server": "223.5.5.5"},
			},
			"rules":    dnsRules,
			"final":    "dns-remote",
			"strategy": "ipv4_only",
		},
		"inbounds": inbounds,
		"outbounds": []any{
			map[string]any{
				"type":        "hysteria2",
				"tag":         "proxy",
				"server":      p.Host,
				"server_port": p.Port,
				// 官方 Hysteria 的 userpass 约定：认证串就是 "用户名:密码"
				"password": username + ":" + password,
				"tls": map[string]any{
					"enabled":                       true,
					"server_name":                   p.SNI,
					"certificate_public_key_sha256": []string{p.PinSHA256},
				},
			},
			map[string]any{"type": "direct", "tag": "direct"},
		},
		"route": route,
	}
}

// internalHostOf 取出 me_url 里的主机名（不含端口）。
func internalHostOf(meURL string) string {
	s := meURL
	for _, prefix := range []string{"http://", "https://"} {
		if len(s) > len(prefix) && s[:len(prefix)] == prefix {
			s = s[len(prefix):]
		}
	}
	for i := 0; i < len(s); i++ {
		if s[i] == ':' || s[i] == '/' {
			return s[:i]
		}
	}
	return s
}
