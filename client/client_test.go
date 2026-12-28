package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var testProfile = &Profile{
	Name: "VPN", Host: "203.0.113.9", Port: 443, SNI: "www.bing.com",
	PinSHA256: "47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=",
	MeURL:     "http://vpn.internal:28083/api/me",
}

func find(list []any, key, val string) map[string]any {
	for _, item := range list {
		if m := item.(map[string]any); m[key] == val {
			return m
		}
	}
	return nil
}

func TestSingboxConfigShape(t *testing.T) {
	cfg := buildSingboxConfig(testProfile, "tom", "p:w", sbOptions{Mode: modeGlobal, ProbePort: 5555, TunName: "VPN"})

	out := find(cfg["outbounds"].([]any), "tag", "proxy")
	if out["type"] != "hysteria2" || out["server"] != "203.0.113.9" || out["server_port"] != 443 {
		t.Errorf("出站配置不对: %v", out)
	}
	if out["password"] != "tom:p:w" {
		t.Errorf("认证串应为「用户名:密码」，实际 %v", out["password"])
	}
	tls := out["tls"].(map[string]any)
	if tls["server_name"] != "www.bing.com" || tls["certificate_public_key_sha256"].([]string)[0] != testProfile.PinSHA256 {
		t.Errorf("TLS 配置不对: %v", tls)
	}
	if _, insecure := tls["insecure"]; insecure {
		t.Error("不能关闭证书校验，必须靠公钥指纹验证服务器")
	}

	tun := find(cfg["inbounds"].([]any), "type", "tun")
	if tun == nil || tun["auto_route"] != true || tun["strict_route"] != true || tun["interface_name"] != "VPN" {
		t.Errorf("虚拟网卡配置不对: %v", tun)
	}
	if len(tun["address"].([]string)) != 2 {
		t.Error("虚拟网卡必须同时接管 IPv4 和 IPv6，否则 IPv6 会绕过隧道泄露真实位置")
	}

	route := cfg["route"].(map[string]any)
	if route["final"] != "proxy" || route["auto_detect_interface"] != true {
		t.Errorf("路由配置不对: %v", route)
	}
	if cfg["dns"].(map[string]any)["final"] != "dns-remote" {
		t.Error("默认 DNS 必须走隧道")
	}
	if _, has := route["rule_set"]; has {
		t.Error("全局模式不应该加载分流规则集")
	}

	// 对反作弊友好：整份配置里不能出现任何需要查询或打开其他进程的功能。
	raw, _ := json.Marshal(cfg)
	for _, banned := range []string{"process_name", "process_path", "find_process", "package_name"} {
		if strings.Contains(string(raw), banned) {
			t.Errorf("配置里不应该出现 %s（不碰游戏进程）", banned)
		}
	}
}

func TestSingboxConfigSplitAndNoTUN(t *testing.T) {
	cfg := buildSingboxConfig(testProfile, "tom", "pw", sbOptions{Mode: modeSplit, ProbePort: 5555, RulesDir: "/app/rules", NoTUN: true})
	if find(cfg["inbounds"].([]any), "type", "tun") != nil {
		t.Error("NoTUN 时不应该有虚拟网卡")
	}
	route := cfg["route"].(map[string]any)
	if _, bound := route["auto_detect_interface"]; bound {
		t.Error("没有虚拟网卡时不应该绑定出站网卡")
	}
	sets := route["rule_set"].([]any)
	if len(sets) != 2 || find(sets, "tag", "geoip-cn")["path"] != filepath.Join("/app/rules", "geoip-cn.srs") {
		t.Errorf("分流规则集不对: %v", sets)
	}
	rules := route["rules"].([]any)
	last := rules[len(rules)-1].(map[string]any)
	if last["outbound"] != "direct" {
		t.Errorf("分流模式最后一条规则应该让国内流量直连: %v", last)
	}
	// 账号接口的虚拟域名必须排在「私有地址直连」之前
	internalIdx, privateIdx := -1, -1
	for i, r := range rules {
		m := r.(map[string]any)
		if _, ok := m["domain"]; ok {
			internalIdx = i
		}
		if m["ip_is_private"] == true {
			privateIdx = i
		}
	}
	if internalIdx < 0 || privateIdx < 0 || internalIdx > privateIdx {
		t.Errorf("规则顺序不对: internal=%d private=%d", internalIdx, privateIdx)
	}
}

