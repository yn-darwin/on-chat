package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func writeSelfSignedPEM(t *testing.T, certPath, keyPath string, hosts ...string) *x509.Certificate {
	t.Helper()
	cert, err := selfSignedCertificate(hosts...)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	keyDER, err := x509.MarshalECPrivateKey(cert.PrivateKey.(*ecdsa.PrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return cert.Leaf
}

func TestTLSOptionsValidation(t *testing.T) {
	if err := (tlsOptions{}).validate(); err != nil {
		t.Fatalf("empty options rejected: %v", err)
	}
	if (tlsOptions{}).enabled() {
		t.Fatal("empty options reported enabled")
	}

	for _, opts := range []tlsOptions{
		{https: true},
		{https: true, extraHosts: "chat.local,203.0.113.5"},
		{https: true, redirectAddr: ":80"},
		{certFile: "cert.pem", keyFile: "key.pem"},
		{certFile: "cert.pem", keyFile: "key.pem", redirectAddr: ":80"},
		{https: true, certFile: "cert.pem", keyFile: "key.pem"},
		{caCertFile: "ca.pem", caKeyFile: "ca.key"},
		{caCertFile: "ca.pem", caKeyFile: "ca.key", extraHosts: "chat.local,203.0.113.5"},
		{https: true, caCertFile: "ca.pem", caKeyFile: "ca.key", redirectAddr: ":80"},
	} {
		if !opts.enabled() {
			t.Errorf("expected enabled for %+v", opts)
		}
		if err := opts.validate(); err != nil {
			t.Errorf("unexpected error for %+v: %v", opts, err)
		}
	}

	for _, opts := range []tlsOptions{
		{certFile: "cert.pem"},
		{keyFile: "key.pem"},
		{https: true, certFile: "cert.pem"},
		{caCertFile: "ca.pem"},
		{caKeyFile: "ca.key"},
		{certFile: "cert.pem", keyFile: "key.pem", caCertFile: "ca.pem", caKeyFile: "ca.key"},
		{extraHosts: "chat.local"},
		{certFile: "cert.pem", keyFile: "key.pem", extraHosts: "chat.local"},
		{redirectAddr: ":80"},
	} {
		if err := opts.validate(); err == nil {
			t.Errorf("expected error for %+v", opts)
		}
	}
}

func TestHTTPSAndWSSWithSelfSigned(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	room, err := store.CreateRoom(randomToken(), "TLS 房间", true, false, 0)
	if err != nil {
		t.Fatal(err)
	}

	tlsCfg, err := buildTLSConfig(tlsOptions{https: true}, "127.0.0.1:0", "https://203.0.113.5:8443")
	if err != nil {
		t.Fatal(err)
	}
	if len(tlsCfg.Certificates) != 1 || tlsCfg.Certificates[0].Leaf == nil {
		t.Fatalf("unexpected self-signed tls config: %+v", tlsCfg)
	}
	leaf := tlsCfg.Certificates[0].Leaf
	if err := leaf.VerifyHostname("203.0.113.5"); err != nil {
		t.Errorf("public IP missing from self-signed SANs: %v", err)
	}
	if err := leaf.VerifyHostname("127.0.0.1"); err != nil {
		t.Errorf("loopback IP missing from self-signed SANs: %v", err)
	}

	app := NewApp(store, "https://203.0.113.5:8443")
	ctx, cancel := context.WithCancel(context.Background())
	go app.hub.Run(ctx)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newHTTPServer(app.PublicHandler())
	srv.TLSConfig = tlsCfg
	go srv.ServeTLS(ln, "", "")
	t.Cleanup(func() {
		cancel()
		app.hub.Close()
		srv.Close()
		store.Close()
	})

	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	clientTLS := &tls.Config{RootCAs: pool}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLS}}
	t.Cleanup(client.CloseIdleConnections)

	baseURL := "https://" + ln.Addr().String()
	resp, err := client.Get(baseURL + "/api/rooms/" + room.Token)
	if err != nil {
		t.Fatalf("HTTPS GET failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTPS GET status %d", resp.StatusCode)
	}
	if resp.TLS == nil || resp.TLS.Version < tls.VersionTLS12 {
		t.Fatalf("unexpected TLS state: %+v", resp.TLS)
	}
	var gotRoom Room
	if err := json.NewDecoder(resp.Body).Decode(&gotRoom); err != nil {
		t.Fatal(err)
	}
	if gotRoom.Token != room.Token {
		t.Fatalf("got room %+v, want %q", gotRoom, room.Token)
	}

	dialer := websocket.Dialer{TLSClientConfig: clientTLS}
	wsEndpoint := "wss://" + ln.Addr().String() + "/api/rooms/" + room.Token + "/ws"
	conn, _, err := dialer.Dial(wsEndpoint, http.Header{"Origin": {baseURL}})
	if err != nil {
		t.Fatalf("WSS dial failed: %v", err)
	}
	defer conn.Close()

	if err := conn.WriteJSON(map[string]any{"type": "hello", "visitor_id": visitorA, "after": 0}); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var welcome wsEvent
	if err := conn.ReadJSON(&welcome); err != nil || welcome.Type != "welcome" {
		t.Fatalf("welcome over WSS: %+v, %v", welcome, err)
	}

	if err := conn.WriteJSON(map[string]any{"type": "send", "ref": 1, "body": "加密消息"}); err != nil {
		t.Fatal(err)
	}
	var msg wsEvent
	if err := conn.ReadJSON(&msg); err != nil || msg.Type != "message" || msg.Message.Body != "加密消息" {
		t.Fatalf("message over WSS: %+v, %v", msg, err)
	}
	var ack wsEvent
	if err := conn.ReadJSON(&ack); err != nil || ack.Type != "ack" || ack.Ref != 1 {
		t.Fatalf("ack over WSS: %+v, %v", ack, err)
	}
}

