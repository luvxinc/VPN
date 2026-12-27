package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var uiHTML []byte

const productName = "Moneypower VPN"

// 构建时由 -ldflags 写入
var (
	version  = "dev"
	released = "" // 发布日期
)

// Account 是服务器返回的账号情况。
type Account struct {
	UsedBytes  int64  `json:"used_bytes"`
	QuotaBytes int64  `json:"quota_bytes"`
	ExpiresAt  string `json:"expires_at"`
}

// Settings 保存在用户目录里。密码只有勾了「记住密码」才保存，
// 在 Windows 上用系统的 DPAPI 加密（只有同一个 Windows 用户能解开）。
type Settings struct {
	Username    string `json:"username"`
	Mode        string `json:"mode"`
	Remember    bool   `json:"remember"`
	PasswordEnc string `json:"password_enc,omitempty"`
}

const (
	stIdle         = "idle"
	stConnecting   = "connecting"
	stConnected    = "connected"
	stReconnecting = "reconnecting"
)

type App struct {
	profile *Profile
	appDir  string
	dataDir string
	runDir  string
	token   string
	noTUN   bool

	connectTimeout time.Duration
	probeInterval  time.Duration

	mu          sync.Mutex
	state       string
	message     string
	username    string
	password    string
	mode        string
	probePort   int
	account     *Account
	latencyMS   int
	connectedAt time.Time
	lastUIPoll  time.Time
	settings    Settings
	gen         int // 每次连接/断开加一，让上一次连接的监控协程自己退出

	port           int // 本机界面服务的端口
	uiSeen         bool
	update         *Update
	checkingUpdate bool
	installPause   time.Duration

	connectMu sync.Mutex // 同一时间只处理一个连接/断开请求
	quit      chan struct{}
}

func newApp(profile *Profile, appDir, dataDir string) (*App, error) {
	runDir := filepath.Join(dataDir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return nil, err
	}
	tok := make([]byte, 16)
	rand.Read(tok)
	a := &App{
		profile: profile, appDir: appDir, dataDir: dataDir, runDir: runDir,
		token: hex.EncodeToString(tok), noTUN: os.Getenv("VPN_NO_TUN") == "1",
		connectTimeout: 20 * time.Second, probeInterval: 10 * time.Second,
		installPause: 2500 * time.Millisecond,
		state:        stIdle, lastUIPoll: time.Now(), quit: make(chan struct{}),
	}
	a.loadSettings()
	return a, nil
}

// ── 设置 ─────────────────────────────────────────────────────────────────────

func (a *App) settingsPath() string { return filepath.Join(a.dataDir, "settings.json") }

func (a *App) loadSettings() {
	a.settings = Settings{Mode: modeGlobal}
	if b, err := os.ReadFile(a.settingsPath()); err == nil {
		json.Unmarshal(b, &a.settings)
	}
	if a.settings.Mode != modeSplit {
		a.settings.Mode = modeGlobal
	}
}

func (a *App) saveSettings(username, password, mode string, remember bool) {
	s := Settings{Username: username, Mode: mode, Remember: remember}
	if remember {
		if enc, err := protectSecret([]byte(password)); err == nil {
			s.PasswordEnc = base64.StdEncoding.EncodeToString(enc)
		}
	}
	a.mu.Lock()
	a.settings = s
	a.mu.Unlock()
	b, _ := json.MarshalIndent(s, "", "  ")
	os.WriteFile(a.settingsPath(), b, 0o600)
}

func (a *App) savedPassword() string {
	a.mu.Lock()
	enc := a.settings.PasswordEnc
	a.mu.Unlock()
	if enc == "" {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return ""
	}
	plain, err := unprotectSecret(raw)
	if err != nil {
		return ""
	}
	return string(plain)
}

// ── 探测 ─────────────────────────────────────────────────────────────────────

type probeResult struct {
	Account *Account
	Latest  string // 服务器上最新的客户端版本
	Status  int    // HTTP 状态码；0 表示请求没发出去或隧道不通
	Reason  string // 服务器拒绝时给的原因
	RTT     time.Duration
}

