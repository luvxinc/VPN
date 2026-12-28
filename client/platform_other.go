//go:build !windows

// 非 Windows 平台只用于开发和自动化测试：不提权、不加密保存的密码。
// 正式分发的客户端只有 Windows 版。

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

const (
	coreBinaryName = "sing-box"
	tunName        = ""
)

func hideWindow(cmd *exec.Cmd) {}

func startCore(exe string, args []string, dir string) error {
	if os.Getenv("VPN_TEST_DENY_ELEVATION") == "1" {
		return errElevationDenied
	}
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

func openUI(url string) {
	if runtime.GOOS == "darwin" {
		exec.Command("open", url).Start()
		return
	}
	exec.Command("xdg-open", url).Start()
}

func fatalBox(msg string) { fmt.Fprintln(os.Stderr, "错误:", msg) }

func isSingboxProcess(pid int) bool {
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	return err == nil && strings.Contains(string(out), "sing-box")
}

// gameProcesses 返回正在运行的魔兽世界和战网进程号。VPN_TEST_GAME_DIR 让同时跑的几套测试互不干扰。
func gameProcesses() []int {
	out, _ := exec.Command("ps", "-axo", "pid=,comm=").Output()
	var pids []int
	for _, line := range strings.Split(string(out), "\n") {
		pid, path, _ := strings.Cut(strings.TrimSpace(line), " ")
		path = strings.TrimSpace(path)
		if isGame(filepath.Base(path)) && strings.Contains(path, os.Getenv("VPN_TEST_GAME_DIR")) {
			n, _ := strconv.Atoi(pid)
			pids = append(pids, n)
		}
	}
	return pids
}

func endProcess(pid int) { syscall.Kill(pid, syscall.SIGKILL) }

func protectSecret(plain []byte) ([]byte, error) { return plain, nil }
func unprotectSecret(enc []byte) ([]byte, error) { return enc, nil }
