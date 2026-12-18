package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

const testToken = "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij"

func TestSettingsRetention(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	w := e.do("POST", "/settings/retention", url.Values{"retention_days": {"7"}, "log_total_max_mib": {"100"}}, c)
	if w.Code != 303 || location(w) != "/settings?saved=retention" {
		t.Fatalf("save: %d %q %s", w.Code, location(w), w.Body)
	}
	if st, _ := e.svc.GetSettings(t.Context()); st.RetentionDays != 7 || st.LogTotalMaxBytes != 100<<20 {
		t.Fatalf("settings: %+v", st)
	}
	w = e.do("GET", "/settings?saved=retention", nil, c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Retention settings saved.") || !strings.Contains(w.Body.String(), `value="100"`) {
		t.Fatalf("page: %d %s", w.Code, w.Body)
	}
	if w = e.do("GET", "/settings?saved=<b>x</b>", nil, c); strings.Contains(w.Body.String(), "<b>x</b>") || strings.Contains(w.Body.String(), "saved.") {
		t.Fatal("unknown saved key shown")
	}
	w = e.do("POST", "/settings/retention", url.Values{"retention_days": {"0"}, "log_total_max_mib": {"100"}}, c)
	if w.Code != 422 || !strings.Contains(w.Body.String(), "must be between 1 and 3650") {
		t.Fatalf("0 days: %d %s", w.Code, w.Body)
	}
	w = e.do("POST", "/settings/retention", url.Values{"retention_days": {"x"}, "log_total_max_mib": {"1"}}, c)
	if w.Code != 422 {
		t.Fatalf("bad number: %d", w.Code)
	}
	w = e.do("POST", "/settings/retention", url.Values{"retention_days": {"5"}, "log_total_max_mib": {"1"}}, c)
	if w.Code != 422 || !strings.Contains(w.Body.String(), "must be at least 10 MiB") {
		t.Fatalf("small cap: %d %s", w.Code, w.Body)
	}
}

func telegramEnv(t *testing.T, status int) *env {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
	t.Cleanup(api.Close)
	return newEnvWith(t, func(c *service.Config) { c.TelegramAPI = api.URL })
}