// 用真实的 sing-box 校验配置。设置 SINGBOX_BIN 和 VPN_RULES_DIR 后才运行。
func TestSingboxAcceptsConfig(t *testing.T) {
	bin := os.Getenv("SINGBOX_BIN")
	if bin == "" {
		t.Skip("未设置 SINGBOX_BIN，跳过")
	}
	rules := os.Getenv("VPN_RULES_DIR")
	cases := map[string]sbOptions{
		"global-tun":   {Mode: modeGlobal, ProbePort: 5555},
		"global-notun": {Mode: modeGlobal, ProbePort: 5555, NoTUN: true},
		"split-tun":    {Mode: modeSplit, ProbePort: 5555, RulesDir: rules},
		"split-notun":  {Mode: modeSplit, ProbePort: 5555, RulesDir: rules, NoTUN: true},
	}
	for name, opt := range cases {
		if opt.Mode == modeSplit && rules == "" {
			continue
		}
		for _, host := range []string{"203.0.113.9", "home.example.com"} { // IP 和域名两种服务器地址
			p := *testProfile
			p.Host = host
			b, _ := json.Marshal(buildSingboxConfig(&p, "tom", "pw", opt))
			path := filepath.Join(t.TempDir(), "config.json")
			os.WriteFile(path, b, 0o600)
			out, err := exec.Command(bin, "check", "-c", path).CombinedOutput()
			if err != nil {
				t.Errorf("%s (%s): sing-box 不接受这份配置: %v\n%s", name, host, err, out)
			} else if strings.Contains(strings.ToLower(string(out)), "deprecated") {
				t.Errorf("%s (%s): 用到了已弃用的配置项:\n%s", name, host, out)
			}
		}
	}
}

