package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// The admin interface has no login. `serve` offers it only on a Unix socket
// beside the database, so being allowed to open that file is the permission, and
// `admin` lends it a loopback port for a browser.

func socketPath(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), "admin.sock")
}

func listenAdminSocket(path string) (net.Listener, error) {
	conn, err := net.Dial("unix", path)
	if err == nil {
		conn.Close()
		return nil, fmt.Errorf("已经有一个 onchat serve 在使用 %s", path)
	} else if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("无法连接后台 socket %s: %w", path, err)
	}
	// A server that was killed leaves its socket behind.
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("监听后台 socket %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

func runAdmin(args []string) error {
	flags := flag.NewFlagSet("admin", flag.ExitOnError)
	port := flags.Int("port", 8081, "后台端口，只监听 127.0.0.1")
	dbPath := flags.String("db", envOr("DB_PATH", defaultDBPath), "和 serve 用同一个数据库文件")
	flags.Parse(args)

	socket := socketPath(*dbPath)
	conn, err := net.Dial("unix", socket)
	if err != nil {
		return fmt.Errorf("连不上聊天服务: %w\n请先运行 onchat serve，并让两条命令的 -db 指向同一个文件", err)
	}
	conn.Close()
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		return err
	}
	log.Printf("管理后台: http://%s/admin （Ctrl-C 关闭）", listener.Addr())
	return newHTTPServer(adminProxy(socket)).Serve(listener)
}

// adminProxy forwards a browser's requests to the server's admin socket.
func adminProxy(socket string) http.Handler {
	return loopbackOnly(&httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme = "http"
			r.Out.URL.Host = "onchat"
			// Keep the browser's Host: the WebSocket Origin check compares them.
			r.Out.Host = r.In.Host
		},
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socket)
		}},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			log.Printf("proxy: %v", err)
			writeError(w, http.StatusBadGateway, "连不上聊天服务，请确认 onchat serve 正在运行")
		},
	})
}

// loopbackOnly refuses requests made under any other host name, so that a web
// page cannot reach the admin port by pointing its own domain at 127.0.0.1.
func loopbackOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if name, _, err := net.SplitHostPort(host); err == nil {
			host = name
		}
		if ip := net.ParseIP(strings.Trim(host, "[]")); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			writeError(w, http.StatusForbidden, "请用 127.0.0.1 或 localhost 访问后台")
			return
		}
		next.ServeHTTP(w, r)
	})
}
