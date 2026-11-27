// vpn-server 是 Hysteria 2 的账号管理面板。
//
// 它不转发任何流量。流量全部由官方 Hysteria 2 处理；面板只做三件事：
// 回答 Hysteria 的认证请求、从 Hysteria 的统计接口记流量、提供一个网页管理账号。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

var version = "dev" // 构建时由 -ldflags 写入

func usage() {
	fmt.Fprint(os.Stderr, `用法:
  vpn-server init    --dir DIR --host 公网地址 [--port 443] [--listen-port N] [--sni www.bing.com]
  vpn-server run     --dir DIR
  vpn-server profile --dir DIR        输出打包进 Windows 客户端的连接信息
  vpn-server passwd  --dir DIR        重置管理员密码
  vpn-server version
`)
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd, args := os.Args[1], os.Args[2:]
	switch cmd {
	case "init":
		cmdInit(args)
	case "run":
		cmdRun(args)
	case "profile":
		cmdProfile(args)
	case "passwd":
		cmdPasswd(args)
	case "version":
		fmt.Println(version)
	default:
		usage()
	}
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "错误: "+format+"\n", a...)
	os.Exit(1)
}

func cmdInit(args []string) {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	o := initOptions{}
	fs.StringVar(&o.Dir, "dir", "data", "数据目录")
	fs.StringVar(&o.Host, "host", "", "客户端连接的公网地址（IP 或域名）")
	fs.IntVar(&o.PublicPort, "port", 443, "客户端连接的 UDP 端口（路由器对外端口）")
	fs.IntVar(&o.ListenPort, "listen-port", 0, "Hysteria 在本机监听的 UDP 端口，默认与 --port 相同")
	fs.StringVar(&o.SNI, "sni", "www.bing.com", "TLS 握手里使用的域名")
	fs.StringVar(&o.AdminUser, "admin-user", "admin", "管理员用户名")
	fs.IntVar(&o.BasePort, "base-port", 28080, "面板占用的四个连续本地 TCP 端口的起始值")
	fs.BoolVar(&o.Force, "force", false, "覆盖已有配置（会更换证书）")
	fs.Parse(args)

	pass, err := runInit(o)
	if err != nil {
		fatal("%v", err)
	}
	fmt.Printf("初始化完成，数据目录: %s\n", o.Dir)
	fmt.Printf("管理员用户名: %s\n", o.AdminUser)
	fmt.Printf("管理员初始密码: %s\n", pass)
	fmt.Println("这个密码只显示这一次，请记下来；之后可以在面板里修改。")
}

func cmdProfile(args []string) {
	fs := flag.NewFlagSet("profile", flag.ExitOnError)
	dir := fs.String("dir", "data", "数据目录")
	fs.Parse(args)
	cfg, err := loadConfig(*dir)
	if err != nil {
		fatal("%v", err)
	}
	p, err := buildProfile(*dir, cfg)
	if err != nil {
		fatal("%v", err)
	}
	b, _ := json.MarshalIndent(p, "", "  ")
	fmt.Println(string(b))
}

func cmdPasswd(args []string) {
	fs := flag.NewFlagSet("passwd", flag.ExitOnError)
	dir := fs.String("dir", "data", "数据目录")
	fs.Parse(args)
	cfg, err := loadConfig(*dir)
	if err != nil {
		fatal("%v", err)
	}
	pass := randomPassword(14)
	cfg.AdminPassHash = hashPassword(pass)
	if err := saveConfig(*dir, cfg); err != nil {
		fatal("%v", err)
	}
	fmt.Printf("管理员 %s 的新密码: %s\n", cfg.AdminUser, pass)
	fmt.Println("重启面板后生效。")
}

func cmdRun(args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	dir := fs.String("dir", "data", "数据目录")
	fs.Parse(args)

	log.SetFlags(log.LstdFlags)
	cfg, err := loadConfig(*dir)
	if err != nil {
		fatal("读取配置失败: %v（还没初始化的话先运行 vpn-server init）", err)
	}
	store, err := openStore(usersPath(*dir))
	if err != nil {
		fatal("读取账号数据失败: %v", err)
	}
	eng := newEngine(store, newHyClient(cfg.StatsURL, cfg.StatsSecret))
	admin := newAdmin(*dir, cfg, store, eng)

	authMux := http.NewServeMux()
	authMux.HandleFunc("/auth", eng.handleAuth)
	userMux := http.NewServeMux()
	userMux.HandleFunc("/api/me", eng.handleMe)

	servers := []struct {
		name, addr string
		h          http.Handler
	}{
		{"管理面板", cfg.AdminListen, admin.Handler()},
		{"认证回调", cfg.AuthListen, authMux},
		{"账号查询", cfg.UserAPIListen, userMux},
	}
	for _, s := range servers {
		ln, err := net.Listen("tcp", s.addr)
		if err != nil {
			fatal("%s 无法监听 %s: %v", s.name, s.addr, err)
		}
		srv := &http.Server{Handler: s.h, ReadHeaderTimeout: 10 * time.Second}
		log.Printf("%s 监听 %s", s.name, s.addr)
		go func() {
			if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
				log.Fatalf("HTTP 服务异常退出: %v", err)
			}
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.Printf("vpn-server %s 已启动，共 %d 个账号", version, len(store.List()))
	eng.Run(ctx, time.Duration(cfg.PollSeconds)*time.Second)
	log.Printf("已退出")
}
