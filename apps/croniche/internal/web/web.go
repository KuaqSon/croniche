// Package web is the HTTP front end. Every path except /login, the static
// files and /mcp needs a session.
package web

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/iplimit"
	"github.com/KuaqSon/croniche/apps/croniche/internal/mcpserver"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

const (
	cookieName   = "__Host-croniche"
	maxFormBytes = 8 << 10
	csp          = "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'; font-src 'self'"
)

//go:generate sh ../../../../tools/tailwind.sh -i styles/app.css -o static/app.css --minify

//go:embed templates/*.html
var templateFS embed.FS

var templates = template.Must(template.New("").Funcs(template.FuncMap{
	"asset":   asset,
	"ts":      ts,
	"tsp":     tsp,
	"dur":     dur,
	"bytes":   byteSize,
	"headers": formatHeaders,
}).ParseFS(templateFS, "templates/*.html"))

// page is the data every signed-in page gets. Nav is jobs, variables, audit, changes, tokens or settings.
type page struct {
	Title, Nav   string
	User         service.User
	Data         any
	Refresh      bool // app.js reloads the page every 5 seconds
	PendingCount int  // changes proposed by agents and waiting for approval
}

// ts renders a UTC time that app.js shows in the viewer's zone.
func ts(t time.Time) template.HTML {
	t = t.UTC()
	return template.HTML(fmt.Sprintf(`<time datetime="%s">%s UTC</time>`, t.Format(time.RFC3339), t.Format("2006-01-02 15:04")))
}

func tsp(t *time.Time) template.HTML {
	if t == nil {
		return "\u2014"
	}
	return ts(*t)
}

// dur is how long a run took: "850ms", "1m 5s", "2h 3m"; "running" while end is nil.
func dur(start time.Time, end *time.Time) string {
	if end == nil {
		return "running"
	}
	d := end.Sub(start)
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", max(d.Milliseconds(), 0))
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
}

func byteSize(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	f, unit := float64(n), "KMGTPE"
	i := 0
	for f /= 1024; f >= 1024 && i < len(unit)-1; i++ {
		f /= 1024
	}
	return fmt.Sprintf("%.1f %ciB", f, unit[i])
}

type server struct {
	svc *service.Service
	lim *iplimit.Limiter
	now func() time.Time
}

type userKey struct{}

// userFrom is the signed-in user; the zero User when there is no session.
func userFrom(ctx context.Context) service.User {
	u, _ := ctx.Value(userKey{}).(service.User)
	return u
}

// New returns the handler for the whole site. now may be nil, meaning time.Now.
func New(svc *service.Service, now func() time.Time) http.Handler {
	if now == nil {
		now = time.Now
	}
	s := &server{svc: svc, lim: iplimit.New(now, "login blocked"), now: now}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.loginSubmit)
	mux.HandleFunc("GET /{$}", s.jobs)
	mux.HandleFunc("GET /jobs/new", s.newJob)
	mux.HandleFunc("GET /jobs/{id}", s.jobDetail)
	mux.HandleFunc("GET /runs/{id}", s.runDetail)
	mux.HandleFunc("GET /runs/{id}/log", s.runLog)
	mux.HandleFunc("POST /runs/{id}/stop", s.stopRun)
	mux.HandleFunc("POST /jobs", s.createJob)
	mux.HandleFunc("POST /jobs/bulk", s.bulk)
	mux.HandleFunc("GET /jobs/{id}/edit", s.editJob)
	mux.HandleFunc("POST /jobs/{id}", s.updateJob)
	mux.HandleFunc("POST /jobs/{id}/delete", s.deleteJob)
	mux.HandleFunc("POST /jobs/{id}/enable", s.toggle(true))
	mux.HandleFunc("POST /jobs/{id}/disable", s.toggle(false))
	mux.HandleFunc("POST /jobs/{id}/run", s.runNow)
	mux.HandleFunc("GET /variables", s.variables)
	mux.HandleFunc("GET /variables/new", s.newVariable)
	mux.HandleFunc("POST /variables", s.createVariable)
	mux.HandleFunc("GET /variables/{id}/edit", s.editVariable)
	mux.HandleFunc("POST /variables/{id}", s.updateVariable)
	mux.HandleFunc("POST /variables/{id}/delete", s.deleteVariable)
	mux.HandleFunc("GET /settings", s.settings)
	mux.HandleFunc("POST /settings/retention", s.saveRetention)
	mux.HandleFunc("POST /settings/telegram", s.saveTelegram)
	mux.HandleFunc("POST /settings/telegram/test", s.telegramTest)
	mux.HandleFunc("POST /settings/password", s.changePassword)
	mux.HandleFunc("GET /audit", s.audit)
	mux.HandleFunc("GET /changes", s.changes)
	mux.HandleFunc("GET /changes/{id}", s.change)
	mux.HandleFunc("POST /changes/{id}/approve", s.decide(true))
	mux.HandleFunc("POST /changes/{id}/reject", s.decide(false))
	mux.HandleFunc("GET /tokens", s.tokens)
	mux.HandleFunc("POST /tokens", s.createToken)
	mux.HandleFunc("POST /tokens/{id}/revoke", s.revokeToken)
	mux.HandleFunc("GET /schedule/preview", s.schedulePreview)
	mux.HandleFunc("GET /static/", serveStatic)
	mux.HandleFunc("POST /logout", s.logout)
	mux.Handle("/mcp", mcpserver.New(svc, now, iplimit.New(now, "mcp token blocked"))) // the SDK answers 405 to anything but POST
	return securityHeaders(http.NewCrossOriginProtection().Handler(s.guard(mux)))
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// fail answers 500 without details. A client that went away is not an error.
func fail(w http.ResponseWriter, r *http.Request, what string, err error) {
	if r.Context().Err() == nil {
		slog.Error(what, "err", err)
	}
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}

