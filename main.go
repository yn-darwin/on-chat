package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	defaultDBPath = "data/onchat.db"
	usage         = `用法:
  onchat help
  onchat serve [-listen 127.0.0.1:8080] [-base-path /on-chat] [-db data/onchat.db] [-admin-socket 路径]
               [-https] [-tls-cert cert.pem -tls-key key.pem | -tls-ca-cert ca.pem -tls-ca-key ca.key]
               [-tls-hosts 域名或IP,...] [-hsts] [-http-redirect :80]
               [-domain 域名 | -public-ip 公网IP | -public-url https://地址]
               [-attachments-dir 目录] [-max-upload-mb 0] [-orphan-ttl 24h] [-trusted-proxies CIDR,...]
        启动聊天服务（访客访问的端口，上面没有任何后台接口）
  onchat admin [-port 8081] [-db data/onchat.db] [-admin-socket 路径]
               [-https] [-tls-cert cert.pem -tls-key key.pem | -tls-ca-cert ca.pem -tls-ca-key ca.key]
        启动管理后台（只监听本机，无需登录；需要 serve 正在运行）
  onchat update [-version vX.Y.Z] [-check] [-force]
        从 GitHub Release 更新当前程序
  onchat version
        显示当前版本

查看完整启动参数：onchat serve -help 或 onchat admin -help
`
)

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	command := ""
	if len(args) > 0 {
		command = args[0]
	}
	if isHelpCommand(command) {
		fmt.Fprint(stdout, usage)
		return 0
	}

	var err error
	switch command {
	case "serve":
		err = runServe(args[1:])
	case "admin":
		err = runAdmin(args[1:])
	case "update":
		return runUpdateCLI(args[1:], stdout, stderr)
	case "version", "-version", "--version":
		fmt.Fprintf(stdout, "onchat %s\n", version)
		return 0
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err != nil {
		log.New(stderr, "", log.LstdFlags).Print(err)
		return 1
	}
	return 0
}

func isHelpCommand(command string) bool {
	switch command {
	case "-h", "-help", "--help", "help":
		return true
	default:
		return false
	}
}

