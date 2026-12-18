package web

import (
	"bytes"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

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
