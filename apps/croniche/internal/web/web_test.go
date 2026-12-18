package web

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/secret"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
	"github.com/KuaqSon/croniche/apps/croniche/internal/store"
)

const (
	adminName = "admin"
	adminPass = "correct horse battery"
	wantCSP   = "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'; font-src 'self'"
)

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	os.Exit(m.Run())
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type env struct {
	t   *testing.T
	h   http.Handler
	clk *clock
	st  *store.Store
	svc *service.Service
}

func newEnv(t *testing.T) *env { return newEnvRunner(t, nil) }

// newEnvRunner is newEnv with a job runner; nil means none.
func newEnvRunner(t *testing.T, r service.Runner) *env {
	return newEnvWith(t, func(c *service.Config) { c.Runner = r })
}

// newEnvWith is newEnv with a hook to adjust the service config.
func newEnvWith(t *testing.T, mod func(*service.Config)) *env {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, err := secret.OpenBox(filepath.Join(t.TempDir(), "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	cfg := service.Config{Store: st, Box: box, Now: clk.Now}
	mod(&cfg)
	svc := service.New(cfg)
	if _, err := svc.SetAdmin(t.Context(), adminName, adminPass); err != nil {
		t.Fatal(err)
	}
	return &env{t: t, h: New(svc, clk.Now), clk: clk, st: st, svc: svc}
}

// do sends a request and checks the security headers every response must carry.
func (e *env) do(method, path string, form url.Values, mods ...func(*http.Request)) *httptest.ResponseRecorder {
	e.t.Helper()
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	r := httptest.NewRequest(method, path, body)
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, m := range mods {
		m(r)
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	cache := "no-store"
	if w.Code == 200 && strings.HasPrefix(path, "/static/") { // embedded files are immutable by URL hash
		cache = "public, max-age=31536000, immutable"
	}
	for k, v := range map[string]string{
		"Content-Security-Policy": wantCSP,
		"X-Frame-Options":         "DENY",
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "same-origin",
		"Cache-Control":           cache,
	} {
		if got := w.Header().Get(k); got != v {
			e.t.Errorf("%s %s (%d): %s = %q, want %q", method, path, w.Code, k, got, v)
		}
	}
	return w
}

func creds(user, pass string) url.Values {
	return url.Values{"username": {user}, "password": {pass}}
}

func withIP(addr string) func(*http.Request) {
	return func(r *http.Request) { r.RemoteAddr = addr }
}

func withCookie(v string) func(*http.Request) {
	return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: cookieName, Value: v}) }
}

func withHeader(k, v string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set(k, v) }
}

func sessionCookie(t *testing.T, w *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	c := findCookie(w)
	if c == nil {
		t.Fatalf("no %s cookie in %v", cookieName, w.Header())
	}
	return c
}

func (e *env) login(mods ...func(*http.Request)) string {
	e.t.Helper()
	w := e.do("POST", "/login", creds(adminName, adminPass), mods...)
	if w.Code != 303 {
		e.t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	return sessionCookie(e.t, w).Value
}

func location(w *httptest.ResponseRecorder) string { return w.Header().Get("Location") }

func TestRequiresLogin(t *testing.T) {
	e := newEnv(t)
	token := e.login()
	e.clk.Add(7*24*time.Hour + time.Second)
	cookies := map[string][]func(*http.Request){
		"none":    nil,
		"garbage": {withCookie("garbage")},
		"expired": {withCookie(token)},
		"other name": {func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: "croniche", Value: token})
		}},
	}
	for name, mods := range cookies {
		for _, p := range []string{"/", "/nope", "/login/x", "//login", "/login/..", "/./", "//", "/mcp/", "/mcp/x", "/MCP", "//mcp"} {
			w := e.do("GET", p, nil, mods...)
			if w.Code != 303 || location(w) != "/login" {
				t.Errorf("%s: GET %s = %d %q", name, p, w.Code, location(w))
			}
		}
		for _, c := range []struct{ m, p string }{{"POST", "/"}, {"POST", "/logout"}, {"DELETE", "/x"}, {"POST", "/login/x"}, {"POST", "/mcp/"}, {"POST", "/mcp/.."}} {
			if w := e.do(c.m, c.p, nil, mods...); w.Code != 401 {
				t.Errorf("%s: %s %s = %d", name, c.m, c.p, w.Code)
			}
		}
	}
}

