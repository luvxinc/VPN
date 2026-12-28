package main

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 自动更新。
//
// 新版本的信息和文件都经 VPN 隧道从自己的服务器取得：隧道用固定的公钥指纹验证服务器，
// 每个文件再核对清单里的 SHA-256。只下载内容有变化的文件。
//
// 替换文件时，旧文件先挪进 updateDir 而不是删除：Windows 不允许覆盖正在运行的程序，但允许改名；
// 任何一步失败都能原样挪回来。

const (
	updateDir     = ".moneypower-update" // 放在程序目录里，保证和程序在同一个磁盘分区，改名才能成功
	stallTimeout  = 30 * time.Second     // 下载多久没有新数据就算失败
	resumeWait    = 15 * time.Second     // 更新重启后，等原来的窗口重新连上的时间
	updateRetry   = time.Minute          // 后台下载失败后多久再试
	quietSpeed    = 256 << 10            // 后台下载的限速，字节每秒
	stagedFile    = "ready.json"
	phaseReady    = "available"   // 发现了新版本，正在后台下载
	phaseStaged   = "ready"       // 已经下载好，等合适的时候安装
	phaseDownload = "downloading" // 用户点了「立即更新」，正在等它下完
	phaseInstall  = "installing"
	phaseError    = "error"
)

type manifest struct {
	Version  string         `json:"version"`
	Released string         `json:"released"`
	Notes    []string       `json:"notes"`
	Exe      string         `json:"exe"`
	Files    []manifestFile `json:"files"`
}

type manifestFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"` // 压缩后的下载大小
}

// Update 是给界面看的更新状态。
type Update struct {
	Version  string   `json:"version"`
	Released string   `json:"released"`
	Notes    []string `json:"notes"`
	Size     int64    `json:"size"` // 实际需要下载的大小
	Phase    string   `json:"phase"`
	Progress int      `json:"progress"`
	Error    string   `json:"error"`

	exe     string
	changed []manifestFile
	working bool // 正在下载
	retryAt time.Time
}

// newerVersion 判断 a 是否比 b 新。任何一个不是 x.y.z 形式时返回 false（开发版不提示更新）。
func newerVersion(a, b string) bool {
	pa, okA := parseVersion(a)
	pb, okB := parseVersion(b)
	if !okA || !okB {
		return false
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

func parseVersion(s string) (out [3]int, ok bool) {
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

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

// tunnelGet 经隧道请求服务器上的客户端接口（和 me_url 同一个地址）。
func (a *App) tunnelGet(ctx context.Context, path string) (*http.Response, error) {
	a.mu.Lock()
	username, password, port, server := a.username, a.password, a.probePort, a.profile
	a.mu.Unlock()
	base, err := url.Parse(server.MeURL)
	if err != nil {
		return nil, err
	}
	ref, err := url.Parse(path)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", base.ResolveReference(ref).String(), nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(username, password)
	proxyURL := &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", port)}
	client := &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true, ResponseHeaderTimeout: stallTimeout,
	}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("服务器返回 %d", resp.StatusCode)
	}
	return resp, nil
}

// noticeVersion 在每次探测成功后调用：服务器上有更新的版本，就取清单、算出要下载什么，然后提示用户。
func (a *App) noticeVersion(latest string) {
	if !newerVersion(latest, version) {
		return
	}
	a.mu.Lock()
	busy := a.checkingUpdate || (a.update != nil && (a.update.Version == latest || a.update.working ||
		a.update.Phase == phaseDownload || a.update.Phase == phaseInstall))
	if u := a.update; busy && u != nil && u.Phase == phaseReady && !u.working && time.Now().After(u.retryAt) {
		go a.prepare() // 上次后台下载没成功，再试一次
	}
	if !busy {
		a.checkingUpdate = true
	}
	a.mu.Unlock()
	if busy {
		return
	}
	go func() {
		u, err := a.fetchUpdate()
		a.mu.Lock()
		defer a.mu.Unlock()
		a.checkingUpdate = false
		if err == nil && u != nil { // 失败就等下一次探测再试，不打扰用户
			a.update = u
			go a.prepare()
		}
	}()
}

func (a *App) fetchUpdate() (*Update, error) {
	ctx, cancel := context.WithTimeout(context.Background(), stallTimeout)
	defer cancel()
	resp, err := a.tunnelGet(ctx, "/api/client/manifest")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var m manifest
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&m); err != nil {
		return nil, err
	}
	if !newerVersion(m.Version, version) {
		return nil, nil
	}
	u := &Update{Version: m.Version, Released: m.Released, Notes: m.Notes, Phase: phaseReady, exe: m.Exe}
	if u.Notes == nil {
		u.Notes = []string{}
	}
	hasExe := false
	for _, f := range m.Files {
		// 清单来自自己的服务器，但仍然不允许写到程序目录以外
		if !filepath.IsLocal(filepath.FromSlash(f.Path)) || strings.HasPrefix(f.Path, updateDir) || len(f.SHA256) != 64 {
			return nil, fmt.Errorf("更新清单不合法: %q", f.Path)
		}
		hasExe = hasExe || f.Path == m.Exe
		if fileSHA256(filepath.Join(a.appDir, filepath.FromSlash(f.Path))) != f.SHA256 {
			u.changed = append(u.changed, f)
			u.Size += f.Size
		}
	}
	if !hasExe {
		return nil, errors.New("更新清单里没有主程序")
	}
	return u, nil
}

