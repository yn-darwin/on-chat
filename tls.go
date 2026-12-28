package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const defaultCertReloadInterval = 5 * time.Second

type tlsOptions struct {
	https        bool
	certFile     string
	keyFile      string
	caCertFile   string
	caKeyFile    string
	extraHosts   string
	redirectAddr string
}

func (o tlsOptions) enabled() bool {
	return o.https || o.certFile != "" || o.keyFile != "" || o.caCertFile != "" || o.caKeyFile != ""
}

func (o tlsOptions) validate() error {
	hasCert := o.certFile != "" || o.keyFile != ""
	hasCA := o.caCertFile != "" || o.caKeyFile != ""
	if hasCert && hasCA {
		return fmt.Errorf("-tls-cert/-tls-key 与 -tls-ca-cert/-tls-ca-key 不能同时使用")
	}
	if (o.certFile == "") != (o.keyFile == "") {
		return fmt.Errorf("-tls-cert 和 -tls-key 必须同时指定")
	}
	if (o.caCertFile == "") != (o.caKeyFile == "") {
		return fmt.Errorf("-tls-ca-cert 和 -tls-ca-key 必须同时指定")
	}
	if o.extraHosts != "" && (!o.enabled() || hasCert) {
		return fmt.Errorf("-tls-hosts 仅在自签名（-https）或自定义 CA 签名（-tls-ca-cert/-tls-ca-key）模式下可用")
	}
	if o.redirectAddr != "" && !o.enabled() {
		return fmt.Errorf("-http-redirect 仅在启用 HTTPS 时可用")
	}
	return nil
}

// buildTLSConfig builds a TLS 1.2+ config from runtime flags:
//   - -tls-cert/-tls-key: load PEM files with automatic hot-reload
//   - -tls-ca-cert/-tls-ca-key: sign a leaf server cert using the user's CA for
//     the runtime domains/IPs and serve the full certificate chain
//   - -https alone: generate an in-memory self-signed certificate on the fly
func buildTLSConfig(opts tlsOptions, listenAddr, publicURL string) (*tls.Config, error) {
	if err := opts.validate(); err != nil {
		return nil, err
	}
	if !opts.enabled() {
		return nil, nil
	}
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	if opts.certFile != "" {
		reloader, err := newCertReloader(opts.certFile, opts.keyFile)
		if err != nil {
			return nil, err
		}
		cfg.GetCertificate = reloader.getCertificate
		return cfg, nil
	}

	hosts, err := collectTLSHosts(listenAddr, publicURL, opts.extraHosts)
	if err != nil {
		return nil, err
	}
	var cert *tls.Certificate
	if opts.caCertFile != "" {
		cert, err = signCertificateWithCA(opts.caCertFile, opts.caKeyFile, hosts...)
	} else {
		cert, err = selfSignedCertificate(hosts...)
	}
	if err != nil {
		return nil, err
	}
	cfg.Certificates = []tls.Certificate{*cert}
	return cfg, nil
}

func collectTLSHosts(listenAddr, publicURL, extraHosts string) ([]string, error) {
	hosts := localInterfaceIPs()
	if host, _, err := net.SplitHostPort(listenAddr); err == nil && host != "" {
		hosts = append(hosts, host)
	}
	if parsed, err := url.Parse(publicURL); err == nil && parsed.Hostname() != "" {
		hosts = append(hosts, parsed.Hostname())
	}
	if strings.TrimSpace(extraHosts) != "" {
		for _, raw := range strings.Split(extraHosts, ",") {
			host := strings.TrimSpace(raw)
			if host == "" {
				continue
			}
			if strings.Contains(host, "://") || strings.ContainsAny(host, "/?#@ ") {
				return nil, fmt.Errorf("tls-hosts 包含无效主机名或 IP: %q", host)
			}
			trimmed := strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
			if ip := net.ParseIP(trimmed); ip != nil {
				hosts = append(hosts, ip.String())
				continue
			}
			if strings.Contains(host, ":") {
				return nil, fmt.Errorf("tls-hosts 不能包含端口号: %q", host)
			}
			hosts = append(hosts, strings.ToLower(strings.TrimSuffix(host, ".")))
		}
	}
	return hosts, nil
}

