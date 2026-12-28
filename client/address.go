package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// 服务器地址。
//
// 从自己的管理面板下载的客户端自带 profile.json，用户不用管地址。通用版客户端没有自带服务器，
// 想连别的服务器时，也可以在界面里填管理员给的地址，格式是：
//
//	域名或IP[:端口]#校验码
//
// 校验码是服务器证书公钥的 SHA-256。必须有它：服务器用的是自签证书，没有校验码就分不清
// 连上的是真服务器还是中间人，而密码、全部流量和自动更新都信任这条隧道。
// 后面还可能带 &sni=… 和 &api=…，只有服务端改过默认值时才有。和 server/config.go 的 connectAddress 对应。

const (
	defaultPort    = 443
	defaultSNI     = "www.bing.com"
	defaultAPIPort = 28083
)

// 只要文字里有一个完整的地址就认，所以把管理员发来的整段登录信息粘贴进来也行。
var addressRe = regexp.MustCompile(`([A-Za-z0-9][A-Za-z0-9.-]*)(?::(\d{1,5}))?#([A-Za-z0-9_-]{43})(?:&sni=([A-Za-z0-9.-]+))?(?:&api=(\d{1,5}))?(?:[^A-Za-z0-9_-]|$)`)

var hostRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]([a-z0-9-]*[a-z0-9])?$`)

func parseAddress(text string) (*Profile, error) {
	m := addressRe.FindStringSubmatch(text)
	if m == nil {
		if strings.Contains(text, "#") {
			return nil, errors.New("校验码不完整。请重新复制整个服务器地址，不要漏掉 # 后面的部分。")
		}
		return nil, errors.New("服务器地址要带上 # 后面的校验码。请让管理员在管理面板的「登录信息」里复制完整的地址发给你。")
	}
	host := strings.ToLower(m[1])
	if ip := net.ParseIP(host); ip == nil && !hostRe.MatchString(host) {
		return nil, fmt.Errorf("「%s」不是有效的域名或 IP。", m[1])
	}
	port, api, sni := defaultPort, defaultAPIPort, defaultSNI
	for _, f := range []struct {
		s   string
		dst *int
	}{{m[2], &port}, {m[5], &api}} {
		if f.s == "" {
			continue
		}
		n, _ := strconv.Atoi(f.s)
		if n < 1 || n > 65535 {
			return nil, errors.New("端口要在 1 到 65535 之间。")
		}
		*f.dst = n
	}
	if m[4] != "" {
		sni = m[4]
	}
	pin, err := base64.RawURLEncoding.DecodeString(m[3])
	if err != nil || len(pin) != 32 {
		return nil, errors.New("校验码不对。请重新复制整个服务器地址。")
	}
	return &Profile{
		Name: productName, Host: host, Port: port, SNI: sni,
		PinSHA256: base64.StdEncoding.EncodeToString(pin),
		MeURL:     fmt.Sprintf("http://vpn.internal:%d/api/me", api),
	}, nil
}

// address 是 parseAddress 的反操作。
func (p *Profile) address() string {
	if p == nil {
		return ""
	}
	pin, _ := base64.StdEncoding.DecodeString(p.PinSHA256)
	s := p.hostPort() + "#" + base64.RawURLEncoding.EncodeToString(pin)
	if p.SNI != defaultSNI {
		s += "&sni=" + p.SNI
	}
	if u, err := url.Parse(p.MeURL); err == nil && u.Port() != strconv.Itoa(defaultAPIPort) {
		s += "&api=" + u.Port()
	}
	return s
}

// hostPort 是给人看的服务器名，默认端口不显示。
func (p *Profile) hostPort() string {
	if p.Port == defaultPort {
		return p.Host
	}
	return fmt.Sprintf("%s:%d", p.Host, p.Port)
}
