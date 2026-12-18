// Package mcpserver serves the MCP endpoint: stateless, JSON responses, one
// server per token scope, behind Bearer token checks and per-token rate limits.
package mcpserver

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/KuaqSon/croniche/apps/croniche/internal/iplimit"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

// deps is what the tool handlers share.
type deps struct {
	svc *service.Service
	now func() time.Time
	lim *limits
	ips *iplimit.Limiter // failed token checks per client address, shared with the login form
}

// New returns the /mcp handler. now may be nil, meaning time.Now. ips counts
// wrong tokens per client address.
func New(svc *service.Service, now func() time.Time, ips *iplimit.Limiter) http.Handler {
	if now == nil {
		now = time.Now
	}
	d := &deps{svc: svc, now: now, lim: newLimits(), ips: ips}
	servers := map[string]*mcp.Server{}
	for _, scope := range []string{"read", "operate", "write"} {
		srv := mcp.NewServer(&mcp.Implementation{Name: "croniche", Version: "1"}, nil)
		addTools(srv, scope, d)
		servers[scope] = srv
	}
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return servers[auth.TokenInfoFromContext(r.Context()).Scopes[0]]
	}, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// Behind the reverse proxy every request comes from 127.0.0.1 with the
		// public Host, which the SDK's DNS rebinding check would refuse. The
		// Bearer token and the site's cross-origin protection stand in for it.
		DisableLocalhostProtection: true,
	})
	verify := auth.RequireBearerToken(d.verify, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})
	return challenge(d.limitBadTokens(verify(d.limitRequests(h))))
}

// limitBadTokens answers 429, without looking the token up, once the client's
// address has used up its failed checks; verify counts each wrong token.
func (d *deps) limitBadTokens(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if wait, ok := d.ips.Blocked(iplimit.ClientIP(r)); !ok {
			w.Header().Set("Retry-After", strconv.FormatInt(seconds(wait), 10))
			http.Error(w, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// challenge answers a request without a Bearer token itself, because the SDK
// leaves out WWW-Authenticate in that case.
func challenge(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f := strings.Fields(r.Header.Get("Authorization"))
		if len(f) != 2 || !strings.EqualFold(f[0], "Bearer") {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "no bearer token", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// verify checks a token. Its errors become the response body, so they never
// carry the token or database details.
func (d *deps) verify(ctx context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
	t, err := d.svc.VerifyToken(ctx, token)
	switch {
	case errors.Is(err, service.ErrNoSession):
		d.ips.Take(iplimit.ClientIP(r))
		return nil, auth.ErrInvalidToken
	case err != nil:
		if ctx.Err() == nil {
			slog.Error("verify token", "err", err)
		}
		return nil, errors.New("internal error")
	}
	return &auth.TokenInfo{Scopes: []string{t.Scope}, UserID: strconv.FormatInt(t.ID, 10)}, nil
}

// caller is the verified token behind a request; ok is false without one.
func caller(ctx context.Context) (id int64, scope string, ok bool) {
	ti := auth.TokenInfoFromContext(ctx)
	if ti == nil || len(ti.Scopes) != 1 {
		return 0, "", false
	}
	id, err := strconv.ParseInt(ti.UserID, 10, 64)
	return id, ti.Scopes[0], err == nil
}