// guard runs before the mux and decides on the exact request path, so a path
// the mux would clean or redirect, or one that does not exist, still needs a
// session. Only /login and the exact static files are open, and /mcp, which
// checks its own Bearer token instead of the cookie.
func (s *server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			next.ServeHTTP(w, r)
			return
		}
		var u service.User
		if c, err := r.Cookie(cookieName); err == nil {
			switch u, err = s.svc.Authenticate(r.Context(), c.Value); {
			case err == nil:
				r = r.WithContext(context.WithValue(r.Context(), userKey{}, u))
			case errors.Is(err, service.ErrNoSession):
			default:
				fail(w, r, "authenticate", err)
				return
			}
		}
		if u.ID == 0 && r.URL.Path != "/login" && !isStatic(r) {
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				http.Redirect(w, r, "/login", http.StatusSeeOther)
			} else {
				http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}

// render builds the page in memory first, so a template error cannot send half a page.
func render(w http.ResponseWriter, r *http.Request, status int, name string, data any) {
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, name, data); err != nil {
		fail(w, r, "render "+name, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

// page renders a signed-in page inside the layout.
func (s *server) page(w http.ResponseWriter, r *http.Request, status int, tmpl, title, nav string, data any) {
	n, err := s.svc.CountPendingChanges(r.Context())
	if err != nil {
		fail(w, r, "count changes", err)
		return
	}
	render(w, r, status, tmpl, page{Title: title, Nav: nav, User: userFrom(r.Context()), Data: data, PendingCount: n})
}

func loginForm(w http.ResponseWriter, r *http.Request, status int, msg string) {
	render(w, r, status, "login.html", struct{ Error string }{msg})
}

func (s *server) loginPage(w http.ResponseWriter, r *http.Request) {
	if userFrom(r.Context()).ID != 0 {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	loginForm(w, r, http.StatusOK, "")
}

func (s *server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, http.StatusText(http.StatusRequestEntityTooLarge), http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		}
		return
	}
	ip := iplimit.ClientIP(r)
	if wait, ok := s.lim.Take(ip); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
		loginForm(w, r, http.StatusTooManyRequests, "Too many failed attempts. Try again later.")
		return
	}
	token, expires, err := s.svc.Login(r.Context(), r.PostForm.Get("username"), r.PostForm.Get("password"))
	switch {
	case err == nil:
		s.lim.Clear(ip)
		slog.Info("login", "ip", ip.String())
		http.SetCookie(w, s.cookie(token, int(expires.Sub(s.now()).Round(time.Second)/time.Second)))
		http.Redirect(w, r, "/", http.StatusSeeOther)
	case errors.Is(err, service.ErrBadLogin):
		slog.Warn("login failed", "ip", ip.String())
		loginForm(w, r, http.StatusUnauthorized, "Wrong username or password.")
	case errors.Is(err, service.ErrBusy):
		s.lim.GiveBack(ip)
		w.Header().Set("Retry-After", "5")
		loginForm(w, r, http.StatusServiceUnavailable, "The server is busy. Try again in a moment.")
	default:
		s.lim.GiveBack(ip)
		fail(w, r, "login", err)
	}
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(cookieName) // the guard has already checked it
	if err == nil {
		err = s.svc.Logout(r.Context(), c.Value)
	}
	if err != nil {
		fail(w, r, "logout", err)
		return
	}
	http.SetCookie(w, s.cookie("", -1))
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *server) cookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: cookieName, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode}
}