func TestInternalHostOf(t *testing.T) {
	for in, want := range map[string]string{
		"http://vpn.internal:28083/api/me": "vpn.internal",
		"http://vpn.internal/api/me":       "vpn.internal",
		"https://a.b:1/x":                  "a.b",
	} {
		if got := internalHostOf(in); got != want {
			t.Errorf("internalHostOf(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestLogHelpers(t *testing.T) {
	log := "+0800 2026-11-26 10:00:00 \x1b[31mERROR\x1b[0m outbound/hysteria2[proxy]: authentication failed, status code: 404\n\n"
	if got := lastLogLine(log); strings.Contains(got, "\x1b") || !strings.Contains(got, "ERROR outbound/hysteria2") {
		t.Errorf("lastLogLine 没有去掉颜色控制符: %q", got)
	}
	if !looksLikeAuthFailure(log) {
		t.Error("应该识别出认证失败")
	}
	if looksLikeAuthFailure("dial udp: i/o timeout") {
		t.Error("超时不应该被当成认证失败")
	}
	if lastLogLine("") != "" {
		t.Error("空日志应该返回空串")
	}
}

// ── 核心守护进程 ─────────────────────────────────────────────────────────────

func fakeCoreOptions(t *testing.T, script string) coreOptions {
	runDir := t.TempDir()
	os.WriteFile(filepath.Join(runDir, fileConfig), []byte(`{"password":"secret"}`), 0o600)
	os.WriteFile(filepath.Join(runDir, fileAlive), []byte("x"), 0o644)
	return coreOptions{
		RunDir: runDir, AppDir: runDir, Poll: 20 * time.Millisecond, StaleChecks: 1000, ConfigTTL: time.Hour,
		Command: func(o coreOptions) *exec.Cmd { return exec.Command("sh", "-c", script) },
	}
}

func runCoreAsync(o coreOptions) chan int {
	done := make(chan int, 1)
	go func() { done <- runCore(o) }()
	return done
}

func waitExit(t *testing.T, done chan int) int {
	t.Helper()
	select {
	case code := <-done:
		return code
	case <-time.After(5 * time.Second):
		t.Fatal("守护进程没有按时退出")
		return -1
	}
}

func waitRunning(t *testing.T, runDir string) coreStatus {
	t.Helper()
	for i := 0; i < 200; i++ {
		if st, ok := readStatus(runDir); ok && st.State == "running" {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("核心没有进入 running 状态")
	return coreStatus{}
}

func processAlive(pid int) bool {
	return exec.Command("kill", "-0", itoa(pid)).Run() == nil
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestCoreStopsOnStopFile(t *testing.T) {
	o := fakeCoreOptions(t, "echo started; sleep 60")
	done := runCoreAsync(o)
	st := waitRunning(t, o.RunDir)
	os.WriteFile(filepath.Join(o.RunDir, fileStop), []byte("stop"), 0o644)
	waitExit(t, done)

	final, _ := readStatus(o.RunDir)
	if final.State != "exited" || final.Reason != "stopped" {
		t.Errorf("状态应为 exited/stopped，实际 %+v", final)
	}
	if processAlive(st.PID) {
		t.Error("子进程应该已被结束")
	}
	if _, err := os.Stat(filepath.Join(o.RunDir, fileConfig)); err == nil {
		t.Error("退出后含密码的配置文件应该被删掉")
	}
	if log, _ := os.ReadFile(filepath.Join(o.RunDir, fileLog)); !strings.Contains(string(log), "started") {
		t.Errorf("核心的输出应该写进日志: %q", log)
	}
}

func TestCoreStopsWhenLauncherGone(t *testing.T) {
	o := fakeCoreOptions(t, "sleep 60")
	o.StaleChecks = 5 // 心跳文件不再更新，5 次检查后判定界面进程没了
	done := runCoreAsync(o)
	st := waitRunning(t, o.RunDir)
	waitExit(t, done)
	final, _ := readStatus(o.RunDir)
	if final.Reason != "launcher_gone" || processAlive(st.PID) {
		t.Errorf("界面进程消失后应该自行断开: %+v", final)
	}
}

func TestCoreKeepsRunningWhileHeartbeatFresh(t *testing.T) {
	o := fakeCoreOptions(t, "sleep 60")
	o.StaleChecks = 5
	done := runCoreAsync(o)
	waitRunning(t, o.RunDir)
	stopBeat := make(chan struct{})
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stopBeat:
				return
			case <-time.After(15 * time.Millisecond):
				// 显式改 mtime，避免文件系统时间戳精度不够导致看起来没变化
				now := time.Now().Add(time.Duration(i) * time.Second)
				os.Chtimes(filepath.Join(o.RunDir, fileAlive), now, now)
			}
		}
	}()
	select {
	case <-done:
		t.Fatal("心跳一直在更新，不应该退出")
	case <-time.After(600 * time.Millisecond):
	}
	close(stopBeat)
	os.WriteFile(filepath.Join(o.RunDir, fileStop), nil, 0o644)
	waitExit(t, done)
}

func TestCoreReportsCrash(t *testing.T) {
	o := fakeCoreOptions(t, "echo 'FATAL boom' >&2; exit 3")
	code := waitExit(t, runCoreAsync(o))
	final, _ := readStatus(o.RunDir)
	if code == 0 || final.State != "exited" || final.Reason != "crashed" {
		t.Errorf("核心崩溃应该如实上报: code=%d %+v", code, final)
	}
	if log, _ := os.ReadFile(filepath.Join(o.RunDir, fileLog)); !strings.Contains(string(log), "FATAL boom") {
		t.Errorf("崩溃原因应该留在日志里: %q", log)
	}
}

func TestCoreDeletesConfigAfterStart(t *testing.T) {
	o := fakeCoreOptions(t, "sleep 60")
	o.ConfigTTL = 50 * time.Millisecond
	done := runCoreAsync(o)
	waitRunning(t, o.RunDir)
	deleted := false
	for i := 0; i < 100 && !deleted; i++ {
		time.Sleep(20 * time.Millisecond)
		_, err := os.Stat(filepath.Join(o.RunDir, fileConfig))
		deleted = err != nil
	}
	if !deleted {
		t.Error("核心启动后，含密码的配置文件应该很快被删掉")
	}
	os.WriteFile(filepath.Join(o.RunDir, fileStop), nil, 0o644)
	waitExit(t, done)
}

// ── 界面进程 ─────────────────────────────────────────────────────────────────

func newTestApp(t *testing.T) *App {
	dir := t.TempDir()
	app, err := newApp(testProfile, dir, filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	app.connectTimeout = 2 * time.Second
	return app
}

func TestLocalAPIRejectsOutsiders(t *testing.T) {
	app := newTestApp(t)
	h := app.Handler(4321)
	do := func(host, token, method, path string) int {
		req := httptest.NewRequest(method, path, bytes.NewReader([]byte("{}")))
		req.Host = host
		if token != "" {
			req.Header.Set("X-Token", token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if c := do("127.0.0.1:4321", app.token, "GET", "/api/state"); c != 200 {
		t.Errorf("带口令的本机请求应该成功，实际 %d", c)
	}
	if c := do("127.0.0.1:4321", "", "GET", "/api/state"); c != 403 {
		t.Errorf("不带口令应该 403，实际 %d", c)
	}
	if c := do("127.0.0.1:4321", "wrong", "POST", "/api/disconnect"); c != 403 {
		t.Errorf("口令不对应该 403，实际 %d", c)
	}
	if c := do("evil.example.com:4321", app.token, "GET", "/api/state"); c != 403 {
		t.Errorf("Host 不是本机（DNS 重绑定）应该 403，实际 %d", c)
	}
	if c := do("127.0.0.1:4321", "", "GET", "/"); c != 200 {
		t.Errorf("界面页面本身应该能打开，实际 %d", c)
	}
}

func TestConnectValidationAndElevationDenied(t *testing.T) {
	app := newTestApp(t)
	if err := app.Connect("", "x", modeGlobal, false); err == nil {
		t.Error("空用户名应该被拒绝")
	}
	if err := app.Connect("tom", "", modeGlobal, false); err == nil {
		t.Error("空密码应该被拒绝")
	}
	t.Setenv("VPN_TEST_DENY_ELEVATION", "1")
	err := app.Connect("tom", "pw", modeGlobal, true)
	if err == nil || !strings.Contains(err.Error(), "管理员权限") {
		t.Errorf("用户拒绝提权时应该给出明确提示，实际 %v", err)
	}
	if app.state != stIdle {
		t.Errorf("失败后应该回到未连接状态，实际 %s", app.state)
	}
	if _, statErr := os.Stat(filepath.Join(app.runDir, fileConfig)); statErr == nil {
		t.Error("连接失败后不应该留下含密码的配置文件")
	}
	if _, statErr := os.Stat(app.settingsPath()); statErr == nil {
		t.Error("连接失败时不应该保存账号")
	}
}

func TestSettingsRoundTrip(t *testing.T) {
	app := newTestApp(t)
	app.saveLogin(testProfile, "tom", "s3cret", modeSplit, true)
	again, _ := newApp(testProfile, app.appDir, app.dataDir)
	if again.settings.Username != "tom" || again.settings.Mode != modeSplit || again.savedPassword() != "s3cret" {
		t.Errorf("设置没有正确保存: %+v", again.settings)
	}
	app.saveLogin(testProfile, "tom", "s3cret", modeGlobal, false)
	again, _ = newApp(testProfile, app.appDir, app.dataDir)
	if again.settings.PasswordEnc != "" || again.savedPassword() != "" {
		t.Error("没勾「记住密码」时不应该保存密码")
	}
	raw, _ := os.ReadFile(app.settingsPath())
	if strings.Contains(string(raw), "s3cret") {
		t.Error("没勾「记住密码」时文件里不应该出现密码")
	}
}

func TestProbeIgnoresNonPanelAnswers(t *testing.T) {
	// 一个假的「代理」：对任何请求都回 HTML。探测必须把它当作隧道不通，而不是登录成功。
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<html>captive portal</html>"))
	}))
	defer fake.Close()
	app := newTestApp(t)
	port := fake.Listener.Addr().(interface{ String() string }).String()
	var p int
	if _, err := fmtSscan(port[strings.LastIndex(port, ":")+1:], &p); err != nil {
		t.Fatal(err)
	}
	if res := app.probe("tom", "pw", p, 2*time.Second); res.Account != nil || res.Status != 0 {
		t.Errorf("非面板的回答不应该被当成成功: %+v", res)
	}
}

func fmtSscan(s string, p *int) (int, error) {
	return 1, json.Unmarshal([]byte(s), p)
}