func TestLoginFlow(t *testing.T) {
	e := newEnv(t)
	w := e.do("GET", "/login", nil)
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html; charset=utf-8") {
		t.Fatalf("login page: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	for _, s := range []string{"<!doctype html>", `lang="en"`, `autocomplete="username"`, `autocomplete="current-password"`, "<label"} {
		if !strings.Contains(w.Body.String(), s) {
			t.Errorf("login page lacks %q", s)
		}
	}

	w = e.do("POST", "/login", creds(adminName, adminPass))
	if w.Code != 303 || location(w) != "/" {
		t.Fatalf("login: %d %q", w.Code, location(w))
	}
	c := sessionCookie(t, w)
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Domain != "" || c.MaxAge != 604800 {
		t.Errorf("cookie attributes: %+v", c)
	}

	w = e.do("GET", "/", nil, withCookie(c.Value))
	if w.Code != 200 || !strings.Contains(w.Body.String(), ">Jobs</h1>") || !strings.Contains(w.Body.String(), ">admin</span>") || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html; charset=utf-8") {
		t.Fatalf("home: %d %s", w.Code, w.Body)
	}
	if w = e.do("GET", "/login", nil, withCookie(c.Value)); w.Code != 303 || location(w) != "/" {
		t.Errorf("login page when signed in: %d %q", w.Code, location(w))
	}
	if w = e.do("GET", "/nope", nil, withCookie(c.Value)); w.Code != 404 {
		t.Errorf("unknown path when signed in: %d", w.Code)
	}
	if w = e.do("GET", "/logout", nil, withCookie(c.Value)); w.Code != 405 {
		t.Errorf("GET /logout: %d", w.Code)
	}

	w = e.do("POST", "/logout", nil, withCookie(c.Value))
	if w.Code != 303 || location(w) != "/login" {
		t.Fatalf("logout: %d %q", w.Code, location(w))
	}
	gone := sessionCookie(t, w)
	if gone.MaxAge >= 0 || gone.Value != "" || !gone.HttpOnly || !gone.Secure || gone.SameSite != http.SameSiteStrictMode || gone.Path != "/" {
		t.Errorf("cleared cookie: %+v", gone)
	}
	if w = e.do("GET", "/", nil, withCookie(c.Value)); w.Code != 303 {
		t.Errorf("old cookie after logout: %d", w.Code)
	}
}

func TestLoginErrors(t *testing.T) {
	e := newEnv(t)
	badUser := e.do("POST", "/login", creds("nobody", adminPass))
	badPass := e.do("POST", "/login", creds(adminName, "wrong password!"))
	if badUser.Code != 401 || badPass.Code != 401 {
		t.Fatalf("codes: %d %d", badUser.Code, badPass.Code)
	}
	if badUser.Body.String() != badPass.Body.String() {
		t.Error("wrong username and wrong password give different bodies")
	}
	if !strings.Contains(badPass.Body.String(), `role="alert"`) || strings.Contains(badPass.Body.String(), "wrong password!") {
		t.Errorf("body: %s", badPass.Body)
	}
	if w := e.do("POST", "/login", creds("<script>alert(1)</script>", "wrong password!")); strings.Contains(w.Body.String(), "<script>") {
		t.Error("submitted username appears verbatim")
	}
	if findCookie(badPass) != nil {
		t.Error("failed login sets a cookie")
	}
}

func findCookie(w *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == cookieName {
			return c
		}
	}
	return nil
}

func TestLoginBody(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 10; i++ {
		r := httptest.NewRequest("POST", "/login", strings.NewReader("username=%zz"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		if w.Code != 400 {
			t.Fatalf("malformed body: %d", w.Code)
		}
		big := e.do("POST", "/login", url.Values{"username": {adminName}, "password": {strings.Repeat("a", 9<<10)}})
		if big.Code != 413 {
			t.Fatalf("big body: %d", big.Code)
		}
	}
	// The 400 page carries the security headers too (do checks them).
	bad := func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader("username=%zz")) }
	if w := e.do("POST", "/login", url.Values{}, bad); w.Code != 400 {
		t.Fatalf("malformed body via do: %d", w.Code)
	}
	// Credentials in the query string are ignored, and the failed attempts above were not counted.
	w := e.do("POST", "/login?"+creds(adminName, adminPass).Encode(), nil)
	if w.Code != 401 {
		t.Errorf("query credentials: %d", w.Code)
	}
	if w := e.do("POST", "/login", creds(adminName, adminPass)); w.Code != 303 {
		t.Errorf("login after malformed bodies: %d", w.Code)
	}
}

