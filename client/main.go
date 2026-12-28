// Moneypower VPN 的 Windows 客户端。
//
// 它自己不处理任何网络流量：流量由官方的 sing-box 通过系统虚拟网卡转发到自己的
// Hysteria 2 服务器。这个程序只负责三件事：显示登录界面、按用户名密码生成 sing-box
// 配置、启动和停止 sing-box。
//
// 同一个 exe 有两种运行方式：
//   - 直接运行：普通权限，显示界面
//   - --core：管理员权限，守着 sing-box（创建虚拟网卡需要管理员）
//
// 更新完成后，旧进程会用 --resume 端口 口令 启动新版本，接管原来的窗口。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "--core" {
		os.Exit(coreMain(os.Args[2:]))
	}
	if len(os.Args) >= 2 && os.Args[1] == "--version" {
		fmt.Println(version)
		return
	}
	var resume instanceInfo
	if len(os.Args) == 4 && os.Args[1] == "--resume" {
		resume.Port, _ = strconv.Atoi(os.Args[2])
		resume.Token = os.Args[3]
	}
	if err := uiMain(resume); err != nil {
		fatalBox(err.Error())
		os.Exit(1)
	}
}

func resolveDirs() (appDir, dataDir string, err error) {
	if appDir = os.Getenv("VPN_APPDIR"); appDir == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", "", err
		}
		appDir = filepath.Dir(exe)
	}
	if dataDir = os.Getenv("VPN_DATADIR"); dataDir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return "", "", err
		}
		dataDir = filepath.Join(base, "MoneypowerVPN")
	}
	return appDir, dataDir, os.MkdirAll(dataDir, 0o755)
}

type instanceInfo struct {
	Port  int    `json:"port"`
	Token string `json:"token"`
}

// showExisting 检查是否已经有一个实例在运行；有的话让它把窗口重新打开。
func showExisting(dataDir string) bool {
	b, err := os.ReadFile(filepath.Join(dataDir, "instance.json"))
	if err != nil {
		return false
	}
	var inst instanceInfo
	if json.Unmarshal(b, &inst) != nil || inst.Port == 0 {
		return false
	}
	req, _ := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d/api/show", inst.Port), nil)
	req.Header.Set("X-Token", inst.Token)
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// listenLocal 监听本机端口。更新后重启时要接着用原来的端口，等旧进程退出让出来。
func listenLocal(port int) (net.Listener, error) {
	if port > 0 {
		for i := 0; i < 75; i++ {
			if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
				return ln, nil
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	return net.Listen("tcp", "127.0.0.1:0")
}

func uiMain(resume instanceInfo) error {
	appDir, dataDir, err := resolveDirs()
	if err != nil {
		return fmt.Errorf("无法确定程序目录：%w", err)
	}
	resuming := resume.Port > 0 && resume.Token != ""
	if !resuming && showExisting(dataDir) {
		return nil
	}
	if !resuming { // 上次下载好了更新但没来得及装（比如直接关机了），现在装上再打开
		if exe, rollback, err := applyStaged(appDir); err == nil {
			if exec.Command(exe).Start() == nil {
				return nil
			}
			rollback()
		}
	}
	profile, err := loadProfile(appDir)
	if err != nil {
		return fmt.Errorf("%w\n\n请把整个文件夹完整解压后再运行，不要只拿出 exe。", err)
	}
	if _, err := os.Stat(filepath.Join(appDir, coreBinaryName)); err != nil {
		return fmt.Errorf("找不到 %s。\n\n请把整个文件夹完整解压后再运行；如果被杀毒软件删除了，请把这个文件夹加入信任。", coreBinaryName)
	}
	app, err := newApp(profile, appDir, dataDir)
	if err != nil {
		return err
	}

	var login resumeLogin
	if resuming {
		app.token = resume.Token
		login = readResumeLogin(os.Stdin)
	}
	ln, err := listenLocal(resume.Port)
	if err != nil {
		return fmt.Errorf("无法启动本机界面服务：%w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	app.port = port
	go cleanupUpdate(appDir)
	instPath := filepath.Join(dataDir, "instance.json")
	inst, _ := json.Marshal(instanceInfo{Port: port, Token: app.token})
	os.WriteFile(instPath, inst, 0o600)
	defer os.Remove(instPath)

	srv := &http.Server{Handler: app.Handler(port), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go app.background(ctx)

	switch {
	case os.Getenv("VPN_NO_UI") == "1":
		fmt.Println(app.uiURL(port)) // 测试用：把地址打印出来，不开窗口
	case resuming && port == resume.Port:
		// 原来的窗口会自己接上；如果用户已经把它关了，就开一个新的。
		time.AfterFunc(resumeWait, func() {
			app.mu.Lock()
			seen := app.uiSeen
			app.mu.Unlock()
			if !seen {
				openUI(app.uiURL(port))
			}
		})
	default:
		openUI(app.uiURL(port))
	}

	if login.Password != "" { // 更新前是连着的，自动连回去
		go app.Connect(login.Username, login.Password, login.Mode, login.Remember)
	}

	<-app.quit
	app.Disconnect("")
	app.mu.Lock()
	staged := app.update != nil && app.update.Phase == phaseStaged
	app.mu.Unlock()
	if staged {
		applyStaged(appDir) // 退出时顺手装上，下次打开就是新版本
	}
	return nil
}