// certReloader serves a PEM certificate from disk and transparently reloads it
// whenever the cert or key file changes.
type certReloader struct {
	certFile      string
	keyFile       string
	checkInterval time.Duration

	mu          sync.RWMutex
	cert        *tls.Certificate
	certModTime time.Time
	certSize    int64
	keyModTime  time.Time
	keySize     int64
	lastCheck   time.Time
}

func newCertReloader(certFile, keyFile string) (*certReloader, error) {
	r := &certReloader{
		certFile:      certFile,
		keyFile:       keyFile,
		checkInterval: defaultCertReloadInterval,
	}
	if err := r.loadLocked(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *certReloader) loadLocked() error {
	certInfo, err := os.Stat(r.certFile)
	if err != nil {
		return fmt.Errorf("读取证书文件失败: %w", err)
	}
	keyInfo, err := os.Stat(r.keyFile)
	if err != nil {
		return fmt.Errorf("读取私钥文件失败: %w", err)
	}
	pair, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return fmt.Errorf("加载 TLS 证书失败: %w", err)
	}
	if len(pair.Certificate) > 0 && pair.Leaf == nil {
		if leaf, err := x509.ParseCertificate(pair.Certificate[0]); err == nil {
			pair.Leaf = leaf
		}
	}
	r.cert = &pair
	r.certModTime = certInfo.ModTime()
	r.certSize = certInfo.Size()
	r.keyModTime = keyInfo.ModTime()
	r.keySize = keyInfo.Size()
	r.lastCheck = time.Now()
	return nil
}

func (r *certReloader) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.RLock()
	if r.checkInterval > 0 && time.Since(r.lastCheck) < r.checkInterval {
		cert := r.cert
		r.mu.RUnlock()
		return cert, nil
	}
	r.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.checkInterval > 0 && time.Since(r.lastCheck) < r.checkInterval {
		return r.cert, nil
	}
	r.lastCheck = time.Now()
	certInfo, err := os.Stat(r.certFile)
	if err != nil {
		log.Printf("tls reload: %v", err)
		return r.cert, nil
	}
	keyInfo, err := os.Stat(r.keyFile)
	if err != nil {
		log.Printf("tls reload: %v", err)
		return r.cert, nil
	}
	if certInfo.ModTime().Equal(r.certModTime) && certInfo.Size() == r.certSize &&
		keyInfo.ModTime().Equal(r.keyModTime) && keyInfo.Size() == r.keySize {
		return r.cert, nil
	}
	if err := r.loadLocked(); err != nil {
		log.Printf("tls reload: %v", err)
	}
	return r.cert, nil
}

func splitSANs(hosts []string) ([]string, []net.IP) {
	dnsSet := map[string]bool{"localhost": true}
	ipSet := map[string]net.IP{
		"127.0.0.1": net.IPv4(127, 0, 0, 1),
		"::1":       net.IPv6loopback,
	}
	for _, raw := range hosts {
		host := strings.Trim(strings.TrimSpace(raw), "[]")
		if host == "" {
			continue
		}
		if ip := net.ParseIP(host); ip != nil {
			if !ip.IsUnspecified() {
				ipSet[ip.String()] = ip
			}
		} else {
			dnsSet[strings.ToLower(strings.TrimSuffix(host, "."))] = true
		}
	}
	dnsNames := make([]string, 0, len(dnsSet))
	for name := range dnsSet {
		dnsNames = append(dnsNames, name)
	}
	sort.Strings(dnsNames)
	ipKeys := make([]string, 0, len(ipSet))
	for key := range ipSet {
		ipKeys = append(ipKeys, key)
	}
	sort.Strings(ipKeys)
	ipAddrs := make([]net.IP, 0, len(ipKeys))
	for _, key := range ipKeys {
		ipAddrs = append(ipAddrs, ipSet[key])
	}
	return dnsNames, ipAddrs
}

