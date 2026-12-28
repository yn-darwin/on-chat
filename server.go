package main

import (
	"embed"
	"encoding/json"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"net/netip"
	"time"
)

//go:embed web
var webFS embed.FS

type App struct {
	store          *Store
	hub            *Hub
	publicURL      string
	maxUploadBytes int64
	trustedProxies []netip.Prefix
	enableHSTS     bool
}

func NewApp(store *Store, publicURL string) *App {
	return &App{store: store, hub: NewHub(store), publicURL: publicURL}
}

// PublicHandler is what visitors reach. It has no admin routes at all.
func (a *App) PublicHandler() http.Handler {
	mux, assets := staticMux()
	mux.HandleFunc("GET /room/{token}", page(assets, "chat.html"))
	mux.HandleFunc("GET /api/rooms/{token}", a.visitorRoom)
	mux.HandleFunc("GET /api/rooms/{token}/messages", a.visitorHistory)
	mux.HandleFunc("POST /api/rooms/{token}/attachments", a.visitorUpload)
	mux.HandleFunc("GET /api/rooms/{token}/attachments/{attachment}", a.visitorAttachment)
	mux.HandleFunc("GET /api/rooms/{token}/ws", a.visitorSocket)
	return secureHeaders(mux, a.enableHSTS)
}

// AdminHandler has no login of its own: serve it only on the admin socket.
func (a *App) AdminHandler() http.Handler {
	mux, assets := staticMux()
	mux.Handle("GET /{$}", http.RedirectHandler("/admin", http.StatusFound))
	mux.HandleFunc("GET /admin", page(assets, "admin.html"))
	mux.HandleFunc("GET /admin/room/{token}", page(assets, "chat.html"))
	mux.HandleFunc("GET /api/admin/rooms", a.listRooms)
	mux.HandleFunc("POST /api/admin/rooms", jsonOnly(a.createRoom))
	mux.HandleFunc("GET /api/admin/rooms/{token}", a.adminRoom)
	mux.HandleFunc("PUT /api/admin/rooms/{token}", jsonOnly(a.updateRoom))
	mux.HandleFunc("POST /api/admin/rooms/{token}/archive", jsonOnly(a.archiveRoom))
	mux.HandleFunc("GET /api/admin/rooms/{token}/messages", a.adminHistory)
	mux.HandleFunc("POST /api/admin/rooms/{token}/attachments", a.adminUpload)
	mux.HandleFunc("GET /api/admin/rooms/{token}/attachments/{attachment}", a.adminAttachment)
	mux.HandleFunc("GET /api/admin/rooms/{token}/ws", a.adminSocket)
	return secureHeaders(mux, false)
}

func staticMux() (*http.ServeMux, fs.FS) {
	assets, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(assets)))
	return mux, assets
}

func newHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
}

func page(assets fs.FS, name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, assets, name)
	}
}

func secureHeaders(next http.Handler, enableHSTS bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob:; base-uri 'none'; frame-ancestors 'none'")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("X-Robots-Tag", "noindex, nofollow")
		header.Set("Cache-Control", "no-store")
		if enableHSTS && r.TLS != nil {
			header.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// jsonOnly makes cross-site form posts impossible: they cannot send this type
// without a CORS preflight, which is never granted.
func jsonOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType != "application/json" {
			writeError(w, http.StatusUnsupportedMediaType, "请使用 application/json")
			return
		}
		next(w, r)
	}
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式错误")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write response: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func internalError(w http.ResponseWriter, err error) {
	log.Printf("internal error: %v", err)
	writeError(w, http.StatusInternalServerError, "服务器内部错误")
}
