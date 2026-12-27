//go:build !windows

package main

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
)

// runAsService 运行 main 直到收到退出信号。macOS 上由 launchd 管理，不需要特殊处理。
func runAsService(_ bool, _ string, main func(ctx context.Context)) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	main(ctx)
}

func askToStop(p *os.Process) { p.Signal(syscall.SIGTERM) }

// tieToParent：launchd 会在主进程退出后清理同组的进程，这里不用做什么。
func tieToParent(*os.Process) {}

func defaultGateway() string {
	out, _ := exec.Command("/sbin/route", "-n", "get", "default").Output()
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "gateway: "); ok {
			return v
		}
	}
	return ""
}
