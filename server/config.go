package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config 是面板自身的配置，保存在 <dir>/config.json。
// Hysteria 的配置（hysteria.yaml）由它和 own_ips.txt 生成，见 guard.go。
type Config struct {
	AdminUser     string `json:"admin_user"`
	AdminPassHash string `json:"admin_pass_hash"`
	AdminListen   string `json:"admin_listen"`    // 管理面板，例如 ":28080"
	AuthListen    string `json:"auth_listen"`     // Hysteria 认证回调，只听本机
	UserAPIListen string `json:"user_api_listen"` // 客户端经隧道查询账号信息，只听本机
	StatsURL      string `json:"stats_url"`       // Hysteria Traffic Stats API
	StatsSecret   string `json:"stats_secret"`
	PublicHost    string `json:"public_host"` // 客户端连接的公网地址（IP 或域名）
	PublicPort    int    `json:"public_port"` // 路由器对外的 UDP 端口
	ListenPort    int    `json:"listen_port"` // Hysteria 在本机监听的 UDP 端口
	SNI           string `json:"sni"`
	PollSeconds   int    `json:"poll_seconds"`

	CloudflareToken string `json:"cloudflare_token,omitempty"` // 只能改一个域名 DNS 的 API Token
	CloudflareAuto  bool   `json:"cloudflare_auto,omitempty"`  // 公网 IP 变了自动改域名

	NoAutoUpdate bool `json:"no_auto_update,omitempty"` // 有新版本时只提示，不自动安装
}

func configPath(dir string) string { return filepath.Join(dir, "config.json") }
func usersPath(dir string) string  { return filepath.Join(dir, "users.json") }
func sessPath(dir string) string   { return filepath.Join(dir, "sessions.json") }
func certPath(dir string) string   { return filepath.Join(dir, "cert.pem") }
func keyPath(dir string) string    { return filepath.Join(dir, "key.pem") }
func hyPath(dir string) string     { return filepath.Join(dir, "hysteria.yaml") }

func loadConfig(dir string) (*Config, error) {
	b, err := os.ReadFile(configPath(dir))
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("config.json 格式错误: %w", err)
	}
	if c.PollSeconds <= 0 {
		c.PollSeconds = 10
	}
	return &c, nil
}

func saveConfig(dir string, c *Config) error {
	b, _ := json.MarshalIndent(c, "", "  ")
	return writeFileAtomic(configPath(dir), b, 0o600)
}

// writeFileAtomic 先写临时文件再改名，断电或崩溃时不会留下半截文件。
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ── 管理员密码 ───────────────────────────────────────────────────────────────

const pbkdf2Iter = 210_000

func hashPassword(password string) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	key, _ := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iter, 32)
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iter,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
}

