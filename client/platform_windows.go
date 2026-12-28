//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const (
	coreBinaryName = "sing-box.exe"
	tunName        = "MoneypowerVPN"
)

var (
	shell32                = syscall.NewLazyDLL("shell32.dll")
	procShellExecuteW      = shell32.NewProc("ShellExecuteW")
	user32                 = syscall.NewLazyDLL("user32.dll")
	procMessageBoxW        = user32.NewProc("MessageBoxW")
	crypt32                = syscall.NewLazyDLL("crypt32.dll")
	procCryptProtectData   = crypt32.NewProc("CryptProtectData")
	procCryptUnprotectData = crypt32.NewProc("CryptUnprotectData")
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procLocalFree          = kernel32.NewProc("LocalFree")
)

const createNoWindow = 0x08000000

// hideWindow 让控制台子进程 sing-box 不弹黑窗口。
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}

// startCore 以管理员权限启动核心守护进程，系统会弹出 UAC 确认。
// 创建虚拟网卡必须有管理员权限；界面进程本身保持普通权限。
func startCore(exe string, args []string, dir string) error {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = syscall.EscapeArg(a)
	}
	verb, _ := syscall.UTF16PtrFromString("runas")
	file, _ := syscall.UTF16PtrFromString(exe)
	params, _ := syscall.UTF16PtrFromString(strings.Join(quoted, " "))
	cwd, _ := syscall.UTF16PtrFromString(dir)
	ret, _, _ := procShellExecuteW.Call(0,
		uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(file)),
		uintptr(unsafe.Pointer(params)), uintptr(unsafe.Pointer(cwd)), 0 /* SW_HIDE */)
	if ret > 32 {
		return nil
	}
	if ret == 5 { // SE_ERR_ACCESSDENIED：用户在 UAC 提示里点了「否」
		return errElevationDenied
	}
	return fmt.Errorf("ShellExecute 返回 %d", ret)
}

// openUI 用 Edge 或 Chrome 的「应用窗口」模式打开界面（没有地址栏和标签页，像个独立程序）；
// 都没有的话退回到默认浏览器。
func openUI(url string) {
	pf, pf86, local := os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LocalAppData")
	candidates := []string{
		filepath.Join(pf86, `Microsoft\Edge\Application\msedge.exe`),
		filepath.Join(pf, `Microsoft\Edge\Application\msedge.exe`),
		filepath.Join(local, `Microsoft\Edge\Application\msedge.exe`),
		filepath.Join(pf, `Google\Chrome\Application\chrome.exe`),
		filepath.Join(pf86, `Google\Chrome\Application\chrome.exe`),
		filepath.Join(local, `Google\Chrome\Application\chrome.exe`),
	}
	for _, browser := range candidates {
		if _, err := os.Stat(browser); err == nil {
			if exec.Command(browser, "--app="+url, "--window-size=440,720").Start() == nil {
				return
			}
		}
	}
	exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
}

func fatalBox(msg string) {
	text, _ := syscall.UTF16PtrFromString(msg)
	title, _ := syscall.UTF16PtrFromString(productName)
	procMessageBoxW.Call(0, uintptr(unsafe.Pointer(text)), uintptr(unsafe.Pointer(title)), 0x10 /* MB_ICONERROR */)
}

// isSingboxProcess 确认某个进程号现在确实是 sing-box，避免进程号被别的程序复用时误杀。
func isSingboxProcess(pid int) bool {
	found := false
	eachProcess(func(id int, name string) { found = found || id == pid && strings.EqualFold(name, coreBinaryName) })
	return found
}

// eachProcess 列出系统里的进程。只读进程列表，不打开任何进程。
func eachProcess(fn func(pid int, name string)) {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return
	}
	defer syscall.CloseHandle(snap)
	e := syscall.ProcessEntry32{}
	e.Size = uint32(unsafe.Sizeof(e))
	for err = syscall.Process32First(snap, &e); err == nil; err = syscall.Process32Next(snap, &e) {
		fn(int(e.ProcessID), syscall.UTF16ToString(e.ExeFile[:]))
	}
}

// gameProcesses 返回正在运行的魔兽世界和战网进程号。
func gameProcesses() []int {
	var pids []int
	eachProcess(func(pid int, name string) {
		if isGame(name) {
			pids = append(pids, pid)
		}
	})
	return pids
}

func endProcess(pid int) {
	if h, err := syscall.OpenProcess(syscall.PROCESS_TERMINATE, false, uint32(pid)); err == nil {
		syscall.TerminateProcess(h, 1)
		syscall.CloseHandle(h)
	}
}

// ── DPAPI：用当前 Windows 用户的密钥加密「记住的密码」 ──────────────────────

type dataBlob struct {
	cbData uint32
	pbData *byte
}

func dpapi(proc *syscall.LazyProc, data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("empty input")
	}
	in := dataBlob{cbData: uint32(len(data)), pbData: &data[0]}
	var out dataBlob
	ret, _, err := proc.Call(uintptr(unsafe.Pointer(&in)), 0, 0, 0, 0,
		1 /* CRYPTPROTECT_UI_FORBIDDEN */, uintptr(unsafe.Pointer(&out)))
	if ret == 0 {
		return nil, err
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	return append([]byte(nil), unsafe.Slice(out.pbData, out.cbData)...), nil
}

func protectSecret(plain []byte) ([]byte, error) { return dpapi(procCryptProtectData, plain) }
func unprotectSecret(enc []byte) ([]byte, error) { return dpapi(procCryptUnprotectData, enc) }