// probe 经隧道访问服务器上的账号接口。它同时回答三个问题：
// 隧道通不通、连的是不是我们的服务器、账号现在还能不能用。
func (a *App) probe(username, password string, probePort int, timeout time.Duration) probeResult {
	proxyURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", probePort))
	client := &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true},
	}
	req, _ := http.NewRequest("GET", a.profile.MeURL, nil)
	req.SetBasicAuth(username, password)
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return probeResult{}
	}
	defer resp.Body.Close()
	res := probeResult{Status: resp.StatusCode, RTT: time.Since(start)}
	var body struct {
		OK     bool   `json:"ok"`
		Reason string `json:"reason"`
		Client string `json:"client"`
		Account
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if json.Unmarshal(b, &body) != nil {
		// 不是我们面板的回答（比如代理自己返回的错误页）：当作隧道不通
		return probeResult{}
	}
	res.Reason = body.Reason
	if resp.StatusCode == http.StatusOK && body.OK {
		acct := body.Account
		res.Account, res.Latest = &acct, body.Client
	}
	return res
}

func denyMessage(reason string) string {
	switch reason {
	case "disabled":
		return "账号已被停用，请联系管理员。"
	case "expired":
		return "账号已到期，请联系管理员续期。"
	case "quota":
		return "流量已用完，请联系管理员。"
	}
	return "账号暂时不可用，请联系管理员。"
}

// ── 连接与断开 ───────────────────────────────────────────────────────────────

var errElevationDenied = errors.New("elevation denied")

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func (a *App) logTail() string {
	b, err := os.ReadFile(filepath.Join(a.runDir, fileLog))
	if err != nil {
		return ""
	}
	return string(b)
}

// lastLogLine 取日志里最后一行有内容的文字，去掉颜色控制符，用于向用户解释核心为什么起不来。
func lastLogLine(log string) string {
	lines := strings.Split(strings.TrimSpace(log), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := stripANSI(strings.TrimSpace(lines[i]))
		if line != "" {
			if len(line) > 300 {
				line = line[:300]
			}
			return line
		}
	}
	return ""
}

func stripANSI(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			i += 2
			for i < len(s) && !(s[i] >= '@' && s[i] <= '~') {
				i++
			}
			continue
		}
		out.WriteByte(s[i])
	}
	return out.String()
}

// looksLikeAuthFailure 判断日志是否显示服务器拒绝了认证。
func looksLikeAuthFailure(log string) bool {
	l := strings.ToLower(log)
	return strings.Contains(l, "authentication failed") || strings.Contains(l, "auth failed")
}

func (a *App) setState(state, message string) {
	a.mu.Lock()
	a.state, a.message = state, message
	a.mu.Unlock()
}

// Connect 启动核心并等隧道真正可用。成功返回 nil；失败时已经清理干净，返回给用户看的原因。
func (a *App) Connect(username, password, mode string, remember bool) error {
	a.connectMu.Lock()
	defer a.connectMu.Unlock()

	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return errors.New("请输入用户名和密码。")
	}
	if mode != modeSplit {
		mode = modeGlobal
	}
	a.stopCore() // 先确保没有上一次的残留

	probePort, err := freePort()
	if err != nil {
		return errors.New("本机没有可用端口。")
	}
	cfg := buildSingboxConfig(a.profile, username, password, sbOptions{
		Mode: mode, ProbePort: probePort, RulesDir: filepath.Join(a.appDir, "rules"),
		NoTUN: a.noTUN, TunName: tunName,
	})
	cfgBytes, _ := json.Marshal(cfg)
	for _, f := range []string{fileStop, fileStatus, fileLog} {
		os.Remove(filepath.Join(a.runDir, f))
	}
	a.touchAlive()
	if err := os.WriteFile(filepath.Join(a.runDir, fileConfig), cfgBytes, 0o600); err != nil {
		return errors.New("无法写入配置文件：" + err.Error())
	}

	a.mu.Lock()
	a.gen++
	gen := a.gen
	a.state, a.message = stConnecting, ""
	a.mu.Unlock()

	fail := func(msg string) error {
		a.stopCore()
		a.setState(stIdle, msg)
		return errors.New(msg)
	}

	exe, _ := os.Executable()
	if err := startCore(exe, []string{"--core", a.runDir, a.appDir}, a.appDir); err != nil {
		os.Remove(filepath.Join(a.runDir, fileConfig))
		if errors.Is(err, errElevationDenied) {
			return fail("需要管理员权限才能创建虚拟网卡。请重新点「连接」，并在弹出的系统提示里选「是」。")
		}
		return fail("无法启动核心程序：" + err.Error())
	}

	deadline := time.Now().Add(a.connectTimeout)
	for time.Now().Before(deadline) {
		time.Sleep(400 * time.Millisecond)
		if st, ok := readStatus(a.runDir); ok && st.State == "exited" {
			detail := lastLogLine(a.logTail())
			if detail == "" {
				detail = st.Detail
			}
			return fail("核心程序启动失败：" + detail)
		}
		res := a.probe(username, password, probePort, 4*time.Second)
		switch {
		case res.Account != nil:
			a.mu.Lock()
			a.state, a.message = stConnected, ""
			a.username, a.password, a.mode, a.probePort = username, password, mode, probePort
			a.account, a.latencyMS, a.connectedAt = res.Account, int(res.RTT.Milliseconds()), time.Now()
			a.mu.Unlock()
			a.saveSettings(username, password, mode, remember)
			a.noticeVersion(res.Latest)
			go a.monitor(gen)
			return nil
		case res.Status == http.StatusForbidden:
			return fail(denyMessage(res.Reason))
		case res.Status == http.StatusUnauthorized:
			return fail("用户名或密码不对。")
		}
		if looksLikeAuthFailure(a.logTail()) {
			return fail("登录被服务器拒绝：用户名或密码不对，或者账号已被停用、到期、流量用完。")
		}
	}
	return fail("连不上服务器。请检查网络后重试；如果一直不行，请联系管理员。")
}

