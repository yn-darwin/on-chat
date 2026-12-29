package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestNormalizeBasePath(t *testing.T) {
	for _, test := range []struct {
		input string
		want  string
	}{
		{"", ""},
		{"/", ""},
		{"/on-chat/", "/on-chat"},
		{"on-chat", "/on-chat"},
		{"/apps/chat/", "/apps/chat"},
	} {
		got, err := normalizeBasePath(test.input)
		if err != nil {
			t.Fatalf("normalizeBasePath(%q): %v", test.input, err)
		}
		if got != test.want {
			t.Errorf("normalizeBasePath(%q) = %q, want %q", test.input, got, test.want)
		}
	}
	if got, err := normalizeBasePath("/on-chat/../secret"); err != nil || got != "/secret" {
		t.Fatalf("cleaned traversal prefix = %q, %v", got, err)
	}
}

func TestWithBasePath(t *testing.T) {
	if got := withBasePath("https://chat.example.com/", "/on-chat"); got != "https://chat.example.com/on-chat" {
		t.Fatalf("append base path: %q", got)
	}
	if got := withBasePath("https://chat.example.com/on-chat", "/on-chat"); got != "https://chat.example.com/on-chat" {
		t.Fatalf("existing base path duplicated: %q", got)
	}
	if got := withBasePath("https://chat.example.com/on-chat/", "/on-chat"); got != "https://chat.example.com/on-chat" {
		t.Fatalf("trailing public URL should be normalized: %q", got)
	}
}

func TestBasePathRouting(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "prefix.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.CreateRoom("prefix-token", "前缀房间", true, false, 0); err != nil {
		t.Fatal(err)
	}

	app := NewApp(store, "http://127.0.0.1/on-chat")
	app.basePath = "/on-chat"
	publicServer := httptest.NewServer(app.PublicHandler())
	defer publicServer.Close()
	adminServer := httptest.NewServer(app.AdminHandler())
	defer adminServer.Close()

	getBody := func(url string) (int, string) {
		response, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, string(data)
	}

	status, adminHTML := getBody(adminServer.URL + "/on-chat/admin")
	if status != http.StatusOK {
		t.Fatalf("admin page status = %d", status)
	}
	for _, want := range []string{
		`name="onchat-base-path" content="/on-chat"`,
		`href="/on-chat/static/style.css"`,
		`src="/on-chat/static/admin.js"`,
	} {
		if !strings.Contains(adminHTML, want) {
			t.Errorf("admin HTML missing %q", want)
		}
	}

	status, chatHTML := getBody(publicServer.URL + "/on-chat/room/prefix-token")
	if status != http.StatusOK {
		t.Fatalf("visitor page status = %d", status)
	}
	for _, want := range []string{
		`name="onchat-base-path" content="/on-chat"`,
		`href="/on-chat/static/style.css"`,
		`src="/on-chat/static/chat.js"`,
		`href="/on-chat/admin"`,
	} {
		if !strings.Contains(chatHTML, want) {
			t.Errorf("chat HTML missing %q", want)
		}
	}

	if status, _ := getBody(adminServer.URL + "/on-chat/api/admin/rooms"); status != http.StatusOK {
		t.Errorf("prefixed admin API status = %d, want 200", status)
	}
	if status, _ := getBody(publicServer.URL + "/on-chat/api/rooms/prefix-token"); status != http.StatusOK {
		t.Errorf("prefixed visitor API status = %d, want 200", status)
	}
	if status, _ := getBody(publicServer.URL + "/on-chat/static/chat.js"); status != http.StatusOK {
		t.Errorf("prefixed static asset status = %d, want 200", status)
	}
	if status, _ := getBody(adminServer.URL + "/api/admin/rooms"); status != http.StatusNotFound {
		t.Errorf("unprefixed admin API status = %d, want 404", status)
	}
	if status, _ := getBody(publicServer.URL + "/api/rooms/prefix-token"); status != http.StatusNotFound {
		t.Errorf("unprefixed visitor API status = %d, want 404", status)
	}

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := noRedirect.Get(adminServer.URL + "/on-chat")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusFound || response.Header.Get("Location") != "/on-chat/admin" {
		t.Fatalf("base redirect = %d %q", response.StatusCode, response.Header.Get("Location"))
	}

	wsURL := "ws" + strings.TrimPrefix(publicServer.URL, "http") + "/on-chat/api/rooms/prefix-token/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial prefixed WebSocket: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(map[string]any{"type": "hello", "visitor_id": visitorA}); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var event wsEvent
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read welcome from prefixed WebSocket: %v", err)
	}
	if event.Type != "welcome" || event.Room.Token != "prefix-token" {
		t.Fatalf("unexpected prefixed WebSocket event: %+v", event)
	}
}
