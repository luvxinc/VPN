package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestCleanHost(t *testing.T) {
	for in, want := range map[string]string{
		"vpn.example.com": "vpn.example.com", " HTTPS://VPN.Example.com/ ": "vpn.example.com", "8.8.8.8": "8.8.8.8", "a.b.co.uk.": "a.b.co.uk",
		"": "", "localhost": "", "192.168.1.5": "", "100.64.0.1": "", "127.0.0.1": "", "::1": "", "vpn_x.com": "", "a b.com": "",
		"vpn.example.com:443": "", "example.com/path": "", "1.2.3": "", "-a.com": "",
	} {
		got, err := cleanHost(in)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("cleanHost(%q) = %q, %v", in, got, err)
		}
	}
}

// fakeCloudflare 模拟 Cloudflare 的接口，只认 token「good」和域名 example.com。
type fakeCloudflare struct {
	mu     sync.Mutex
	recs   []cfRecord
	writes []string
	raw    string // 最近一次写请求的内容
}

func (f *fakeCloudflare) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(code int, v any) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]any{"success": code == 200, "result": v,
			"errors": []map[string]any{{"code": 9109, "message": "x"}}})
	}
	if r.Header.Get("Authorization") != "Bearer good" {
		reply(403, nil)
		return
	}
	switch {
	case r.URL.Path == "/zones":
		out := []map[string]string{}
		if r.URL.Query().Get("name") == "example.com" {
			out = append(out, map[string]string{"id": "z1", "name": "example.com"})
		}
		reply(200, out)
	case r.Method == "GET" && r.URL.Path == "/zones/z1/dns_records": // 故意不理会 name 条件，返回全部
		reply(200, f.recs)
	case r.Method == "POST" && r.URL.Path == "/zones/z1/dns_records":
		b, _ := io.ReadAll(r.Body)
		var rec cfRecord
		json.Unmarshal(b, &rec)
		rec.ID = fmt.Sprintf("new%d", len(f.recs))
		f.recs, f.writes, f.raw = append(f.recs, rec), append(f.writes, "POST "+rec.Name), string(b)
		reply(200, rec)
	case r.Method == "PATCH":
		b, _ := io.ReadAll(r.Body)
		id := filepath.Base(r.URL.Path)
		for i := range f.recs {
			if f.recs[i].ID == id {
				json.Unmarshal(b, &f.recs[i])
				f.writes, f.raw = append(f.writes, "PATCH "+f.recs[i].Name), string(b)
				reply(200, f.recs[i])
				return
			}
		}
		reply(404, nil)
	default:
		reply(400, nil)
	}
}

func startFakeCloudflare(t *testing.T, recs ...cfRecord) *fakeCloudflare {
	f := &fakeCloudflare{recs: recs}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Setenv("VPN_TEST_CLOUDFLARE_URL", srv.URL)
	return f
}

func TestCloudflarePlan(t *testing.T) {
	other := cfRecord{ID: "r0", Type: "A", Name: "erp.example.com", Content: "203.0.113.1", Proxied: true}
	vpn := func(typ, ip string, proxied bool) cfRecord {
		return cfRecord{ID: "r1", Type: typ, Name: "vpn.example.com", Content: ip, Proxied: proxied}
	}
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		recs   []cfRecord
		token  string
		host   string
		action string
		err    string
	}{
		{"没有就新建", nil, "good", "vpn.example.com", "create", ""},
		{"大小写不同也算同一条", []cfRecord{vpn("A", "203.0.113.8", false)}, "good", "VPN.example.com", "none", ""},
		{"IP 变了就改", []cfRecord{vpn("A", "203.0.113.7", false)}, "good", "vpn.example.com", "update", ""},
		{"开着代理的不碰", []cfRecord{vpn("A", "203.0.113.7", true)}, "good", "vpn.example.com", "", "代理"},
		{"CNAME 不碰", []cfRecord{vpn("CNAME", "x.com", false)}, "good", "vpn.example.com", "", "CNAME"},
		{"多条 A 不碰", []cfRecord{vpn("A", "1.1.1.1", false), {ID: "r2", Type: "A", Name: "vpn.example.com", Content: "2.2.2.2"}}, "good", "vpn.example.com", "", "好几条"},
		{"TXT 不影响", []cfRecord{vpn("TXT", "abc", false)}, "good", "vpn.example.com", "create", ""},
		{"Token 不对", nil, "bad", "vpn.example.com", "", "权限"},
		{"没填 Token", nil, "", "vpn.example.com", "", "请先填写"},
		{"别的域名", nil, "good", "vpn.other.com", "", "看不到"},
		{"多级子域名", nil, "good", "a.b.example.com", "create", ""},
	} {
		f := startFakeCloudflare(t, append([]cfRecord{other}, c.recs...)...)
		p, err := cfMakePlan(ctx, c.token, c.host, "203.0.113.8")
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: 错误不对: %v", c.name, err)
			}
		} else if err != nil || p.Action != c.action || p.Zone != "example.com" {
			t.Errorf("%s: %+v %v", c.name, p, err)
		}
		if len(f.writes) != 0 {
			t.Errorf("%s: 检查阶段不应该改动任何东西: %v", c.name, f.writes)
		}
	}
}

