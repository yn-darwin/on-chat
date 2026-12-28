package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	testPublicURL = "https://chat.example.com"
	visitorA      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	visitorB      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	visitorC      = "cccccccccccccccccccccccccccccccc"
)

type testServer struct {
	t      *testing.T
	public string // what visitors reach
	admin  string // what `onchat admin` serves, in front of the socket
	socket string
	app    *App
	stop   func()
}

type wsEvent struct {
	Type     string         `json:"type"`
	Self     int            `json:"self"`
	Room     Room           `json:"room"`
	Messages []Message      `json:"messages"`
	Message  Message        `json:"message"`
	Reads    []MessageReads `json:"reads"`
	Error    string         `json:"error"`
	Reason   string         `json:"reason"`
	Ref      int64          `json:"ref"`
	HasMore  bool           `json:"has_more"`
	Reset    bool           `json:"reset"`
}

// shortDir exists because Unix socket paths are limited to about 100 bytes,
// which t.TempDir can exceed.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "onchat")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func startServer(t *testing.T, dbPath string) *testServer {
	t.Helper()
	store, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	socket := socketPath(filepath.Join(shortDir(t), "test.db"))
	listener, err := listenAdminSocket(socket)
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(store, testPublicURL)
	ctx, cancel := context.WithCancel(context.Background())
	go app.hub.Run(ctx)
	private := newHTTPServer(app.AdminHandler())
	go private.Serve(listener)
	public := httptest.NewServer(app.PublicHandler())
	admin := httptest.NewServer(adminProxy(socket))
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		app.hub.Close()
		admin.Close()
		public.Close()
		private.Close()
		store.Close()
	}
	t.Cleanup(stop)
	return &testServer{t: t, public: public.URL, admin: admin.URL, socket: socket, app: app, stop: stop}
}

func newServer(t *testing.T) *testServer {
	return startServer(t, filepath.Join(t.TempDir(), "test.db"))
}

func (s *testServer) call(method, url string, in, out any) int {
	s.t.Helper()
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			s.t.Fatal(err)
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequest(method, url, body)
	if err != nil {
		s.t.Fatal(err)
	}
	if in != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		s.t.Fatal(err)
	}
	defer response.Body.Close()
	if out != nil {
		if err := json.NewDecoder(response.Body).Decode(out); err != nil {
			s.t.Fatalf("%s %s: %v", method, url, err)
		}
	}
	return response.StatusCode
}

func (s *testServer) createRoom(allowVisitorPost bool) Room {
	s.t.Helper()
	var room Room
	in := roomInput{Name: "测试房间", AllowVisitorPost: allowVisitorPost}
	if status := s.call("POST", s.admin+"/api/admin/rooms", in, &room); status != 201 {
		s.t.Fatalf("create room: status %d", status)
	}
	return room
}

func (s *testServer) updateRoom(room Room, allowVisitorPost bool, expiresAt int64) {
	s.t.Helper()
	in := roomInput{Name: room.Name, AllowVisitorPost: allowVisitorPost, ExpiresAt: expiresAt}
	if status := s.call("PUT", s.admin+"/api/admin/rooms/"+room.Token, in, nil); status != 200 {
		s.t.Fatalf("update room: status %d", status)
	}
}

func wsURL(url string) string {
	return "ws" + strings.TrimPrefix(url, "http")
}

func (s *testServer) dial(url string, header http.Header, visitorID string, after, oldest int64) (*websocket.Conn, wsEvent) {
	s.t.Helper()
	conn, response, err := websocket.DefaultDialer.Dial(wsURL(url), header)
	if err != nil {
		s.t.Fatalf("dial %s: %v (%v)", url, err, response)
	}
	s.t.Cleanup(func() { conn.Close() })
	if err := conn.WriteJSON(map[string]any{"type": "hello", "visitor_id": visitorID, "after": after, "oldest": oldest}); err != nil {
		s.t.Fatal(err)
	}
	return conn, s.expect(conn, "welcome")
}

func (s *testServer) visit(room Room, visitorID string, after int64) (*websocket.Conn, wsEvent) {
	s.t.Helper()
	return s.resume(room, visitorID, after, 0)
}

// resume reconnects a page that already shows the messages from oldest to after.
func (s *testServer) resume(room Room, visitorID string, after, oldest int64) (*websocket.Conn, wsEvent) {
	s.t.Helper()
	return s.dial(s.public+"/api/rooms/"+room.Token+"/ws", nil, visitorID, after, oldest)
}

// enterAsAdmin sends the Origin a browser would, which only passes if the proxy
// preserves the Host.
func (s *testServer) enterAsAdmin(room Room) (*websocket.Conn, wsEvent) {
	s.t.Helper()
	return s.dial(s.admin+"/api/admin/rooms/"+room.Token+"/ws", http.Header{"Origin": {s.admin}}, "", 0, 0)
}

func (s *testServer) expect(conn *websocket.Conn, kind string) wsEvent {
	s.t.Helper()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var event wsEvent
	if err := conn.ReadJSON(&event); err != nil {
		s.t.Fatalf("waiting for %q: %v", kind, err)
	}
	if event.Type != kind {
		s.t.Fatalf("got event %+v, want type %q", event, kind)
	}
	return event
}

