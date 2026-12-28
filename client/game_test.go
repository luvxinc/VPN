package main

import (
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 测试程序自己改名成 Wow.exe 再启动，就是一个假的游戏进程。
func TestMain(m *testing.M) {
	if strings.HasSuffix(os.Args[0], ".exe") {
		time.Sleep(time.Minute)
		return
	}
	os.Exit(m.Run())
}

func startFake(t *testing.T, name string) *exec.Cmd {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("VPN_TEST_GAME_DIR", dir)
	return startFakeIn(t, dir, name)
}

func startFakeIn(t *testing.T, dir, name string) *exec.Cmd {
	t.Helper()
	self, _ := os.Executable()
	path := filepath.Join(dir, name)
	in, _ := os.Open(self)
	defer in.Close()
	out, _ := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o755)
	io.Copy(out, in)
	out.Close()
	cmd := exec.Command(path)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	go func() { cmd.Wait(); close(gone) }()
	t.Cleanup(func() { cmd.Process.Kill(); <-gone })
	return cmd
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 250; i++ {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("没有等到：" + what)
}

func TestIsGame(t *testing.T) {
	for _, n := range []string{"Wow.exe", "wow.exe", "WowForever.exe", "WowClassic.exe", "WowClassicT.exe", "WowClassicB-ARM64.exe", "WowT.exe", "WowB.exe",
		"Wow-64.exe", "Wow-ARM64.exe", "WowVoiceProxy.exe", "World of Warcraft Launcher.exe", "World of Warcraft.exe",
		"Battle.net.exe", "Battle.net Launcher.exe", "battle.net helper.exe"} {
		if !isGame(n) {
			t.Errorf("应该认出 %s", n)
		}
	}
	for _, n := range []string{"wow64_helper.exe", "WowUp.exe", "WowUp-CF.exe", "wowreg32.exe", "Battle.net-Setup.exe", "Agent.exe", "BattleXnet.exe", "chrome.exe", "powwow.exe", "Wow.exe.txt", "WowMatrix.exe", ""} {
		if isGame(n) {
			t.Errorf("不该把 %q 当成游戏", n)
		}
	}
}

// VPN 断开的三种情形都要关闭游戏；没有真正连上过（没有 guard 文件）就不许动。
func TestGameClosedWhenVPNDrops(t *testing.T) {
	for _, c := range []struct {
		name, script, trigger string
		guard, closes         bool
	}{
		{"sing-box 意外退出", "sleep 0.5; exit 3", "", true, true},
		{"用户断开", "sleep 60", fileStop, true, true},
		{"隧道不通", "sleep 60", fileLost, true, true},
		{"没连上过，登录失败", "sleep 60", fileStop, false, false},
		{"没连上过，核心崩溃", "sleep 0.3; exit 3", "", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			game := startFake(t, "Wow.exe")
			bnet := startFakeIn(t, filepath.Dir(game.Path), "Battle.net.exe")
			other := startFakeIn(t, filepath.Dir(game.Path), "WowUp.exe") // 名字相近的别的程序
			waitUntil(t, "假战网出现", func() bool { return len(gameProcesses()) == 2 })
			o := fakeCoreOptions(t, c.script)
			if c.guard {
				os.WriteFile(filepath.Join(o.RunDir, fileGuard), nil, 0o644)
			}
			done := runCoreAsync(o)
			waitRunning(t, o.RunDir)
			if c.trigger != "" {
				os.WriteFile(filepath.Join(o.RunDir, c.trigger), nil, 0o644)
			}
			if c.trigger == fileLost {
				waitUntil(t, "状态里记下关闭了游戏", func() bool { st, _ := readStatus(o.RunDir); return st.Closed == 2 })
				if st, _ := readStatus(o.RunDir); st.State != "running" {
					t.Error("隧道不通时应该继续等重连，不该退出")
				}
				os.WriteFile(filepath.Join(o.RunDir, fileStop), nil, 0o644)
			}
			waitExit(t, done)
			if processAlive(game.Process.Pid) == c.closes || processAlive(bnet.Process.Pid) == c.closes {
				t.Errorf("游戏和战网的结局不对，应该关闭=%v", c.closes)
			}
			if st, _ := readStatus(o.RunDir); (st.Closed == 2) != c.closes {
				t.Errorf("状态不对: %+v", st)
			}
			if !processAlive(other.Process.Pid) {
				t.Error("误关了别的程序")
			}
		})
	}
}

