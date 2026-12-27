package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	historyMax     = 500              // 所有用户合计保留这么多条连接记录
	kickBlock      = 5 * time.Minute  // 手动下线后，这台设备多久内不能重连
	sessionPending = 30 * time.Second // 认证通过后这么久还没真正连上，就当没发生过
)

// Session 是一台设备的一次连接。
//
// 认证时给每个连接发一个独立的 ID（"用户名#随机串"），Hysteria 的流量、在线和踢人接口
// 都以这个 ID 为准，所以不用改 Hysteria 就能分清每台设备。
type Session struct {
	ID    string    `json:"id"`
	User  string    `json:"user"`
	IP    string    `json:"ip"` // 空表示未知（面板没赶上记录的连接）
	Start time.Time `json:"start"`
	End   time.Time `json:"end"` // 零值表示还在线
	Up    int64     `json:"up"`
	Down  int64     `json:"down"`

	Kicking bool `json:"kicking"` // 已经要求下线，等 Hysteria 生效
	Seen    bool `json:"seen"`    // Hysteria 确认过它在线
}

// userOf 从连接 ID 里取出用户名。用户名里不允许出现 #。
func userOf(id string) string {
	name, _, _ := strings.Cut(id, "#")
	return name
}

func hostOf(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// Sessions 记录当前在线的设备和最近的连接历史，保存在 sessions.json，面板重启后不丢。
type Sessions struct {
	mu      sync.Mutex
	path    string
	active  map[string]*Session
	history []Session            // 旧的在前
	blocked map[string]time.Time // "用户名 IP" → 解封时间
	dirty   bool
}

type sessionsFile struct {
	Active  []Session `json:"active"`
	History []Session `json:"history"`
}

func openSessions(path string) (*Sessions, error) {
	s := &Sessions{path: path, active: map[string]*Session{}, blocked: map[string]time.Time{}}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var f sessionsFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s 格式错误: %w", path, err)
	}
	for _, x := range f.Active {
		s.active[x.ID] = &x
	}
	s.history = f.History
	return s, nil
}

// Flush 有改动时落盘。
func (s *Sessions) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty {
		return nil
	}
	f := sessionsFile{Active: []Session{}, History: append([]Session{}, s.history...)}
	for _, x := range s.active {
		f.Active = append(f.Active, *x)
	}
	b, _ := json.Marshal(f)
	if err := writeFileAtomic(s.path, append(b, '\n'), 0o600); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

// Begin 登记一次刚通过认证的连接，返回交给 Hysteria 的连接 ID。
func (s *Sessions) Begin(user, addr string, now time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := user + "#" + randomHex(6)
	s.active[id] = &Session{ID: id, User: user, IP: hostOf(addr), Start: now}
	s.dirty = true
	return id
}

// Observe 用 Hysteria 最新一轮的数据更新：累加流量，把已经断开的连接转成历史记录。
func (s *Sessions) Observe(traffic map[string]hyTraffic, online map[string]int, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, n := range online {
		if n <= 0 {
			continue
		}
		x, ok := s.active[id]
		if !ok { // 面板没有登记过的连接：至少从现在开始计时
			x = &Session{ID: id, User: userOf(id), Start: now}
			s.active[id] = x
		}
		if !x.Seen {
			x.Seen, s.dirty = true, true
		}
	}
	for id, t := range traffic {
		if t.Tx == 0 && t.Rx == 0 {
			continue
		}
		if x, ok := s.active[id]; ok {
			x.Up, x.Down, x.Seen = x.Up+t.Tx, x.Down+t.Rx, true
			s.dirty = true
			continue
		}
		// 断开前最后一点流量会晚一轮才到，补到刚结束的那条记录上
		for i := len(s.history) - 1; i >= 0; i-- {
			if s.history[i].ID == id {
				s.history[i].Up += t.Tx
				s.history[i].Down += t.Rx
				s.dirty = true
				break
			}
		}
	}
	for id, x := range s.active {
		if online[id] > 0 {
			continue
		}
		if x.Seen {
			x.End, x.Kicking = now, false
			s.history = append(s.history, *x)
		} else if now.Sub(x.Start) < sessionPending {
			continue // 刚认证完，Hysteria 可能还没来得及算它在线
		}
		delete(s.active, id)
		s.dirty = true
	}
	if n := len(s.history) - historyMax; n > 0 {
		s.history = append([]Session(nil), s.history[n:]...)
	}
	for k, until := range s.blocked {
		if now.After(until) {
			delete(s.blocked, k)
		}
	}
}

// Devices 返回某个用户当前在线的设备，先连上的在前。
func (s *Sessions) Devices(user string) []Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Session{}
	for _, x := range s.active {
		if x.User == user && x.Seen {
			out = append(out, *x)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out
}

// History 返回某个用户最近的连接记录，新的在前。
func (s *Sessions) History(user string, limit int) []Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Session{}
	for i := len(s.history) - 1; i >= 0 && len(out) < limit; i-- {
		if s.history[i].User == user {
			out = append(out, s.history[i])
		}
	}
	return out
}

func blockKey(user, ip string) string { return user + " " + ip }

// Block 标记一个连接正在下线，并在一段时间内拒绝同一用户从同一 IP 重连。
// 不这样做的话，客户端几秒内就会自动连回来，「下线」等于没点。
func (s *Sessions) Block(id string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if x, ok := s.active[id]; ok {
		x.Kicking, s.dirty = true, true
		if x.IP != "" {
			s.blocked[blockKey(x.User, x.IP)] = now.Add(kickBlock)
		}
	}
}

func (s *Sessions) Blocked(user, addr string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.blocked[blockKey(user, hostOf(addr))]
	return ok && now.Before(until)
}

// Unblock 解除某个用户的全部临时限制。
func (s *Sessions) Unblock(user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.blocked {
		if strings.HasPrefix(k, user+" ") {
			delete(s.blocked, k)
		}
	}
}

// Forget 删除某个用户的连接历史（删除账号时用，免得以后重建同名账号时混进来）。
func (s *Sessions) Forget(user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.history[:0]
	for _, x := range s.history {
		if x.User != user {
			kept = append(kept, x)
		}
	}
	s.history, s.dirty = kept, true
}