// 公网 IP 变化：先新建记录，之后跟着改；别的记录一条都不能动。
func TestNetWatchFollowsIP(t *testing.T) {
	other := cfRecord{ID: "r0", Type: "A", Name: "erp.example.com", Content: "203.0.113.1", Proxied: true}
	f := startFakeCloudflare(t, other)
	dir := t.TempDir()
	if _, err := runInit(initOptions{Dir: dir, Host: "vpn.example.com", PublicPort: 443, SNI: "www.bing.com", AdminUser: "admin", BasePort: 28080}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := loadConfig(dir)
	cfg.CloudflareToken, cfg.CloudflareAuto = "good", true
	n := &NetWatch{}
	step := func(ip string) cfStatus {
		t.Setenv("VPN_TEST_PUBLIC_IP", ip)
		n.check(context.Background(), dir, cfg, nil)
		return n.Cloudflare(cfg)
	}
	if st := step("203.0.113.8"); st.State != "ok" || st.DNSIP != "203.0.113.8" || st.CheckedAt == "" {
		t.Fatalf("状态不对: %+v", st)
	}
	if !strings.Contains(f.raw, `"proxied":false`) {
		t.Errorf("新建的记录必须关掉代理: %s", f.raw)
	}
	step("203.0.113.8")
	if len(f.writes) != 1 {
		t.Errorf("IP 没变时不应该再写: %v", f.writes)
	}
	step("203.0.113.9")
	if f.raw != `{"content":"203.0.113.9"}` || len(f.writes) != 2 || f.recs[1].Content != "203.0.113.9" {
		t.Errorf("IP 变了应该只改 content: %s %v", f.raw, f.writes)
	}
	if f.recs[0] != other || len(f.recs) != 2 {
		t.Errorf("动了别的记录: %+v", f.recs)
	}
	y := string(mustRead(t, hyPath(dir)))
	if !strings.Contains(y, `cidr("203.0.113.8/32")`) || !strings.Contains(y, `cidr("203.0.113.9/32")`) {
		t.Error("自己的公网 IP 没有加进拒绝规则")
	}
	cfg.CloudflareToken = "bad"
	if st := step("203.0.113.10"); st.State != "error" || st.Message == "" {
		t.Errorf("出错时应该告诉用户: %+v", st)
	}
	cfg.CloudflareAuto = false
	if st := n.Cloudflare(cfg); st.State != "off" || st.Message != "" {
		t.Errorf("关闭后状态不对: %+v", st)
	}
}

func TestFirstRunSetup(t *testing.T) {
	startFakeCloudflare(t)
	t.Setenv("VPN_TEST_PUBLIC_IP", "203.0.113.8")
	dir := t.TempDir()
	if pass, err := runInit(initOptions{Dir: dir, PublicPort: 443, SNI: "www.bing.com", AdminUser: "admin", BasePort: 28080}); err != nil || pass != "" {
		t.Fatal(pass, err)
	}
	cfg, _ := loadConfig(dir)
	if !cfg.needsSetup() || cfg.AdminListen != "127.0.0.1:28080" {
		t.Fatalf("首次启动时应该等待设置，并且只听本机: %+v", cfg)
	}
	store, _ := openStore(usersPath(dir))
	sess, _ := openSessions(sessPath(dir))
	reloaded := make(chan struct{}, 9)
	newPanel := func() *Admin {
		c, _ := loadConfig(dir)
		a := newAdmin(dir, c, store, newEngine(dir, store, sess, newHyClient("http://127.0.0.1:1", "")))
		a.reload = func() { reloaded <- struct{}{} }
		return a
	}
	a := newPanel()
	call := func(method, path, body, remote, host string, cookie *http.Cookie, header bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr, req.Host = remote, host
		if header {
			req.Header.Set("X-VPN", "1")
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		return rec
	}
	const me, local = "127.0.0.1:5555", "127.0.0.1:28080"
	good := `{"username":"boss","password":"12345678","public_host":"vpn.example.com","public_port":8443,"lan_access":false,"cloudflare":{"token":"good","auto":true}}`

	if rec := call("POST", "/api/login", `{"username":"admin","password":""}`, me, local, nil, true); rec.Code != 401 {
		t.Errorf("没设置之前不能登录: %d", rec.Code)
	}
	for _, c := range []struct {
		name, remote, host string
		header             bool
	}{{"局域网里的别人", "192.168.1.50:5", local, true}, {"DNS 重绑定的网页", me, "evil.com:28080", true}, {"跨站表单", me, local, false}} {
		if rec := call("POST", "/api/setup", good, c.remote, c.host, nil, c.header); rec.Code != 403 {
			t.Errorf("%s 不应该能完成首次设置: %d", c.name, rec.Code)
		}
	}
	if rec := call("GET", "/api/setup", "", "192.168.1.50:5", local, nil, true); !strings.Contains(rec.Body.String(), `"local":false`) || !strings.Contains(rec.Body.String(), `"network":null`) {
		t.Errorf("不该把网络信息告诉别人: %s", rec.Body)
	}
	if rec := call("POST", "/api/cloudflare/check", `{"host":"vpn.example.com","token":"good"}`, me, local, nil, true); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"action":"create"`) {
		t.Errorf("首次设置时应该能检查 Cloudflare: %d %s", rec.Code, rec.Body)
	}
	for _, bad := range []string{
		strings.Replace(good, "12345678", "123", 1), strings.Replace(good, "vpn.example.com", "192.168.1.5", 1),
		strings.Replace(good, "vpn.example.com", "8.8.8.8", 1), strings.Replace(good, `"token":"good"`, `"token":""`, 1),
		strings.Replace(good, "8443", "0", 1), strings.Replace(good, "boss", "a b", 1), `{"username":"a","password":"12345678"}`,
	} {
		if rec := call("POST", "/api/setup", bad, me, local, nil, true); rec.Code != 400 {
			t.Errorf("应该拒绝 %s: %d", bad, rec.Code)
		}
	}
	if c, _ := loadConfig(dir); !c.needsSetup() {
		t.Fatal("失败的设置不应该留下痕迹")
	}
	if rec := call("POST", "/api/setup", good, me, local, nil, true); rec.Code != 200 {
		t.Fatalf("首次设置失败: %d %s", rec.Code, rec.Body)
	}
	<-reloaded
	a = newPanel()
	if rec := call("POST", "/api/setup", good, me, local, nil, true); rec.Code != 403 {
		t.Errorf("设置过之后不能再来一次: %d", rec.Code)
	}
	if rec := call("POST", "/api/cloudflare/check", `{"host":"vpn.example.com"}`, me, local, nil, true); rec.Code != 401 {
		t.Errorf("设置过之后检查要先登录: %d", rec.Code)
	}
	rec := call("POST", "/api/login", `{"username":"boss","password":"12345678"}`, me, local, nil, true)
	if rec.Code != 200 {
		t.Fatalf("登录失败: %s", rec.Body)
	}
	ck := rec.Result().Cookies()[0]
	if c := a.cfg; c.PublicPort != 8443 || c.ListenPort != 8443 || c.PublicHost != "vpn.example.com" || c.AdminListen != "127.0.0.1:28080" {
		t.Errorf("设置没有保存对: %+v", c)
	}

	// 设置页：绝不能把 Token 发回浏览器
	for _, p := range []string{"/api/settings", "/api/state"} {
		if rec := call("GET", p, "", me, local, ck, true); rec.Code != 200 || strings.Contains(rec.Body.String(), "good") {
			t.Errorf("%s 泄露了 Token 或者出错: %d %s", p, rec.Code, rec.Body)
		}
	}
	if rec := call("GET", "/api/settings", "", me, local, nil, true); rec.Code != 401 {
		t.Errorf("没登录不能看设置: %d", rec.Code)
	}
	if rec := call("POST", "/api/settings", `{"public_port":8443}`, me, local, ck, true); !strings.Contains(rec.Body.String(), `"restarting":false`) {
		t.Errorf("没有变化时不应该重启: %s", rec.Body)
	}
	if rec := call("POST", "/api/settings", `{"lan_access":true,"cloudflare":{"clear_token":true}}`, me, local, ck, true); !strings.Contains(rec.Body.String(), `"restarting":true`) {
		t.Errorf("修改设置失败: %s", rec.Body)
	}
	<-reloaded
	if c, _ := loadConfig(dir); c.AdminListen != ":28080" || c.CloudflareToken != "" || c.CloudflareAuto || c.PublicHost != "vpn.example.com" {
		t.Errorf("修改后的设置不对: %+v", c)
	}
}

func TestPublishClient(t *testing.T) {
	base, out := t.TempDir(), filepath.Join(t.TempDir(), "client")
	put := func(name, s string) {
		p := filepath.Join(base, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(s), 0o644)
	}
	put("release.json", `{"version":"9.0.0","released":"2027-01-01","notes":["n"],"exe":"A.exe","folder":"我的 VPN","package":"P.zip"}`)
	put("files/A.exe", "exe")
	put("files/rules/使用说明.txt", "说明")
	if ch, err := publishClient(base, out, []byte(`{"host":"a"}`)); !ch || err != nil {
		t.Fatal(ch, err)
	}
	if ch, _ := publishClient(base, out, []byte(`{"host":"a"}`)); ch {
		t.Error("没有变化时不应该重新生成")
	}
	if ch, _ := publishClient(base, out, []byte(`{"host":"b"}`)); !ch {
		t.Error("连接信息变了应该重新生成")
	}
	put("files/A.exe", "exe2")
	if ch, _ := publishClient(base, out, []byte(`{"host":"b"}`)); !ch {
		t.Error("程序文件变了应该重新生成")
	}
	z, err := zip.OpenReader(filepath.Join(out, "P.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	got := map[string]string{}
	for _, f := range z.File {
		r, _ := f.Open()
		b, _ := io.ReadAll(r)
		got[f.Name] = string(b)
		if strings.Contains(f.Name, "使用说明") && f.Flags&0x800 == 0 {
			t.Error("中文文件名没有 UTF-8 标记，Windows 上会乱码")
		}
	}
	if len(got) != 3 || got["我的 VPN/profile.json"] != `{"host":"b"}` || got["我的 VPN/A.exe"] != "exe2" {
		t.Errorf("压缩包内容不对: %v", got)
	}
	var r Release
	json.Unmarshal(mustRead(t, filepath.Join(out, "latest.json")), &r)
	if r.Version != "9.0.0" || len(r.Files) != 3 || r.Size == 0 || r.Exe != "A.exe" {
		t.Errorf("清单不对: %+v", r)
	}
}

func TestParseRoutePrint(t *testing.T) {
	out := "IPv4 路由表\r\n活动路由:\r\n网络目标        网络掩码          网关       接口   跃点数\r\n" +
		"          0.0.0.0          0.0.0.0      192.168.1.1     192.168.1.10     25\r\n" +
		"        127.0.0.0        255.0.0.0            在链路上         127.0.0.1    331\r\n"
	if got := parseRoutePrint(out); got != "192.168.1.1" {
		t.Errorf("网关解析不对: %q", got)
	}
	if got := parseRoutePrint("  0.0.0.0  0.0.0.0  On-link  10.0.0.5  5\r\n"); got != "" {
		t.Errorf("没有网关时应该为空: %q", got)
	}
}

func TestConnectAddress(t *testing.T) {
	p := &ClientProfile{Host: "vpn.example.com", Port: 443, SNI: "www.bing.com", PinSHA256: "OJOwn6v95pgQGgkvfJhJB9cAFGj/CCH9c8XVRiG0jcU=", MeURL: "http://vpn.internal:28083/api/me"}
	if got := connectAddress(p); got != "vpn.example.com#OJOwn6v95pgQGgkvfJhJB9cAFGj_CCH9c8XVRiG0jcU" {
		t.Errorf("地址不对: %s", got)
	}
	p.Port, p.SNI, p.MeURL = 8443, "www.apple.com", "http://vpn.internal:39083/api/me"
	if got := connectAddress(p); got != "vpn.example.com:8443#OJOwn6v95pgQGgkvfJhJB9cAFGj_CCH9c8XVRiG0jcU&sni=www.apple.com&api=39083" {
		t.Errorf("地址不对: %s", got)
	}
}

func TestPublishGenericClient(t *testing.T) {
	base, out := t.TempDir(), filepath.Join(t.TempDir(), "client")
	os.MkdirAll(filepath.Join(base, "files"), 0o755)
	os.WriteFile(filepath.Join(base, "release.json"), []byte(`{"version":"9.0.0","exe":"A.exe","folder":"VPN","package":"P.zip"}`), 0o644)
	os.WriteFile(filepath.Join(base, "files", "A.exe"), []byte("exe"), 0o644)
	if _, err := publishClient(base, out, nil); err != nil {
		t.Fatal(err)
	}
	z, err := zip.OpenReader(filepath.Join(out, "P.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	if len(z.File) != 1 || z.File[0].Name != "VPN/A.exe" {
		t.Errorf("通用版里不应该有连接信息: %v", z.File)
	}
}