func TestAskBeforeClosingGame(t *testing.T) {
	app := newTestApp(t)
	call := func(path, body string) string {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Host = "127.0.0.1:1"
		req.Header.Set("X-Token", app.token)
		rec := httptest.NewRecorder()
		app.Handler(1).ServeHTTP(rec, req)
		return rec.Body.String()
	}
	startFake(t, "Wow.exe")
	waitUntil(t, "假游戏出现", gameRunning)
	if r := call("/api/disconnect", "{}"); strings.Contains(r, "game_running") {
		t.Error("没连上时不用问")
	}
	app.setState(stConnected, "")
	for _, p := range []string{"/api/disconnect", "/api/quit"} {
		if r := call(p, "{}"); !strings.Contains(r, `"game_running":true`) || app.state != stConnected {
			t.Errorf("%s 应该先问用户，而且不能断开: %s", p, r)
		}
	}
	if r := call("/api/disconnect", `{"close_game":true}`); strings.Contains(r, "game_running") || app.state != stIdle {
		t.Errorf("用户同意后应该断开: %s", r)
	}
}

func TestServerAddress(t *testing.T) {
	pin := "OJOwn6v95pgQGgkvfJhJB9cAFGj_CCH9c8XVRiG0jcU"
	for in, want := range map[string]string{
		"vpn.example.com#" + pin:             "vpn.example.com#" + pin,
		" VPN.Example.com:443#" + pin + "\n": "vpn.example.com#" + pin,
		"用户名：tom\n服务器地址：1.2.3.4:8443#" + pin + "（客户端问你的时候才需要填）": "1.2.3.4:8443#" + pin,
		"a.b.co#" + pin + "&sni=www.apple.com&api=39083":        "a.b.co#" + pin + "&sni=www.apple.com&api=39083",
	} {
		p, err := parseAddress(in)
		if err != nil || p.address() != want {
			t.Errorf("%q → %v %v", in, p.address(), err)
		}
	}
	p, _ := parseAddress("vpn.example.com#" + pin)
	if p.PinSHA256 != "OJOwn6v95pgQGgkvfJhJB9cAFGj/CCH9c8XVRiG0jcU=" || p.Port != 443 || p.SNI != defaultSNI || p.MeURL != "http://vpn.internal:28083/api/me" {
		t.Errorf("解析结果不对: %+v", p)
	}
	for in, want := range map[string]string{
		"": "校验码", "vpn.example.com": "校验码", "vpn.example.com:443": "校验码", "vpn.example.com#abc": "不完整", "vpn.example.com#" + pin + "x": "不完整",
		"vpn#" + pin: "不是有效", "1.2.3#" + pin: "不是有效", "vpn.example.com:99999#" + pin: "端口", "vpn.example.com:0#" + pin: "端口",
	} {
		if p, err := parseAddress(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q 应该报「%s」，实际 %+v %v", in, want, p, err)
		}
	}
}

func TestChangeServer(t *testing.T) {
	other := "vpn.other.com#" + strings.Repeat("B", 42) + "A"
	dir := t.TempDir()
	open := func(built *Profile) *App {
		a, err := newApp(built, dir, filepath.Join(dir, "data"))
		if err != nil {
			t.Fatal(err)
		}
		return a
	}

	// 通用版：没有服务器，先填地址
	a := open(nil)
	if err := a.Connect("tom", "pw", modeGlobal, false); err == nil || !strings.Contains(err.Error(), "服务器地址") {
		t.Errorf("没有服务器时应该提示先填: %v", err)
	}
	if a.SetServer(" ") == nil || a.SetServer("vpn.other.com") == nil {
		t.Error("空的和不完整的地址都应该拒绝")
	}
	if err := a.SetServer(other); err != nil {
		t.Fatal(err)
	}
	if a = open(nil); a.profile.address() != other {
		t.Error("重新打开后应该记得服务器")
	}

	// 自带服务器的客户端：不受通用版里填过的地址影响
	a = open(testProfile)
	if a.profile != testProfile {
		t.Error("应该用自带的服务器")
	}
	a.saveLogin(testProfile, "tom", "s3cret", modeGlobal, true)
	if a.savedPassword() != "s3cret" {
		t.Error("应该记得密码")
	}
	if err := a.SetServer(other); err != nil {
		t.Fatal(err)
	}
	if a.savedPassword() != "" || a.hasSavedPassword() {
		t.Error("绝不能把这台服务器的密码发给另一台")
	}
	if a = open(testProfile); a.profile.address() != other || a.savedPassword() != "" {
		t.Error("重新打开后应该还是用户填的服务器，而且不带别家的密码")
	}
	if err := a.SetServer(""); err != nil || a.profile != a.builtIn || a.savedPassword() != "s3cret" {
		t.Errorf("清空后应该回到自带的服务器: %v", err)
	}

	a.setState(stConnected, "")
	if a.SetServer(other) == nil {
		t.Error("连着的时候不能换服务器")
	}
}
