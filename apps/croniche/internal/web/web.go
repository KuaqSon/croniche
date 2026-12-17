// Package web is the HTTP front end. Every path except /login needs a session.
package web

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

const (
	cookieName = "__Host-croniche"
	csp        = "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"
)

//go:embed templates/*.html
var templateFS embed.FS

var templates = template.Must(template.ParseFS(templateFS, "templates/*.html"))

type server struct {
	svc *service.Service
	lim *limiter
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
	s := &server{svc: svc, lim: newLimiter(now), now: now}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.loginSubmit)
	mux.HandleFunc("GET /{$}", s.home)
	mux.HandleFunc("POST /logout", s.logout)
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
// session. Only /login is open.
func (s *server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		if u.ID == 0 && r.URL.Path != "/login" {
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
	ip := clientIP(r)
	if wait, ok := s.lim.take(ip); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
		loginForm(w, r, http.StatusTooManyRequests, "Too many failed attempts. Try again later.")
		return
	}
	token, expires, err := s.svc.Login(r.Context(), r.PostForm.Get("username"), r.PostForm.Get("password"))
	switch {
	case err == nil:
		s.lim.clear(ip)
		slog.Info("login", "ip", ip.String())
		http.SetCookie(w, s.cookie(token, int(expires.Sub(s.now()).Round(time.Second)/time.Second)))
		http.Redirect(w, r, "/", http.StatusSeeOther)
	case errors.Is(err, service.ErrBadLogin):
		slog.Warn("login failed", "ip", ip.String())
		loginForm(w, r, http.StatusUnauthorized, "Wrong username or password.")
	case errors.Is(err, service.ErrBusy):
		s.lim.giveBack(ip)
		w.Header().Set("Retry-After", "5")
		loginForm(w, r, http.StatusServiceUnavailable, "The server is busy. Try again in a moment.")
	default:
		s.lim.giveBack(ip)
		fail(w, r, "login", err)
	}
}

func (s *server) home(w http.ResponseWriter, r *http.Request) {
	render(w, r, http.StatusOK, "home.html", userFrom(r.Context()))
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