func (s *testServer) say(conn *websocket.Conn, body string) {
	s.t.Helper()
	if err := conn.WriteJSON(map[string]any{"type": "send", "ref": 1, "body": body}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *testServer) markRead(conn *websocket.Conn, messageIDs ...int64) {
	s.t.Helper()
	if err := conn.WriteJSON(map[string]any{"type": "read", "ref": 1, "message_ids": messageIDs}); err != nil {
		s.t.Fatal(err)
	}
}

// historyReads is what the newest page of history tells visitorID about reads.
func (s *testServer) historyReads(base string, room Room, visitorID string) []MessageReads {
	s.t.Helper()
	request, err := http.NewRequest("GET", base+"/"+room.Token+"/messages", nil)
	if err != nil {
		s.t.Fatal(err)
	}
	if visitorID != "" {
		request.Header.Set("X-Visitor-ID", visitorID)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		s.t.Fatal(err)
	}
	defer response.Body.Close()
	var page struct{ Reads []MessageReads }
	if err := json.NewDecoder(response.Body).Decode(&page); err != nil {
		s.t.Fatal(err)
	}
	return page.Reads
}

func (s *testServer) sayAttachment(conn *websocket.Conn, body string, attachmentID int64) {
	s.sayAttachments(conn, body, attachmentID)
}

func (s *testServer) sayAttachments(conn *websocket.Conn, body string, attachmentIDs ...int64) {
	s.t.Helper()
	if err := conn.WriteJSON(map[string]any{"type": "send", "ref": 1, "body": body, "attachment_ids": attachmentIDs}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *testServer) upload(base, token, filename string, data []byte, customHeader bool) (int, Attachment) {
	s.t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		s.t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		s.t.Fatal(err)
	}
	writer.Close()
	request, err := http.NewRequest("POST", base+"/"+token+"/attachments", &body)
	if err != nil {
		s.t.Fatal(err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	if customHeader {
		request.Header.Set("X-Onchat-Upload", "1")
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		s.t.Fatal(err)
	}
	defer response.Body.Close()
	var attachment Attachment
	if response.StatusCode == http.StatusCreated {
		if err := json.NewDecoder(response.Body).Decode(&attachment); err != nil {
			s.t.Fatal(err)
		}
	}
	return response.StatusCode, attachment
}

func TestVisitorPortHasNoAdmin(t *testing.T) {
	s := newServer(t)
	room := s.createRoom(true)
	base := "/api/admin/rooms/" + room.Token
	for _, path := range []string{"/", "/admin", "/admin/room/" + room.Token, "/api/admin/rooms", base, base + "/messages", base + "/ws"} {
		if status := s.call("GET", s.public+path, nil, nil); status != 404 {
			t.Errorf("visitor port serves %s: status %d", path, status)
		}
	}
	if status := s.call("POST", s.public+"/api/admin/rooms", roomInput{}, nil); status != 404 {
		t.Errorf("create on the visitor port: status %d", status)
	}
	if status := s.call("PUT", s.public+base, roomInput{}, nil); status != 404 {
		t.Errorf("update on the visitor port: status %d", status)
	}

	var list struct {
		Rooms     []Room `json:"rooms"`
		PublicURL string `json:"public_url"`
	}
	if status := s.call("GET", s.admin+"/api/admin/rooms", nil, &list); status != 200 || len(list.Rooms) != 1 || list.PublicURL != testPublicURL {
		t.Errorf("admin list without credentials: %d %+v", status, list)
	}
}

func TestRoomNameDefaultsToGeneratedID(t *testing.T) {
	s := newServer(t)
	names := map[string]bool{}
	for range 2 {
		var room Room
		if status := s.call("POST", s.admin+"/api/admin/rooms", roomInput{AllowVisitorPost: true}, &room); status != 201 {
			t.Fatalf("create unnamed room: status %d", status)
		}
		if len(room.Name) != 22 || names[room.Name] {
			t.Fatalf("generated name %q is empty or repeated", room.Name)
		}
		names[room.Name] = true
	}

	room := s.createRoom(true)
	var updated Room
	if status := s.call("PUT", s.admin+"/api/admin/rooms/"+room.Token, roomInput{Name: "  ", AllowVisitorPost: true}, &updated); status != 200 {
		t.Fatalf("clear room name: status %d", status)
	}
	if len(updated.Name) != 22 {
		t.Fatalf("cleared name was not regenerated: %q", updated.Name)
	}
}

func TestAdminPortGuards(t *testing.T) {
	s := newServer(t)
	withHost := func(host string) int {
		request, err := http.NewRequest("GET", s.admin+"/api/admin/rooms", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Host = host
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	for _, host := range []string{"evil.example", "evil.example:8081", "127.0.0.1.evil.example", "10.0.0.5:8081"} {
		if status := withHost(host); status != 403 {
			t.Errorf("Host %q: status %d", host, status)
		}
	}
	for _, host := range []string{"localhost:9999", "127.0.0.1", "[::1]:8081"} {
		if status := withHost(host); status != 200 {
			t.Errorf("Host %q: status %d", host, status)
		}
	}

	response, err := http.Post(s.admin+"/api/admin/rooms", "text/plain", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 415 {
		t.Errorf("cross-site style post: status %d", response.StatusCode)
	}
}

func TestAdminSocket(t *testing.T) {
	path := socketPath(filepath.Join(shortDir(t), "onchat.db"))
	first, err := listenAdminSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket permissions: %v %v", info.Mode(), err)
	}
	if second, err := listenAdminSocket(path); err == nil {
		second.Close()
		t.Fatal("two servers shared one socket")
	}
	// A killed server never unlinks its socket.
	first.(*net.UnixListener).SetUnlinkOnClose(false)
	first.Close()
	again, err := listenAdminSocket(path)
	if err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	again.Close()

	server := httptest.NewServer(adminProxy(path))
	defer server.Close()
	response, err := http.Get(server.URL + "/admin")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 502 {
		t.Errorf("admin without a server: status %d", response.StatusCode)
	}

	if got := resolveAdminSocket("", "/var/lib/onchat/onchat.db"); got != "/var/lib/onchat/admin.sock" {
		t.Errorf("default admin socket = %q", got)
	}
	nested := filepath.Join(shortDir(t), "nested", "custom.sock")
	if got := resolveAdminSocket(nested, "/var/lib/onchat/onchat.db"); got != nested {
		t.Errorf("explicit admin socket = %q, want %q", got, nested)
	}
	nestedLn, err := listenAdminSocket(nested)
	if err != nil {
		t.Fatalf("listenAdminSocket nested dir: %v", err)
	}
	nestedLn.Close()
}

func TestPublicBase(t *testing.T) {
	for _, test := range []struct {
		publicURL, domain, publicIP, listen string
		tlsEnabled                          bool
		want                                string
	}{
		{"", "", "", "127.0.0.1:8080", false, "http://127.0.0.1:8080"},
		{"", "", "", ":8080", false, "http://localhost:8080"},
		{"", "", "", "0.0.0.0:8080", false, "http://localhost:8080"},
		{"", "", "", ":80", false, "http://localhost"},
		{"", "Chat.Example.COM.", "", ":443", true, "https://chat.example.com"},
		{"", "chat.example.com", "", ":8443", true, "https://chat.example.com:8443"},
		{"", "chat.example.com", "", ":80", false, "http://chat.example.com"},
		{"", "", "203.0.113.5", ":8080", false, "http://203.0.113.5:8080"},
		{"", "", "203.0.113.5", ":8443", true, "https://203.0.113.5:8443"},
		{"", "", "203.0.113.5", ":443", true, "https://203.0.113.5"},
		{"", "", "[2001:db8::1]", ":443", true, "https://[2001:db8::1]"},
		{"https://chat.example.com/", "", "", "127.0.0.1:8080", false, "https://chat.example.com"},
		{"", "", "", "127.0.0.1:8443", true, "https://127.0.0.1:8443"},
		{"", "", "", ":443", true, "https://localhost"},
		{"", "", "", "0.0.0.0:443", true, "https://localhost"},
		{"", "", "", "[::1]:443", true, "https://[::1]"},
		{"https://chat.example.com/", "", "", ":443", true, "https://chat.example.com"},
	} {
		if got, err := publicBase(test.publicURL, test.domain, test.publicIP, test.listen, test.tlsEnabled); err != nil || got != test.want {
			t.Errorf("publicBase(%q, %q, %q, %q, %v) = %q, %v",
				test.publicURL, test.domain, test.publicIP, test.listen, test.tlsEnabled, got, err)
		}
	}
	for _, test := range []struct {
		publicURL, domain, publicIP string
		tlsEnabled                  bool
	}{
		{"chat.example.com", "", "", false},
		{"ftp://chat.example.com", "", "", false},
		{"https://", "", "", false},
		{"http://chat.example.com", "", "", true},
		{"https://chat.example.com", "chat.example.com", "", true},
		{"https://chat.example.com", "", "203.0.113.5", true},
		{"", "chat.example.com", "203.0.113.5", true},
		{"", "203.0.113.5", "", true},
		{"", "https://chat.example.com", "", true},
		{"", "chat.example.com:8443", "", true},
		{"", "", "chat.example.com", true},
		{"", "", "203.0.113.5:8443", true},
	} {
		if got, err := publicBase(test.publicURL, test.domain, test.publicIP, "127.0.0.1:8080", test.tlsEnabled); err == nil {
			t.Errorf("publicBase(%q, %q, %q, tls=%v) accepted as %q",
				test.publicURL, test.domain, test.publicIP, test.tlsEnabled, got)
		}
	}
}

func TestTrustedProxies(t *testing.T) {
	trusted, err := parseTrustedProxies("172.17.0.0/16, 10.0.0.5")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseTrustedProxies("not-an-ip"); err == nil {
		t.Fatal("accepted invalid trusted proxy")
	}

	req := func(remote, xff string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	if got := clientIP(req("127.0.0.1:1234", "198.51.100.7"), nil); got != "198.51.100.7" {
		t.Errorf("loopback proxy: got %q", got)
	}
	if got := clientIP(req("172.17.0.2:1234", "198.51.100.8"), trusted); got != "198.51.100.8" {
		t.Errorf("trusted CIDR proxy: got %q", got)
	}
	if got := clientIP(req("10.0.0.5:1234", "198.51.100.9"), trusted); got != "198.51.100.9" {
		t.Errorf("trusted IP proxy: got %q", got)
	}
	if got := clientIP(req("203.0.113.99:1234", "198.51.100.10"), trusted); got != "203.0.113.99" {
		t.Errorf("untrusted peer spoofed XFF: got %q", got)
	}
}

func TestPerIPLimits(t *testing.T) {
	limits := newIPLimiter()
	for i := range maxConnsPerIP {
		if !limits.connect("a") {
			t.Fatalf("connection %d refused", i)
		}
	}
	if limits.connect("a") {
		t.Fatal("no cap on connections")
	}
	if !limits.connect("b") {
		t.Fatal("one address's limit affects another")
	}
	for range maxConnsPerIP {
		limits.disconnect("a")
	}
	if limits.connect("a") {
		t.Fatal("reconnecting restored the join budget")
	}
	if ipKey("2001:db8:1:2:aaaa::1") != ipKey("2001:db8:1:2:bbbb::2") {
		t.Error("addresses in one /64 should share a limit")
	}
	if ipKey("2001:db8:1:2::1") == ipKey("2001:db8:1:3::1") || ipKey("203.0.113.7") == ipKey("203.0.113.8") {
		t.Error("unrelated addresses share a limit")
	}
	if !limits.read("c", ipReadBurst) || limits.read("c", maxReadMarks) {
		t.Error("reads are not charged per message")
	}

	s := newServer(t)
	room := s.createRoom(true)
	for range ipSendBurst {
		s.app.hub.limits.send("127.0.0.1")
	}
	visitor, _ := s.visit(room, visitorA, 0)
	s.say(visitor, "换个连接再刷")
	if got := s.expect(visitor, "error"); got.Error != errTooFast.Error() {
		t.Errorf("fresh connection over the address budget: %+v", got)
	}

	s.app.hub.limits.read("127.0.0.1", ipReadBurst)
	s.markRead(visitor, make([]int64, maxReadMarks)...)
	if got := s.expect(visitor, "error"); got.Error != errTooFast.Error() {
		t.Errorf("reads over the address budget: %+v", got)
	}
	history := s.public + "/api/rooms/" + room.Token + "/messages"
	if status := s.call("GET", history, nil, nil); status != 200 {
		t.Errorf("history: status %d", status)
	}
	for range ipHistoryBurst {
		s.app.hub.limits.history("127.0.0.1")
	}
	if status := s.call("GET", history, nil, nil); status != 429 {
		t.Errorf("history over the address budget: status %d", status)
	}
}

func TestGroupChatAndPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "chat.db")
	s := startServer(t, dbPath)
	room, other := s.createRoom(true), s.createRoom(true)
	if room.Token == other.Token || len(room.Token) != 22 {
		t.Fatalf("bad tokens %q %q", room.Token, other.Token)
	}
	if status := s.call("GET", s.public+"/api/rooms/nope", nil, nil); status != 404 {
		t.Errorf("unknown room: status %d", status)
	}

	a, welcomeA := s.visit(room, visitorA, 0)
	b, welcomeB := s.visit(room, visitorB, 0)
	outsider, _ := s.visit(other, visitorC, 0)
	admin, welcomeAdmin := s.enterAsAdmin(room)
	if welcomeA.Self != 1 || welcomeB.Self != 2 || welcomeAdmin.Self != 0 {
		t.Fatalf("identities: %d %d %d", welcomeA.Self, welcomeB.Self, welcomeAdmin.Self)
	}

	s.say(a, "  大家好  ")
	for _, conn := range []*websocket.Conn{a, b, admin} {
		got := s.expect(conn, "message").Message
		if got.Body != "大家好" || got.VisitorNo != 1 {
			t.Fatalf("broadcast: %+v", got)
		}
	}
	s.expect(a, "ack")
	s.say(admin, "欢迎")
	first := s.expect(b, "message").Message
	if first.Body != "欢迎" || first.VisitorNo != 0 {
		t.Fatalf("admin message: %+v", first)
	}

	outsider.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, data, err := outsider.ReadMessage(); err == nil {
		t.Fatalf("message leaked into another room: %s", data)
	}

	_, again := s.visit(room, visitorA, 0)
	if again.Self != 1 || len(again.Messages) != 2 || !again.Reset {
		t.Fatalf("same visitor again: %+v", again)
	}
	_, caughtUp := s.visit(room, visitorB, again.Messages[0].ID)
	if caughtUp.Reset || len(caughtUp.Messages) != 1 || caughtUp.Messages[0].Body != "欢迎" {
		t.Fatalf("catch-up: %+v", caughtUp)
	}
	_, fresh := s.visit(room, visitorC, 0)
	if fresh.Self != 3 {
		t.Fatalf("new visitor id got number %d", fresh.Self)
	}

	s.stop()
	restarted := startServer(t, dbPath)
	_, after := restarted.visit(room, visitorB, 0)
	if after.Self != 2 || len(after.Messages) != 2 || after.Messages[0].Body != "大家好" {
		t.Fatalf("after restart: %+v", after)
	}
}

func TestMutedRoom(t *testing.T) {
	s := newServer(t)
	room := s.createRoom(true)
	visitor, _ := s.visit(room, visitorA, 0)
	admin, _ := s.enterAsAdmin(room)

	s.updateRoom(room, false, 0)
	if s.expect(visitor, "room").Room.AllowVisitorPost {
		t.Fatal("visitor was not told about the mute")
	}
	s.expect(admin, "room")

	s.say(visitor, "还能说话吗")
	if got := s.expect(visitor, "error"); got.Error != errMuted.Error() {
		t.Fatalf("muted post: %+v", got)
	}
	s.say(admin, "公告")
	announcement := s.expect(visitor, "message").Message
	if announcement.Body != "公告" {
		t.Fatalf("admin post while muted: %q", announcement.Body)
	}
	s.expect(admin, "message")
	s.expect(admin, "ack")
	s.markRead(visitor, announcement.ID)
	s.expect(visitor, "ack")
	if got := s.expect(admin, "reads").Reads; len(got) != 1 || got[0].ID != announcement.ID {
		t.Fatalf("read by a muted visitor: %+v", got)
	}
}

func TestReadReceipts(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "chat.db")
	s := startServer(t, dbPath)
	room, other := s.createRoom(true), s.createRoom(true)
	a, _ := s.visit(room, visitorA, 0)
	b, _ := s.visit(room, visitorB, 0)
	admin, _ := s.enterAsAdmin(room)
	elsewhere, _ := s.enterAsAdmin(other)
	s.say(elsewhere, "别的房间")
	foreign := s.expect(elsewhere, "message").Message
	s.expect(elsewhere, "ack")

	expectReads := func(got []MessageReads, want ...MessageReads) {
		t.Helper()
		if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Fatalf("reads: got %+v, want %+v", got, want)
		}
	}
	markRead := func(conn *websocket.Conn, messageIDs ...int64) {
		t.Helper()
		s.markRead(conn, messageIDs...)
		s.expect(conn, "ack")
	}

	s.say(admin, "通知")
	notice := s.expect(admin, "message").Message
	s.expect(admin, "ack")
	s.expect(a, "message")
	s.expect(b, "message")
	if notice.Audience != 2 {
		t.Fatalf("audience of a message to two visitors: %+v", notice)
	}

	markRead(admin, notice.ID)
	markRead(a, notice.ID, foreign.ID, 999)
	expectReads(s.expect(admin, "reads").Reads, MessageReads{notice.ID, []int{1}})
	markRead(a, notice.ID)
	markRead(b, notice.ID)
	expectReads(s.expect(admin, "reads").Reads, MessageReads{notice.ID, []int{2}})
	_, foreignRoom := s.enterAsAdmin(other)
	expectReads(foreignRoom.Reads)

	s.say(a, "收到")
	reply := s.expect(a, "message").Message
	s.expect(a, "ack")
	s.expect(b, "message")
	s.expect(admin, "message")
	markRead(admin, reply.ID)
	expectReads(s.expect(a, "reads").Reads, MessageReads{reply.ID, []int{0}})

	late, welcome := s.visit(room, visitorC, 0)
	expectReads(welcome.Reads)
	markRead(late, notice.ID)
	expectReads(s.expect(admin, "reads").Reads, MessageReads{notice.ID, []int{3}})

	byEveryone := MessageReads{notice.ID, []int{1, 2, 3}}
	byAdmin := MessageReads{reply.ID, []int{0}}
	_, reopened := s.enterAsAdmin(room)
	expectReads(reopened.Reads, byEveryone)
	if reopened.Messages[0].Audience != 2 {
		t.Errorf("a late visitor changed the audience: %+v", reopened.Messages[0])
	}
	for oldest, want := range map[int64][]MessageReads{reply.ID: {byAdmin}, reply.ID + 1: nil} {
		_, resumed := s.resume(room, visitorA, reply.ID+1, oldest)
		if resumed.Reset || len(resumed.Messages) != 0 {
			t.Fatalf("resume from %d: %+v", oldest, resumed)
		}
		expectReads(resumed.Reads, want...)
	}

	adminAPI, publicAPI := s.admin+"/api/admin/rooms", s.public+"/api/rooms"
	expectReads(s.historyReads(adminAPI, room, ""), byEveryone)
	expectReads(s.historyReads(publicAPI, room, visitorA), byAdmin)
	expectReads(s.historyReads(publicAPI, room, visitorB))
	expectReads(s.historyReads(publicAPI, room, ""))

	s.markRead(b, make([]int64, maxReadMarks+1)...)
	if got := s.expect(b, "error"); got.Error != errReadMarks.Error() {
		t.Errorf("oversized read: %+v", got)
	}

	markRead(b, reply.ID)
	s.stop()
	restarted := startServer(t, dbPath)
	_, after := restarted.visit(room, visitorA, 0)
	expectReads(after.Reads, MessageReads{reply.ID, []int{0, 2}})
}

func TestReadsOutliveDatabaseErrors(t *testing.T) {
	s := newServer(t)
	room := s.createRoom(true)
	storedRoom, err := s.app.store.Room(room.Token)
	if err != nil {
		t.Fatal(err)
	}
	visitor, _ := s.visit(room, visitorA, 0)
	admin, _ := s.enterAsAdmin(room)
	s.say(admin, "通知")
	notice := s.expect(admin, "message").Message
	s.expect(admin, "ack")
	s.expect(visitor, "message")

	rename := func(from, to string) {
		t.Helper()
		if _, err := s.app.store.db.Exec("ALTER TABLE " + from + " RENAME TO " + to); err != nil {
			t.Fatal(err)
		}
	}
	rename("message_reads", "unavailable")
	s.markRead(visitor, notice.ID)
	s.expect(visitor, "ack")
	s.app.hub.flushReads()

	s.app.hub.mu.Lock()
	for id := range int64(maxPendingReads) {
		s.app.hub.reads[ReadMark{MessageID: -id}] = struct{}{}
	}
	s.app.hub.mu.Unlock()
	s.markRead(visitor, notice.ID)
	if got := s.expect(visitor, "error"); got.Error != errTooFast.Error() {
		t.Errorf("unsaved reads are not limited: %+v", got)
	}

	// The cap has already been checked; do not make recovery process thousands
	// of intentionally invalid marks.
	s.app.hub.mu.Lock()
	clear(s.app.hub.reads)
	s.app.hub.reads[ReadMark{RoomID: storedRoom.ID, MessageID: notice.ID, Reader: 1}] = struct{}{}
	s.app.hub.mu.Unlock()
	rename("unavailable", "message_reads")
	s.app.hub.flushReads()
	if got := s.expect(admin, "reads").Reads; !reflect.DeepEqual(got, []MessageReads{{notice.ID, []int{1}}}) {
		t.Errorf("reads after the database recovered: %+v", got)
	}
}

func TestArchiveRoom(t *testing.T) {
	s := newServer(t)
	room := s.createRoom(true)
	visitor, _ := s.visit(room, visitorA, 0)
	admin, _ := s.enterAsAdmin(room)

	s.say(visitor, "归档前")
	before := s.expect(visitor, "message").Message
	s.expect(visitor, "ack")
	s.expect(admin, "message")

	setArchived := func(archived bool) Room {
		t.Helper()
		var updated Room
		status := s.call("POST", s.admin+"/api/admin/rooms/"+room.Token+"/archive",
			map[string]bool{"archived": archived}, &updated)
		if status != http.StatusOK || updated.Archived != archived {
			t.Fatalf("archive=%v: status %d room %+v", archived, status, updated)
		}
		return updated
	}
	if archived := setArchived(true); archived.Token != room.Token || !archived.Archived {
		t.Fatalf("archived room: %+v", archived)
	}
	if got := s.expect(visitor, "room").Room; !got.Archived {
		t.Fatalf("visitor did not receive archive state: %+v", got)
	}
	if got := s.expect(admin, "room").Room; !got.Archived {
		t.Fatalf("admin did not receive archive state: %+v", got)
	}
	if status := s.call("POST", s.public+"/api/rooms/"+room.Token+"/archive",
		map[string]bool{"archived": false}, nil); status != http.StatusNotFound {
		t.Errorf("public archive route: status %d", status)
	}

	s.say(visitor, "访客归档后发言")
	if got := s.expect(visitor, "error"); got.Error != errArchived.Error() {
		t.Errorf("visitor send in archived room: %+v", got)
	}
	s.say(admin, "管理员归档后发言")
	if got := s.expect(admin, "error"); got.Error != errArchived.Error() {
		t.Errorf("admin send in archived room: %+v", got)
	}
	if status, _ := s.upload(s.public+"/api/rooms", room.Token, "visitor.png", []byte("x"), true); status != http.StatusForbidden {
		t.Errorf("visitor upload in archived room: status %d", status)
	}
	if status, _ := s.upload(s.admin+"/api/admin/rooms", room.Token, "admin.png", []byte("x"), true); status != http.StatusForbidden {
		t.Errorf("admin upload in archived room: status %d", status)
	}

	var current Room
	if status := s.call("GET", s.public+"/api/rooms/"+room.Token, nil, &current); status != http.StatusOK || !current.Archived {
		t.Fatalf("visitor reads archived room: status %d room %+v", status, current)
	}
	if status := s.call("GET", s.public+"/api/rooms/"+room.Token+"/messages", nil, nil); status != http.StatusOK {
		t.Errorf("visitor history in archived room: status %d", status)
	}
	late, welcome := s.visit(room, visitorB, 0)
	if !welcome.Room.Archived {
		t.Fatalf("new visitor welcome is not archived: %+v", welcome.Room)
	}
	s.markRead(late, before.ID)
	s.expect(late, "ack")
	s.app.hub.flushReads()
	s.expect(visitor, "reads")

	setArchived(false)
	s.expect(visitor, "room")
	s.expect(admin, "room")
	s.expect(late, "room")

	s.say(admin, "恢复后管理员发言")
	s.expect(admin, "message")
	s.expect(admin, "ack")
	s.expect(visitor, "message")
	s.expect(late, "message")
	s.say(visitor, "恢复后访客发言")
	s.expect(visitor, "message")
	s.expect(visitor, "ack")
	s.expect(admin, "message")
	s.expect(late, "message")
}

func TestProtectedRoomSetting(t *testing.T) {
	s := newServer(t)
	var room Room
	create := roomInput{Name: "保密房间", AllowVisitorPost: true, Protected: true}
	if status := s.call("POST", s.admin+"/api/admin/rooms", create, &room); status != http.StatusCreated {
		t.Fatalf("create protected room: status %d", status)
	}
	if !room.Protected {
		t.Fatalf("created room is not protected: %+v", room)
	}

	visitor, welcome := s.visit(room, visitorA, 0)
	if !welcome.Room.Protected {
		t.Fatalf("visitor welcome is not protected: %+v", welcome.Room)
	}
	admin, _ := s.enterAsAdmin(room)

	update := roomInput{Name: room.Name, AllowVisitorPost: true, Protected: false}
	var updated Room
	if status := s.call("PUT", s.admin+"/api/admin/rooms/"+room.Token, update, &updated); status != http.StatusOK {
		t.Fatalf("update protected room: status %d", status)
	}
	if updated.Protected {
		t.Fatalf("room still protected after update: %+v", updated)
	}
	if got := s.expect(visitor, "room").Room; got.Protected {
		t.Fatalf("visitor did not receive protection update: %+v", got)
	}
	if got := s.expect(admin, "room").Room; got.Protected {
		t.Fatalf("admin did not receive protection update: %+v", got)
	}
	stored, err := s.app.store.Room(room.Token)
	if err != nil || stored.Protected {
		t.Fatalf("stored protection = %+v, err %v", stored, err)
	}
}

// Another process, such as a sqlite3 shell, may briefly hold the write lock.
func TestWritesWaitForDatabaseLock(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "chat.db")
	s := startServer(t, dbPath)
	room, err := s.app.store.Room(s.createRoom(true).Token)
	if err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", dbPath+"?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	whileLocked := func(write func() error) {
		t.Helper()
		lock, err := other.Begin()
		if err != nil {
			t.Fatal(err)
		}
		released := make(chan struct{})
		time.AfterFunc(200*time.Millisecond, func() {
			lock.Rollback()
			close(released)
		})
		if err := write(); err != nil {
			t.Errorf("write during a short lock: %v", err)
		}
		<-released
	}

	var message Message
	whileLocked(func() (err error) {
		message, err = s.app.store.AddMessage(room.ID, 0, "通知", nil)
		return err
	})
	whileLocked(func() error {
		_, err := s.app.store.MarkRead([]ReadMark{{RoomID: room.ID, MessageID: message.ID, Reader: 1}})
		return err
	})
}

func TestMessagesOlderThanReadReceipts(t *testing.T) {
	for name, extraColumn := range map[string]string{
		"text only":        "",
		"with attachments": "attachment_id INTEGER NOT NULL DEFAULT 0,",
	} {
		t.Run(name, func(t *testing.T) { testUpgrade(t, extraColumn) })
	}
}

// testUpgrade opens a database from before reads were recorded. extraColumn is
// what its messages table had beyond the first version.
func testUpgrade(t *testing.T, extraColumn string) {
	dbPath := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE rooms (id INTEGER PRIMARY KEY, token TEXT NOT NULL UNIQUE, name TEXT NOT NULL,
			allow_visitor_post INTEGER NOT NULL, expires_at INTEGER NOT NULL, created_at INTEGER NOT NULL);
		CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT, room_id INTEGER NOT NULL REFERENCES rooms(id),
			visitor_no INTEGER NOT NULL, body TEXT NOT NULL, ` + extraColumn + ` created_at INTEGER NOT NULL);
		INSERT INTO rooms VALUES (1, 'old-room', '旧房间', 1, 0, 1);
		INSERT INTO messages (id, room_id, visitor_no, body, created_at) VALUES (1, 1, 0, '旧消息', 1);`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	room := Room{Token: "old-room"}
	for _, audiences := range [][]int{{-1}, {-1, 1}} {
		s := startServer(t, dbPath)
		visitor, welcome := s.visit(room, visitorA, 0)
		if len(welcome.Messages) != len(audiences) {
			t.Fatalf("messages after upgrade: %+v", welcome.Messages)
		}
		for index, audience := range audiences {
			if welcome.Messages[index].Audience != audience {
				t.Errorf("message %d: audience %d, want %d", index, welcome.Messages[index].Audience, audience)
			}
		}
		s.markRead(visitor, welcome.Messages[0].ID)
		s.expect(visitor, "ack")
		s.app.hub.flushReads()
		if _, admin := s.enterAsAdmin(room); len(admin.Reads) != 0 {
			t.Errorf("read recorded for an old message: %+v", admin.Reads)
		}
		s.say(visitor, "新消息")
		s.expect(visitor, "message")
		s.stop()
	}
}

func TestReadersOfLongHistory(t *testing.T) {
	s := newServer(t)
	room := s.createRoom(true)
	stored, err := s.app.store.Room(room.Token)
	if err != nil {
		t.Fatal(err)
	}
	var marks []ReadMark
	for index := range pageSize + 10 {
		message, err := s.app.store.AddMessage(stored.ID, 0, fmt.Sprint(index), nil)
		if err != nil {
			t.Fatal(err)
		}
		marks = append(marks, ReadMark{RoomID: stored.ID, MessageID: message.ID, Reader: 1})
	}
	if added, err := s.app.store.MarkRead(marks); err != nil || len(added) != len(marks) || added[0].Sender != 0 {
		t.Fatalf("mark %d messages: %d added, %v", len(marks), len(added), err)
	}
	_, welcome := s.enterAsAdmin(room)
	if len(welcome.Reads) != pageSize || welcome.Reads[0].ID != welcome.Messages[0].ID {
		t.Errorf("reads cover %d messages, want the page of %d", len(welcome.Reads), pageSize)
	}
	var page struct {
		Messages []Message      `json:"messages"`
		Reads    []MessageReads `json:"reads"`
	}
	s.call("GET", fmt.Sprintf("%s/api/admin/rooms/%s/messages?before=%d", s.admin, room.Token, welcome.Messages[0].ID), nil, &page)
	if len(page.Messages) != 10 || len(page.Reads) != 10 || page.Reads[0].ID != page.Messages[0].ID {
		t.Errorf("older page: %d messages, reads cover %d", len(page.Messages), len(page.Reads))
	}
}

func TestAttachmentMessages(t *testing.T) {
	s := newServer(t)
	room, other := s.createRoom(true), s.createRoom(true)
	visitor, _ := s.visit(room, visitorA, 0)
	admin, _ := s.enterAsAdmin(room)
	publicAPI := s.public + "/api/rooms"
	adminAPI := s.admin + "/api/admin/rooms"
	png := []byte("\x89PNG\r\n\x1a\nimage-data")

	if status, _ := s.upload(publicAPI, room.Token, "x.png", png, false); status != 415 {
		t.Fatalf("cross-site style upload: status %d", status)
	}
	status, image := s.upload(publicAPI, room.Token, "../../截图.png", png, true)
	if status != 201 || image.ID == 0 || image.Name != "截图.png" || image.MIME != "image/png" || image.Size != int64(len(png)) {
		t.Fatalf("image upload: %d %+v", status, image)
	}

	s.sayAttachment(visitor, "看图", image.ID)
	for _, conn := range []*websocket.Conn{visitor, admin} {
		text := s.expect(conn, "message").Message
		if text.Body != "看图" || len(text.Attachments) != 0 {
			t.Fatalf("text was mixed with attachment: %+v", text)
		}
		imageMessage := s.expect(conn, "message").Message
		if imageMessage.Body != "" || len(imageMessage.Attachments) != 1 ||
			imageMessage.Attachments[0].ID != image.ID || imageMessage.Attachments[0].MIME != "image/png" {
			t.Fatalf("attachment broadcast: %+v", imageMessage)
		}
	}
	s.expect(visitor, "ack")

	response, err := http.Get(fmt.Sprintf("%s/%s/attachments/%d", publicAPI, room.Token, image.ID))
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || !bytes.Equal(data, png) || response.Header.Get("Content-Type") != "image/png" ||
		!strings.Contains(response.Header.Get("Content-Disposition"), "inline") {
		t.Fatalf("image download: status %d type %q disposition %q bytes %d", response.StatusCode,
			response.Header.Get("Content-Type"), response.Header.Get("Content-Disposition"), len(data))
	}
	if response, err := http.Get(fmt.Sprintf("%s/%s/attachments/%d", publicAPI, other.Token, image.ID)); err != nil {
		t.Fatal(err)
	} else {
		response.Body.Close()
		if response.StatusCode != 404 {
			t.Errorf("attachment from another room: status %d", response.StatusCode)
		}
	}

	_, welcome := s.visit(room, visitorB, 0)
	if len(welcome.Messages) != 2 || welcome.Messages[0].Body != "看图" ||
		len(welcome.Messages[1].Attachments) != 1 || welcome.Messages[1].Attachments[0].Name != "截图.png" {
		t.Fatalf("attachment missing from history: %+v", welcome.Messages)
	}

	s.sayAttachment(visitor, "重复", image.ID)
	if got := s.expect(visitor, "error"); got.Error != errAttachment.Error() {
		t.Errorf("reuse attachment: %+v", got)
	}

	status, file := s.upload(adminAPI, room.Token, "notes.html", []byte("<!doctype html><script>alert(1)</script>"), true)
	if status != 201 || file.MIME != "application/octet-stream" {
		t.Fatalf("generic upload: %d %+v", status, file)
	}
	response, err = http.Get(fmt.Sprintf("%s/%s/attachments/%d", adminAPI, room.Token, file.ID))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.Header.Get("Content-Type") != "application/octet-stream" ||
		!strings.HasPrefix(response.Header.Get("Content-Disposition"), "attachment") {
		t.Errorf("generic download headers: %q %q", response.Header.Get("Content-Type"), response.Header.Get("Content-Disposition"))
	}

	s.updateRoom(room, false, 0)
	s.expect(visitor, "room")
	s.expect(admin, "room")
	if status, _ := s.upload(publicAPI, room.Token, "x.png", png, true); status != 403 {
		t.Errorf("visitor upload while muted: status %d", status)
	}
	if status, _ := s.upload(adminAPI, room.Token, "x.png", png, true); status != 201 {
		t.Errorf("admin upload while muted: status %d", status)
	}
}

func TestMultipleAttachmentsBecomeIndependentMessages(t *testing.T) {
	s := newServer(t)
	room := s.createRoom(true)
	visitor, _ := s.visit(room, visitorA, 0)
	ids := make([]int64, 3)
	for index := range ids {
		status, attachment := s.upload(s.public+"/api/rooms", room.Token,
			fmt.Sprintf("%d.png", index), []byte("\x89PNG\r\n\x1a\nmulti"), true)
		if status != 201 {
			t.Fatalf("upload %d: status %d", index, status)
		}
		ids[index] = attachment.ID
	}
	s.sayAttachments(visitor, "三张图", ids...)
	text := s.expect(visitor, "message").Message
	if text.Body != "三张图" || len(text.Attachments) != 0 {
		t.Fatalf("separate caption: %+v", text)
	}
	for index, id := range ids {
		message := s.expect(visitor, "message").Message
		if message.Body != "" || len(message.Attachments) != 1 || message.Attachments[0].ID != id {
			t.Fatalf("message %d: %+v", index, message)
		}
	}
	s.expect(visitor, "ack")

	_, welcome := s.visit(room, visitorB, 0)
	if len(welcome.Messages) != 4 {
		t.Fatalf("multi-attachment history: %+v", welcome.Messages)
	}
	if welcome.Messages[0].Body != "三张图" || len(welcome.Messages[0].Attachments) != 0 {
		t.Errorf("history caption: %+v", welcome.Messages[0])
	}
	for index, message := range welcome.Messages[1:] {
		if len(message.Attachments) != 1 || message.Attachments[0].ID != ids[index] {
			t.Errorf("history message %d: %+v", index, message)
		}
	}

	s.sayAttachments(visitor, "重复", ids[0], ids[0])
	if got := s.expect(visitor, "error"); got.Error != errAttachment.Error() {
		t.Errorf("duplicate ids: %+v", got)
	}

	tooMany := make([]int64, maxAttachments+1)
	for index := range tooMany {
		tooMany[index] = int64(index + 1000)
	}
	s.sayAttachments(visitor, "太多", tooMany...)
	if got := s.expect(visitor, "error"); got.Error != errAttachments.Error() {
		t.Errorf("too many attachments: %+v", got)
	}
}

func TestExpiredRoomRejectsUpload(t *testing.T) {
	s := newServer(t)
	room := s.createRoom(true)
	s.updateRoom(room, true, time.Now().Add(-time.Millisecond).UnixMilli())
	time.Sleep(5 * time.Millisecond)
	status, _ := s.upload(s.public+"/api/rooms", room.Token, "x.png", []byte("x"), true)
	if status != 410 {
		t.Errorf("upload to expired room: status %d", status)
	}
}

func TestLargeAttachmentUploadAndPrune(t *testing.T) {
	s := newServer(t)
	room := s.createRoom(true)
	payload := bytes.Repeat([]byte("a"), 21<<20) // 21 MB, above old 20 MB cap
	status, attachment := s.upload(s.public+"/api/rooms", room.Token, "big.bin", payload, true)
	if status != http.StatusCreated || attachment.Size != int64(len(payload)) {
		t.Fatalf("large upload: status %d %+v", status, attachment)
	}

	req, err := http.NewRequest("GET", fmt.Sprintf("%s/api/rooms/%s/attachments/%d", s.public, room.Token, attachment.ID), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-15")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	part, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusPartialContent || string(part) != "aaaaaaaaaaaaaaaa" {
		t.Fatalf("range download: status %d len %d err %v", resp.StatusCode, len(part), err)
	}

	storedPath := s.app.store.attachmentPath(attachment.ID)
	if _, err := os.Stat(storedPath); err != nil {
		t.Fatalf("attachment file missing on disk: %v", err)
	}
	if err := s.app.store.PruneOrphanAttachments(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(storedPath); !os.IsNotExist(err) {
		t.Errorf("orphan attachment file was not pruned: %v", err)
	}
}

func TestOptionalMaxUploadBytes(t *testing.T) {
	s := newServer(t)
	s.app.maxUploadBytes = 1024
	room := s.createRoom(true)

	if status, _ := s.upload(s.public+"/api/rooms", room.Token, "ok.bin", bytes.Repeat([]byte("a"), 1024), true); status != http.StatusCreated {
		t.Fatalf("upload at exact limit: status %d", status)
	}
	if status, _ := s.upload(s.public+"/api/rooms", room.Token, "too-big.bin", bytes.Repeat([]byte("b"), 1025), true); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("upload over limit: status %d, want 413", status)
	}
}

func TestExpiry(t *testing.T) {
	s := newServer(t)
	past := roomInput{Name: "x", ExpiresAt: time.Now().Add(-time.Minute).UnixMilli()}
	if status := s.call("POST", s.admin+"/api/admin/rooms", past, nil); status != 400 {
		t.Errorf("create already expired: status %d", status)
	}

	room := s.createRoom(true)
	visitor, _ := s.visit(room, visitorA, 0)
	admin, _ := s.enterAsAdmin(room)
	s.say(visitor, "过期前")
	s.expect(visitor, "message")
	s.expect(visitor, "ack")
	s.expect(admin, "message")

	s.updateRoom(room, true, time.Now().Add(500*time.Millisecond).UnixMilli())
	s.expect(visitor, "room")
	s.expect(admin, "room")
	if got := s.expect(visitor, "closed"); got.Reason != "expired" {
		t.Fatalf("expiry notice: %+v", got)
	}

	for _, path := range []string{"", "/messages", "/ws"} {
		if status := s.call("GET", s.public+"/api/rooms/"+room.Token+path, nil, nil); status != 410 {
			t.Errorf("expired room %q: status %d", path, status)
		}
	}
	var history struct{ Messages []Message }
	s.call("GET", s.admin+"/api/admin/rooms/"+room.Token+"/messages", nil, &history)
	if len(history.Messages) != 1 {
		t.Fatalf("admin history of expired room: %+v", history)
	}
	s.say(admin, "管理员仍可发言")
	s.expect(admin, "message")
}

func TestHistoryPagination(t *testing.T) {
	s := newServer(t)
	room := s.createRoom(true)
	stored, err := s.app.store.Room(room.Token)
	if err != nil {
		t.Fatal(err)
	}
	total := maxCatchUp + 20
	for i := range total {
		if _, err := s.app.store.AddMessage(stored.ID, 0, fmt.Sprint(i), nil); err != nil {
			t.Fatal(err)
		}
	}

	_, welcome := s.visit(room, visitorA, 0)
	if len(welcome.Messages) != pageSize || !welcome.HasMore || welcome.Messages[pageSize-1].Body != fmt.Sprint(total-1) {
		t.Fatalf("first page: %d messages, has_more %v", len(welcome.Messages), welcome.HasMore)
	}
	_, far := s.visit(room, visitorA, 1)
	if !far.Reset || len(far.Messages) != pageSize {
		t.Fatalf("too far behind: reset %v, %d messages", far.Reset, len(far.Messages))
	}

	seen := len(welcome.Messages)
	before, more := welcome.Messages[0].ID, true
	for more {
		var page struct {
			Messages []Message `json:"messages"`
			HasMore  bool      `json:"has_more"`
		}
		s.call("GET", fmt.Sprintf("%s/api/rooms/%s/messages?before=%d", s.public, room.Token, before), nil, &page)
		seen += len(page.Messages)
		before, more = page.Messages[0].ID, page.HasMore
	}
	if seen != total {
		t.Fatalf("paged through %d of %d messages", seen, total)
	}
}

func TestRejectedInput(t *testing.T) {
	s := newServer(t)
	room := s.createRoom(true)

	header := http.Header{"Origin": {"https://evil.example"}}
	for _, base := range []string{s.admin + "/api/admin/rooms/", s.public + "/api/rooms/"} {
		if _, response, err := websocket.DefaultDialer.Dial(wsURL(base+room.Token+"/ws"), header); err == nil || response == nil || response.StatusCode != 403 {
			t.Errorf("cross-origin %s: %v", base, err)
		}
	}

	bad, _, err := websocket.DefaultDialer.Dial(wsURL(s.public+"/api/rooms/"+room.Token+"/ws"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	bad.WriteJSON(map[string]any{"type": "hello", "visitor_id": "admin"})
	bad.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, data, err := bad.ReadMessage(); err == nil {
		t.Errorf("invalid visitor id was accepted: %s", data)
	}

	visitor, _ := s.visit(room, visitorA, 0)
	s.say(visitor, "   ")
	if got := s.expect(visitor, "error"); got.Error != errLength.Error() {
		t.Errorf("blank message: %+v", got)
	}
	s.say(visitor, strings.Repeat("字", maxBodyRunes+1))
	if got := s.expect(visitor, "error"); got.Error != errLength.Error() {
		t.Errorf("long message: %+v", got)
	}
	for range visitorBurst {
		s.say(visitor, "刷屏")
		s.expect(visitor, "message")
		s.expect(visitor, "ack")
	}
	s.say(visitor, "刷屏")
	if got := s.expect(visitor, "error"); got.Error != errTooFast.Error() {
		t.Errorf("flood: %+v", got)
	}
}
