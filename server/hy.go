package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// hyClient 调用 Hysteria 官方的 Traffic Stats API。
type hyClient struct {
	base   string
	secret string
	http   *http.Client
}

func newHyClient(base, secret string) *hyClient {
	return &hyClient{base: strings.TrimRight(base, "/"), secret: secret, http: &http.Client{Timeout: 4 * time.Second}}
}

func (h *hyClient) do(method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, h.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", h.secret)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("hysteria API %s 返回 %d", path, resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	io.Copy(io.Discard, resp.Body)
	return nil
}

type hyTraffic struct {
	Tx int64 `json:"tx"` // 客户端上传
	Rx int64 `json:"rx"` // 客户端下载
}

// TrafficAndClear 取走自上次以来的流量增量。Hysteria 在返回后把计数清零。
func (h *hyClient) TrafficAndClear() (map[string]hyTraffic, error) {
	out := map[string]hyTraffic{}
	return out, h.do("GET", "/traffic?clear=1", nil, &out)
}

// Online 返回当前在线的连接。键是认证时发给 Hysteria 的连接 ID。
func (h *hyClient) Online() (map[string]int, error) {
	out := map[string]int{}
	return out, h.do("GET", "/online", nil, &out)
}

func (h *hyClient) Kick(ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return h.do("POST", "/kick", ids, nil)
}

// perUser 把按连接统计的在线数合并成按用户统计。
func perUser(online map[string]int) map[string]int {
	out := map[string]int{}
	for id, n := range online {
		if n > 0 {
			out[userOf(id)] += n
		}
	}
	return out
}

// Engine 把账号库和 Hysteria 接到一起：回答认证请求、统计流量、把不该在线的人踢下去。
type Engine struct {
	dir   string // 数据目录，用来找已发布的客户端
	store *Store
	sess  *Sessions
	hy    *hyClient

	mu       sync.Mutex
	online   map[string]int // 用户名 → 在线设备数
	hyOK     bool
	hyErr    string
	hyLogged bool // 已经记过「连不上」的日志
	started  time.Time

	kickLogged map[string]time.Time // 同一个用户的踢人日志不重复刷屏

	meFail failLimiter
}

func newEngine(dir string, store *Store, sess *Sessions, hy *hyClient) *Engine {
	return &Engine{dir: dir, store: store, sess: sess, hy: hy, started: time.Now(), online: map[string]int{}, kickLogged: map[string]time.Time{}}
}

// startupGrace 内连不上 Hysteria 是正常的：它刚被启动，还没准备好。
const startupGrace = 15 * time.Second

// Online 返回每个用户的在线设备数、Hysteria 是否正常、出错原因。不正常但没有原因，表示还在启动。
func (e *Engine) Online() (map[string]int, bool, string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]int, len(e.online))
	for k, v := range e.online {
		out[k] = v
	}
	return out, e.hyOK, e.hyErr
}

func (e *Engine) setHealth(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.hyOK = err == nil
	switch {
	case err == nil:
		if e.hyLogged {
			log.Printf("Hysteria 统计接口已恢复")
		}
		e.hyErr, e.hyLogged = "", false
	case time.Since(e.started) > startupGrace:
		if !e.hyLogged {
			log.Printf("无法访问 Hysteria 统计接口: %v", err)
		}
		e.hyErr, e.hyLogged = err.Error(), true
	}
}

// Poll 执行一轮：记流量、刷新在线状态、踢掉已停用/过期/超量/已删除的用户。
func (e *Engine) Poll() {
	now := time.Now()
	traffic, err := e.hy.TrafficAndClear()
	if err != nil {
		e.setHealth(err)
		return
	}
	for id, t := range traffic {
		e.store.AddTraffic(userOf(id), t.Tx, t.Rx, now)
	}
	online, err := e.hy.Online()
	if err != nil {
		e.setHealth(err)
		return
	}
	e.setHealth(nil)
	e.sess.Observe(traffic, online, now)

	var kick []string
	for id, n := range online {
		if n <= 0 {
			continue
		}
		name := userOf(id)
		u, ok := e.store.Get(name)
		if !ok {
			kick = append(kick, id)
			continue
		}
		if reason := u.DenyReason(now); reason != "" {
			kick = append(kick, id)
			// Hysteria 的踢人在对方下一次收发数据时才生效，空闲的连接会多停留几轮。
			if now.Sub(e.kickLogged[name]) > 10*time.Minute {
				log.Printf("踢下线 %s（%s）", name, reason)
				e.kickLogged[name] = now
			}
			continue
		}
		e.store.Touch(name, now)
	}
	if err := e.hy.Kick(kick); err != nil {
		log.Printf("踢人失败: %v", err)
	}
	e.mu.Lock()
	e.online = perUser(online)
	e.mu.Unlock()
	e.flush()
}

func (e *Engine) flush() {
	if err := e.store.Flush(); err != nil {
		log.Printf("保存账号数据失败: %v", err)
	}
	if err := e.sess.Flush(); err != nil {
		log.Printf("保存连接记录失败: %v", err)
	}
}

func (e *Engine) Run(ctx context.Context, interval time.Duration) {
	e.Poll()
	for ok := false; !ok && time.Since(e.started) < startupGrace; _, ok, _ = e.Online() { // 刚启动时查勤一点，好了马上让页面知道
		select {
		case <-ctx.Done():
			e.flush()
			return
		case <-time.After(500 * time.Millisecond):
			e.Poll()
		}
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			e.flush()
			return
		case <-t.C:
			e.Poll()
		}
	}
}

