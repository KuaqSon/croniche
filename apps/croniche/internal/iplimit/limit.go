// Package iplimit counts failed credential checks per client address. The web
// UI's passwords and /mcp's Bearer tokens each have their own Limiter.
package iplimit

import (
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	maxFailures   = 5
	maxFailures48 = 4 * maxFailures // per IPv6 /48, which one site often gets
	failWindow    = 15 * time.Minute
	pruneEvery    = time.Minute
)

// ClientIP is the address the limit counts. X-Forwarded-For is trusted
// only when the connection comes from this host, where the reverse proxy
// runs; the proxy appends the real client address as the last value.
func ClientIP(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	ip := ap.Addr().Unmap().WithZone("")
	if !ip.IsLoopback() {
		return ip
	}
	h := r.Header.Values("X-Forwarded-For")
	if len(h) == 0 {
		return ip
	}
	last := h[len(h)-1]
	last = last[strings.LastIndexByte(last, ',')+1:]
	if fwd, err := netip.ParseAddr(strings.TrimSpace(last)); err == nil {
		return fwd.Unmap().WithZone("")
	}
	return ip
}

type attempts struct {
	n      int
	reset  time.Time
	logged bool // the refusal was logged
}

// Limiter allows maxFailures credential checks per address in each window,
// and maxFailures48 per IPv6 /48. The window starts at the first attempt and
// refusals do not extend it. IPv6 clients count per /64, so one subscriber
// cannot rotate through addresses, and per /48, so neither can one site.
type Limiter struct {
	mu        sync.Mutex
	now       func() time.Time
	m         map[netip.Prefix]*attempts
	lastPrune time.Time
	blockMsg  string // logged at the first refusal of each lockout
}

// New returns an empty Limiter that logs blockMsg when it starts refusing an
// address; now may be nil, meaning time.Now.
func New(now func() time.Time, blockMsg string) *Limiter {
	if now == nil {
		now = time.Now
	}
	return &Limiter{now: now, m: map[netip.Prefix]*attempts{}, blockMsg: blockMsg}
}

// bucket is one count an address falls in, with its limit.
type bucket struct {
	key netip.Prefix
	max int
}

// buckets are the counts for ip: its /32, or its /64 and /48. An unreadable
// address has one bucket, the zero Prefix, so it is not counted twice.
func buckets(ip netip.Addr) []bucket {
	if ip.Is4() || !ip.IsValid() {
		p, _ := ip.Prefix(32)
		return []bucket{{p, maxFailures}}
	}
	p64, _ := ip.Prefix(64)
	p48, _ := ip.Prefix(48)
	return []bucket{{p64, maxFailures}, {p48, maxFailures48}}
}

// current returns the live entry for k, dropping an expired one; nil when none.
func (l *Limiter) current(k netip.Prefix, now time.Time) *attempts {
	a := l.m[k]
	if a != nil && !now.Before(a.reset) {
		delete(l.m, k)
		return nil
	}
	return a
}

// blocked says how long ip stays refused; ok is false while it is. The first
// refusal from each full count is logged.
func (l *Limiter) blocked(ip netip.Addr, now time.Time) (retryAfter time.Duration, ok bool) {
	for _, b := range buckets(ip) {
		if a := l.current(b.key, now); a != nil && a.n >= b.max {
			retryAfter = max(retryAfter, a.reset.Sub(now))
			if !a.logged {
				a.logged = true
				slog.Warn(l.blockMsg, "ip", ip.String(), "prefix", b.key.String())
			}
		}
	}
	return retryAfter, retryAfter == 0
}

// Blocked reports whether ip is refused, without counting an attempt.
func (l *Limiter) Blocked(ip netip.Addr) (retryAfter time.Duration, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.blocked(ip, l.now())
}

// Take counts an attempt before the credential is checked. When ok is false the
// attempt is refused and retryAfter says how long until the window ends.
func (l *Limiter) Take(ip netip.Addr) (retryAfter time.Duration, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.lastPrune) >= pruneEvery {
		l.lastPrune = now
		for k, a := range l.m {
			if !now.Before(a.reset) {
				delete(l.m, k)
			}
		}
	}
	if wait, ok := l.blocked(ip, now); !ok {
		return wait, false
	}
	for _, b := range buckets(ip) {
		a := l.current(b.key, now)
		if a == nil {
			a = &attempts{reset: now.Add(failWindow)}
			l.m[b.key] = a
		}
		a.n++
	}
	return 0, true
}

// Clear forgets an address's own count after a correct login; its /48 keeps counting.
func (l *Limiter) Clear(ip netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.m, buckets(ip)[0].key)
}

// GiveBack returns an attempt that never reached a credential check.
func (l *Limiter) GiveBack(ip netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, b := range buckets(ip) {
		if a := l.m[b.key]; a != nil && a.n > 0 {
			a.n--
		}
	}
}