// stopCore 要求守护进程断开，并等它确认退出。没有在运行时立即返回。
func (a *App) stopCore() {
	st, ok := readStatus(a.runDir)
	_, cfgErr := os.Stat(filepath.Join(a.runDir, fileConfig))
	if (!ok || st.State == "exited") && cfgErr != nil {
		return
	}
	os.WriteFile(filepath.Join(a.runDir, fileStop), []byte("stop"), 0o644)
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if st, ok := readStatus(a.runDir); ok && st.State == "exited" {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	os.Remove(filepath.Join(a.runDir, fileConfig))
}

func (a *App) Disconnect(message string) {
	a.connectMu.Lock()
	defer a.connectMu.Unlock()
	a.mu.Lock()
	a.gen++
	a.mu.Unlock()
	a.stopCore()
	a.mu.Lock()
	a.state, a.message = stIdle, message
	a.password, a.account, a.latencyMS = "", nil, 0
	a.mu.Unlock()
}

// monitor 在连接期间定期确认隧道和账号状态。
func (a *App) monitor(gen int) {
	failures := 0
	next := time.Now().Add(a.probeInterval)
	for {
		time.Sleep(time.Second)
		a.mu.Lock()
		current := a.gen == gen
		username, password, port := a.username, a.password, a.probePort
		a.mu.Unlock()
		if !current {
			return
		}
		if st, ok := readStatus(a.runDir); ok && st.State == "exited" {
			msg := "连接已断开：核心程序意外退出。"
			if detail := lastLogLine(a.logTail()); detail != "" {
				msg += detail
			}
			go a.Disconnect(msg)
			return
		}
		if time.Now().Before(next) {
			continue
		}
		next = time.Now().Add(a.probeInterval)
		res := a.probe(username, password, port, 5*time.Second)
		a.mu.Lock()
		if a.gen != gen {
			a.mu.Unlock()
			return
		}
		switch {
		case res.Account != nil:
			failures = 0
			a.state, a.account, a.latencyMS = stConnected, res.Account, int(res.RTT.Milliseconds())
			a.mu.Unlock()
			a.noticeVersion(res.Latest)
			continue
		case res.Status == http.StatusForbidden || res.Status == http.StatusUnauthorized:
			a.mu.Unlock()
			msg := "账号密码已被修改，请重新登录。"
			if res.Status == http.StatusForbidden {
				msg = denyMessage(res.Reason)
			}
			go a.Disconnect(msg)
			return
		default:
			// 隧道不通。先看是不是服务器拒绝了重新登录：管理员停用、删除账号或改了密码时，
			// 服务器会把连接踢掉，sing-box 重连时认证失败，这种情况再等也连不上。
			a.mu.Unlock()
			if looksLikeAuthFailure(a.logTail()) {
				go a.Disconnect("服务器拒绝了登录：可能是管理员让这台设备下线了，或者账号被停用、到期、流量用完、改了密码。请联系管理员。")
				return
			}
			// 否则当作网络抖动：sing-box 会自己重连，这里只更新显示，并缩短下一次检查的间隔。
			failures++
			next = time.Now().Add(2 * time.Second)
			a.mu.Lock()
			if a.gen == gen && failures >= 2 {
				a.state = stReconnecting
			}
		}
		a.mu.Unlock()
	}
}

func (a *App) touchAlive() {
	os.WriteFile(filepath.Join(a.runDir, fileAlive), []byte(time.Now().Format(time.RFC3339Nano)), 0o644)
}

// background 维持心跳；界面关掉且没在连接时，过一段时间自动退出，不在后台赖着。
func (a *App) background(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.touchAlive()
			a.mu.Lock()
			idle := a.state == stIdle && (a.update == nil || a.update.Phase != phaseInstall) && time.Since(a.lastUIPoll) > 10*time.Minute
			a.mu.Unlock()
			if idle {
				a.Quit()
				return
			}
		}
	}
}