func TestCertReloaderHotReload(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	cert1 := writeSelfSignedPEM(t, certPath, keyPath, "chat.example.com")

	reloader, err := newCertReloader(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	reloader.checkInterval = 0

	store, err := OpenStore(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	room, err := store.CreateRoom(randomToken(), "热重载房间", true, false, 0)
	if err != nil {
		t.Fatal(err)
	}

	app := NewApp(store, "https://chat.example.com")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newHTTPServer(app.PublicHandler())
	srv.TLSConfig = &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: reloader.getCertificate,
	}
	go srv.ServeTLS(ln, "", "")
	t.Cleanup(func() {
		srv.Close()
		store.Close()
	})

	pool := x509.NewCertPool()
	pool.AddCert(cert1)
	fetchPeer := func() *x509.Certificate {
		t.Helper()
		client := &http.Client{
			Transport: &http.Transport{
				TLSClientConfig:   &tls.Config{RootCAs: pool},
				DisableKeepAlives: true,
			},
		}
		resp, err := client.Get("https://" + ln.Addr().String() + "/api/rooms/" + room.Token)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
		return resp.TLS.PeerCertificates[0]
	}

	if peer := fetchPeer(); peer.SerialNumber.Cmp(cert1.SerialNumber) != 0 {
		t.Fatalf("initial cert serial mismatch")
	}

	cert2 := writeSelfSignedPEM(t, certPath, keyPath, "chat.example.com")
	pool.AddCert(cert2)
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(certPath, future, future); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(keyPath, future, future); err != nil {
		t.Fatal(err)
	}

	if peer := fetchPeer(); peer.SerialNumber.Cmp(cert2.SerialNumber) != 0 {
		t.Fatalf("reloaded cert serial mismatch")
	}

	// Corrupted renewal must keep serving the previous valid certificate.
	if err := os.WriteFile(keyPath, []byte("invalid-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	later := future.Add(time.Minute)
	if err := os.Chtimes(keyPath, later, later); err != nil {
		t.Fatal(err)
	}
	if peer := fetchPeer(); peer.SerialNumber.Cmp(cert2.SerialNumber) != 0 {
		t.Fatalf("failed reload dropped previous valid certificate")
	}
}

func TestAdminHTTPSAndWSS(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	socket := socketPath(filepath.Join(shortDir(t), "test.db"))
	privateLn, err := listenAdminSocket(socket)
	if err != nil {
		t.Fatal(err)
	}
	room, err := store.CreateRoom(randomToken(), "后台 TLS 房间", true, false, 0)
	if err != nil {
		t.Fatal(err)
	}

	app := NewApp(store, "https://203.0.113.5:8443")
	ctx, cancel := context.WithCancel(context.Background())
	go app.hub.Run(ctx)
	privateSrv := newHTTPServer(app.AdminHandler())
	go privateSrv.Serve(privateLn)

	adminLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg, err := buildTLSConfig(tlsOptions{https: true}, adminLn.Addr().String(), "")
	if err != nil {
		t.Fatal(err)
	}
	adminSrv := newHTTPServer(adminProxy(socket))
	adminSrv.TLSConfig = tlsCfg
	go adminSrv.ServeTLS(adminLn, "", "")
	t.Cleanup(func() {
		cancel()
		app.hub.Close()
		adminSrv.Close()
		privateSrv.Close()
		store.Close()
	})

	pool := x509.NewCertPool()
	pool.AddCert(tlsCfg.Certificates[0].Leaf)
	clientTLS := &tls.Config{RootCAs: pool}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLS}}
	t.Cleanup(client.CloseIdleConnections)

	baseURL := "https://" + adminLn.Addr().String()
	resp, err := client.Get(baseURL + "/api/admin/rooms")
	if err != nil {
		t.Fatalf("admin HTTPS GET failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin HTTPS status %d", resp.StatusCode)
	}

	dialer := websocket.Dialer{TLSClientConfig: clientTLS}
	conn, _, err := dialer.Dial("wss://"+adminLn.Addr().String()+"/api/admin/rooms/"+room.Token+"/ws",
		http.Header{"Origin": {baseURL}})
	if err != nil {
		t.Fatalf("admin WSS dial failed: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(map[string]any{"type": "hello", "visitor_id": "", "after": 0}); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var welcome wsEvent
	if err := conn.ReadJSON(&welcome); err != nil || welcome.Type != "welcome" || welcome.Self != 0 {
		t.Fatalf("admin WSS welcome: %+v, %v", welcome, err)
	}
}

func TestHTTPSRedirectHandler(t *testing.T) {
	handler := httpsRedirectHandler("https://chat.example.com")
	for _, test := range []struct {
		method, target, host string
		wantCode             int
		wantLocation         string
	}{
		{"GET", "http://chat.example.com/room/abc?x=1", "chat.example.com", http.StatusMovedPermanently, "https://chat.example.com/room/abc?x=1"},
		{"HEAD", "http://chat.example.com/room/abc", "chat.example.com", http.StatusMovedPermanently, "https://chat.example.com/room/abc"},
		{"POST", "http://chat.example.com/api/rooms/abc/attachments", "chat.example.com", http.StatusPermanentRedirect, "https://chat.example.com/api/rooms/abc/attachments"},
		{"GET", "http://evil.example/room/abc", "evil.example", http.StatusMovedPermanently, "https://chat.example.com/room/abc"},
	} {
		req := httptest.NewRequest(test.method, test.target, nil)
		req.Host = test.host
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != test.wantCode {
			t.Errorf("%s %s: status %d, want %d", test.method, test.target, rec.Code, test.wantCode)
		}
		if loc := rec.Header().Get("Location"); loc != test.wantLocation {
			t.Errorf("%s %s: Location %q, want %q", test.method, test.target, loc, test.wantLocation)
		}
	}
}

func TestHSTSHeaderToggle(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	room, err := store.CreateRoom(randomToken(), "HSTS 房间", true, false, 0)
	if err != nil {
		t.Fatal(err)
	}

	check := func(enableHSTS bool, want string) {
		t.Helper()
		app := NewApp(store, "https://chat.example.com")
		app.enableHSTS = enableHSTS
		srv := httptest.NewTLSServer(app.PublicHandler())
		defer srv.Close()

		resp, err := srv.Client().Get(srv.URL + "/api/rooms/" + room.Token)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("Strict-Transport-Security"); got != want {
			t.Errorf("enableHSTS=%v: Strict-Transport-Security = %q, want %q", enableHSTS, got, want)
		}
	}

	check(false, "")
	check(true, "max-age=31536000")

	// Plain HTTP never emits HSTS even if enabled.
	app := NewApp(store, "https://chat.example.com")
	app.enableHSTS = true
	plain := httptest.NewServer(app.PublicHandler())
	defer plain.Close()
	resp, err := plain.Client().Get(plain.URL + "/api/rooms/" + room.Token)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Strict-Transport-Security"); got != "" {
		t.Errorf("plain HTTP emitted HSTS: %q", got)
	}
}

func writeCustomCAPEM(t *testing.T, certPath, keyPath string, isCA bool, notAfter time.Time) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(100),
		Subject:               pkix.Name{CommonName: "User Custom Root CA"},
		NotBefore:             time.Now().Add(-2 * time.Hour),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  isCA,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestCASignedCertificateWithDomainsAndIPs(t *testing.T) {
	dir := t.TempDir()
	caCertPath := filepath.Join(dir, "ca.crt")
	caKeyPath := filepath.Join(dir, "ca.key")
	caCert := writeCustomCAPEM(t, caCertPath, caKeyPath, true, time.Now().Add(48*time.Hour))

	opts := tlsOptions{
		caCertFile: caCertPath,
		caKeyFile:  caKeyPath,
		extraHosts: "Chat.Internal., 198.51.100.7, [2001:db8::9]",
	}
	tlsCfg, err := buildTLSConfig(opts, ":8443", "https://203.0.113.5:8443")
	if err != nil {
		t.Fatal(err)
	}
	if len(tlsCfg.Certificates) != 1 || len(tlsCfg.Certificates[0].Certificate) != 2 {
		t.Fatalf("expected 2-cert chain [leaf, ca], got %d", len(tlsCfg.Certificates[0].Certificate))
	}
	leaf := tlsCfg.Certificates[0].Leaf
	if leaf.IsCA {
		t.Fatal("signed leaf certificate must not have IsCA=true")
	}
	if leaf.NotAfter.After(caCert.NotAfter) {
		t.Errorf("leaf NotAfter %v exceeds CA NotAfter %v", leaf.NotAfter, caCert.NotAfter)
	}
	for _, wantHost := range []string{"203.0.113.5", "chat.internal", "198.51.100.7", "2001:db8::9", "localhost", "127.0.0.1", "::1"} {
		if err := leaf.VerifyHostname(wantHost); err != nil {
			t.Errorf("CA-signed cert missing SAN %q: %v", wantHost, err)
		}
	}

	store, err := OpenStore(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	room, err := store.CreateRoom(randomToken(), "CA 签名房间", true, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(store, "https://203.0.113.5:8443")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newHTTPServer(app.PublicHandler())
	srv.TLSConfig = tlsCfg
	go srv.ServeTLS(ln, "", "")
	t.Cleanup(func() {
		srv.Close()
		store.Close()
	})

	// Client trusts ONLY the user's CA root, not the generated leaf cert.
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	dialer := &net.Dialer{}
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, ln.Addr().String())
			},
		},
	}
	t.Cleanup(client.CloseIdleConnections)

	for _, target := range []string{"https://203.0.113.5/api/rooms/" + room.Token, "https://chat.internal/api/rooms/" + room.Token} {
		resp, err := client.Get(target)
		if err != nil {
			t.Fatalf("CA-verified GET %s failed: %v", target, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status %d", target, resp.StatusCode)
		}
	}

	// Non-CA certificate must be rejected.
	nonCACert := filepath.Join(dir, "leaf.crt")
	nonCAKey := filepath.Join(dir, "leaf.key")
	writeCustomCAPEM(t, nonCACert, nonCAKey, false, time.Now().Add(24*time.Hour))
	if _, err := buildTLSConfig(tlsOptions{caCertFile: nonCACert, caKeyFile: nonCAKey}, ":8443", ""); err == nil {
		t.Error("non-CA certificate was accepted for -tls-ca-cert")
	}

	// Expired CA certificate must be rejected.
	expCert := filepath.Join(dir, "expired-ca.crt")
	expKey := filepath.Join(dir, "expired-ca.key")
	writeCustomCAPEM(t, expCert, expKey, true, time.Now().Add(-time.Minute))
	if _, err := buildTLSConfig(tlsOptions{caCertFile: expCert, caKeyFile: expKey}, ":8443", ""); err == nil {
		t.Error("expired CA certificate was accepted for -tls-ca-cert")
	}
}
