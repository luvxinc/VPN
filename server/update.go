package main

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 自动更新。
//
// scripts/publish.sh 把新版本发布到 GitHub Releases。每台服务端每五分钟看一次，有新版就下载、核对签名，
// 等没有朋友在线时换上；朋友的客户端下次连上，再从服务端拿到同一版。
//
// 新版本放在 <数据目录>/app/<版本>/，不改动安装目录：服务是用低权限账号运行的，本来就写不了安装目录，
// 也不该为了更新去要管理员权限。安装目录里的程序（下面叫「底座」）启动时发现有更新的版本，就把它作为子进程运行；
// 新版本起不来，自动退回底座自带的版本。
//
// Hysteria 始终用安装目录里的那一份，因为防火墙规则（包括「禁止访问内网」）认的是它的路径。
// 哪天要换 Hysteria 的版本，面板会提示重新运行一次安装包。
//
// 为什么不用现成的更新框架（Sparkle、WinSparkle 等）：它们是给有界面的桌面程序用的，管不了后台服务，
// 也不知道什么时候没人在线。

// 只能在构建时改（端到端测试会用 -ldflags 换掉），运行时没有任何开关能让它信任别的来源。
var (
	updateURL = "https://github.com/luvxinc/VPN/releases/latest/download"
	// 发布签名的公钥。私钥只在开发机上，不在 GitHub：就算 GitHub 账号被盗，也没法给大家的服务器推送程序。
	updateKey      = "ylqCkOCFOoS3VgWM6IS+90GqoLBYctAdfMLnHI75ZQo="
	updateInterval = "5m"
)

const (
	maxStartFailures = 3
	startTimeout     = 60 * time.Second
)

// updateManifest 是 update.json 的内容，由 scripts/publish.sh 生成并签名。
type updateManifest struct {
	Version  string                 `json:"version"`
	Released string                 `json:"released"`
	Notes    []string               `json:"notes"`
	Hysteria string                 `json:"hysteria"` // 配套的 Hysteria 版本
	Assets   map[string]updateAsset `json:"assets"`   // 键是 runtime.GOOS
}

type updateAsset struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Binary string `json:"binary"` // 压缩包里 vpn-server 的 SHA-256，每次启动前再核对一次
}

func parseManifest(raw, sig []byte) (*updateManifest, error) {
	key, err := base64.StdEncoding.DecodeString(updateKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("程序里的签名公钥不对")
	}
	s, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil || !ed25519.Verify(key, raw, s) {
		return nil, errors.New("更新的签名不对，已拒绝安装")
	}
	var m updateManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if parseVersion(m.Version) == nil {
		return nil, fmt.Errorf("版本号 %q 不对", m.Version)
	}
	return &m, nil
}

func parseVersion(s string) []int {
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return nil
	}
	v := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 31)
		if err != nil {
			return nil
		}
		v[i] = int(n)
	}
	return v
}

// newerVersion 说明 a 是不是比 b 新。看不懂的版本号（比如开发时的 dev）一律当作不新，不会触发更新。
func newerVersion(a, b string) bool {
	x, y := parseVersion(a), parseVersion(b)
	if x == nil || y == nil {
		return false
	}
	for i := range x {
		if c := cmp.Compare(x[i], y[i]); c != 0 {
			return c > 0
		}
	}
	return false
}

func binaryName() string {
	if runtime.GOOS == "windows" {
		return "vpn-server.exe"
	}
	return "vpn-server"
}

func appDir(dir string) string { return filepath.Join(dir, "app") }

