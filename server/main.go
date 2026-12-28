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
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"time"
)

// 构建时由 -ldflags 写入
var (
	version  = "dev"
	released = "" // 发布日期
)

func usage() {
	fmt.Fprint(os.Stderr, `用法:
  vpn-server init    --dir DIR --host 公网地址 [--port 443] [--listen-port N] [--sni www.bing.com]
  vpn-server run     --dir DIR        运行；第一次运行时在本机浏览器里完成设置
  vpn-server publish --base DIR --profile FILE --out DIR
                                      用客户端底包和连接信息生成客户端
  vpn-server profile --dir DIR        输出打包进 Windows 客户端的连接信息
  vpn-server render  --dir DIR        按当前公网 IP 重新生成 Hysteria 的配置和沙箱规则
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
	case "publish":
		cmdPublish(args)
	case "render":
		cmdRender(args)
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

	if o.Host == "" {
		fatal("必须用 --host 指定客户端连接的公网地址（IP 或域名）")
	}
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

// cmdPublish 供打包脚本和测试使用；正式运行时面板会自己生成。
func cmdPublish(args []string) {
	fs := flag.NewFlagSet("publish", flag.ExitOnError)
	base := fs.String("base", "client/dist/client-base", "客户端底包")
	profile := fs.String("profile", "client/profile.json", "连接信息；留空则生成不带服务器的通用版")
	out := fs.String("out", "client/dist/release", "输出目录")
	fs.Parse(args)
	var p []byte
	if *profile != "" {
		var err error
		if p, err = os.ReadFile(*profile); err != nil {
			fatal("%v", err)
		}
	}
	if _, err := publishClient(*base, *out, p); err != nil {
		fatal("%v", err)
	}
}

// cmdRender 供部署脚本使用。查不到公网 IP 时宁可失败，也不生成少一条规则的配置。
func cmdRender(args []string) {
	fs := flag.NewFlagSet("render", flag.ExitOnError)
	dir := fs.String("dir", "data", "数据目录")
	fs.Parse(args)
	cfg, err := loadConfig(*dir)
	if err != nil {
		fatal("%v", err)
	}
	found, err := discoverOwnIPs(context.Background(), cfg.PublicHost)
	if err != nil {
		fatal("%v", err)
	}
	if _, err := addOwnIPs(*dir, found); err != nil {
		fatal("%v", err)
	}
	changed, err := renderFiles(*dir, cfg)
	if err != nil {
		fatal("%v", err)
	}
	if changed {
		fmt.Println("changed")
	} else {
		fmt.Println("same")
	}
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
	asService := fs.Bool("service", false, "作为 Windows 服务运行（由安装程序设置）")
	basePort := fs.Int("base-port", 28080, "首次启动时使用的本地 TCP 端口起始值")
	child := fs.Bool("child", false, "由安装目录里的程序作为子进程启动（自动更新后的新版本）")
	home := fs.String("home", "", "安装目录，默认是程序所在的目录")
	fs.Parse(args)
	log.SetFlags(log.LstdFlags)
	if *home == "" {
		self, err := os.Executable()
		if err != nil {
			fatal("%v", err)
		}
		*home = filepath.Dir(self)
	}
	upd := newUpdater(*dir, *home)
	run := func(parent context.Context) {
		ctx, stop := context.WithCancel(parent)
		defer stop()
		if _, err := os.Stat(configPath(*dir)); os.IsNotExist(err) {
			_, err := runInit(initOptions{Dir: *dir, PublicPort: 443, SNI: "www.bing.com", AdminUser: "admin", BasePort: *basePort})
			if err != nil {
				log.Printf("初始化失败: %v", err)
				return
			}
			log.Printf("首次启动：在这台电脑上打开 http://127.0.0.1:%d 完成设置", *basePort)
		}
		go upd.Run(ctx, stop)
		sup := newSupervisor(*dir, *home)
		supDone := make(chan struct{})
		var prev *Admin
		first := true
		for ctx.Err() == nil {
			admin, err := serve(ctx, *dir, prev, func(cfg *Config) {
				if first && sup != nil { // 等面板的认证回调就绪后再启动 Hysteria
					go func() { sup.Run(ctx); close(supDone) }()
				}
				first = false
			}, sup, upd)
			if err != nil {
				log.Printf("启动失败: %v", err)
				select {
				case <-ctx.Done():
				case <-time.After(3 * time.Second):
				}
				continue
			}
			prev = admin
		}
		if sup != nil && !first {
			<-supDone
		}
		log.Printf("已退出")
	}
	runAsService(*asService, *dir, func(ctx context.Context) {
		if *child { // 标准输入关闭，说明底座要我们退出，或者它自己没了
			ctx, stop := context.WithCancel(ctx)
			defer stop()
			go func() { io.Copy(io.Discard, os.Stdin); stop() }()
			run(ctx)
			return
		}
		runBase(ctx, *dir, *home, run)
	})
}

// serve 用当前配置运行面板，直到 ctx 结束或者设置被修改。prev 是上一轮的面板，用来保留登录状态。
func serve(parent context.Context, dir string, prev *Admin, ready func(*Config), sup *Supervisor, upd *Updater) (*Admin, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	cfg, err := loadConfig(dir)
	if err != nil {
		return nil, fmt.Errorf("读取配置失败: %w", err)
	}
	store, err := openStore(usersPath(dir))
	if err != nil {
		return nil, fmt.Errorf("读取账号数据失败: %w", err)
	}
	sess, err := openSessions(sessPath(dir))
	if err != nil {
		return nil, fmt.Errorf("读取连接记录失败: %w", err)
	}
	if sup != nil && !cfg.needsSetup() { // 端口之类的设置变了，配置文件要跟着变
		if prev != nil { // 首次设置时已经查过公网 IP，先写进访问规则，免得 Hysteria 刚启动又要重启
			if ip, err := netip.ParseAddr(prev.net.PublicIP()); err == nil {
				addOwnIPs(dir, []netip.Addr{ip})
			}
		}
		if changed, err := renderFiles(dir, cfg); err != nil {
			return nil, err
		} else if changed || prev != nil && prev.cfg.needsSetup() {
			sup.Restart()
		}
	}
	eng := newEngine(dir, store, sess, newHyClient(cfg.StatsURL, cfg.StatsSecret))
	admin := newAdmin(dir, cfg, store, eng)
	admin.reload, admin.updater = cancel, upd
	upd.watch(eng)
	if prev != nil {
		admin.sessions, admin.loginFails, admin.net = prev.sessions, prev.loginFails, prev.net
	}

	authMux := http.NewServeMux()
	authMux.HandleFunc("/auth", eng.handleAuth)
	userMux := http.NewServeMux()
	userMux.HandleFunc("/api/me", eng.handleMe)
	userMux.HandleFunc("GET /api/client/manifest", eng.handleManifest)
	userMux.HandleFunc("GET /api/client/file", eng.handleClientFile)

	for _, s := range []struct {
		name, addr string
		h          http.Handler
	}{
		{"管理面板", cfg.AdminListen, admin.Handler()},
		{"认证回调", cfg.AuthListen, authMux},
		{"账号查询", cfg.UserAPIListen, userMux},
	} {
		ln, err := net.Listen("tcp", s.addr)
		if err != nil {
			return nil, fmt.Errorf("%s无法监听 %s: %w", s.name, s.addr, err)
		}
		srv := &http.Server{Handler: s.h, ReadHeaderTimeout: 10 * time.Second}
		defer srv.Close()
		log.Printf("%s 监听 %s", s.name, s.addr)
		go func() {
			if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
				log.Printf("%s异常退出: %v", s.name, err)
				cancel()
			}
		}()
	}
	ready(cfg)
	watching := make(chan struct{})
	go func() { admin.net.Run(ctx, dir, cfg, sup); close(watching) }()
	publishing := make(chan struct{})
	go func() { publishOwnClient(dir, cfg); close(publishing) }()
	log.Printf("vpn-server %s 已启动，共 %d 个账号", version, len(store.List()))
	eng.Run(ctx, time.Duration(cfg.PollSeconds)*time.Second)
	<-watching
	<-publishing
	return admin, nil
}