// KickNow 立即把一个用户的所有设备踢下线。客户端会自动重连，
// 所以调用前应先让认证拒绝他（停用、删除、改密码），否则他马上又连上来。
//
// 只踢此刻真的在线的连接：对不在线的 ID 调用踢人接口，Hysteria 会记着，等他下次登录时误踢一次。
func (e *Engine) KickNow(name string) error {
	_, err := e.kick(name, "", false)
	return err
}

// TakeOffline 让一个用户的某台设备（id 为空则是全部设备）下线，并在一段时间内不许它重连。
// 返回实际处理的设备数。
func (e *Engine) TakeOffline(name, id string) (int, error) { return e.kick(name, id, true) }

func (e *Engine) kick(name, only string, block bool) (int, error) {
	online, err := e.hy.Online()
	if err != nil {
		return 0, err
	}
	var ids []string
	for id, n := range online {
		if n > 0 && userOf(id) == name && (only == "" || id == only) {
			ids = append(ids, id)
		}
	}
	if block { // 先拦住重连再踢，中间不留空档
		now := time.Now()
		for _, id := range ids {
			e.sess.Block(id, now)
		}
	}
	return len(ids), e.hy.Kick(ids)
}

// splitAuth 把客户端发来的 "用户名:密码" 拆开。密码里可以有冒号。
func splitAuth(auth string) (user, pass string, ok bool) {
	i := strings.IndexByte(auth, ':')
	if i <= 0 || i == len(auth)-1 {
		return "", "", false
	}
	return auth[:i], auth[i+1:], true
}

// handleAuth 是 Hysteria 的 HTTP 认证回调。只监听本机回环地址。
func (e *Engine) handleAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Addr string `json:"addr"`
		Auth string `json:"auth"`
		Tx   int64  `json:"tx"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	reply := func(ok bool, id string) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": ok, "id": id})
	}
	user, pass, ok := splitAuth(req.Auth)
	if !ok {
		log.Printf("认证失败 来自 %s：格式不对", req.Addr)
		reply(false, "")
		return
	}
	now := time.Now()
	allowed, reason := e.store.Authenticate(user, pass, now)
	if !allowed {
		log.Printf("认证失败 用户 %s 来自 %s：%s", user, req.Addr, reason)
		reply(false, "")
		return
	}
	if e.sess.Blocked(user, req.Addr, now) {
		log.Printf("认证失败 用户 %s 来自 %s：刚被管理员下线", user, req.Addr)
		reply(false, "")
		return
	}
	if u, _ := e.store.Get(user); u.MaxDevices > 0 {
		// 设备数上限：实时问一次 Hysteria，避免用到过期的在线数。
		if online, err := e.hy.Online(); err == nil && perUser(online)[user] >= u.MaxDevices {
			log.Printf("认证失败 用户 %s 来自 %s：同时在线设备数已达上限 %d", user, req.Addr, u.MaxDevices)
			reply(false, "")
			return
		}
	}
	reply(true, e.sess.Begin(user, req.Addr, now))
}

// userAuth 校验客户端经隧道发来的用户名密码。不通过时已经写好了响应。
func (e *Engine) userAuth(w http.ResponseWriter, r *http.Request) (User, bool) {
	if !e.meFail.Allow() {
		http.Error(w, "too many failures", http.StatusTooManyRequests)
		return User{}, false
	}
	user, pass, ok := r.BasicAuth()
	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="vpn"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return User{}, false
	}
	allowed, reason := e.store.Authenticate(user, pass, time.Now())
	if !allowed {
		w.Header().Set("Content-Type", "application/json")
		if reason == "credentials" {
			e.meFail.Fail()
			w.WriteHeader(http.StatusUnauthorized)
		} else {
			w.WriteHeader(http.StatusForbidden)
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "reason": reason})
		return User{}, false
	}
	return e.store.Get(user)
}

// handleMe 让客户端经隧道查询自己的账号情况（用量、配额、到期时间）和最新的客户端版本。
// 客户端也用它确认「隧道真的通了，而且连的是我们的服务器」。
func (e *Engine) handleMe(w http.ResponseWriter, r *http.Request) {
	u, ok := e.userAuth(w, r)
	if !ok {
		return
	}
	latest := ""
	if rel := loadRelease(e.dir); rel != nil {
		latest = rel.Version
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"username":    u.Username,
		"used_bytes":  u.Used(),
		"quota_bytes": u.QuotaBytes,
		"expires_at":  u.ExpiresAt,
		"server_time": time.Now().Format(time.RFC3339),
		"version":     version,
		"client":      latest,
	})
}

// failLimiter 是一个全局的失败次数限制：一分钟内失败太多就暂停服务一会儿。
// handleMe 的请求都来自本机的 Hysteria，分不出来源，所以只能全局限。
type failLimiter struct {
	mu     sync.Mutex
	fails  []time.Time
	Max    int
	Window time.Duration
}

func (l *failLimiter) limits() (int, time.Duration) {
	max, win := l.Max, l.Window
	if max == 0 {
		max = 30
	}
	if win == 0 {
		win = time.Minute
	}
	return max, win
}

func (l *failLimiter) prune(now time.Time, win time.Duration) {
	i := 0
	for i < len(l.fails) && now.Sub(l.fails[i]) > win {
		i++
	}
	l.fails = l.fails[i:]
}

func (l *failLimiter) Allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	max, win := l.limits()
	l.prune(time.Now(), win)
	return len(l.fails) < max
}

func (l *failLimiter) Fail() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails = append(l.fails, time.Now())
}
