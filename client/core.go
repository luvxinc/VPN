package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 运行目录里的文件。界面进程（普通权限）和核心守护进程（管理员权限）靠这几个文件沟通，
// 不需要任何进程间句柄或管道，所以两边权限不同也没问题。
const (
	fileConfig = "config.json" // 界面进程写，sing-box 读，启动后即删除（里面有密码）
	fileLog    = "core.log"    // sing-box 的输出
	fileStop   = "stop"        // 界面进程创建它表示「请断开」
	fileAlive  = "alive"       // 界面进程每 2 秒更新一次，表示自己还活着
	fileStatus = "status.json" // 守护进程写：核心当前状态
	fileGuard  = "guard"       // 界面进程在真正连上后创建：从这时起，VPN 一断就关闭游戏
	fileLost   = "lost"        // 界面进程发现隧道不通时创建，表示「掉线了，请关闭游戏」
	filePID    = "singbox.pid" // 上次启动的 sing-box 进程号，用于清理残留
)

type coreStatus struct {
	State  string `json:"state"`  // running / exited
	Reason string `json:"reason"` // stopped / launcher_gone / crashed / start_failed
	Detail string `json:"detail"`
	PID    int    `json:"pid"`
	Closed int    `json:"closed"` // 因为 VPN 断开关掉了几个游戏进程
}

func writeStatus(runDir string, s coreStatus) {
	b, _ := json.Marshal(s)
	tmp := filepath.Join(runDir, fileStatus+".tmp")
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, filepath.Join(runDir, fileStatus))
	}
}

func readStatus(runDir string) (coreStatus, bool) {
	var s coreStatus
	b, err := os.ReadFile(filepath.Join(runDir, fileStatus))
	if err != nil || json.Unmarshal(b, &s) != nil {
		return s, false
	}
	return s, true
}

type coreOptions struct {
	RunDir      string
	AppDir      string
	Poll        time.Duration // 检查间隔
	StaleChecks int           // 心跳连续这么多次没变化，就认为界面进程没了
	ConfigTTL   time.Duration // 启动多久后删掉含密码的配置文件
	Command     func(o coreOptions) *exec.Cmd
}

func defaultCoreOptions(runDir, appDir string) coreOptions {
	return coreOptions{
		RunDir: runDir, AppDir: appDir,
		Poll: 250 * time.Millisecond, StaleChecks: 80, ConfigTTL: 5 * time.Second,
		Command: func(o coreOptions) *exec.Cmd {
			return exec.Command(filepath.Join(o.AppDir, coreBinaryName),
				"run", "-c", filepath.Join(o.RunDir, fileConfig), "-D", o.AppDir)
		},
	}
}

// killStale 清理上一次异常退出时可能残留的 sing-box。
// 只按记录下来的进程号处理，并且先确认它确实是 sing-box，不会误杀其他软件。
func killStale(runDir string) {
	b, err := os.ReadFile(filepath.Join(runDir, filePID))
	if err != nil {
		return
	}
	os.Remove(filepath.Join(runDir, filePID))
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 || !isSingboxProcess(pid) {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		p.Kill()
		time.Sleep(300 * time.Millisecond)
	}
}

// runCore 是核心守护进程的主体：启动 sing-box，然后一直守着它，直到
// 界面进程要求断开、界面进程消失、或者 sing-box 自己退出。
// 在 Windows 上它以管理员权限运行（创建虚拟网卡需要）。
func runCore(o coreOptions) int {
	killStale(o.RunDir)

	logFile, err := os.Create(filepath.Join(o.RunDir, fileLog))
	if err != nil {
		writeStatus(o.RunDir, coreStatus{State: "exited", Reason: "start_failed", Detail: err.Error()})
		return 1
	}
	defer logFile.Close()

	cmd := o.Command(o)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		writeStatus(o.RunDir, coreStatus{State: "exited", Reason: "start_failed", Detail: err.Error()})
		return 1
	}
	os.WriteFile(filepath.Join(o.RunDir, filePID), []byte(strconv.Itoa(cmd.Process.Pid)), 0o644)
	writeStatus(o.RunDir, coreStatus{State: "running", PID: cmd.Process.Pid})

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	closed := 0
	protect := func() {
		if _, err := os.Stat(filepath.Join(o.RunDir, fileGuard)); err == nil {
			closed += closeGames()
		}
	}

	finish := func(reason, detail string) int {
		protect() // 先关游戏，再撤虚拟网卡
		cmd.Process.Kill()
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
		}
		os.Remove(filepath.Join(o.RunDir, fileConfig))
		os.Remove(filepath.Join(o.RunDir, filePID))
		writeStatus(o.RunDir, coreStatus{State: "exited", Reason: reason, Detail: detail, Closed: closed})
		return 0
	}

	started := time.Now()
	configGone := false
	var lastAlive time.Time
	stale := 0
	tick := time.NewTicker(o.Poll)
	defer tick.Stop()
	for {
		select {
		case err := <-exited:
			protect() // 虚拟网卡已经没了，游戏随时会用真实 IP 重连，所以最先做这件事
			os.Remove(filepath.Join(o.RunDir, fileConfig))
			os.Remove(filepath.Join(o.RunDir, filePID))
			detail := ""
			if err != nil {
				detail = err.Error()
			}
			writeStatus(o.RunDir, coreStatus{State: "exited", Reason: "crashed", Detail: detail, Closed: closed})
			return 1
		case <-tick.C:
			if _, err := os.Stat(filepath.Join(o.RunDir, fileStop)); err == nil {
				return finish("stopped", "")
			}
			if lost := filepath.Join(o.RunDir, fileLost); os.Remove(lost) == nil {
				// 隧道不通，但虚拟网卡还在：游戏的流量出不去，不会露出真实 IP。关掉它，等重新连上再玩。
				protect()
				writeStatus(o.RunDir, coreStatus{State: "running", PID: cmd.Process.Pid, Closed: closed})
			}
			// 用「连续多少次没变化」而不是比较时钟：电脑睡眠再唤醒时，
			// 文件时间戳会显得很旧，按时钟算会误判成界面进程没了。
			mtime := time.Time{}
			if fi, err := os.Stat(filepath.Join(o.RunDir, fileAlive)); err == nil {
				mtime = fi.ModTime()
			}
			if mtime.Equal(lastAlive) {
				stale++
			} else {
				stale, lastAlive = 0, mtime
			}
			if stale >= o.StaleChecks {
				return finish("launcher_gone", "")
			}
			if !configGone && time.Since(started) > o.ConfigTTL {
				os.Remove(filepath.Join(o.RunDir, fileConfig))
				configGone = true
			}
		}
	}
}

func coreMain(args []string) int {
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "用法: --core <运行目录> <程序目录>")
		return 2
	}
	return runCore(defaultCoreOptions(args[0], args[1]))
}
