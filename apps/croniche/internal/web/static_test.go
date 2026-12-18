package web

import (
	"bytes"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestStaticIsPublicButExact(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"/static/app.css", "/static/app.js", "/static/inter-4.1.woff2"} {
		w := e.do("GET", p, nil)
		if w.Code != 200 {
			t.Fatalf("%s: %d", p, w.Code)
		}
		if cc := w.Header().Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
			t.Fatalf("%s cache %q", p, cc)
		}
	}
	for _, p := range []string{"/static/", "/static", "/static/x.css", "/static/../web.go", "/staticx/app.css", "/static/app.css/"} {
		if w := e.do("GET", p, nil); w.Code != http.StatusSeeOther || location(w) != "/login" {
			t.Fatalf("%s: %d %q", p, w.Code, location(w))
		}
	}
	tok := e.login()
	for _, p := range []string{"/static/x.css", "/static/"} {
		if w := e.do("GET", p, nil, withCookie(tok)); w.Code != http.StatusNotFound {
			t.Fatalf("signed-in %s: %d", p, w.Code)
		}
	}
	if w := e.do("POST", "/static/app.css", url.Values{}); w.Code != http.StatusUnauthorized {
		t.Fatalf("POST static: %d", w.Code)
	}
}

func TestAssetURLHasHash(t *testing.T) {
	u := asset("app.css")
	if !regexp.MustCompile(`^/static/app\.css\?v=[0-9a-f]{8}$`).MatchString(u) {
		t.Fatalf("asset url %q", u)
	}
	if body := newEnv(t).do("GET", "/login", nil).Body.String(); !strings.Contains(body, u) {
		t.Fatalf("login page does not link %s:\n%s", u, body)
	}
}

func TestStaticContentTypes(t *testing.T) {
	e := newEnv(t)
	for p, want := range map[string]string{
		"/static/app.css":         "text/css; charset=utf-8",
		"/static/app.js":          "text/javascript; charset=utf-8",
		"/static/inter-4.1.woff2": "font/woff2",
		"/static/favicon.svg":     "image/svg+xml",
	} {
		if got := e.do("GET", p, nil).Header().Get("Content-Type"); got != want {
			t.Errorf("%s: Content-Type %q, want %q", p, got, want)
		}
	}
}

// TestCSSUpToDate fails when a template or styles/app.css changed without
// running go generate. It needs the Tailwind CLI, so it is opt-in.
func TestCSSUpToDate(t *testing.T) {
	if os.Getenv("CRONICHE_CSS") != "1" {
		t.Skip("set CRONICHE_CSS=1 to rebuild the CSS and compare")
	}
	out := filepath.Join(t.TempDir(), "app.css")
	cmd := exec.Command("sh", "../../../../tools/tailwind.sh", "-i", "styles/app.css", "-o", out, "--minify")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tailwind: %v\n%s", err, b)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("static/app.css is stale: run go generate ./internal/web")
	}
}

func TestFavicon(t *testing.T) {
	e := newEnv(t)
	u := asset("favicon.svg")
	w := e.do("GET", u, nil)
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/svg+xml" || w.Body.Len() >= 1024 {
		t.Fatalf("%s: %d %q, %d bytes", u, w.Code, w.Header().Get("Content-Type"), w.Body.Len())
	}
	link := `<link rel="icon" href="` + u + `" type="image/svg+xml">`
	if body := e.do("GET", "/login", nil).Body.String(); !strings.Contains(body, link) {
		t.Errorf("login page has no %s", link)
	}
	if body := e.do("GET", "/", nil, withCookie(e.login())).Body.String(); !strings.Contains(body, link) {
		t.Errorf("signed-in page has no %s", link)
	}
}
