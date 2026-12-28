package main

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

// Supervisor 负责让官方 Hysteria 一直运行：退出了就重启，配置变了就换新配置重启。
type Supervisor struct {
	dir, bin string
	restart  chan struct{}
}

func hysteriaPath(home string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(home, "hysteria.exe")
	}
	return filepath.Join(home, "hysteria")
}

// newSupervisor 在安装目录里找 hysteria。找不到就返回 nil，由外部自己启动（开发和测试时）。
func newSupervisor(dir, home string) *Supervisor {
	bin := hysteriaPath(home)
	if _, err := os.Stat(bin); err != nil {
		log.Printf("没有 %s，不负责启动 Hysteria", bin)
		return nil
	}
	return &Supervisor{dir: dir, bin: bin, restart: make(chan struct{}, 1)}
}

func (s *Supervisor) Restart() {
	if s == nil {
		return
	}
	select {
	case s.restart <- struct{}{}:
	default:
	}
}

// Run 一直运行到 ctx 结束。还没完成首次设置时先等着。
func (s *Supervisor) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if c, err := loadConfig(s.dir); err != nil || c.needsSetup() {
			select {
			case <-ctx.Done():
			case <-s.restart:
			}
			continue
		}
		select { // 即将用最新配置启动，之前攒下的重启请求不用再处理
		case <-s.restart:
		default:
		}
		started := time.Now()
		asked, err := s.runOnce(ctx)
		if err != nil {
			log.Printf("Hysteria 退出: %v", err)
		}
		if !asked && time.Since(started) < 10*time.Second { // 一启动就退出：别疯狂重试
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
		}
	}
}

// runOnce 运行一次 Hysteria，直到它退出。asked 表示是我们让它停的。
func (s *Supervisor) runOnce(ctx context.Context) (asked bool, err error) {
	args := []string{s.bin, "server", "--disable-update-check", "-c", hyPath(s.dir)}
	if runtime.GOOS == "darwin" { // Windows 上靠低权限的服务账号和防火墙规则，见 installer/windows.nsi
		args = append([]string{"/usr/bin/sandbox-exec", "-f", sandboxPath(s.dir)}, args...)
	}
	out, err := openLog(s.dir, "hysteria.log")
	if err != nil {
		return false, err
	}
	defer out.Close()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = s.dir, out, out
	if err := cmd.Start(); err != nil {
		return false, err
	}
	tieToParent(cmd.Process)
	log.Printf("Hysteria 已启动 (pid %d)", cmd.Process.Pid)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		return false, err
	case <-ctx.Done():
	case <-s.restart:
		log.Printf("用新的配置重启 Hysteria")
	}
	askToStop(cmd.Process)
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		cmd.Process.Kill()
		<-exited
	}
	return true, nil
}

const maxLogSize = 5 << 20

// openLog 打开日志文件；太大时把旧的改名留一份。
func openLog(dir, name string) (*os.File, error) {
	path := filepath.Join(dir, "logs", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if st, err := os.Stat(path); err == nil && st.Size() > maxLogSize {
		os.Rename(path, path+".old")
	}
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}
