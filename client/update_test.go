package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestNewerVersion(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"2.2.1", "2.2.0", true}, {"2.10.0", "2.9.9", true}, {"3.0.0", "2.99.99", true},
		{"2.2.0", "2.2.0", false}, {"2.1.9", "2.2.0", false},
		{"", "2.2.0", false}, {"2.3", "2.2.0", false}, {"9.9.9", "dev", false}, {"2.-3.0", "2.2.0", false},
	} {
		if got := newerVersion(c.a, c.b); got != c.want {
			t.Errorf("newerVersion(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "<没有>"
	}
	return string(b)
}

func TestSwapFilesAndRollback(t *testing.T) {
	app, work := t.TempDir(), t.TempDir()
	staged, old := filepath.Join(work, "new"), filepath.Join(work, "old")
	write(t, filepath.Join(app, "a.exe"), "旧a")
	write(t, filepath.Join(app, "rules", "x.srs"), "旧x")
	write(t, filepath.Join(app, "用户自己的.txt"), "别动")
	files := []manifestFile{{Path: "a.exe"}, {Path: "rules/x.srs"}, {Path: "new/b.dll"}}
	stage := func() {
		write(t, filepath.Join(staged, "a.exe"), "新a")
		write(t, filepath.Join(staged, "rules", "x.srs"), "新x")
		write(t, filepath.Join(staged, "new", "b.dll"), "新b")
	}
	check := func(when, a, x, b string) {
		t.Helper()
		if ga, gx, gb := read(filepath.Join(app, "a.exe")), read(filepath.Join(app, "rules", "x.srs")), read(filepath.Join(app, "new", "b.dll")); ga != a || gx != x || gb != b {
			t.Errorf("%s：文件内容不对 %s %s %s", when, ga, gx, gb)
		}
		if read(filepath.Join(app, "用户自己的.txt")) != "别动" {
			t.Errorf("%s：动了不该动的文件", when)
		}
	}

	stage()
	rollback, err := swapFiles(app, staged, old, files)
	if err != nil {
		t.Fatal(err)
	}
	check("替换后", "新a", "新x", "新b")
	rollback()
	check("还原后", "旧a", "旧x", "<没有>")

	// 换到一半失败（少一个文件）：必须自动全部还原
	stage()
	os.Remove(filepath.Join(staged, "new", "b.dll"))
	if _, err := swapFiles(app, staged, old, files); err == nil {
		t.Fatal("缺文件时应该报错")
	}
	check("中途失败后", "旧a", "旧x", "<没有>")
}

// updateServer 同时扮演本机代理和服务器上的客户端接口。
func updateServer(t *testing.T, version string, files map[string]string, corrupt bool) (*httptest.Server, *[]string) {
	m := manifest{Version: version, Released: "2027-01-05", Notes: []string{"更快"}, Exe: "app.exe"}
	gz := map[string][]byte{}
	for path, content := range files {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		zw.Write([]byte(content))
		zw.Close()
		gz[path] = buf.Bytes()
		sum := sha256.Sum256([]byte(content))
		if corrupt {
			sum[0]++
		}
		m.Files = append(m.Files, manifestFile{Path: path, SHA256: hex.EncodeToString(sum[:]), Size: int64(buf.Len())})
	}
	var fetched []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "tom" || p != "pw" || r.URL.Host != "vpn.internal:28083" {
			t.Errorf("请求不对: %s %s", u, r.URL)
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/api/client/manifest":
			json.NewEncoder(w).Encode(m)
		case "/api/client/file":
			path := r.URL.Query().Get("path")
			fetched = append(fetched, path)
			w.Write(gz[path])
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &fetched
}

func updateApp(t *testing.T, srv *httptest.Server) *App {
	a := newTestApp(t)
	u, _ := url.Parse(srv.URL)
	a.probePort, _ = strconv.Atoi(u.Port())
	a.username, a.password, a.state, a.installPause = "tom", "pw", stConnected, 0
	old := version
	version = "2.2.0"
	t.Cleanup(func() { version = old })
	return a
}

func (a *App) snapshot() Update {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.update == nil {
		return Update{}
	}
	return *a.update
}

func waitPhase(t *testing.T, a *App, phase string) Update {
	t.Helper()
	for i := 0; i < 200; i++ {
		if u := a.snapshot(); u.Phase == phase {
			return u
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("没有等到 %s，当前 %+v", phase, a.snapshot())
	return Update{}
}

func TestUpdateDownloadsOnlyChangedFiles(t *testing.T) {
	srv, fetched := updateServer(t, "2.3.0", map[string]string{"app.exe": "不能执行的新程序", "same.dll": "没变"}, false)
	a := updateApp(t, srv)
	write(t, filepath.Join(a.appDir, "app.exe"), "旧程序")
	write(t, filepath.Join(a.appDir, "same.dll"), "没变")

	a.noticeVersion("2.2.0")
	if a.snapshot().Phase != "" {
		t.Error("版本相同时不应该提示更新")
	}
	a.noticeVersion("2.3.0")
	u := waitPhase(t, a, phaseStaged) // 不用点，后台就下载好了
	if u.Version != "2.3.0" || u.Released != "2027-01-05" || len(u.Notes) != 1 || len(u.changed) != 1 || u.Size != u.changed[0].Size {
		t.Errorf("更新信息不对: %+v", u)
	}

	// 新程序启动不了：必须还原旧程序，并把原因告诉用户
	a.StartUpdate()
	u = waitPhase(t, a, phaseError)
	if len(*fetched) != 1 || (*fetched)[0] != "app.exe" {
		t.Errorf("应该只下载有变化的文件: %v", *fetched)
	}
	if got := read(filepath.Join(a.appDir, "app.exe")); got != "旧程序" {
		t.Errorf("更新失败后没有还原旧程序: %s", got)
	}
	if u.Error == "" || a.state != stIdle || a.message == "" {
		t.Errorf("失败原因没有告诉用户: %+v %s", u, a.message)
	}
}

func TestUpdateRejectsBadFiles(t *testing.T) {
	srv, _ := updateServer(t, "2.3.0", map[string]string{"app.exe": "被篡改"}, true)
	a := updateApp(t, srv)
	write(t, filepath.Join(a.appDir, "app.exe"), "旧程序")
	a.noticeVersion("2.3.0")
	for a.snapshot().retryAt.IsZero() { // 后台下载失败：不打扰用户，过一会儿再试
		time.Sleep(10 * time.Millisecond)
	}
	if u := a.snapshot(); u.Phase != phaseReady || u.Error != "" {
		t.Errorf("后台下载失败不应该提示: %+v", u)
	}
	a.StartUpdate()
	waitPhase(t, a, phaseError)
	if a.state != stConnected || read(filepath.Join(a.appDir, "app.exe")) != "旧程序" {
		t.Error("校验不过时不应该断线，也不应该动任何文件")
	}

	srv, _ = updateServer(t, "2.3.0", map[string]string{"app.exe": "x", "../evil.exe": "x"}, false)
	b := updateApp(t, srv)
	if _, err := b.fetchUpdate(); err == nil {
		t.Error("清单里有程序目录以外的路径时必须拒绝")
	}
}

func TestApplyStagedChecksFiles(t *testing.T) {
	old := version
	version = "2.2.0"
	defer func() { version = old }()
	dir := t.TempDir()
	stage := func(v, content string) {
		write(t, filepath.Join(dir, "a.exe"), "旧")
		write(t, filepath.Join(dir, updateDir, "new", "a.exe"), content)
		sum := sha256.Sum256([]byte("新"))
		b, _ := json.Marshal(stagedUpdate{Version: v, Exe: "a.exe", Files: []manifestFile{{Path: "a.exe", SHA256: hex.EncodeToString(sum[:])}}})
		write(t, filepath.Join(dir, updateDir, stagedFile), string(b))
	}
	if _, _, err := applyStaged(dir); err == nil {
		t.Error("没有更新时不应该成功")
	}
	stage("2.3.0", "坏了")
	if _, _, err := applyStaged(dir); err == nil || read(filepath.Join(dir, "a.exe")) != "旧" {
		t.Error("文件不完整时不能换")
	}
	stage("2.2.0", "新")
	if _, _, err := applyStaged(dir); err == nil || read(filepath.Join(dir, "a.exe")) != "旧" {
		t.Error("不比现在新的不能换")
	}
	stage("2.3.0", "新")
	if exe, _, err := applyStaged(dir); err != nil || read(exe) != "新" {
		t.Errorf("应该换上: %v", err)
	}
	if _, _, err := applyStaged(dir); err == nil {
		t.Error("同一个更新只装一次")
	}
}