func TestSettingsTelegram(t *testing.T) {
	e := telegramEnv(t, 200)
	c := withCookie(e.login())
	w := e.do("POST", "/settings/telegram", url.Values{"chat_id": {"12345"}, "token": {testToken}}, c)
	if w.Code != 303 || location(w) != "/settings?saved=telegram" {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	w = e.do("GET", "/settings", nil, c)
	if b := w.Body.String(); !strings.Contains(b, "Token is set") || strings.Contains(b, testToken) || !strings.Contains(b, `value="12345"`) {
		t.Fatalf("page: %s", b)
	}
	if w = e.do("POST", "/settings/telegram", url.Values{"chat_id": {"999"}, "token": {""}}, c); w.Code != 303 {
		t.Fatalf("keep token: %d %s", w.Code, w.Body)
	}
	if tg, _ := e.svc.GetTelegram(t.Context()); tg.ChatID != "999" || !tg.TokenSet {
		t.Fatalf("telegram: %+v", tg)
	}
	w = e.do("POST", "/settings/telegram", url.Values{"chat_id": {"bad id"}, "token": {testToken}}, c)
	if b := w.Body.String(); w.Code != 422 || !strings.Contains(b, "must be a number or @channelname") || strings.Contains(b, testToken) {
		t.Fatalf("bad chat: %d %s", w.Code, b)
	}
	if w = e.do("POST", "/settings/telegram/test", url.Values{}, c); w.Code != 303 || location(w) != "/settings?saved=test" {
		t.Fatalf("test: %d %s", w.Code, w.Body)
	}
	if w = e.do("POST", "/settings/telegram", url.Values{"clear": {"on"}, "chat_id": {"999"}}, c); w.Code != 303 {
		t.Fatalf("clear: %d %s", w.Code, w.Body)
	}
	if tg, _ := e.svc.GetTelegram(t.Context()); tg.ChatID != "" || tg.TokenSet {
		t.Fatalf("not cleared: %+v", tg)
	}
	w = e.do("POST", "/settings/telegram/test", url.Values{}, c)
	if w.Code != 422 || !strings.Contains(w.Body.String(), "Telegram is not configured") {
		t.Fatalf("unconfigured test: %d %s", w.Code, w.Body)
	}
}

func TestSettingsTelegramSendFailure(t *testing.T) {
	e := telegramEnv(t, 500)
	c := withCookie(e.login())
	if w := e.do("POST", "/settings/telegram", url.Values{"chat_id": {"12345"}, "token": {testToken}}, c); w.Code != 303 {
		t.Fatalf("save: %d", w.Code)
	}
	w := e.do("POST", "/settings/telegram/test", url.Values{}, c)
	if b := w.Body.String(); w.Code != 502 || strings.Contains(b, testToken) || !strings.Contains(b, "role=\"alert\"") {
		t.Fatalf("failure: %d %s", w.Code, b)
	}
}

func pwForm(cur, pw, confirm string) url.Values {
	return url.Values{"current": {cur}, "password": {pw}, "confirm": {confirm}}
}

func TestChangePasswordPage(t *testing.T) {
	e := newEnv(t)
	tok := e.login()
	other := e.login(withIP("192.0.2.9:1"))
	c := withCookie(tok)
	const next = "a brand new passphrase"
	w := e.do("POST", "/settings/password", pwForm(adminPass, next, "different one 123"), c)
	if w.Code != 422 || !strings.Contains(w.Body.String(), "Passwords do not match") || strings.Contains(w.Body.String(), next) {
		t.Fatalf("mismatch: %d %s", w.Code, w.Body)
	}
	w = e.do("POST", "/settings/password", pwForm("wrong", next, next), c)
	if w.Code != 422 || !strings.Contains(w.Body.String(), "Current password is wrong") || strings.Contains(w.Body.String(), next) {
		t.Fatalf("wrong current: %d %s", w.Code, w.Body)
	}
	w = e.do("POST", "/settings/password", pwForm(adminPass, "short", "short"), c)
	if w.Code != 422 || !strings.Contains(w.Body.String(), "must be 12 to 1024") {
		t.Fatalf("short: %d %s", w.Code, w.Body)
	}
	w = e.do("POST", "/settings/password", pwForm(adminPass, next, next), c)
	if w.Code != 303 || location(w) != "/settings?saved=password" {
		t.Fatalf("change: %d %s", w.Code, w.Body)
	}
	if w = e.do("GET", "/settings", nil, c); w.Code != 200 {
		t.Fatalf("current session: %d", w.Code)
	}
	if w = e.do("GET", "/settings", nil, withCookie(other)); w.Code != 303 || location(w) != "/login" {
		t.Fatalf("other session: %d", w.Code)
	}
}

// armedCtx reports cancelled to the first Done call made by the hash slot wait
// after it is armed, which the request body does when the handler reads it. Every
// other caller, such as database/sql, sees a live context, so the page can still
// be rendered afterwards. A closed Done with a nil Err is only safe because the
// slot wait never reads Err; database/sql would dereference a nil connection.
type armedCtx struct {
	context.Context
	done  chan struct{}
	armed atomic.Bool
}

func (c *armedCtx) Done() <-chan struct{} {
	pc := make([]uintptr, 8)
	frames := runtime.CallersFrames(pc[:runtime.Callers(2, pc)])
	for f, more := frames.Next(); more; f, more = frames.Next() {
		if strings.HasSuffix(f.Function, "(*Service).acquireHash") && c.armed.Swap(false) {
			return c.done
		}
	}
	return nil
}

type armingBody struct {
	io.Reader
	ctx *armedCtx
}

func (b armingBody) Read(p []byte) (int, error) { b.ctx.armed.Store(true); return b.Reader.Read(p) }
func (armingBody) Close() error                 { return nil }

// A cancelled request cannot get a hashing slot, which ChangePassword reports as ErrBusy.
// When the slot is free the select may still pick it, so a wrong current password
// (422, nothing changes) is retried, from a fresh IP so the failure limit never hits, until the busy branch is taken.
func TestChangePasswordBusy(t *testing.T) {
	e := newEnv(t)
	cookie := e.login()
	for i := range 40 {
		ctx := &armedCtx{Context: t.Context(), done: make(chan struct{})}
		close(ctx.done)
		w := e.do("POST", "/settings/password", pwForm("wrong", "a brand new passphrase", "a brand new passphrase"), withCookie(cookie), withIP(fmt.Sprintf("192.0.2.%d:1", i+10)), func(r *http.Request) {
			*r = *r.WithContext(ctx)
			r.Body = armingBody{r.Body, ctx}
		})
		if w.Code == 422 {
			continue
		}
		if w.Code != 503 || w.Header().Get("Retry-After") != "5" {
			t.Fatalf("busy: %d %q %s", w.Code, w.Header().Get("Retry-After"), w.Body)
		}
		return
	}
	t.Fatal("never got the busy answer")
}

func TestChangePasswordRateLimited(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	for i := range maxFailures {
		if w := e.do("POST", "/settings/password", pwForm("wrong", "a brand new passphrase", "a brand new passphrase"), c); w.Code != 422 {
			t.Fatalf("attempt %d: %d", i, w.Code)
		}
	}
	w := e.do("POST", "/settings/password", pwForm(adminPass, "a brand new passphrase", "a brand new passphrase"), c)
	if w.Code != 429 || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "Too many failed attempts") {
		t.Fatalf("limited: %d %q %s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
}

// Only a failed send is a bad gateway; an internal error such as an unreadable token is a 500.
func TestTelegramTestInternalErrorIs500(t *testing.T) {
	e := telegramEnv(t, 200)
	c := withCookie(e.login())
	if w := e.do("POST", "/settings/telegram", url.Values{"chat_id": {"12345"}, "token": {testToken}}, c); w.Code != 303 {
		t.Fatalf("save: %d", w.Code)
	}
	if _, err := e.st.DB.ExecContext(t.Context(), `UPDATE settings SET value=x'00' WHERE key='telegram_token'`); err != nil {
		t.Fatal(err)
	}
	if w := e.do("POST", "/settings/telegram/test", url.Values{}, c); w.Code != 500 || strings.Contains(w.Body.String(), "decrypt") {
		t.Fatalf("internal: %d %s", w.Code, w.Body)
	}
}
