package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const (
	defaultDBPath = "data/onchat.db"
	usage         = `用法:
  onchat serve [-listen 127.0.0.1:8080] [-db data/onchat.db] [-public-url https://域名]
        启动聊天服务（访客访问的端口，上面没有任何后台接口）
  onchat admin [-port 8081] [-db data/onchat.db]
        启动管理后台（只监听本机，无需登录；需要 serve 正在运行）
`
)

func main() {
	var command string
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	var err error
	switch command {
	case "serve":
		err = runServe(os.Args[2:])
	case "admin":
		err = runAdmin(os.Args[2:])
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func runServe(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := flags.String("listen", envOr("LISTEN_ADDR", "127.0.0.1:8080"), "访客服务监听地址")
	dbPath := flags.String("db", envOr("DB_PATH", defaultDBPath), "SQLite 文件")
	publicURL := flags.String("public-url", os.Getenv("PUBLIC_URL"), "访客链接前缀，默认按监听地址推断")
	flags.Parse(args)

	base, err := publicBase(*publicURL, *addr)
	if err != nil {
		return err
	}
	store, err := OpenStore(*dbPath)
	if err != nil {
		return fmt.Errorf("打开数据库失败: %w", err)
	}
	defer store.Close()
	public, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	defer public.Close()
	private, err := listenAdminSocket(socketPath(*dbPath))
	if err != nil {
		return err
	}
	defer private.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app := NewApp(store, base)
	go app.hub.Run(ctx)

	servers := []*http.Server{newHTTPServer(app.PublicHandler()), newHTTPServer(app.AdminHandler())}
	failed := make(chan error, len(servers))
	for i, listener := range []net.Listener{public, private} {
		go func() { failed <- servers[i].Serve(listener) }()
	}
	log.Printf("onchat listening on http://%s (db: %s)", public.Addr(), *dbPath)
	log.Printf("管理后台: 另开一个终端运行 onchat admin -db %s", *dbPath)

	select {
	case <-ctx.Done():
	case err = <-failed:
	}
	app.hub.Close()
	timeout, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, server := range servers {
		if err := server.Shutdown(timeout); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}
	return err
}

// publicBase is the prefix of the links handed to visitors.
func publicBase(publicURL, listenAddr string) (string, error) {
	if publicURL == "" {
		host, port, err := net.SplitHostPort(listenAddr)
		if err != nil {
			return "", fmt.Errorf("监听地址格式不对: %w", err)
		}
		if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
			host = "localhost"
		}
		return "http://" + net.JoinHostPort(host, port), nil
	}
	parsed, err := url.Parse(publicURL)
	if err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Host == "" {
		return "", fmt.Errorf("public-url 应形如 https://chat.example.com，收到 %q", publicURL)
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