func (a *App) setUpdate(fn func(u *Update)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.update != nil {
		fn(a.update)
	}
}

// ── 后台下载，找不打扰人的时候安装 ───────────────────────────────────────────
//
// 发现新版本就在后台限速下载。下好以后，用户断开、退出，或者下次打开程序时自动装上，不用等。
// 用户点「立即更新」时不再限速，装好后自动连回去。

// prepare 把更新下载好。同一时间只有一个在跑；后台下载失败不打扰用户，过一会儿再试。
func (a *App) prepare() {
	a.mu.Lock()
	u := a.update
	if u == nil || u.working || a.state != stConnected || u.Phase == phaseStaged || u.Phase == phaseInstall {
		a.mu.Unlock()
		return
	}
	u.working = true
	job := *u
	a.mu.Unlock()

	err := a.downloadAll(&job)
	a.mu.Lock()
	defer a.mu.Unlock()
	u.working = false
	asked := u.Phase == phaseDownload // 用户在等
	switch {
	case err == nil && asked:
		u.Phase, u.Progress = phaseInstall, 100
		go a.install(job, true)
	case err == nil:
		u.Phase = phaseStaged
	case asked:
		u.Phase, u.Error = phaseError, err.Error()
	default:
		u.retryAt = time.Now().Add(updateRetry)
	}
}

// StartUpdate 是用户点了「立即更新」。重复点击、没有更新时不做任何事。
func (a *App) StartUpdate() {
	a.mu.Lock()
	defer a.mu.Unlock()
	u := a.update
	switch {
	case u == nil:
	case u.Phase == phaseStaged:
		u.Phase, u.Progress = phaseInstall, 100
		go a.install(*u, a.state == stConnected)
	case a.state == stConnected && (u.Phase == phaseReady || u.Phase == phaseError):
		u.Phase, u.Error = phaseDownload, ""
		go a.prepare() // 后台已经在下的话，它会接着下完，然后直接安装
	}
}

// installIfStaged 在用户自己断开之后调用：反正已经断开了，顺手装上。
func (a *App) installIfStaged() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if u := a.update; u != nil && u.Phase == phaseStaged {
		u.Phase, u.Progress = phaseInstall, 100
		go a.install(*u, false)
	}
}

func (a *App) downloadAll(job *Update) error {
	staged := filepath.Join(a.appDir, updateDir, "new")
	if err := os.MkdirAll(staged, 0o755); err != nil {
		return errors.New("程序所在的文件夹不能写入。请把整个文件夹移到桌面或「文档」里再更新。")
	}
	var done int64
	for _, f := range job.changed {
		dst := filepath.Join(staged, filepath.FromSlash(f.Path))
		if fileSHA256(dst) != f.SHA256 { // 上次已经下好的不重复下
			start := time.Now()
			err := a.download(f, dst, func(n int64) {
				waiting := false
				a.setUpdate(func(u *Update) {
					if job.Size > 0 {
						u.Progress = int(min(99, (done+n)*100/job.Size))
					}
					waiting = u.Phase == phaseDownload
				})
				if ahead := time.Duration(n)*time.Second/quietSpeed - time.Since(start); !waiting && ahead > 0 {
					time.Sleep(min(ahead, time.Second)) // 后台下载时限速，别影响正在打的游戏
				}
			})
			if err != nil {
				return fmt.Errorf("下载失败，请重试（%v）", err)
			}
		}
		done += f.Size
	}
	b, _ := json.Marshal(stagedUpdate{Version: job.Version, Exe: job.exe, Files: job.changed})
	return os.WriteFile(filepath.Join(a.appDir, updateDir, stagedFile), b, 0o644)
}

// install 换上已经下载好的新版本并重启程序。reconnect 表示重启后自动连回去。
func (a *App) install(job Update, reconnect bool) {
	time.Sleep(a.installPause) // 让界面来得及显示「正在安装」
	a.mu.Lock()
	login := resumeLogin{Username: a.username, Password: a.password, Mode: a.mode, Remember: a.settings.Remember}
	a.mu.Unlock()
	a.Disconnect("")
	if !reconnect {
		login = resumeLogin{}
	}
	exe, rollback, err := applyStaged(a.appDir)
	if err == nil {
		if err = a.relaunch(exe, login); err == nil {
			a.Quit()
			return
		}
		rollback()
	}
	msg := "更新没有装上，已恢复原来的版本，可以继续使用（" + err.Error() + "）"
	a.mu.Lock()
	a.state, a.message = stIdle, msg
	if a.update != nil {
		a.update.Phase, a.update.Error = phaseError, msg
	}
	a.mu.Unlock()
}

