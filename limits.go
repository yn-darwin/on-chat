package main

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// A per-connection limit is dodged by reconnecting, so visitors are also limited
// per address. The thresholds are loose: a whole office may share one address.
const (
	maxConnsPerIP = 100
	ipJoinBurst   = 100
	ipJoinRate    = 2.0
	ipSendBurst   = 30
	ipSendRate    = 2.0
	ipUploadBurst = 20
	ipUploadRate  = 1.0
	ipReadBurst   = 3000
	ipReadRate    = 300.0
	// A page of history can list many readers, which makes it slow to load.
	ipHistoryBurst = 60
	ipHistoryRate  = 5.0
	ipIdleTTL      = time.Minute
)

type rateLimit struct {
	burst, rate, tokens float64
	last                time.Time
}

func newRateLimit(burst, rate float64) rateLimit {
	return rateLimit{burst: burst, rate: rate, tokens: burst, last: time.Now()}
}

func (l *rateLimit) allow() bool {
	return l.take(1)
}

func (l *rateLimit) take(count float64) bool {
	now := time.Now()
	l.tokens = min(l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rate)
	l.last = now
	if l.tokens < count {
		return false
	}
	l.tokens -= count
	return true
}

type ipUsage struct {
	conns        int
	idleSince    time.Time
	joins, sends rateLimit
	uploads      rateLimit
	reads        rateLimit
	pages        rateLimit
}

type ipLimiter struct {
	mu  sync.Mutex
	ips map[string]*ipUsage
}

func newIPLimiter() *ipLimiter {
	return &ipLimiter{ips: map[string]*ipUsage{}}
}

// connect reserves a connection slot; on success the caller must disconnect.
func (l *ipLimiter) connect(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	usage := l.usageLocked(key)
	if usage.conns >= maxConnsPerIP || !usage.joins.allow() {
		return false
	}
	usage.conns++
	return true
}

func (l *ipLimiter) disconnect(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if usage := l.ips[key]; usage != nil {
		usage.conns--
		usage.idleSince = time.Now()
	}
}

func (l *ipLimiter) send(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.usageLocked(key).sends.allow()
}

func (l *ipLimiter) upload(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.usageLocked(key).uploads.allow()
}

// read charges for each message marked as read, not for each request.
func (l *ipLimiter) read(key string, count int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.usageLocked(key).reads.take(float64(count))
}

func (l *ipLimiter) history(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.usageLocked(key).pages.allow()
}

// prune forgets addresses idle long enough for their budgets to be full again.
func (l *ipLimiter) prune() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for key, usage := range l.ips {
		if usage.conns == 0 && time.Since(usage.idleSince) > ipIdleTTL {
			delete(l.ips, key)
		}
	}
}

func (l *ipLimiter) usageLocked(key string) *ipUsage {
	usage := l.ips[key]
	if usage == nil {
		usage = &ipUsage{
			idleSince: time.Now(),
			joins:     newRateLimit(ipJoinBurst, ipJoinRate),
			sends:     newRateLimit(ipSendBurst, ipSendRate),
			uploads:   newRateLimit(ipUploadBurst, ipUploadRate),
			reads:     newRateLimit(ipReadBurst, ipReadRate),
			pages:     newRateLimit(ipHistoryBurst, ipHistoryRate),
		}
		l.ips[key] = usage
	}
	return usage
}

// ipKey groups IPv6 addresses by /64, the block one subscriber holds.
func ipKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is6() {
		prefix, _ := addr.Prefix(64)
		return prefix.String()
	}
	return addr.String()
}

func parseTrustedProxies(spec string) ([]netip.Prefix, error) {
	if strings.TrimSpace(spec) == "" {
		return nil, nil
	}
	var prefixes []netip.Prefix
	for _, raw := range strings.Split(spec, ",") {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			prefix, err := netip.ParsePrefix(entry)
			if err != nil {
				return nil, fmt.Errorf("trusted-proxies 网段无效 %q: %w", entry, err)
			}
			prefixes = append(prefixes, prefix.Masked())
			continue
		}
		addr, err := netip.ParseAddr(entry)
		if err != nil {
			return nil, fmt.Errorf("trusted-proxies 地址无效 %q: %w", entry, err)
		}
		addr = addr.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return prefixes, nil
}

// fromProxy reports whether the peer is loopback or in the configured trusted
// proxy list, so its X-Forwarded-For header can be believed.
func fromProxy(r *http.Request, trusted []netip.Prefix) bool {
	addr, err := netip.ParseAddr(remoteHost(r))
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() {
		return true
	}
	for _, prefix := range trusted {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func remoteHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func clientIP(r *http.Request, trusted []netip.Prefix) string {
	if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" && fromProxy(r, trusted) {
		hops := strings.Split(forwarded, ",")
		return strings.TrimSpace(hops[len(hops)-1])
	}
	return remoteHost(r)
}
