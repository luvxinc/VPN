package main

import (
	"context"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

const serviceName = "MoneypowerVPNServer" // 和 installer/windows.nsi 里的一致

type service struct{ main func(ctx context.Context) }

func (s service) Execute(_ []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { s.main(ctx); close(done) }()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case <-done: // 自己退出了：报告失败，让系统按恢复策略重启
			return false, 1
		case r := <-req:
			switch r.Cmd {
			case svc.Interrogate:
				status <- r.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending, WaitHint: 10000}
				cancel()
				<-done
				return false, 0
			}
		}
	}
}

// runAsService 由系统服务管理器启动时（安装程序注册服务时带了 --service）按服务运行；
// 手动在命令行里启动时按 Ctrl+C 退出。
func runAsService(asService bool, dir string, main func(ctx context.Context)) {
	if asService {
		if f, err := openLog(dir, "panel.log"); err == nil { // 服务没有控制台，日志写进文件
			log.SetOutput(f)
		}
		if err := svc.Run(serviceName, service{main}); err != nil {
			log.Fatalf("服务运行失败: %v", err)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	main(ctx)
}

func askToStop(p *os.Process) { p.Kill() }

// tieToParent 把子进程放进一个作业对象：主进程无论怎么退出，系统都会一起结束它，不会占着端口。
func tieToParent(p *os.Process) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(p.Pid))
	if err != nil {
		windows.CloseHandle(job)
		return
	}
	defer windows.CloseHandle(h)
	windows.AssignProcessToJobObject(job, h) // job 句柄故意不关：进程退出时由系统关闭，从而触发清理
}

func defaultGateway() string {
	cmd := exec.Command("route", "print", "-4", "0.0.0.0")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, _ := cmd.Output()
	return parseRoutePrint(string(out))
}
