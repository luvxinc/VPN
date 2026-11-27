package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

//go:embed web/index.html
var adminHTML []byte

const (
	sessionCookie = "vpn_session"
	sessionTTL    = 12 * time.Hour
)

// Admin 是管理面板的 HTTP 服务。
type Admin struct {
	dir   string
	cfg   *Config
	store *Store
	eng   *Engine

	mu         sync.Mutex
	sessions   map[string]time.Time
	loginFails map[string]*failLimiter
}

func newAdmin(dir string, cfg *Config, store *Store, eng *Engine) *Admin {
	return &Admin{dir: dir, cfg: cfg, store: store, eng: eng,
		sessions: map[string]time.Time{}, loginFails: map[string]*failLimiter{}}
}

func (a *Admin) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(adminHTML)
	})
	mux.HandleFunc("POST /api/login", a.handleLogin)
	mux.HandleFunc("POST /api/logout", a.authed(a.handleLogout))
	mux.HandleFunc("GET /api/state", a.authed(a.handleState))
	mux.HandleFunc("POST /api/users", a.authed(a.handleCreate))
	mux.HandleFunc("POST /api/users/{name}", a.authed(a.handleUpdate))
	mux.HandleFunc("DELETE /api/users/{name}", a.authed(a.handleDelete))
	mux.HandleFunc("POST /api/users/{name}/kick", a.authed(a.handleKick))
	mux.HandleFunc("POST /api/users/{name}/reset", a.authed(a.handleReset))
	mux.HandleFunc("POST /api/password", a.authed(a.handlePassword))
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

// authed 要求已登录；对会改数据的请求还要求带自定义请求头。
// 浏览器跨站请求带不了自定义头（会先触发 CORS 预检，而我们不放行），以此防 CSRF。
func (a *Admin) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Header.Get("X-VPN") != "1" {
			writeErr(w, http.StatusForbidden, "缺少请求头")
			return
		}
		c, err := r.Cookie(sessionCookie)
		if err != nil || !a.sessionValid(c.Value) {
			writeErr(w, http.StatusUnauthorized, "未登录")
			return
		}
		next(w, r)
	}
}

func (a *Admin) sessionValid(token string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.sessions[token]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(a.sessions, token)
		return false
	}
	return true
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (a *Admin) limiterFor(ip string) *failLimiter {
	a.mu.Lock()
	defer a.mu.Unlock()
	l, ok := a.loginFails[ip]
	if !ok {
		l = &failLimiter{Max: 8, Window: 5 * time.Minute}
		a.loginFails[ip] = l
	}
	return l
}

func (a *Admin) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-VPN") != "1" {
		writeErr(w, http.StatusForbidden, "缺少请求头")
		return
	}
	lim := a.limiterFor(clientIP(r))
	if !lim.Allow() {
		writeErr(w, http.StatusTooManyRequests, "尝试次数过多，请 5 分钟后再试")
		return
	}
	var req struct{ Username, Password string }
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if req.Username != a.cfg.AdminUser || !verifyPassword(a.cfg.AdminPassHash, req.Password) {
		lim.Fail()
		log.Printf("管理员登录失败 来自 %s", clientIP(r))
		writeErr(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	token := randomHex(32)
	a.mu.Lock()
	a.sessions[token] = time.Now().Add(sessionTTL)
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int(sessionTTL.Seconds())})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *Admin) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		a.mu.Lock()
		delete(a.sessions, c.Value)
		a.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// shareLink 生成标准的 hysteria2:// 链接，给 v2rayN 等第三方客户端导入用。
func shareLink(c *Config, certHex string, u User) string {
	host := net.JoinHostPort(c.PublicHost, strconv.Itoa(c.PublicPort))
	q := url.Values{"sni": {c.SNI}, "insecure": {"1"}, "pinSHA256": {certHex}}
	return "hysteria2://" + url.UserPassword(u.Username, u.Password).String() + "@" + host +
		"/?" + q.Encode() + "#" + url.PathEscape("VPN-"+u.Username)
}

type userView struct {
	User
	Online int    `json:"online"`
	Status string `json:"status"` // ok / disabled / expired / quota
	Link   string `json:"link"`
}

