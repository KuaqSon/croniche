package iplimit

import (
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	os.Exit(m.Run())
}

type clock struct{ t time.Time }

func (c *clock) Now() time.Time      { return c.t }
func (c *clock) Add(d time.Duration) { c.t = c.t.Add(d) }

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
		if got := ClientIP(r); got != netip.MustParseAddr(c.want) {
			t.Errorf("%s: got %v, want %s", c.name, got, c.want)
		}
	}
}

func TestLimiter(t *testing.T) {
	clk := &clock{time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	l := New(clk.Now, "blocked")
	ip := netip.MustParseAddr("1.1.1.1")
	for i := 0; i < 5; i++ {
		if _, ok := l.Take(ip); !ok {
			t.Fatalf("attempt %d refused", i+1)
		}
	}
	l.GiveBack(ip)
	if _, ok := l.Take(ip); !ok {
		t.Error("attempt refused after giveBack")
	}
	clk.Add(time.Minute)
	if wait, ok := l.Take(ip); ok || wait != 14*time.Minute {
		t.Errorf("sixth attempt: %v %v", wait, ok)
	}
	// Many expired entries are dropped.
	for i := 0; i < 1100; i++ {
		l.Take(netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}))
	}
	clk.Add(time.Hour)
	l.Take(ip)
	if n := len(l.m); n != 1 {
		t.Errorf("%d entries left", n)
	}
}

// One subscriber usually gets a /48: 20 failures across its /64s block the rest of it.
func TestLimiter48(t *testing.T) {
	l := New((&clock{time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}).Now, "blocked")
	for i := range 20 {
		ip := netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 0, 1, 0, byte(i), 15: 1})
		if _, ok := l.Take(ip); !ok {
			t.Fatalf("attempt %d from its own /64 refused", i+1)
		}
	}
	if _, ok := l.Take(netip.MustParseAddr("2001:db8:1:99::1")); ok {
		t.Error("21st attempt in the /48 allowed")
	}
	if _, ok := l.Take(netip.MustParseAddr("2001:db8:2::1")); !ok {
		t.Error("another /48 refused")
	}
}

// Expired entries are dropped at most once a minute.
func TestLimiterPrunesOncePerMinute(t *testing.T) {
	clk := &clock{time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	l := New(clk.Now, "blocked")
	l.Take(netip.MustParseAddr("10.0.0.1"))
	clk.Add(failWindow - 10*time.Second)
	l.Take(netip.MustParseAddr("10.0.0.2")) // prunes; 10.0.0.1 has not expired yet
	clk.Add(20 * time.Second)
	l.Take(netip.MustParseAddr("10.0.0.3")) // 10.0.0.1 expired, but the last prune was 20 s ago
	if n := len(l.m); n != 3 {
		t.Errorf("%d entries after 20 s, want 3", n)
	}
	clk.Add(time.Minute)
	l.Take(netip.MustParseAddr("10.0.0.4"))
	if n := len(l.m); n != 3 {
		t.Errorf("%d entries after a minute, want 3", n)
	}
}

// An address that could not be read is counted once, not once per bucket.
func TestLimiterZeroAddr(t *testing.T) {
	l := New((&clock{time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}).Now, "blocked")
	for i := range 5 {
		if _, ok := l.Take(netip.Addr{}); !ok {
			t.Fatalf("attempt %d refused", i+1)
		}
	}
	if _, ok := l.Take(netip.Addr{}); ok {
		t.Error("6th attempt allowed")
	}
}