func TestCSRF(t *testing.T) {
	e := newEnv(t)
	token := e.login()
	blocked := []func(*http.Request){
		withHeader("Sec-Fetch-Site", "cross-site"),
		withHeader("Sec-Fetch-Site", "same-site"),
		withHeader("Origin", "https://evil.example"),
	}
	for _, m := range blocked {
		for i := 0; i < 3; i++ {
			if w := e.do("POST", "/logout", nil, withCookie(token), m); w.Code != 403 {
				t.Fatalf("logout: %d", w.Code)
			}
			if w := e.do("POST", "/login", creds(adminName, "wrong password!"), m); w.Code != 403 {
				t.Fatalf("login: %d", w.Code)
			}
		}
	}
	if w := e.do("GET", "/", nil, withCookie(token)); w.Code != 200 {
		t.Errorf("session lost after blocked requests: %d", w.Code)
	}
	// Blocked attempts did not count: a full set of wrong passwords is still checked.
	for i := 0; i < 5; i++ {
		if w := e.do("POST", "/login", creds(adminName, "wrong password!"), withHeader("Sec-Fetch-Site", "same-origin")); w.Code != 401 {
			t.Fatalf("same-origin attempt %d: %d", i, w.Code)
		}
	}
	if w := e.do("POST", "/logout", nil, withCookie(token), withHeader("Sec-Fetch-Site", "same-origin")); w.Code != 303 {
		t.Errorf("same-origin logout: %d", w.Code)
	}
}

func TestHeaders(t *testing.T) {
	e := newEnv(t)
	token := e.login()
	cases := []struct {
		method, path string
		code         int
		mods         []func(*http.Request)
	}{
		{"GET", "/login", 200, nil},
		{"GET", "/", 303, nil},
		{"POST", "/", 401, nil},
		{"POST", "/logout", 403, []func(*http.Request){withHeader("Sec-Fetch-Site", "cross-site")}},
		{"GET", "/", 200, []func(*http.Request){withCookie(token)}},
		{"GET", "/nope", 404, []func(*http.Request){withCookie(token)}},
		{"POST", "/", 405, []func(*http.Request){withCookie(token)}},
	}
	for _, c := range cases {
		if w := e.do(c.method, c.path, nil, c.mods...); w.Code != c.code {
			t.Errorf("%s %s = %d, want %d", c.method, c.path, w.Code, c.code)
		}
	}
	// 413 is covered by TestLoginBody, 429 by TestRateLimit and 500 by TestDatabaseErrorIsNotLoggedOut,
	// all through do, which checks the headers.
}

func TestDatabaseErrorIsNotLoggedOut(t *testing.T) {
	e := newEnv(t)
	token := e.login()
	e.st.Close()
	for _, p := range []string{"/", "/login", "/nope"} {
		w := e.do("GET", p, nil, withCookie(token))
		if w.Code != 500 || location(w) != "" {
			t.Errorf("GET %s = %d %q", p, w.Code, location(w))
		}
		if b := strings.ToLower(w.Body.String()); strings.Contains(b, "sql") || strings.Contains(b, "closed") {
			t.Errorf("error page reveals details: %s", w.Body)
		}
	}
	if w := e.do("POST", "/logout", nil, withCookie(token)); w.Code != 500 {
		t.Errorf("POST /logout = %d", w.Code)
	}
}

func TestLoginLogHasNoCredentials(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	e := newEnv(t)
	e.do("POST", "/login", creds("zz-nobody-user", "zz-wrong-pass-9"))
	e.do("POST", "/login", creds(adminName, adminPass))
	if !strings.Contains(buf.String(), "login") {
		t.Fatalf("expected login log lines, got %q", buf.String())
	}
	for _, secret := range []string{"zz-nobody-user", "zz-wrong-pass-9", adminName, adminPass} {
		if strings.Contains(buf.String(), secret) {
			t.Errorf("log contains %q:\n%s", secret, buf.String())
		}
	}
}

func TestFormatters(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	after := func(d time.Duration) *time.Time { e := t0.Add(d); return &e }
	for _, c := range []struct {
		got, want string
	}{
		{dur(t0, nil), "running"},
		{dur(t0, after(850*time.Millisecond)), "850ms"},
		{dur(t0, after(5*time.Second)), "5s"},
		{dur(t0, after(65*time.Second)), "1m 5s"},
		{dur(t0, after(2*time.Hour+3*time.Minute)), "2h 3m"},
		{byteSize(12), "12 B"},
		{byteSize(1024), "1.0 KiB"},
		{byteSize(1<<20 + 1<<18), "1.2 MiB"},
		{string(tsp(nil)), "\u2014"},
		{string(ts(t0.In(time.FixedZone("x", 7*3600)))), `<time datetime="2026-01-02T03:04:05Z">2026-01-02 03:04 UTC</time>`},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
}