func selfSignedCertificate(hosts ...string) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("生成自签名私钥失败: %w", err)
	}
	serial, err := randomSerialNumber()
	if err != nil {
		return nil, err
	}
	dnsNames, ipAddrs := splitSANs(hosts)
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "onchat self-signed"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              dnsNames,
		IPAddresses:           ipAddrs,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("生成自签名证书失败: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("解析自签名证书失败: %w", err)
	}
	return &tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        leaf,
	}, nil
}

// signCertificateWithCA generates an in-memory server keypair and signs a leaf
// certificate covering all SANs using the user-supplied CA certificate and key.
func signCertificateWithCA(caCertFile, caKeyFile string, hosts ...string) (*tls.Certificate, error) {
	caPair, err := tls.LoadX509KeyPair(caCertFile, caKeyFile)
	if err != nil {
		return nil, fmt.Errorf("加载 CA 证书和私钥失败: %w", err)
	}
	if len(caPair.Certificate) == 0 {
		return nil, fmt.Errorf("CA 证书文件为空")
	}
	caCert, err := x509.ParseCertificate(caPair.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("解析 CA 证书失败: %w", err)
	}
	if !caCert.IsCA {
		return nil, fmt.Errorf("证书 %s 不是 CA 证书（IsCA=false），如需直接使用服务端证书请改用 -tls-cert/-tls-key", caCertFile)
	}
	now := time.Now()
	if !now.Before(caCert.NotAfter) {
		return nil, fmt.Errorf("CA 证书已于 %s 过期", caCert.NotAfter.Format(time.RFC3339))
	}

	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("生成服务端私钥失败: %w", err)
	}
	serial, err := randomSerialNumber()
	if err != nil {
		return nil, err
	}
	dnsNames, ipAddrs := splitSANs(hosts)
	notBefore := now.Add(-time.Hour)
	if notBefore.Before(caCert.NotBefore) {
		notBefore = caCert.NotBefore
	}
	notAfter := now.Add(365 * 24 * time.Hour)
	if notAfter.After(caCert.NotAfter) {
		notAfter = caCert.NotAfter
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "onchat"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		DNSNames:              dnsNames,
		IPAddresses:           ipAddrs,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, template, caCert, &serverKey.PublicKey, caPair.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("使用 CA 签发服务端证书失败: %w", err)
	}
	leaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		return nil, fmt.Errorf("解析签发证书失败: %w", err)
	}
	chain := make([][]byte, 0, 1+len(caPair.Certificate))
	chain = append(chain, leafDER)
	chain = append(chain, caPair.Certificate...)
	return &tls.Certificate{
		Certificate: chain,
		PrivateKey:  serverKey,
		Leaf:        leaf,
	}, nil
}

func randomSerialNumber() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, fmt.Errorf("生成证书序列号失败: %w", err)
	}
	return serial, nil
}

func localInterfaceIPs() []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var ips []string
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok || ipNet.IP == nil {
			continue
		}
		ip := ipNet.IP
		if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
			continue
		}
		ips = append(ips, ip.String())
	}
	return ips
}

// httpsRedirectHandler redirects plain HTTP requests to the configured HTTPS
// publicBase, ignoring the incoming Host header to prevent open redirects.
func httpsRedirectHandler(base string) http.Handler {
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" {
		panic(fmt.Sprintf("invalid redirect base %q", base))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := &url.URL{
			Scheme:   "https",
			Host:     parsed.Host,
			Path:     r.URL.Path,
			RawPath:  r.URL.RawPath,
			RawQuery: r.URL.RawQuery,
		}
		if !strings.HasPrefix(target.Path, "/") {
			target.Path = "/" + target.Path
			target.RawPath = ""
		}
		code := http.StatusPermanentRedirect
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			code = http.StatusMovedPermanently
		}
		http.Redirect(w, r, target.String(), code)
	})
}
