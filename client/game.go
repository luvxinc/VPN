package main

import (
	"regexp"
	"time"
)

// 掉线保护：VPN 一断，立刻关闭魔兽世界和战网，不让它们用真实 IP 重新连上去。
//
// 由守护进程（管理员权限）来做：sing-box 一退出它马上知道。主动断开时先关游戏再撤虚拟网卡，
// 中间没有空档。只有真正连上过之后才生效，输错密码之类的不会动用户的游戏。
//
// 平时不碰游戏：不打开、不读取、不监视它的进程，只在要关闭它、或者用户点「断开」时，
// 按名字查一次系统的进程列表。对游戏来说，和在任务管理器里点「结束任务」没有区别。
//
// 关闭时只向系统申请「结束进程」这一项权限，不申请读写内存之类的。全部用系统自带的标准接口，不启动 taskkill、PowerShell 之类的子进程，也不需要额外的权限：
// 守护进程本来就经用户在 UAC 里同意、以管理员身份运行（创建虚拟网卡要用）。

// 魔兽世界的 Forever（_forever_\\Wow.exe）、正式服、怀旧服、测试服，它们的语音进程和启动器，以及战网客户端。
// 名字卡得比较死，因为 Windows 自己和插件管理器也有 wow 开头的程序（wow64_helper.exe、WowUp.exe）。
// 战网的后台更新程序叫 Agent.exe，很多别的软件也用这个名字，所以不碰它；战网关掉后它自己会退出。
var gameRe = regexp.MustCompile(`(?i)^(wow(classic|forever|voiceproxy)?[tbx]?(-64|-arm64)?|world of warcraft( launcher)?|battle\.net( launcher| helper)?)\.exe$`)

func isGame(name string) bool { return gameRe.MatchString(name) }

func gameRunning() bool { return len(gameProcesses()) > 0 }

// closeGames 关闭所有魔兽世界和战网进程，确认它们真的没了才返回（最多等一秒左右）。返回关掉了几个。
func closeGames() int {
	seen := map[int]bool{}
	for i := 0; i < 20; i++ {
		running := gameProcesses()
		if len(running) == 0 {
			return len(seen)
		}
		for _, pid := range running {
			seen[pid] = true
			endProcess(pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return len(seen) - len(gameProcesses())
}