func (a *App) Quit() {
	select {
	case <-a.quit:
	default:
		close(a.quit)
	}
}

// ── 本机界面接口 ─────────────────────────────────────────────────────────────

func (a *App) Handler(listenPort int) http.Handler {
	allowedHosts := map[string]bool{
		fmt.Sprintf("127.0.0.1:%d", listenPort): true,
		fmt.Sprintf("localhost:%d", listenPort): true,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(uiHTML)
	})
	api := func(fn func(w http.ResponseWriter, r *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			// 只接受带着本次启动随机口令的请求，别的网页即使知道端口也调不动。
			if r.Header.Get("X-Token") != a.token {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			fn(w, r)
		}
	}
	mux.HandleFunc("GET /api/state", api(a.handleState))
	mux.HandleFunc("POST /api/connect", api(a.handleConnect))
	mux.HandleFunc("POST /api/disconnect", api(func(w http.ResponseWriter, r *http.Request) {
		a.Disconnect("")
		a.handleState(w, r)
	}))
	mux.HandleFunc("POST /api/update", api(func(w http.ResponseWriter, r *http.Request) {
		a.StartUpdate()
		a.handleState(w, r)
	}))
	mux.HandleFunc("POST /api/quit", api(func(w http.ResponseWriter, r *http.Request) {
		a.Disconnect("")
		writeJSON(w, map[string]any{"ok": true})
		go func() { time.Sleep(200 * time.Millisecond); a.Quit() }()
	}))
	mux.HandleFunc("POST /api/show", api(func(w http.ResponseWriter, r *http.Request) {
		openUI(a.uiURL(listenPort))
		writeJSON(w, map[string]any{"ok": true})
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowedHosts[r.Host] { // 防 DNS 重绑定
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (a *App) uiURL(port int) string {
	return fmt.Sprintf("http://127.0.0.1:%d/?t=%s", port, a.token)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func (a *App) handleState(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.lastUIPoll, a.uiSeen = time.Now(), true
	var update *Update
	if a.update != nil {
		u := *a.update
		update = &u
	}
	out := map[string]any{
		"name": productName, "version": version, "released": released, "update": update,
		"state": a.state, "message": a.message, "username": a.username, "mode": a.mode,
		"account": a.account, "latency_ms": a.latencyMS,
		"saved": map[string]any{
			"username": a.settings.Username, "mode": a.settings.Mode,
			"remember": a.settings.Remember, "has_password": a.settings.PasswordEnc != "",
		},
	}
	if a.state != stIdle && !a.connectedAt.IsZero() {
		out["connected_seconds"] = int(time.Since(a.connectedAt).Seconds())
	}
	a.mu.Unlock()
	writeJSON(w, out)
}

func (a *App) handleConnect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Mode     string `json:"mode"`
		Remember bool   `json:"remember"`
		UseSaved bool   `json:"use_saved"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if req.UseSaved && req.Password == "" {
		req.Password = a.savedPassword()
	}
	if err := a.Connect(req.Username, req.Password, req.Mode, req.Remember); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
		return
	}
	a.handleState(w, r)
}
