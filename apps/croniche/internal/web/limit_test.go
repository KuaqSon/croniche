package web

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestClientIP(t *testing.T) {
	cases := []struct {
		name, remote string
		xff          []string
		want         string
	}{
		{"loopback uses last value", "127.0.0.1:5", []string{"1.1.1.1, 2.2.2.2"}, "2.2.2.2"},
		{"loopback uses last line", "127.0.0.1:5", []string{"1.1.1.1", "3.3.3.3, 2.2.2.2"}, "2.2.2.2"},
		{"ipv6 loopback", "[::1]:5", []string{"2.2.2.2"}, "2.2.2.2"},
		{"mapped loopback", "[::ffff:127.0.0.1]:5", []string{"2.2.2.2"}, "2.2.2.2"},
		{"remote is not loopback", "9.9.9.9:5", []string{"2.2.2.2"}, "9.9.9.9"},
		{"empty header", "127.0.0.1:5", []string{""}, "127.0.0.1"},
		{"empty last line", "127.0.0.1:5", []string{"2.2.2.2", ""}, "127.0.0.1"},
		{"broken header", "127.0.0.1:5", []string{"1.1.1.1, nonsense"}, "127.0.0.1"},
		{"no header", "127.0.0.1:5", nil, "127.0.0.1"},
		{"mapped value", "127.0.0.1:5", []string{"::ffff:2.2.2.2"}, "2.2.2.2"},
		{"zone dropped", "127.0.0.1:5", []string{"fe80::1%eth0"}, "fe80::1"},
		{"mapped remote", "[::ffff:9.9.9.9]:5", nil, "9.9.9.9"},
	}
	for _, c := range cases {
		r := &http.Request{RemoteAddr: c.remote, Header: http.Header{}}
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := clientIP(r); got != netip.MustParseAddr(c.want) {
			t.Errorf("%s: got %v, want %s", c.name, got, c.want)
		}
	}
}

func TestLimiter(t *testing.T) {
	clk := &clock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	l := newLimiter(clk.Now)
	ip := netip.MustParseAddr("1.1.1.1")
	for i := 0; i < 5; i++ {
		if _, ok := l.take(ip); !ok {
			t.Fatalf("attempt %d refused", i+1)
		}
	}
	l.giveBack(ip)
	if _, ok := l.take(ip); !ok {
		t.Error("attempt refused after giveBack")
	}
	clk.Add(time.Minute)
	if wait, ok := l.take(ip); ok || wait != 14*time.Minute {
		t.Errorf("sixth attempt: %v %v", wait, ok)
	}
	// Many expired entries are dropped.
	for i := 0; i < 1100; i++ {
		l.take(netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}))
	}
	clk.Add(time.Hour)
	l.take(ip)
	if n := len(l.m); n != 1 {
		t.Errorf("%d entries left", n)
	}
}

