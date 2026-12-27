package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHy 模拟 Hysteria 的 Traffic Stats API。
type fakeHy struct {
	mu      sync.Mutex
	secret  string
	traffic map[string]hyTraffic
	online  map[string]int
	kicked  []string
	srv     *httptest.Server
}

func newFakeHy(t *testing.T) *fakeHy {
	f := &fakeHy{secret: "s3cret", traffic: map[string]hyTraffic{}, online: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != f.secret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/traffic":
			json.NewEncoder(w).Encode(f.traffic)
			if r.URL.Query().Get("clear") == "1" {
				f.traffic = map[string]hyTraffic{}
			}
		case "/online":
			json.NewEncoder(w).Encode(f.online)
		case "/kick":
			var names []string
			json.NewDecoder(r.Body).Decode(&names)
			f.kicked = append(f.kicked, names...)
			for _, n := range names {
				delete(f.online, n)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeHy) client() *hyClient { return newHyClient(f.srv.URL, f.secret) }

func newTestStore(t *testing.T) *Store {
	s, err := openStore(filepath.Join(t.TempDir(), "users.json"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newTestSessions(t *testing.T) *Sessions {
	s, err := openSessions(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustCreate(t *testing.T, s *Store, u User) {
	t.Helper()
	if u.Password == "" {
		u.Password = "pass1234"
	}
	if err := s.Create(u); err != nil {
		t.Fatalf("创建 %s 失败: %v", u.Username, err)
	}
}

func TestDenyReason(t *testing.T) {
	now := time.Date(2026, 11, 26, 15, 0, 0, 0, time.Local)
	cases := []struct {
		name string
		u    User
		want string
	}{
		{"正常", User{Enabled: true}, ""},
		{"停用", User{Enabled: false}, denyDisabled},
		{"今天到期当天仍可用", User{Enabled: true, ExpiresAt: "2026-11-26"}, ""},
		{"昨天到期", User{Enabled: true, ExpiresAt: "2026-11-25"}, denyExpired},
		{"明天到期", User{Enabled: true, ExpiresAt: "2026-11-27"}, ""},
		{"流量未用完", User{Enabled: true, QuotaBytes: 100, UsedUp: 40, UsedDown: 59}, ""},
		{"流量刚好用完", User{Enabled: true, QuotaBytes: 100, UsedUp: 40, UsedDown: 60}, denyQuota},
		{"不限流量", User{Enabled: true, QuotaBytes: 0, UsedDown: 1 << 40}, ""},
		{"停用优先于过期", User{Enabled: false, ExpiresAt: "2020-01-01"}, denyDisabled},
	}
	for _, c := range cases {
		if got := c.u.DenyReason(now); got != c.want {
			t.Errorf("%s: 得到 %q，期望 %q", c.name, got, c.want)
		}
	}
	// 到期日的最后一秒可用，下一秒不可用
	u := User{Enabled: true, ExpiresAt: "2026-11-26"}
	if u.DenyReason(time.Date(2026, 11, 26, 23, 59, 59, 0, time.Local)) != "" {
		t.Error("到期日 23:59:59 应该仍可用")
	}
	if u.DenyReason(time.Date(2026, 11, 27, 0, 0, 0, 0, time.Local)) != denyExpired {
		t.Error("到期日次日 00:00:00 应该已过期")
	}
}

func TestSplitAuth(t *testing.T) {
	cases := []struct {
		in, user, pass string
		ok             bool
	}{
		{"tom:secret", "tom", "secret", true},
		{"tom:se:cr:et", "tom", "se:cr:et", true},
		{"tom", "", "", false},
		{":secret", "", "", false},
		{"tom:", "", "", false},
		{"", "", "", false},
	}
	for _, c := range cases {
		u, p, ok := splitAuth(c.in)
		if u != c.user || p != c.pass || ok != c.ok {
			t.Errorf("splitAuth(%q) = %q,%q,%v", c.in, u, p, ok)
		}
	}
}

func TestStoreValidationAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.json")
	s, _ := openStore(path)
	for _, bad := range []string{"", "has space", "a:b", "中文", strings.Repeat("x", 33)} {
		if err := s.Create(User{Username: bad, Password: "pass1234", Enabled: true}); err == nil {
			t.Errorf("用户名 %q 应该被拒绝", bad)
		}
	}
	for _, bad := range []string{"", "abc", "has space", "tab\tx"} {
		if err := s.Create(User{Username: "u", Password: bad, Enabled: true}); err == nil {
			t.Errorf("密码 %q 应该被拒绝", bad)
		}
	}
	if err := s.Create(User{Username: "u", Password: "pass1234", ExpiresAt: "2026/01/01"}); err == nil {
		t.Error("错误的日期格式应该被拒绝")
	}
	mustCreate(t, s, User{Username: "tom", Password: "p:w:1234", Enabled: true, Note: "备注"})
	if err := s.Create(User{Username: "tom", Password: "pass1234"}); err == nil {
		t.Error("重复用户名应该被拒绝")
	}
	s.AddTraffic("tom", 10, 20, time.Now())
	s.AddTraffic("ghost", 99, 99, time.Now()) // 未知用户不应该导致崩溃或被创建
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}

	s2, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	u, ok := s2.Get("tom")
	if !ok || u.Password != "p:w:1234" || u.UsedUp != 10 || u.UsedDown != 20 || u.Note != "备注" {
		t.Errorf("重新加载后数据不对: %+v", u)
	}
	if _, ok := s2.Get("ghost"); ok {
		t.Error("未知用户不应该被创建")
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("users.json 权限应为 0600，实际 %v", fi.Mode().Perm())
	}
}

func TestAuthenticate(t *testing.T) {
	s := newTestStore(t)
	mustCreate(t, s, User{Username: "ok", Enabled: true})
	mustCreate(t, s, User{Username: "off", Enabled: false})
	mustCreate(t, s, User{Username: "old", Enabled: true, ExpiresAt: "2020-01-01"})
	now := time.Now()
	check := func(user, pass string, wantOK bool, wantReason string) {
		t.Helper()
		ok, reason := s.Authenticate(user, pass, now)
		if ok != wantOK || reason != wantReason {
			t.Errorf("Authenticate(%s) = %v,%q，期望 %v,%q", user, ok, reason, wantOK, wantReason)
		}
	}
	check("ok", "pass1234", true, "")
	check("ok", "wrong", false, "credentials")
	check("nobody", "pass1234", false, "credentials")
	check("off", "pass1234", false, denyDisabled)
	check("old", "pass1234", false, denyExpired)
	check("off", "wrong", false, "credentials") // 密码错时不泄露账号状态
}

func TestPollAccountsTrafficAndKicks(t *testing.T) {
	hy := newFakeHy(t)
	s := newTestStore(t)
	mustCreate(t, s, User{Username: "good", Enabled: true})
	mustCreate(t, s, User{Username: "off", Enabled: false})
	mustCreate(t, s, User{Username: "capped", Enabled: true, QuotaBytes: 1000})
	e := newEngine(t.TempDir(), s, newTestSessions(t), hy.client())

	hy.traffic = map[string]hyTraffic{"good": {Tx: 100, Rx: 900}, "capped": {Tx: 400, Rx: 700}}
	hy.online = map[string]int{"good": 2, "off": 1, "capped": 1, "deleted": 1}
	e.Poll()

	if u, _ := s.Get("good"); u.UsedUp != 100 || u.UsedDown != 900 {
		t.Errorf("good 的流量记错了: up=%d down=%d", u.UsedUp, u.UsedDown)
	}
	sort.Strings(hy.kicked)
	if got := strings.Join(hy.kicked, ","); got != "capped,deleted,off" {
		t.Errorf("应该踢掉 capped,deleted,off，实际 %q", got)
	}
	online, ok, _ := e.Online()
	if !ok || online["good"] != 2 {
		t.Errorf("在线状态不对: ok=%v %v", ok, online)
	}

	// 第二轮：Hysteria 已清零，不应重复计流量，也不应再踢 good
	hy.kicked = nil
	e.Poll()
	if u, _ := s.Get("good"); u.Used() != 1000 {
		t.Errorf("流量被重复累加: %d", u.Used())
	}
	if len(hy.kicked) != 0 {
		t.Errorf("不应该再踢人: %v", hy.kicked)
	}
}

func TestPollSurvivesHysteriaDown(t *testing.T) {
	s := newTestStore(t)
	mustCreate(t, s, User{Username: "good", Enabled: true})
	e := newEngine(t.TempDir(), s, newTestSessions(t), newHyClient("http://127.0.0.1:1", "x"))
	e.Poll() // 不能崩
	if _, ok, errText := e.Online(); ok || errText != "" {
		t.Error("刚启动时连不上，应该算「正在启动」，不报错")
	}
	e.started = time.Now().Add(-startupGrace - time.Second)
	e.Poll()
	if _, ok, errText := e.Online(); ok || errText == "" {
		t.Error("Hysteria 不通时应该报告不健康")
	}
}

func postAuth(t *testing.T, e *Engine, auth string) bool {
	t.Helper()
	return postAuthFrom(t, e, "1.2.3.4:5", auth) != ""
}

// postAuthFrom 返回认证通过后发给 Hysteria 的连接 ID，被拒绝时返回空。
func postAuthFrom(t *testing.T, e *Engine, addr, auth string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"addr": addr, "auth": auth, "tx": 0})
	rec := httptest.NewRecorder()
	e.handleAuth(rec, httptest.NewRequest("POST", "/auth", bytes.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("认证回调必须返回 200，实际 %d", rec.Code)
	}
	var out struct {
		OK bool
		ID string
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out.OK && out.ID == "" {
		t.Fatal("认证通过时必须返回用户 ID")
	}
	if !out.OK {
		return ""
	}
	return out.ID
}

func TestSessionsPerDevice(t *testing.T) {
	hy := newFakeHy(t)
	s := newTestStore(t)
	mustCreate(t, s, User{Username: "tom", Enabled: true, MaxDevices: 2})
	path := filepath.Join(t.TempDir(), "sessions.json")
	sess, _ := openSessions(path)
	e := newEngine(t.TempDir(), s, sess, hy.client())

	pc := postAuthFrom(t, e, "1.1.1.1:100", "tom:pass1234")
	nb := postAuthFrom(t, e, "2.2.2.2:200", "tom:pass1234")
	if pc == "" || nb == "" || pc == nb || userOf(pc) != "tom" {
		t.Fatalf("每个连接应该有自己的 ID: %q %q", pc, nb)
	}
	if n := len(sess.Devices("tom")); n != 0 {
		t.Errorf("Hysteria 还没确认在线时不应该显示: %d", n)
	}
	hy.online = map[string]int{pc: 1, nb: 1}
	hy.traffic = map[string]hyTraffic{pc: {Tx: 10, Rx: 100}, nb: {Tx: 1, Rx: 2}}
	e.Poll()
	devs := sess.Devices("tom")
	if len(devs) != 2 || devs[0].ID != pc || devs[0].IP != "1.1.1.1" || devs[0].Up != 10 || devs[0].Down != 100 || devs[0].Start.IsZero() {
		t.Fatalf("设备列表不对: %+v", devs)
	}
	if online, _, _ := e.Online(); online["tom"] != 2 {
		t.Errorf("在线数应该按用户合并: %v", online)
	}
	if u, _ := s.Get("tom"); u.Used() != 113 {
		t.Errorf("用户总流量应该是两台之和: %d", u.Used())
	}
	if postAuthFrom(t, e, "3.3.3.3:300", "tom:pass1234") != "" {
		t.Error("两台设备已达上限，第三台应该被拒绝")
	}

	// 面板重启：在线设备的 IP、开始时间和流量都还在
	sess, err := openSessions(path)
	if err != nil {
		t.Fatal(err)
	}
	e = newEngine(t.TempDir(), s, sess, hy.client())
	e.Poll()
	if again := sess.Devices("tom"); len(again) != 2 || !again[0].Start.Equal(devs[0].Start) || again[0].Down != 100 {
		t.Errorf("重启后设备信息丢了: %+v", again)
	}

	// 只让一台下线：另一台不受影响，被下线的那台暂时不能重连
	if n, err := e.TakeOffline("tom", pc); n != 1 || err != nil {
		t.Fatalf("下线失败: %d %v", n, err)
	}
	if len(hy.kicked) != 1 || hy.kicked[0] != pc || hy.online[nb] != 1 {
		t.Errorf("应该只踢 %s: %v", pc, hy.kicked)
	}
	if !sess.Devices("tom")[0].Kicking {
		t.Error("下线生效前应该标记为正在下线")
	}
	if postAuthFrom(t, e, "1.1.1.1:999", "tom:pass1234") != "" {
		t.Error("刚被下线的设备不应该马上连回来")
	}
	if sess.Blocked("tom", "1.1.1.1:999", time.Now().Add(kickBlock+time.Second)) {
		t.Error("限制到期后应该可以重连")
	}
	if sess.Blocked("other", "1.1.1.1:999", time.Now()) || sess.Blocked("tom", "2.2.2.2:1", time.Now()) {
		t.Error("不应该影响别的用户或别的设备")
	}

	// 断开后进历史，断开前最后一点流量也补得上
	hy.traffic = map[string]hyTraffic{}
	e.Poll()
	hy.traffic = map[string]hyTraffic{pc: {Rx: 5}}
	e.Poll()
	h := sess.History("tom", 10)
	if len(h) != 1 || h[0].ID != pc || h[0].End.IsZero() || h[0].Down != 105 {
		t.Errorf("连接历史不对: %+v", h)
	}
	if u, _ := s.Get("tom"); u.Used() != 118 {
		t.Errorf("迟到的流量也要算进总量: %d", u.Used())
	}
	if len(sess.Devices("tom")) != 1 {
		t.Error("剩下的那台应该还在线")
	}

	// 下线全部
	hy.kicked = nil
	if n, _ := e.TakeOffline("tom", ""); n != 1 || len(hy.kicked) != 1 || hy.kicked[0] != nb {
		t.Errorf("应该踢掉剩下的那台: %v", hy.kicked)
	}
	// 不在线时不能去踢：Hysteria 会记着，误伤下一次登录
	hy.kicked = nil
	if err := e.KickNow("tom"); err != nil || len(hy.kicked) != 0 {
		t.Errorf("没有设备在线时不应该调用踢人: %v %v", hy.kicked, err)
	}
}

func TestSessionsCleanup(t *testing.T) {
	sess := newTestSessions(t)
	now := time.Now()
	// 认证通过但从没真正连上：过一会儿清掉，不进历史
	sess.Begin("ghost", "1.1.1.1:1", now)
	sess.Observe(nil, nil, now.Add(time.Second))
	if len(sess.active) != 1 {
		t.Error("刚认证的连接不应该马上清掉")
	}
	sess.Observe(nil, nil, now.Add(sessionPending+time.Second))
	if len(sess.active) != 0 || len(sess.History("ghost", 10)) != 0 {
		t.Error("没连上的认证不应该留下记录")
	}
	// 历史有上限，超出时丢最旧的
	for i := 0; i < historyMax+20; i++ {
		id := sess.Begin("tom", "1.1.1.1:1", now)
		sess.Observe(nil, map[string]int{id: 1}, now)
		sess.Observe(nil, nil, now)
	}
	if n := len(sess.History("tom", 9999)); n != historyMax {
		t.Errorf("历史应该封顶在 %d，实际 %d", historyMax, n)
	}
	sess.Forget("tom")
	if len(sess.History("tom", 10)) != 0 {
		t.Error("删除用户后不应该留下历史")
	}
}

func TestHandleAuth(t *testing.T) {
	hy := newFakeHy(t)
	s := newTestStore(t)
	mustCreate(t, s, User{Username: "tom", Password: "a:b:c:d", Enabled: true})
	mustCreate(t, s, User{Username: "off", Enabled: false})
	mustCreate(t, s, User{Username: "one", Enabled: true, MaxDevices: 1})
	e := newEngine(t.TempDir(), s, newTestSessions(t), hy.client())

	if !postAuth(t, e, "tom:a:b:c:d") {
		t.Error("正确的用户名密码应该通过（密码里带冒号）")
	}
	for _, bad := range []string{"tom:wrong", "tom", "nobody:pass1234", "off:pass1234", ""} {
		if postAuth(t, e, bad) {
			t.Errorf("%q 不应该通过", bad)
		}
	}
	if !postAuth(t, e, "one:pass1234") {
		t.Error("设备数未达上限时应该通过")
	}
	hy.online["one"] = 1
	if postAuth(t, e, "one:pass1234") {
		t.Error("设备数已达上限时应该拒绝")
	}
}

func TestHandleMe(t *testing.T) {
	hy := newFakeHy(t)
	s := newTestStore(t)
	mustCreate(t, s, User{Username: "tom", Enabled: true, QuotaBytes: 5000, ExpiresAt: "2099-01-01"})
	mustCreate(t, s, User{Username: "off", Enabled: false})
	s.AddTraffic("tom", 100, 200, time.Now())
	e := newEngine(t.TempDir(), s, newTestSessions(t), hy.client())

	get := func(user, pass string) (int, map[string]any) {
		req := httptest.NewRequest("GET", "/api/me", nil)
		if user != "" {
			req.SetBasicAuth(user, pass)
		}
		rec := httptest.NewRecorder()
		e.handleMe(rec, req)
		var out map[string]any
		json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	code, out := get("tom", "pass1234")
	if code != 200 || out["used_bytes"].(float64) != 300 || out["quota_bytes"].(float64) != 5000 || out["expires_at"] != "2099-01-01" {
		t.Errorf("账号信息不对: %d %v", code, out)
	}
	if code, _ := get("", ""); code != 401 {
		t.Errorf("没带凭据应该 401，实际 %d", code)
	}
	if code, _ := get("tom", "wrong"); code != 401 {
		t.Errorf("密码错应该 401，实际 %d", code)
	}
	if code, out := get("off", "pass1234"); code != 403 || out["reason"] != denyDisabled {
		t.Errorf("停用账号应该 403 disabled，实际 %d %v", code, out)
	}
	// 连续输错密码会触发全局限流
	for i := 0; i < 40; i++ {
		get("tom", "wrong")
	}
	if code, _ := get("tom", "pass1234"); code != 429 {
		t.Errorf("失败过多后应该 429，实际 %d", code)
	}
}

// ── 管理面板 ─────────────────────────────────────────────────────────────────

type adminEnv struct {
	t      *testing.T
	hy     *fakeHy
	store  *Store
	eng    *Engine
	srv    *httptest.Server
	cookie *http.Cookie
}

func newAdminEnv(t *testing.T) *adminEnv {
	dir := t.TempDir()
	pass, err := runInit(initOptions{Dir: dir, Host: "203.0.113.9", PublicPort: 443, SNI: "www.bing.com", AdminUser: "admin", BasePort: 28080})
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := loadConfig(dir)
	hy := newFakeHy(t)
	store, _ := openStore(usersPath(dir))
	eng := newEngine(dir, store, newTestSessions(t), hy.client())
	env := &adminEnv{t: t, hy: hy, store: store, eng: eng}
	env.srv = httptest.NewServer(newAdmin(dir, cfg, store, eng).Handler())
	t.Cleanup(env.srv.Close)

	code, _ := env.call("POST", "/api/login", map[string]string{"username": "admin", "password": "nope"})
	if code != 401 {
		t.Fatalf("错误密码登录应该 401，实际 %d", code)
	}
	res := env.raw("POST", "/api/login", map[string]string{"username": "admin", "password": pass}, true)
	if res.StatusCode != 200 {
		t.Fatalf("登录失败: %d", res.StatusCode)
	}
	for _, c := range res.Cookies() {
		if c.Name == sessionCookie {
			env.cookie = c
		}
	}
	if env.cookie == nil || !env.cookie.HttpOnly {
		t.Fatal("登录后应该下发 HttpOnly 的会话 cookie")
	}
	return env
}

func (e *adminEnv) raw(method, path string, body any, header bool) *http.Response {
	e.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rd)
	if header {
		req.Header.Set("X-VPN", "1")
	}
	if e.cookie != nil {
		req.AddCookie(e.cookie)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func (e *adminEnv) call(method, path string, body any) (int, map[string]any) {
	e.t.Helper()
	res := e.raw(method, path, body, true)
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func TestAdminRequiresLoginAndHeader(t *testing.T) {
	env := newAdminEnv(t)
	saved := env.cookie
	env.cookie = nil
	if code, _ := env.call("GET", "/api/state", nil); code != 401 {
		t.Errorf("未登录访问应该 401，实际 %d", code)
	}
	if code, _ := env.call("POST", "/api/users", map[string]any{"username": "x"}); code != 401 {
		t.Errorf("未登录创建用户应该 401，实际 %d", code)
	}
	env.cookie = saved
	// 已登录但没带自定义头（模拟跨站表单提交）必须被拒绝
	res := env.raw("POST", "/api/users", map[string]any{"username": "csrf"}, false)
	if res.StatusCode != 403 {
		t.Errorf("没带 X-VPN 头应该 403，实际 %d", res.StatusCode)
	}
	if _, ok := env.store.Get("csrf"); ok {
		t.Error("CSRF 请求不应该创建出用户")
	}
}

func TestAdminUserLifecycle(t *testing.T) {
	env := newAdminEnv(t)

	// 不填密码时自动生成
	if code, out := env.call("POST", "/api/users", map[string]any{"username": "tom", "note": "小王", "quota_gb": 1.5, "max_devices": 2, "expires_at": "2099-12-31"}); code != 200 {
		t.Fatalf("创建失败: %d %v", code, out)
	}
	u, _ := env.store.Get("tom")
	if len(u.Password) != 10 || !u.Enabled || u.QuotaBytes != 3<<29 || u.MaxDevices != 2 || u.ExpiresAt != "2099-12-31" || u.Note != "小王" {
		t.Errorf("创建出的用户不对: %+v", u)
	}
	if code, _ := env.call("POST", "/api/users", map[string]any{"username": "tom"}); code != 400 {
		t.Errorf("重复创建应该 400，实际 %d", code)
	}

	// 状态接口带出在线数、状态和分享链接
	env.hy.online["tom"] = 1
	env.store.AddTraffic("tom", 1, 2, time.Now())
	_, state := env.call("GET", "/api/state", nil)
	users := state["users"].([]any)
	if len(users) != 1 {
		t.Fatalf("应该有 1 个用户: %v", state)
	}
	row := users[0].(map[string]any)
	link := row["link"].(string)
	if row["status"] != "ok" || !strings.HasPrefix(link, "hysteria2://tom:"+u.Password+"@203.0.113.9:443/?") ||
		!strings.Contains(link, "sni=www.bing.com") || !strings.Contains(link, "pinSHA256=") {
		t.Errorf("状态行不对: %v", row)
	}

	// 只改备注：不应该踢人，其他字段不变
	if code, _ := env.call("POST", "/api/users/tom", map[string]any{"note": "改了"}); code != 200 {
		t.Fatal("修改备注失败")
	}
	if u2, _ := env.store.Get("tom"); u2.Note != "改了" || u2.Password != u.Password || u2.QuotaBytes != u.QuotaBytes {
		t.Errorf("只改备注时其他字段被动了: %+v", u2)
	}
	if len(env.hy.kicked) != 0 {
		t.Errorf("只改备注不应该踢人: %v", env.hy.kicked)
	}

	// 改密码：立刻踢下线
	if code, _ := env.call("POST", "/api/users/tom", map[string]any{"password": "newpass99"}); code != 200 {
		t.Fatal("改密码失败")
	}
	if len(env.hy.kicked) != 1 || env.hy.kicked[0] != "tom" {
		t.Errorf("改密码后应该踢下线: %v", env.hy.kicked)
	}

	// 停用：立刻踢下线，状态变为 disabled
	env.hy.kicked = nil
	env.hy.online["tom#1"] = 1
	env.call("POST", "/api/users/tom", map[string]any{"enabled": false})
	if len(env.hy.kicked) != 1 {
		t.Errorf("停用后应该踢下线: %v", env.hy.kicked)
	}
	_, state = env.call("GET", "/api/state", nil)
	if st := state["users"].([]any)[0].(map[string]any)["status"]; st != "disabled" {
		t.Errorf("停用后状态应为 disabled，实际 %v", st)
	}

	// 让一台设备下线；连接记录接口
	env.hy.kicked = nil
	env.hy.online = map[string]int{"tom#1": 1, "tom#2": 1, "tommy#3": 1}
	if code, out := env.call("POST", "/api/users/tom/kick", map[string]any{"id": "tom#2"}); code != 200 || strings.Join(env.hy.kicked, ",") != "tom#2" {
		t.Errorf("应该只让 tom#2 下线: %d %v %v", code, out, env.hy.kicked)
	}
	if code, _ := env.call("POST", "/api/users/tom/kick", map[string]any{"id": "tommy#3"}); code != 404 || env.hy.online["tommy#3"] != 1 {
		t.Errorf("不能借 tom 踢掉别的用户的设备: %d", code)
	}
	if code, out := env.call("GET", "/api/users/tom/sessions", nil); code != 200 || out["sessions"] == nil {
		t.Errorf("连接记录接口不对: %d %v", code, out)
	}

	// 清零流量
	env.call("POST", "/api/users/tom/reset", map[string]any{})
	if u3, _ := env.store.Get("tom"); u3.Used() != 0 {
		t.Errorf("清零后仍有流量: %d", u3.Used())
	}

	// 非法输入
	if code, _ := env.call("POST", "/api/users/tom", map[string]any{"quota_gb": -1}); code != 400 {
		t.Errorf("负配额应该 400，实际 %d", code)
	}
	if code, _ := env.call("POST", "/api/users/nobody", map[string]any{"note": "x"}); code != 404 {
		t.Errorf("改不存在的用户应该 404，实际 %d", code)
	}

	// 删除：踢下线并消失
	env.hy.kicked = nil
	env.hy.online = map[string]int{"tom#4": 1}
	if code, _ := env.call("DELETE", "/api/users/tom", nil); code != 200 {
		t.Fatal("删除失败")
	}
	if _, ok := env.store.Get("tom"); ok || len(env.hy.kicked) != 1 {
		t.Errorf("删除后应该消失并被踢下线: kicked=%v", env.hy.kicked)
	}
}

func TestAdminChangePassword(t *testing.T) {
	env := newAdminEnv(t)
	if code, _ := env.call("POST", "/api/password", map[string]string{"old": "wrong", "new": "longenough1"}); code != 403 {
		t.Errorf("原密码错应该 403，实际 %d", code)
	}
}

// ── init ─────────────────────────────────────────────────────────────────────

func TestInitGeneratesUsableFiles(t *testing.T) {
	dir := t.TempDir()
	pass, err := runInit(initOptions{Dir: dir, Host: "vpn.example.com", PublicPort: 443, ListenPort: 36712, SNI: "www.bing.com", AdminUser: "admin", BasePort: 28080})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !verifyPassword(cfg.AdminPassHash, pass) || verifyPassword(cfg.AdminPassHash, pass+"x") {
		t.Error("管理员密码哈希校验不对")
	}
	if strings.Contains(string(mustRead(t, configPath(dir))), pass) {
		t.Error("config.json 里不应该出现明文管理员密码")
	}

	// 证书：ECDSA、带 SAN、私钥权限 0600
	block, _ := pem.Decode(mustRead(t, certPath(dir)))
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cert.PublicKey.(*ecdsa.PublicKey); !ok {
		t.Error("证书必须是 ECDSA（Chrome 指纹不支持 Ed25519）")
	}
	if err := cert.VerifyHostname("www.bing.com"); err != nil {
		t.Errorf("证书 SAN 不对: %v", err)
	}
	if fi, _ := os.Stat(keyPath(dir)); fi.Mode().Perm() != 0o600 {
		t.Errorf("私钥权限应为 0600，实际 %v", fi.Mode().Perm())
	}

	// 客户端 profile：指纹与证书公钥一致，不含任何账号
	p, err := buildProfile(dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	if p.PinSHA256 != base64.StdEncoding.EncodeToString(sum[:]) {
		t.Error("profile 里的公钥指纹与证书不一致")
	}
	if p.Host != "vpn.example.com" || p.Port != 443 || p.MeURL != "http://vpn.internal:28083/api/me" {
		t.Errorf("profile 内容不对: %+v", p)
	}

	// Hysteria 配置：监听端口用的是本机端口，回调和统计只在回环地址上
	hy := string(mustRead(t, hyPath(dir)))
	for _, want := range []string{
		"listen: :36712", "url: http://127.0.0.1:28081/auth", "listen: 127.0.0.1:28082",
		"secret: " + cfg.StatsSecret, `dst.host == "vpn.internal" && proto == "tcp" && dst.port == 28083`,
		`cidr("192.168.0.0/16")`, `cidr("100.64.0.0/10")`, `cidr("127.0.0.0/8")`, `cidr("8000::/1")`, "dst.host matches",
	} {
		if !strings.Contains(hy, want) {
			t.Errorf("hysteria.yaml 缺少 %q", want)
		}
	}

	// 不加 --force 不能覆盖（否则会悄悄换掉证书，让所有客户端失效）
	if _, err := runInit(initOptions{Dir: dir, Host: "x", PublicPort: 443, SNI: "a.b", AdminUser: "admin", BasePort: 28080}); err == nil {
		t.Error("已初始化的目录不加 --force 应该拒绝")
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestClientRelease(t *testing.T) {
	env := newAdminEnv(t)
	mustCreate(t, env.store, User{Username: "tom", Enabled: true})
	dir := env.eng.dir
	get := func(h http.HandlerFunc, path, user, pass string) *httptest.ResponseRecorder {
		rec, req := httptest.NewRecorder(), httptest.NewRequest("GET", path, nil)
		req.SetBasicAuth(user, pass)
		h(rec, req)
		return rec
	}

	// 还没发布过客户端
	if _, st := env.call("GET", "/api/state", nil); st["server"].(map[string]any)["client"] != nil {
		t.Error("没发布过时 client 应为 null")
	}
	if code, _ := env.call("GET", "/api/client/package", nil); code != 404 {
		t.Errorf("没发布过时下载应该 404，实际 %d", code)
	}

	os.MkdirAll(filepath.Join(releaseDir(dir), "files", "rules"), 0o755)
	write := func(name, s string) { os.WriteFile(filepath.Join(releaseDir(dir), name), []byte(s), 0o644) }
	write("latest.json", `{"version":"9.1.0","released":"2027-01-05","notes":["n"],"exe":"a.exe","package":"P.zip","size":3,
		"files":[{"path":"rules/x.srs","sha256":"00","size":2}]}`)
	write("files/rules/x.srs.gz", "gz")
	write("files/secret.gz", "no")
	write("P.zip", "zip")

	if rec := get(env.eng.handleMe, "/api/me", "tom", "pass1234"); !strings.Contains(rec.Body.String(), `"client":"9.1.0"`) {
		t.Errorf("账号接口应该带上最新客户端版本: %s", rec.Body)
	}
	if rec := get(env.eng.handleManifest, "/api/client/manifest", "tom", "pass1234"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "a.exe") {
		t.Errorf("清单不对: %d %s", rec.Code, rec.Body)
	}
	if rec := get(env.eng.handleClientFile, "/api/client/file?path=rules/x.srs", "tom", "pass1234"); rec.Code != 200 || rec.Body.String() != "gz" {
		t.Errorf("文件下载不对: %d %s", rec.Code, rec.Body)
	}
	for _, p := range []string{"secret", "../../users.json", ""} {
		if rec := get(env.eng.handleClientFile, "/api/client/file?path="+p, "tom", "pass1234"); rec.Code != 404 {
			t.Errorf("清单以外的路径 %q 应该 404，实际 %d", p, rec.Code)
		}
	}
	for _, h := range []http.HandlerFunc{env.eng.handleManifest, env.eng.handleClientFile} {
		if rec := get(h, "/x?path=rules/x.srs", "tom", "wrong"); rec.Code != 401 {
			t.Errorf("密码不对应该 401，实际 %d", rec.Code)
		}
	}

	res := env.raw("GET", "/api/client/package", nil, false)
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Disposition"), "P.zip") {
		t.Errorf("管理员下载压缩包不对: %d", res.StatusCode)
	}
	env.cookie = nil
	if res := env.raw("GET", "/api/client/package", nil, false); res.StatusCode != 401 {
		t.Errorf("未登录下载应该 401，实际 %d", res.StatusCode)
	}
}

func TestGuardFiles(t *testing.T) {
	dir := t.TempDir()
	if _, err := runInit(initOptions{Dir: dir, Host: "vpn.example.com", PublicPort: 443, SNI: "www.bing.com", AdminUser: "admin", BasePort: 28080}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := loadConfig(dir)
	if changed, err := renderFiles(dir, cfg); changed || err != nil {
		t.Errorf("没有变化时不应该要求重启: %v %v", changed, err)
	}
	a, ok := parseOwnIP("fl=1\nip=198.51.100.7\nts=1")
	b, ok2 := parseOwnIP("198.51.100.8\n")
	if _, bad := parseOwnIP("<html>error</html>"); !ok || !ok2 || bad {
		t.Fatal("公网 IP 解析不对")
	}
	if ch, _ := addOwnIPs(dir, []netip.Addr{a}); !ch {
		t.Error("新的公网 IP 应该算变化")
	}
	if ch, _ := addOwnIPs(dir, []netip.Addr{a}); ch {
		t.Error("同一个公网 IP 不应该重复算变化")
	}
	addOwnIPs(dir, []netip.Addr{b})
	if changed, _ := renderFiles(dir, cfg); !changed {
		t.Error("公网 IP 变了，配置应该更新")
	}
	y := string(mustRead(t, hyPath(dir)))
	if !strings.Contains(y, `cidr("198.51.100.7/32")`) || !strings.Contains(y, `cidr("198.51.100.8/32")`) {
		t.Errorf("公网 IP 没有写进拒绝规则:\n%s", y)
	}
	re := regexp.MustCompile(ipv4Literal)
	for _, x := range []string{"8.8.8.8", "255.255.255.255", "1.0.0.10"} {
		if !re.MatchString(x) {
			t.Errorf("%s 应该匹配", x)
		}
	}
	for _, x := range []string{"012.0.0.1", "127.1", "0x7f.0.0.1", "256.1.1.1", "a.com", "8.8.8.8.nip.io", "1.2.3.4\n", "::1", ""} {
		if re.MatchString(x) {
			t.Errorf("%q 不应该匹配", x)
		}
	}
}
