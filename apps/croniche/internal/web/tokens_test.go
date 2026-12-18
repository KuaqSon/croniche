package web

import (
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func TestTokenPages(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	b := e.do("GET", "/tokens", nil, c).Body.String()
	if !strings.Contains(b, "No tokens yet") || !strings.Contains(b, `value="read" type="radio" checked`) {
		t.Fatalf("empty page: %s", b)
	}
	w := e.do("POST", "/tokens", url.Values{"name": {"my-agent"}, "scope": {"operate"}}, c)
	secret := regexp.MustCompile(`cnch_[A-Za-z0-9_-]{43}`).FindString(w.Body.String())
	if w.Code != 200 || secret == "" || strings.Count(w.Body.String(), secret) != 1 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	b = e.do("GET", "/tokens", nil, c).Body.String()
	if strings.Contains(b, secret) || !strings.Contains(b, "my-agent") || !strings.Contains(b, "operate") || !strings.Contains(b, "Never") {
		t.Fatalf("list: %s", b)
	}
	if w := e.do("POST", "/tokens", url.Values{"name": {""}, "scope": {"read"}}, c); w.Code != 422 || !strings.Contains(w.Body.String(), "Name") {
		t.Fatalf("invalid: %d %s", w.Code, w.Body)
	}
	if w := e.do("POST", "/tokens/1/revoke", nil, c); w.Code != 303 || location(w) != "/tokens" {
		t.Fatalf("revoke: %d %q", w.Code, location(w))
	}
	if b = e.do("GET", "/tokens", nil, c).Body.String(); !strings.Contains(b, "Revoked") || strings.Contains(b, "/tokens/1/revoke") {
		t.Fatalf("after revoke: %s", b)
	}
	if w := e.do("POST", "/tokens/99/revoke", nil, c); w.Code != 404 {
		t.Fatalf("unknown revoke: %d", w.Code)
	}
}