func TestRateLimit(t *testing.T) {
	e := newEnv(t)
	bad := creds(adminName, "wrong password!")
	for i := 0; i < 5; i++ {
		if w := e.do("POST", "/login", bad); w.Code != 401 {
			t.Fatalf("attempt %d: %d", i+1, w.Code)
		}
	}
	e.clk.Add(1500 * time.Millisecond)
	w := e.do("POST", "/login", bad)
	if w.Code != 429 || w.Header().Get("Retry-After") != strconv.Itoa(899) {
		t.Fatalf("sixth attempt: %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	if w := e.do("POST", "/login", creds(adminName, adminPass)); w.Code != 429 || findCookie(w) != nil {
		t.Errorf("correct password while limited: %d", w.Code)
	}
	if w := e.do("POST", "/login", creds(adminName, adminPass), withIP("192.0.2.77:1")); w.Code != 303 {
		t.Errorf("other IP: %d", w.Code)
	}
	// The refusals did not extend the window.
	e.clk.Add(15*time.Minute - 1500*time.Millisecond)
	if w := e.do("POST", "/login", creds(adminName, adminPass)); w.Code != 303 {
		t.Errorf("after the window: %d", w.Code)
	}
}

func TestRateLimitIPv6AndReset(t *testing.T) {
	e := newEnv(t)
	bad := creds(adminName, "wrong password!")
	for i, a := range []string{"[2001:db8:1:2::1]:1", "[2001:db8:1:2::2]:1", "[2001:db8:1:2:ffff::3]:1", "[2001:db8:1:2::4]:1", "[2001:db8:1:2::5]:1"} {
		if w := e.do("POST", "/login", bad, withIP(a)); w.Code != 401 {
			t.Fatalf("attempt %d: %d", i+1, w.Code)
		}
	}
	if w := e.do("POST", "/login", bad, withIP("[2001:db8:1:2::9]:1")); w.Code != 429 {
		t.Errorf("same /64: %d", w.Code)
	}
	if w := e.do("POST", "/login", bad, withIP("[2001:db8:1:3::9]:1")); w.Code != 401 {
		t.Errorf("other /64: %d", w.Code)
	}

	// A correct login resets the counter.
	ip := withIP("192.0.2.50:1")
	for i := 0; i < 4; i++ {
		e.do("POST", "/login", bad, ip)
	}
	e.login(ip)
	for i := 0; i < 5; i++ {
		if w := e.do("POST", "/login", bad, ip); w.Code != 401 {
			t.Fatalf("after reset, attempt %d: %d", i+1, w.Code)
		}
	}
	if w := e.do("POST", "/login", bad, ip); w.Code != 429 {
		t.Errorf("after reset, sixth: %d", w.Code)
	}
}

func TestRateLimitParallel(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	got := map[int]int{}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := e.do("POST", "/login", creds(adminName, "wrong password!"))
			mu.Lock()
			got[w.Code]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if got[401] != 5 || got[429] != 15 {
		t.Errorf("results: %v", got)
	}
}

func TestRateLimitUsesForwardedAddress(t *testing.T) {
	e := newEnv(t)
	bad := creds(adminName, "wrong password!")
	proxy := withIP("127.0.0.1:1")
	from := func(xff string) []func(*http.Request) {
		return []func(*http.Request){proxy, withHeader("X-Forwarded-For", xff)}
	}
	for i := 0; i < 5; i++ {
		if w := e.do("POST", "/login", bad, from("198.51.100.1")...); w.Code != 401 {
			t.Fatalf("attempt %d: %d", i+1, w.Code)
		}
	}
	if w := e.do("POST", "/login", bad, from("198.51.100.1")...); w.Code != 429 {
		t.Errorf("blocked forwarded IP: %d", w.Code)
	}
	// A forged earlier value does not help: only the last one counts.
	if w := e.do("POST", "/login", bad, from("203.0.113.9, 198.51.100.1")...); w.Code != 429 {
		t.Errorf("forged earlier value: %d", w.Code)
	}
	// Another forwarded client is still checked, not counted with the proxy.
	if w := e.do("POST", "/login", bad, from("198.51.100.2")...); w.Code != 401 {
		t.Errorf("other forwarded IP: %d", w.Code)
	}
}

func TestRefusedLoginIsLoggedOnce(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	e := newEnv(t)
	bad := creds("someone-typo", "secret-typed-here!")
	for i := 0; i < 5; i++ {
		e.do("POST", "/login", bad)
	}
	buf.Reset()
	for i := 0; i < 3; i++ {
		if w := e.do("POST", "/login", bad); w.Code != 429 {
			t.Fatalf("refused attempt %d: %d", i+1, w.Code)
		}
	}
	out := buf.String()
	if n := strings.Count(out, "login blocked"); n != 1 || !strings.Contains(out, "192.0.2.1") || strings.Count(out, "\n") != 1 {
		t.Errorf("log after 3 refusals:\n%s", out)
	}
	if strings.Contains(out, "someone-typo") || strings.Contains(out, "secret-typed-here") {
		t.Errorf("log has credentials:\n%s", out)
	}
}