func verifyPassword(hash, password string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1000 {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[2])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[3])
	if err1 != nil || err2 != nil {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

const passwordAlphabet = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// randomPassword 生成不含易混字符（0/O、1/l/I）的随机密码，方便口头或截图转达。
func randomPassword(n int) string {
	out := make([]byte, n)
	max := big.NewInt(int64(len(passwordAlphabet)))
	for i := range out {
		k, _ := rand.Int(rand.Reader, max)
		out[i] = passwordAlphabet[k.Int64()]
	}
	return string(out)
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ── 证书 ─────────────────────────────────────────────────────────────────────

// generateCert 生成自签名证书。用 ECDSA P-256：sing-box 客户端模拟 Chrome 的 QUIC 握手，
// 而 Chrome 不支持 Ed25519 证书。
func generateCert(dir, sni string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: sni},
		DNSNames:              []string{sni},
		NotBefore:             time.Now().Add(-24 * time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath(dir), certPEM, 0o644); err != nil {
		return err
	}
	return os.WriteFile(keyPath(dir), keyPEM, 0o600)
}

// certPins 返回两种指纹：
//   - pubKeyB64：证书公钥的 SHA-256（base64），给 sing-box 的 certificate_public_key_sha256 用
//   - certHex：整张证书的 SHA-256（hex），给 hysteria2:// 链接的 pinSHA256 用
func certPins(dir string) (pubKeyB64, certHex string, err error) {
	b, err := os.ReadFile(certPath(dir))
	if err != nil {
		return "", "", err
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return "", "", errors.New("cert.pem 不是有效的 PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", "", err
	}
	pk := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	full := sha256.Sum256(cert.Raw)
	return base64.StdEncoding.EncodeToString(pk[:]), hex.EncodeToString(full[:]), nil
}

// ── Hysteria 配置 ────────────────────────────────────────────────────────────

func portOf(listen string) string {
	if i := strings.LastIndex(listen, ":"); i >= 0 {
		return listen[i+1:]
	}
	return listen
}

// ipv4Literal 匹配规范写法的 IPv4 地址。不接受前导零：012.0.0.1 会被系统当成八进制的 10.0.0.1。
const ipv4Literal = `^((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])[.]){3}(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])$`

// internalHost 是客户端经隧道访问账号信息接口时用的虚拟域名，由 ACL 劫持到本机。
const internalHost = "vpn.internal"

func renderHysteriaConfig(dir string, c *Config) string {
	var cidrs []string
	for _, n := range blockedCIDRs {
		cidrs = append(cidrs, fmt.Sprintf(`cidr("%s")`, n))
	}
	for _, ip := range loadOwnIPs(dir) {
		bits := 32
		if strings.Contains(ip, ":") {
			bits = 128
		}
		cidrs = append(cidrs, fmt.Sprintf(`cidr("%s/%d")`, ip, bits))
	}
	abs := func(p string) string {
		a, err := filepath.Abs(p)
		if err != nil {
			return p
		}
		return a
	}
	return fmt.Sprintf(`# 由 vpn-server 生成，手动改动会被覆盖。
listen: :%d

tls:
  cert: %s
  key: %s

# 每次有客户端连接，Hysteria 都会来问面板：这个用户名和密码能不能进。
auth:
  type: http
  http:
    url: http://%s/auth

# 面板用它统计每个用户的流量、查看在线设备、踢人。
trafficStats:
  listen: %s
  secret: %s

# 不认识的访问者看到的是一个普通的 HTTP/3 网站。
masquerade:
  type: proxy
  proxy:
    url: https://%s
    rewriteHost: true

udpIdleTimeout: 60s

# 只用公共 DNS：客户端查不到内网的主机名
resolver:
  type: udp
  udp:
    addr: 1.1.1.1:53
    timeout: 4s

# 只用 IPv4 出站：没有 IPv6 旁路
outbounds:
  - name: internet
    type: direct
    direct:
      mode: 4

acl:
  rules:
    # 客户端查询自己的流量和到期时间
    - outbound: internet
      match: dst.host == "%s" && proto == "tcp" && dst.port == %s
      hijack: 127.0.0.1
    # 只许访问互联网：拒绝本机、局域网、Tailscale、组播，以及这条宽带自己的公网 IP
    - outbound: reject
      match: %s
    # 禁止发垃圾邮件
    - outbound: reject
      match: proto == "tcp" && dst.port == 25
    # 白名单收尾：目标必须直接写成 IPv4 地址，任何域名都不接受（客户端会先自己解析好）。
    # 原因：Hysteria 检查规则时解析一次域名，发 UDP 时又解析一次，攻击者可以让两次结果不同，
    # 第一次给公网地址骗过检查，第二次给内网地址（DNS 重绑定）。
    - outbound: internet
      match: cidr("0.0.0.0/0") && dst.host matches "%s"
    - outbound: reject
`,
		c.ListenPort, abs(certPath(dir)), abs(keyPath(dir)),
		c.AuthListen,
		strings.TrimPrefix(c.StatsURL, "http://"), c.StatsSecret,
		c.SNI,
		internalHost, portOf(c.UserAPIListen),
		strings.Join(cidrs, " || "),
		ipv4Literal,
	)
}

// ── init ─────────────────────────────────────────────────────────────────────

type initOptions struct {
	Dir        string
	Host       string
	PublicPort int
	ListenPort int
	SNI        string
	AdminUser  string
	BasePort   int // 面板用到的四个本地 TCP 端口从这里连续分配
	Force      bool
}

// runInit 生成全部初始文件，返回管理员初始密码（只显示这一次；没有指定地址时为空）。
func runInit(o initOptions) (adminPassword string, err error) {
	if _, err := os.Stat(configPath(o.Dir)); err == nil && !o.Force {
		return "", fmt.Errorf("%s 已存在；如确实要重新生成，加 --force（会更换证书，所有客户端要重新分发）", configPath(o.Dir))
	}
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return "", err
	}
	if o.ListenPort == 0 {
		o.ListenPort = o.PublicPort
	}
	c := &Config{
		AdminUser:     o.AdminUser,
		AdminListen:   fmt.Sprintf("127.0.0.1:%d", o.BasePort),
		AuthListen:    fmt.Sprintf("127.0.0.1:%d", o.BasePort+1),
		StatsURL:      fmt.Sprintf("http://127.0.0.1:%d", o.BasePort+2),
		StatsSecret:   randomHex(24),
		UserAPIListen: fmt.Sprintf("127.0.0.1:%d", o.BasePort+3),
		PublicHost:    o.Host,
		PublicPort:    o.PublicPort,
		ListenPort:    o.ListenPort,
		SNI:           o.SNI,
		PollSeconds:   10,
	}
	if o.Host != "" { // 没给地址就是安装包的首次启动：账号和地址留给网页上的首次设置
		adminPassword = randomPassword(14)
		c.AdminPassHash, c.AdminListen = hashPassword(adminPassword), fmt.Sprintf(":%d", o.BasePort)
	}
	if err := generateCert(o.Dir, o.SNI); err != nil {
		return "", fmt.Errorf("生成证书失败: %w", err)
	}
	if err := saveConfig(o.Dir, c); err != nil {
		return "", err
	}
	if _, err := renderFiles(o.Dir, c); err != nil {
		return "", err
	}
	if _, err := os.Stat(usersPath(o.Dir)); os.IsNotExist(err) {
		if err := os.WriteFile(usersPath(o.Dir), []byte("[]\n"), 0o600); err != nil {
			return "", err
		}
	}
	return adminPassword, nil
}

// ClientProfile 是打包进 Windows 客户端的连接信息，不含任何用户的账号密码。
type ClientProfile struct {
	Name      string `json:"name"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	SNI       string `json:"sni"`
	PinSHA256 string `json:"pin_sha256"`
	MeURL     string `json:"me_url"`
}

// connectAddress 是给通用版客户端填的服务器地址：域名[:端口]#校验码。格式由 client/address.go 解析。
func connectAddress(p *ClientProfile) string {
	s := p.Host
	if p.Port != 443 {
		s += ":" + strconv.Itoa(p.Port)
	}
	pin, _ := base64.StdEncoding.DecodeString(p.PinSHA256)
	s += "#" + base64.RawURLEncoding.EncodeToString(pin)
	if p.SNI != "www.bing.com" {
		s += "&sni=" + p.SNI
	}
	if u, err := url.Parse(p.MeURL); err == nil && u.Port() != "28083" {
		s += "&api=" + u.Port()
	}
	return s
}

func buildProfile(dir string, c *Config) (*ClientProfile, error) {
	pin, _, err := certPins(dir)
	if err != nil {
		return nil, err
	}
	return &ClientProfile{
		Name:      productName,
		Host:      c.PublicHost,
		Port:      c.PublicPort,
		SNI:       c.SNI,
		PinSHA256: pin,
		MeURL:     fmt.Sprintf("http://%s:%s/api/me", internalHost, portOf(c.UserAPIListen)),
	}, nil
}