func fileSHA256(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ── 底座：选一个版本来运行 ───────────────────────────────────────────────────

const failedMark = "failed" // 这个版本在这台电脑上起不来，不再尝试

// stagedVersion 找出已经下载好、签名和校验值都对、并且比 than 新的最新版本。没有时返回空。
func stagedVersion(dir, than string) string {
	entries, _ := os.ReadDir(appDir(dir))
	for _, e := range entries {
		v, d := e.Name(), filepath.Join(appDir(dir), e.Name())
		if !newerVersion(v, than) {
			continue
		}
		if _, err := os.Stat(filepath.Join(d, failedMark)); err == nil {
			continue
		}
		raw, _ := os.ReadFile(filepath.Join(d, "update.json"))
		sig, _ := os.ReadFile(filepath.Join(d, "update.json.sig"))
		m, err := parseManifest(raw, sig)
		if err != nil || m.Version != v || fileSHA256(filepath.Join(d, binaryName())) != m.Assets[runtime.GOOS].Binary {
			log.Printf("更新 %s 不完整或者被改动过，忽略它", v)
			continue
		}
		than = v
	}
	if newerVersion(than, version) {
		return than
	}
	return ""
}

// removeOldVersions 删掉不比 current 新的版本。
func removeOldVersions(dir, current string) {
	entries, _ := os.ReadDir(appDir(dir))
	for _, e := range entries {
		if e.Name() != current && !newerVersion(e.Name(), current) {
			os.RemoveAll(filepath.Join(appDir(dir), e.Name()))
		}
	}
}

// runBase 是底座的主循环：有更新的版本就运行它，否则运行自己。
func runBase(ctx context.Context, dir, home string, runSelf func(context.Context)) {
	failures := map[string]int{}
	for ctx.Err() == nil {
		v := stagedVersion(dir, version)
		if v == "" {
			removeOldVersions(dir, version)
			runSelf(ctx)
			if stagedVersion(dir, version) == "" {
				return // 不是为了更新才停的
			}
			continue
		}
		since := time.Now()
		err := runVersion(ctx, dir, home, v)
		if ctx.Err() != nil {
			return
		}
		if err == nil || time.Since(since) > 2*startTimeout {
			continue // 退出是为了换新版本；或者正常运行了很久才意外退出，重新启动就好
		}
		log.Printf("版本 %s 没能正常运行: %v", v, err)
		if failures[v]++; failures[v] >= maxStartFailures {
			log.Printf("放弃版本 %s，继续使用旧版", v)
			os.WriteFile(filepath.Join(appDir(dir), v, failedMark), []byte(err.Error()), 0o600)
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

// runVersion 把某个版本作为子进程运行，直到它退出。它的面板打开过、又自己正常退出，才算没有错误。
// 底座不会跟着更新，所以这里的约定（--child、--home，以及「标准输入关闭就退出」）以后的版本都要遵守。
func runVersion(ctx context.Context, dir, home, v string) error {
	cmd := exec.Command(filepath.Join(appDir(dir), v, binaryName()), "run", "--child", "--home", home, "--dir", dir)
	cmd.Stdout, cmd.Stderr = log.Writer(), log.Writer()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	tieToParent(cmd.Process)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	stop := func() {
		stdin.Close()
		select {
		case <-exited:
		case <-time.After(8 * time.Second):
			cmd.Process.Kill()
			<-exited
		}
	}
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	deadline, started := time.Now().Add(startTimeout), false
	for {
		select {
		case <-ctx.Done():
			stop()
			return nil
		case err := <-exited:
			if err == nil && !started {
				err = errors.New("一启动就退出了")
			}
			return err
		case <-tick.C:
			if started {
				continue
			}
			if panelAnswers(dir) {
				started = true
				log.Printf("版本 %s 运行正常", v)
				removeOldVersions(dir, v)
			} else if time.Now().After(deadline) {
				stop()
				return errors.New("面板一直没有响应")
			}
		}
	}
}

func panelAnswers(dir string) bool {
	c, err := loadConfig(dir)
	if err != nil {
		return false
	}
	client := http.Client{Timeout: 2 * time.Second}
	res, err := client.Get("http://127.0.0.1:" + portOf(c.AdminListen) + "/api/setup")
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == http.StatusOK
}

// ── 检查、下载、等合适的时候换上 ─────────────────────────────────────────────

type updateStatus struct {
	State    string    `json:"state"` // none、available（关了自动更新）、downloading、waiting（等人下线）、installing、manual（要重新运行安装包）、error
	Version  string    `json:"version"`
	Released string    `json:"released"`
	Notes    []string  `json:"notes"`
	Error    string    `json:"error"`
	Checked  time.Time `json:"checked_at,omitzero"`
}

type Updater struct {
	dir, home string
	check     chan bool // 管理员在面板里点了按钮；true 表示立即安装

	mu     sync.Mutex
	status updateStatus
	eng    *Engine // 用来看有没有人在线；改设置后会换成新的
}

func (u *Updater) watch(e *Engine) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.eng = e
}

// online 是现在在线的设备数。面板还没起来时当作有人；Hysteria 不正常时谁也连不上，算没有人，
// 不然修好它的那一版就永远装不上了。
func (u *Updater) online() int {
	u.mu.Lock()
	e := u.eng
	u.mu.Unlock()
	if e == nil {
		return 1
	}
	counts, ok, _ := e.Online()
	if !ok {
		return 0
	}
	n := 0
	for _, c := range counts {
		n += c
	}
	return n
}

func newUpdater(dir, home string) *Updater {
	return &Updater{dir: dir, home: home, check: make(chan bool, 1), status: updateStatus{State: "none"}}
}

func (u *Updater) Status() updateStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.status
}

func (u *Updater) set(fn func(s *updateStatus)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	fn(&u.status)
}

// Ask 让它马上检查一次；install 表示不等大家下线，直接装。
func (u *Updater) Ask(install bool) {
	select {
	case <-u.check: // 换掉还没处理的旧请求
	default:
	}
	u.check <- install
}

// Run 定期检查更新，直到 ctx 结束。装好新版本后调用 restart，由底座换上。
func (u *Updater) Run(ctx context.Context, restart func()) {
	if parseVersion(version) == nil {
		return // 开发版本
	}
	interval, _ := time.ParseDuration(updateInterval)
	next := time.Now().Add(min(interval, 20*time.Second))
	quietSince := time.Time{} // 从什么时候开始没人在线
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		install := false
		select {
		case <-ctx.Done():
			return
		case install = <-u.check:
			next = time.Time{}
		case <-tick.C:
		}
		if time.Now().After(next) {
			next = time.Now().Add(interval)
			auto := true
			if c, err := loadConfig(u.dir); err == nil {
				auto = !c.NoAutoUpdate && !c.needsSetup() // 正在做首次设置时别打断
			}
			if err := u.fetch(ctx, auto || install); err != nil && ctx.Err() == nil {
				log.Printf("检查更新失败: %v", err)
				u.set(func(s *updateStatus) { s.State, s.Error = "error", err.Error() })
			}
		}
		if u.Status().State != "waiting" {
			continue
		}
		// 更新会让在线的人断开，正在打的游戏也会被关掉，所以等到没人在线满一分钟才换。
		if u.online() > 0 {
			quietSince = time.Time{}
		} else if quietSince.IsZero() {
			quietSince = time.Now()
		}
		if install || !quietSince.IsZero() && time.Since(quietSince) >= min(interval, time.Minute) {
			log.Printf("换用版本 %s", u.Status().Version)
			u.set(func(s *updateStatus) { s.State = "installing" })
			restart()
			return
		}
	}
}

// fetch 看一眼有没有新版本；download 为真时下载好，等着换上。
func (u *Updater) fetch(ctx context.Context, download bool) error {
	raw, err := u.get(ctx, "update.json", 1<<20, 30*time.Second)
	if err != nil {
		return err
	}
	sig, err := u.get(ctx, "update.json.sig", 1<<10, 30*time.Second)
	if err != nil {
		return err
	}
	m, err := parseManifest(raw, sig)
	if err != nil {
		return err
	}
	set := func(state string) {
		u.set(func(s *updateStatus) {
			*s = updateStatus{State: state, Version: m.Version, Released: m.Released, Notes: m.Notes, Checked: time.Now()}
		})
	}
	asset, ok := m.Assets[runtime.GOOS]
	target := filepath.Join(appDir(u.dir), m.Version)
	if !newerVersion(m.Version, version) || !ok {
		set("none")
		return nil
	}
	if _, err := os.Stat(filepath.Join(target, failedMark)); err == nil {
		set("manual")
		u.set(func(s *updateStatus) {
			s.Error = "自动安装这个版本没有成功，已经退回原来的版本。"
		})
		return nil
	}
	if have := hysteriaVersion(u.home); have != "" && have != m.Hysteria {
		set("manual")
		return nil
	}
	if stagedVersion(u.dir, version) == m.Version {
		set("waiting")
		return nil
	}
	if !download {
		set("available")
		return nil
	}
	set("downloading")
	log.Printf("下载版本 %s", m.Version)
	data, err := u.get(ctx, asset.Name, asset.Size, 30*time.Minute)
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != asset.SHA256 {
		return errors.New("下载的文件校验值不对")
	}
	tmp := target + ".new"
	defer os.RemoveAll(tmp)
	if err := unpack(data, tmp); err != nil {
		return err
	}
	for name, b := range map[string][]byte{"update.json": raw, "update.json.sig": sig} {
		if err := os.WriteFile(filepath.Join(tmp, name), b, 0o600); err != nil {
			return err
		}
	}
	os.RemoveAll(target)
	if err := os.Rename(tmp, target); err != nil {
		return err
	}
	if stagedVersion(u.dir, version) != m.Version {
		return errors.New("更新包不完整")
	}
	set("waiting")
	return nil
}

func (u *Updater) get(ctx context.Context, name string, limit int64, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", updateURL+"/"+name, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("连不上 GitHub: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub 回答 %d（%s）", res.StatusCode, name)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("%s 比预期的大", name)
	}
	return data, err
}

func unpack(data []byte, out string) error {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	os.RemoveAll(out)
	for _, f := range z.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if !filepath.IsLocal(f.Name) {
			return fmt.Errorf("更新包里有不该有的路径 %q", f.Name)
		}
		dst := filepath.Join(out, filepath.FromSlash(f.Name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		r, err := f.Open()
		if err != nil {
			return err
		}
		mode := os.FileMode(0o600)
		if f.Name == binaryName() {
			mode = 0o700
		}
		w, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err == nil {
			_, err = io.Copy(w, r)
			err = errors.Join(err, w.Close())
		}
		r.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// hysteriaVersion 问安装目录里的 Hysteria 是哪一版。没有它时（开发和测试）返回空。
func hysteriaVersion(home string) string {
	out, _ := exec.Command(hysteriaPath(home), "version").Output()
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "Version:"); ok {
			return strings.TrimPrefix(strings.TrimSpace(v), "v")
		}
	}
	return ""
}

func (a *Admin) handleUpdateServer(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Install bool `json:"install"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	a.updater.Ask(in.Install)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