func runServe(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := flags.String("listen", envOr("LISTEN_ADDR", "127.0.0.1:8080"), "访客服务监听地址")
	basePathFlag := flags.String("base-path", envOr("BASE_PATH", ""), "可选，反向代理子路径前缀，例如 /on-chat")
	dbPath := flags.String("db", envOr("DB_PATH", defaultDBPath), "SQLite 文件")
	adminSocket := flags.String("admin-socket", os.Getenv("ADMIN_SOCKET"), "可选，后台 Unix socket 路径，默认在数据库同级 admin.sock")
	attachmentsDir := flags.String("attachments-dir", os.Getenv("ATTACHMENTS_DIR"), "可选，附件文件目录，默认在数据库同级 attachments/")
	maxUploadMB := flags.Int64("max-upload-mb", envInt64("MAX_UPLOAD_MB", 0), "可选，单个附件大小上限（MB），0 表示不限制")
	orphanTTL := flags.Duration("orphan-ttl", envDuration("ORPHAN_TTL", defaultOrphanTTL), "可选，未发送孤立附件的清理时间（如 1h、24h）")
	domain := flags.String("domain", os.Getenv("DOMAIN"), "可选，对外访问域名（与 -public-ip、-public-url 三选一）")
	publicIP := flags.String("public-ip", os.Getenv("PUBLIC_IP"), "可选，对外访问公网 IP（与 -domain、-public-url 三选一）")
	publicURL := flags.String("public-url", os.Getenv("PUBLIC_URL"), "可选，完整访客链接前缀（与 -domain、-public-ip 三选一）")
	enableHTTPS := flags.Bool("https", envBool("HTTPS"), "启用 HTTPS（未指定证书或 CA 时自动生成内存自签名证书）")
	tlsCert := flags.String("tls-cert", os.Getenv("TLS_CERT"), "可选，服务端 PEM 证书文件路径（需与 -tls-key 同时使用，支持热重载）")
	tlsKey := flags.String("tls-key", os.Getenv("TLS_KEY"), "可选，服务端 PEM 私钥文件路径（需与 -tls-cert 同时使用）")
	tlsCACert := flags.String("tls-ca-cert", os.Getenv("TLS_CA_CERT"), "可选，用户自定义 CA 证书路径（与 -tls-ca-key 配合，自动为域名/IP 签发服务端证书）")
	tlsCAKey := flags.String("tls-ca-key", os.Getenv("TLS_CA_KEY"), "可选，用户自定义 CA 私钥路径（需与 -tls-ca-cert 同时使用）")
	tlsHosts := flags.String("tls-hosts", os.Getenv("TLS_HOSTS"), "可选，自签名或 CA 签名证书额外写入 SAN 的域名/IP 列表（逗号分隔）")
	enableHSTS := flags.Bool("hsts", envBool("HSTS"), "可选，启用 HTTPS 时下发 Strict-Transport-Security 响应头（建议仅在使用受信任证书时开启）")
	httpRedirect := flags.String("http-redirect", os.Getenv("HTTP_REDIRECT_ADDR"), "可选，启用 HTTPS 时监听 HTTP 并自动重定向到 HTTPS（如 :80）")
	trustedProxiesSpec := flags.String("trusted-proxies", os.Getenv("TRUSTED_PROXIES"), "可选，受信任反向代理 IP/CIDR 列表（逗号分隔，默认仅信任本机回环）")
	flags.Parse(args)

	basePath, err := normalizeBasePath(*basePathFlag)
	if err != nil {
		return err
	}
	if *maxUploadMB < 0 {
		return fmt.Errorf("-max-upload-mb 不能为负数，收到 %d", *maxUploadMB)
	}
	if *orphanTTL <= 0 {
		return fmt.Errorf("-orphan-ttl 必须大于 0，收到 %v", *orphanTTL)
	}
	trustedProxies, err := parseTrustedProxies(*trustedProxiesSpec)
	if err != nil {
		return err
	}
	tlsOpts := tlsOptions{
		https:        *enableHTTPS,
		certFile:     *tlsCert,
		keyFile:      *tlsKey,
		caCertFile:   *tlsCACert,
		caKeyFile:    *tlsCAKey,
		extraHosts:   *tlsHosts,
		redirectAddr: *httpRedirect,
	}
	if err := tlsOpts.validate(); err != nil {
		return err
	}
	if *enableHSTS && !tlsOpts.enabled() {
		return fmt.Errorf("-hsts 仅在启用 HTTPS 时可用")
	}
	base, err := publicBase(*publicURL, *domain, *publicIP, *addr, tlsOpts.enabled())
	if err != nil {
		return err
	}
	base = withBasePath(base, basePath)
	tlsConfig, err := buildTLSConfig(tlsOpts, *addr, base)
	if err != nil {
		return err
	}
	store, err := OpenStore(*dbPath)
	if err != nil {
		return fmt.Errorf("打开数据库失败: %w", err)
	}
	defer store.Close()
	if *attachmentsDir != "" {
		store.attachmentsDir = *attachmentsDir
	}
	public, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	defer public.Close()
	var redirectListener net.Listener
	if tlsOpts.redirectAddr != "" {
		redirectListener, err = net.Listen("tcp", tlsOpts.redirectAddr)
		if err != nil {
			return err
		}
		defer redirectListener.Close()
	}
	socket := resolveAdminSocket(*adminSocket, *dbPath)
	private, err := listenAdminSocket(socket)
	if err != nil {
		return err
	}
	defer private.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app := NewApp(store, base)
	app.basePath = basePath
	app.maxUploadBytes = *maxUploadMB << 20
	app.trustedProxies = trustedProxies
	app.enableHSTS = *enableHSTS
	app.hub.orphanTTL = *orphanTTL
	go app.hub.Run(ctx)

	publicServer := newHTTPServer(app.PublicHandler())
	publicServer.TLSConfig = tlsConfig
	adminServer := newHTTPServer(app.AdminHandler())
	servers := []*http.Server{publicServer, adminServer}

	var redirectServer *http.Server
	if redirectListener != nil {
		redirectServer = newHTTPServer(httpsRedirectHandler(base))
		servers = append(servers, redirectServer)
	}

	failed := make(chan error, len(servers))
	go func() {
		if tlsConfig != nil {
			failed <- publicServer.ServeTLS(public, "", "")
			return
		}
		failed <- publicServer.Serve(public)
	}()
	go func() { failed <- adminServer.Serve(private) }()
	if redirectServer != nil {
		go func() { failed <- redirectServer.Serve(redirectListener) }()
	}

	scheme := "http"
	if tlsConfig != nil {
		scheme = "https"
	}
	log.Printf("onchat listening on %s://%s (public: %s, db: %s)", scheme, public.Addr(), base, *dbPath)
	if redirectListener != nil {
		log.Printf("HTTP 重定向监听 http://%s -> %s", redirectListener.Addr(), base)
	}
	if *adminSocket != "" {
		log.Printf("管理后台: 另开一个终端运行 onchat admin -admin-socket %s", socket)
	} else {
		log.Printf("管理后台: 另开一个终端运行 onchat admin -db %s", *dbPath)
	}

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
func publicBase(publicURL, domain, publicIP, listenAddr string, tlsEnabled bool) (string, error) {
	chosen := 0
	if publicURL != "" {
		chosen++
	}
	if domain != "" {
		chosen++
	}
	if publicIP != "" {
		chosen++
	}
	if chosen > 1 {
		return "", fmt.Errorf("-domain、-public-ip、-public-url 只能指定一个")
	}

	scheme := "http"
	defaultPort := "80"
	if tlsEnabled {
		scheme = "https"
		defaultPort = "443"
	}
	if publicURL == "" {
		host, port, err := net.SplitHostPort(listenAddr)
		if err != nil {
			return "", fmt.Errorf("监听地址格式不对: %w", err)
		}
		switch {
		case domain != "":
			normalized, err := normalizeDomain(domain)
			if err != nil {
				return "", err
			}
			host = normalized
		case publicIP != "":
			normalized, err := normalizePublicIP(publicIP)
			if err != nil {
				return "", err
			}
			host = normalized
		default:
			if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
				host = "localhost"
			}
		}
		if port == defaultPort {
			if strings.Contains(host, ":") {
				host = "[" + host + "]"
			}
			return scheme + "://" + host, nil
		}
		return scheme + "://" + net.JoinHostPort(host, port), nil
	}
	parsed, err := url.Parse(publicURL)
	if err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Host == "" {
		return "", fmt.Errorf("public-url 应形如 https://chat.example.com，收到 %q", publicURL)
	}
	if tlsEnabled && parsed.Scheme != "https" {
		return "", fmt.Errorf("启用 HTTPS 时 public-url 必须使用 https://，收到 %q", publicURL)
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

func normalizeDomain(raw string) (string, error) {
	host := strings.TrimSpace(raw)
	if host == "" || strings.Contains(host, "://") || strings.ContainsAny(host, "/?#@: ") {
		return "", fmt.Errorf("domain 应只填写域名（不含协议、端口或路径），收到 %q", raw)
	}
	trimmed := strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	if net.ParseIP(trimmed) != nil {
		return "", fmt.Errorf("domain 收到 IP 地址 %q，请改用 -public-ip", raw)
	}
	domain := strings.ToLower(strings.TrimSuffix(host, "."))
	if strings.HasPrefix(domain, ".") || strings.Contains(domain, "..") {
		return "", fmt.Errorf("domain 格式无效: %q", raw)
	}
	return domain, nil
}

func normalizePublicIP(raw string) (string, error) {
	host := strings.TrimSpace(raw)
	trimmed := strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	ip := net.ParseIP(trimmed)
	if ip == nil {
		return "", fmt.Errorf("public-ip 应为有效的 IPv4 或 IPv6 地址（如使用域名请改用 -domain），收到 %q", raw)
	}
	return ip.String(), nil
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func envBool(key string) bool {
	value, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(key)))
	return err == nil && value
}

func envInt(key string, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key)))
	if err != nil {
		return fallback
	}
	return value
}

func envInt64(key string, fallback int64) int64 {
	value, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(key)), 10, 64)
	if err != nil {
		return fallback
	}
	return value
}

func envDuration(key string, fallback time.Duration) time.Duration {
	value, err := time.ParseDuration(strings.TrimSpace(os.Getenv(key)))
	if err != nil {
		return fallback
	}
	return value
}
