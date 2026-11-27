// VPN 是 Windows 上的登录器。
//
// 它自己不处理任何网络流量：流量由官方的 sing-box 通过系统虚拟网卡转发到家里的
// Hysteria 2 服务器。这个程序只负责三件事：显示登录界面、按用户名密码生成 sing-box
// 配置、启动和停止 sing-box。
//
// 同一个 exe 有两种运行方式：
//   - 直接运行：普通权限，显示界面
//   - --core：管理员权限，守着 sing-box（创建虚拟网卡需要管理员）
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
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
	if err := uiMain(); err != nil {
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
		dataDir = filepath.Join(base, "VPN")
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

func uiMain() error {
	appDir, dataDir, err := resolveDirs()
	if err != nil {
		return fmt.Errorf("无法确定程序目录：%w", err)
	}
	if showExisting(dataDir) {
		return nil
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

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("无法启动本机界面服务：%w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	instPath := filepath.Join(dataDir, "instance.json")
	inst, _ := json.Marshal(instanceInfo{Port: port, Token: app.token})
	os.WriteFile(instPath, inst, 0o600)
	defer os.Remove(instPath)

	srv := &http.Server{Handler: app.Handler(port), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go app.background(ctx)

	if os.Getenv("VPN_NO_UI") == "1" {
		fmt.Println(app.uiURL(port)) // 测试用：把地址打印出来，不开窗口
	} else {
		openUI(app.uiURL(port))
	}

	<-app.quit
	app.Disconnect("")
	return nil
}