// stagedUpdate 记在 updateDir/stagedFile 里，说明新文件已经全部下载并核对过。
type stagedUpdate struct {
	Version string         `json:"version"`
	Exe     string         `json:"exe"`
	Files   []manifestFile `json:"files"`
}

var errNothingStaged = errors.New("没有下载好的更新")

// applyStaged 把下载好的文件换进程序目录，返回新的主程序。换之前再核对一次，缺了坏了都不换。
func applyStaged(appDir string) (exe string, rollback func(), err error) {
	work := filepath.Join(appDir, updateDir)
	b, err := os.ReadFile(filepath.Join(work, stagedFile))
	var st stagedUpdate
	if err != nil || json.Unmarshal(b, &st) != nil || !newerVersion(st.Version, version) || !filepath.IsLocal(filepath.FromSlash(st.Exe)) {
		return "", nil, errNothingStaged
	}
	os.Remove(filepath.Join(work, stagedFile)) // 只试一次，失败了就重新下载
	for _, f := range st.Files {
		rel := filepath.FromSlash(f.Path)
		if !filepath.IsLocal(rel) || fileSHA256(filepath.Join(work, "new", rel)) != f.SHA256 {
			return "", nil, errors.New("下载好的文件不完整，可能被杀毒软件删除了")
		}
	}
	rollback, err = swapFiles(appDir, filepath.Join(work, "new"), filepath.Join(work, "old"), st.Files)
	return filepath.Join(appDir, filepath.FromSlash(st.Exe)), rollback, err
}

// resumeLogin 是更新重启时交给新版本的登录信息，经管道传递，不写进文件，也不出现在命令行里。
type resumeLogin struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Mode     string `json:"mode"`
	Remember bool   `json:"remember"`
}

func readResumeLogin(r io.Reader) (l resumeLogin) {
	json.NewDecoder(io.LimitReader(r, 1<<16)).Decode(&l)
	return l
}

type countingReader struct {
	r  io.Reader
	n  int64
	on func(int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if n > 0 {
		c.on(c.n)
	}
	return n, err
}

// download 下载一个文件并核对 SHA-256，核对不过就不留下任何东西。
func (a *App) download(f manifestFile, dst string, progress func(int64)) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp, err := a.tunnelGet(ctx, "/api/client/file?path="+url.QueryEscape(f.Path))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	watchdog := time.AfterFunc(stallTimeout, cancel)
	defer watchdog.Stop()
	zr, err := gzip.NewReader(&countingReader{r: resp.Body, on: func(n int64) {
		watchdog.Reset(stallTimeout)
		progress(n)
	}})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst+".part", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), zr)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
		err = errors.New("文件校验不一致")
	}
	if err != nil {
		os.Remove(dst + ".part")
		return err
	}
	return os.Rename(dst+".part", dst)
}

// swapFiles 把 staged 里的新文件换进 appDir，旧文件挪进 old。
// 出错时已经全部还原；成功时返回一个可以事后还原的函数。
func swapFiles(appDir, staged, old string, files []manifestFile) (rollback func(), err error) {
	os.RemoveAll(old)
	var undo []func()
	rollback = func() {
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i]()
		}
	}
	for _, f := range files {
		rel := filepath.FromSlash(f.Path)
		dst, src, bak := filepath.Join(appDir, rel), filepath.Join(staged, rel), filepath.Join(old, rel)
		for _, d := range []string{filepath.Dir(dst), filepath.Dir(bak)} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				rollback()
				return nil, err
			}
		}
		if _, serr := os.Stat(dst); serr == nil {
			if err := renameRetry(dst, bak); err != nil {
				rollback()
				return nil, err
			}
			undo = append(undo, func() { renameRetry(bak, dst) })
		}
		if err := renameRetry(src, dst); err != nil {
			rollback()
			return nil, err
		}
		undo = append(undo, func() { renameRetry(dst, src) })
	}
	return rollback, nil
}

// renameRetry 改名；杀毒软件扫描新文件时会短暂占用，稍等再试。
func renameRetry(from, to string) (err error) {
	for i := 0; i < 10; i++ {
		if err = os.Rename(from, to); err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return err
}

// relaunch 启动新版本，让它接着用同一个端口和口令，这样已经打开的窗口会自动接上。
func (a *App) relaunch(exe string, login resumeLogin) error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	b, _ := json.Marshal(login)
	w.Write(b) // 很短，管道放得下，不会卡住
	w.Close()
	cmd := exec.Command(exe, "--resume", strconv.Itoa(a.port), a.token)
	cmd.Stdin = r
	return cmd.Start()
}

// cleanupUpdate 清理上次更新留下的旧文件。旧进程可能还没完全退出，所以多试几次。
func cleanupUpdate(appDir string) {
	for i := 0; i < 20; i++ {
		if os.RemoveAll(filepath.Join(appDir, updateDir)) == nil {
			return
		}
		time.Sleep(time.Second)
	}
}
