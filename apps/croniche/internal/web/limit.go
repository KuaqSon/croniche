package web

import (
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	maxFailures  = 5
	failWindow   = 15 * time.Minute
	pruneAbove   = 1000
	maxFormBytes = 8 << 10
)

// clientIP is the address the login limit counts. X-Forwarded-For is trusted
// only when the connection comes from this host, where the reverse proxy
// runs; the proxy appends the real client address as the last value.
func clientIP(r *http.Request) netip.Addr {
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

// limiter allows maxFailures password checks per address in each window. The
// window starts at the first attempt and refusals do not extend it. IPv6
// clients count per /64, so one subscriber cannot rotate through addresses.
type limiter struct {
	mu  sync.Mutex
	now func() time.Time
	m   map[netip.Prefix]*attempts
}

func newLimiter(now func() time.Time) *limiter {
	return &limiter{now: now, m: map[netip.Prefix]*attempts{}}
}

func key(ip netip.Addr) netip.Prefix {
	bits := 64
	if ip.Is4() {
		bits = 32
	}
	p, _ := ip.Prefix(bits) // the zero Addr gives the zero Prefix
	return p
}

// take counts an attempt before the password is checked. When ok is false the
// attempt is refused and retryAfter says how long until the window ends.
func (l *limiter) take(ip netip.Addr) (retryAfter time.Duration, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if len(l.m) > pruneAbove {
		for k, a := range l.m {
			if !now.Before(a.reset) {
				delete(l.m, k)
			}
		}
	}
	k := key(ip)
	a := l.m[k]
	if a == nil || !now.Before(a.reset) {
		a = &attempts{reset: now.Add(failWindow)}
		l.m[k] = a
	}
	if a.n >= maxFailures {
		if !a.logged {
			a.logged = true
			slog.Warn("login blocked", "ip", ip.String())
		}
		return a.reset.Sub(now), false
	}
	a.n++
	return 0, true
}

// clear forgets an address after a correct login.
func (l *limiter) clear(ip netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.m, key(ip))
}

// giveBack returns an attempt that never reached a password check.
func (l *limiter) giveBack(ip netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.m[key(ip)]; a != nil && a.n > 0 {
		a.n--
	}
}
