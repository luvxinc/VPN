package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// User 是一个 VPN 账号。密码以明文保存（和 Hysteria 自带的 userpass 一样）：
// 它是管理员分配的访问口令，管理员需要随时能查看并转告对方。文件权限为 0600。
type User struct {
	Username   string    `json:"username"`
	Password   string    `json:"password"`
	Note       string    `json:"note"`
	Enabled    bool      `json:"enabled"`
	QuotaBytes int64     `json:"quota_bytes"` // 0 表示不限流量
	UsedUp     int64     `json:"used_up"`     // 客户端上传
	UsedDown   int64     `json:"used_down"`   // 客户端下载
	ExpiresAt  string    `json:"expires_at"`  // "2026-12-31"，当天结束后失效；空表示永不过期
	MaxDevices int       `json:"max_devices"` // 0 表示不限同时在线设备数
	CreatedAt  time.Time `json:"created_at"`
	LastSeen   time.Time `json:"last_seen"`
}

func (u *User) Used() int64 { return u.UsedUp + u.UsedDown }

// 拒绝原因。空字符串表示账号可用。
const (
	denyDisabled = "disabled"
	denyExpired  = "expired"
	denyQuota    = "quota"
)

// DenyReason 判断账号此刻能否使用。
func (u *User) DenyReason(now time.Time) string {
	if !u.Enabled {
		return denyDisabled
	}
	if u.ExpiresAt != "" {
		if end, err := time.ParseInLocation("2006-01-02", u.ExpiresAt, now.Location()); err == nil {
			if !now.Before(end.AddDate(0, 0, 1)) {
				return denyExpired
			}
		}
	}
	if u.QuotaBytes > 0 && u.Used() >= u.QuotaBytes {
		return denyQuota
	}
	return ""
}

var usernameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)

func validateUsername(name string) error {
	if !usernameRe.MatchString(name) {
		return errors.New("用户名只能用字母、数字、下划线、点、短横线，长度 1–32")
	}
	return nil
}

func validatePassword(p string) error {
	if len(p) < 4 || len(p) > 64 {
		return errors.New("密码长度需要在 4–64 之间")
	}
	for _, r := range p {
		if r <= ' ' || r == 0x7f {
			return errors.New("密码不能包含空格或控制字符")
		}
	}
	return nil
}

func validateExpiry(s string) error {
	if s == "" {
		return nil
	}
	if _, err := time.Parse("2006-01-02", s); err != nil {
		return errors.New("到期日期格式应为 YYYY-MM-DD")
	}
	return nil
}

// Store 把所有账号保存在一个 JSON 文件里。几十个用户的规模不需要数据库。
type Store struct {
	mu    sync.Mutex
	path  string
	users map[string]*User
	dirty bool
}

func openStore(path string) (*Store, error) {
	s := &Store{path: path, users: map[string]*User{}}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var list []*User
	if len(strings.TrimSpace(string(b))) > 0 {
		if err := json.Unmarshal(b, &list); err != nil {
			return nil, fmt.Errorf("%s 格式错误: %w", path, err)
		}
	}
	for _, u := range list {
		s.users[u.Username] = u
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	list := make([]*User, 0, len(s.users))
	for _, u := range s.users {
		list = append(list, u)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
	b, _ := json.MarshalIndent(list, "", "  ")
	if err := writeFileAtomic(s.path, append(b, '\n'), 0o600); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

// Flush 把流量统计等后台改动落盘。
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty {
		return nil
	}
	return s.saveLocked()
}

// List 返回按创建时间排序的账号副本。
func (s *Store) List() []User {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]User, 0, len(s.users))
	for _, u := range s.users {
		out = append(out, *u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

func (s *Store) Get(name string) (User, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[name]
	if !ok {
		return User{}, false
	}
	return *u, true
}

func (s *Store) Create(u User) error {
	if err := validateUsername(u.Username); err != nil {
		return err
	}
	if err := validatePassword(u.Password); err != nil {
		return err
	}
	if err := validateExpiry(u.ExpiresAt); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.users[u.Username]; exists {
		return errors.New("用户名已存在")
	}
	u.CreatedAt = time.Now()
	s.users[u.Username] = &u
	return s.saveLocked()
}

// Update 在锁内修改一个账号并立即落盘。fn 返回错误时不保存。
func (s *Store) Update(name string, fn func(u *User) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[name]
	if !ok {
		return errors.New("用户不存在")
	}
	edited := *u
	if err := fn(&edited); err != nil {
		return err
	}
	edited.Username = u.Username
	if err := validatePassword(edited.Password); err != nil {
		return err
	}
	if err := validateExpiry(edited.ExpiresAt); err != nil {
		return err
	}
	*u = edited
	return s.saveLocked()
}

func (s *Store) Delete(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.users[name]; !ok {
		return errors.New("用户不存在")
	}
	delete(s.users, name)
	return s.saveLocked()
}

// Authenticate 校验用户名和密码，并检查账号是否可用。
// 返回的 reason：账号不存在或密码错误为 "credentials"，否则为 DenyReason 的结果。
func (s *Store) Authenticate(name, password string, now time.Time) (ok bool, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, exists := s.users[name]
	if !exists {
		// 仍然做一次比较，避免通过响应时间探测用户名是否存在。
		subtle.ConstantTimeCompare([]byte(password), []byte("not-a-real-password"))
		return false, "credentials"
	}
	if subtle.ConstantTimeCompare([]byte(password), []byte(u.Password)) != 1 {
		return false, "credentials"
	}
	if r := u.DenyReason(now); r != "" {
		return false, r
	}
	return true, ""
}

// AddTraffic 累加流量（只改内存，由 Flush 落盘）。未知用户的流量被忽略。
func (s *Store) AddTraffic(name string, up, down int64, now time.Time) {
	if up == 0 && down == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if u, ok := s.users[name]; ok {
		u.UsedUp += up
		u.UsedDown += down
		u.LastSeen = now
		s.dirty = true
	}
}

// Touch 记录用户最近一次在线的时间。
func (s *Store) Touch(name string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u, ok := s.users[name]; ok {
		if now.Sub(u.LastSeen) > time.Minute {
			u.LastSeen = now
			s.dirty = true
		}
	}
}