func (a *Admin) handleState(w http.ResponseWriter, r *http.Request) {
	online, hyOK, hyErr := a.eng.Online()
	_, certHex, _ := certPins(a.dir)
	now := time.Now()
	users := []userView{}
	total := 0
	for _, u := range a.store.List() {
		status := u.DenyReason(now)
		if status == "" {
			status = "ok"
		}
		total += online[u.Username]
		users = append(users, userView{User: u, Online: online[u.Username], Status: status,
			Link: shareLink(a.cfg, certHex, u)})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"server": map[string]any{
			"version":      version,
			"public_host":  a.cfg.PublicHost,
			"public_port":  a.cfg.PublicPort,
			"hysteria_ok":  hyOK,
			"hysteria_err": hyErr,
			"online_total": total,
			"admin_user":   a.cfg.AdminUser,
		},
		"users": users,
	})
}

// userInput 是新建和编辑共用的表单。指针为 nil 表示这个字段不改。
type userInput struct {
	Username   string   `json:"username"`
	Password   *string  `json:"password"`
	Note       *string  `json:"note"`
	Enabled    *bool    `json:"enabled"`
	QuotaGB    *float64 `json:"quota_gb"`
	ExpiresAt  *string  `json:"expires_at"`
	MaxDevices *int     `json:"max_devices"`
}

func gbToBytes(gb float64) (int64, error) {
	if gb < 0 || math.IsNaN(gb) || gb > 1e6 {
		return 0, errors.New("流量配额不合法")
	}
	return int64(gb * (1 << 30)), nil
}

func (in *userInput) apply(u *User) error {
	if in.Password != nil {
		u.Password = *in.Password
	}
	if in.Note != nil {
		if len(*in.Note) > 200 {
			return errors.New("备注太长")
		}
		u.Note = *in.Note
	}
	if in.Enabled != nil {
		u.Enabled = *in.Enabled
	}
	if in.QuotaGB != nil {
		b, err := gbToBytes(*in.QuotaGB)
		if err != nil {
			return err
		}
		u.QuotaBytes = b
	}
	if in.ExpiresAt != nil {
		u.ExpiresAt = *in.ExpiresAt
	}
	if in.MaxDevices != nil {
		if *in.MaxDevices < 0 || *in.MaxDevices > 100 {
			return errors.New("设备数上限不合法")
		}
		u.MaxDevices = *in.MaxDevices
	}
	return nil
}

func (a *Admin) handleCreate(w http.ResponseWriter, r *http.Request) {
	var in userInput
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	u := User{Username: in.Username, Enabled: true}
	if in.Password == nil || *in.Password == "" {
		p := randomPassword(10)
		in.Password = &p
	}
	if err := in.apply(&u); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.store.Create(u); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	log.Printf("新建用户 %s", u.Username)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *Admin) handleUpdate(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var in userInput
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	before, ok := a.store.Get(name)
	if !ok {
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	if err := a.store.Update(name, in.apply); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	after, _ := a.store.Get(name)
	// 改了密码，或者改完之后账号不可用了：立刻踢下线，不等下一轮巡检。
	if after.Password != before.Password || after.DenyReason(time.Now()) != "" {
		if err := a.eng.KickNow(name); err != nil {
			log.Printf("踢下线 %s 失败: %v", name, err)
		}
	}
	log.Printf("修改用户 %s", name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *Admin) handleDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := a.store.Delete(name); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err := a.eng.KickNow(name); err != nil {
		log.Printf("踢下线 %s 失败: %v", name, err)
	}
	log.Printf("删除用户 %s", name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *Admin) handleKick(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, ok := a.store.Get(name); !ok {
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	if err := a.eng.KickNow(name); err != nil {
		writeErr(w, http.StatusBadGateway, "Hysteria 没有响应: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *Admin) handleReset(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	err := a.store.Update(name, func(u *User) error {
		u.UsedUp, u.UsedDown = 0, 0
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	log.Printf("重置流量 %s", name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *Admin) handlePassword(w http.ResponseWriter, r *http.Request) {
	var req struct{ Old, New string }
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if !verifyPassword(a.cfg.AdminPassHash, req.Old) {
		writeErr(w, http.StatusForbidden, "原密码不对")
		return
	}
	if len(req.New) < 8 {
		writeErr(w, http.StatusBadRequest, "新密码至少 8 位")
		return
	}
	a.cfg.AdminPassHash = hashPassword(req.New)
	if err := saveConfig(a.dir, a.cfg); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 改密后让其他已登录的会话全部失效，只保留当前这一个。
	cur, _ := r.Cookie(sessionCookie)
	a.mu.Lock()
	for t := range a.sessions {
		if cur == nil || t != cur.Value {
			delete(a.sessions, t)
		}
	}
	a.mu.Unlock()
	log.Printf("管理员密码已修改")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
