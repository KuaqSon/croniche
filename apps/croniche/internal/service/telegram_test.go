package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
)

const testToken = "123456:ABCdefGHIjklMNOpqrSTUvwxYZ0123456789"

type tgCall struct {
	path string
	form url.Values
}

// fakeTelegram records every request and answers with status.
type fakeTelegram struct {
	mu     sync.Mutex
	calls  []tgCall
	status int
	srv    *httptest.Server
}

func newFakeTelegram(t *testing.T, s *Service) *fakeTelegram {
	t.Helper()
	f := &fakeTelegram{status: 200}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		f.mu.Lock()
		f.calls = append(f.calls, tgCall{r.URL.Path, r.PostForm})
		st := f.status
		f.mu.Unlock()
		w.WriteHeader(st)
	}))
	t.Cleanup(f.srv.Close)
	s.telegramAPI = f.srv.URL
	return f
}

func (f *fakeTelegram) all() []tgCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]tgCall(nil), f.calls...)
}

func configureTelegram(t *testing.T, s *Service) {
	t.Helper()
	if err := s.UpdateTelegram(ctx, actor, "-100123", str(testToken)); err != nil {
		t.Fatal(err)
	}
}

func isValidation(err error, field string) bool {
	var v *ValidationError
	return errors.As(err, &v) && v.Field == field
}

func TestUpdateTelegram(t *testing.T) {
	s := newTestService(t)
	if tg, err := s.GetTelegram(ctx); err != nil || tg.TokenSet || tg.ChatID != "" {
		t.Fatalf("initial = %+v, %v", tg, err)
	}
	for _, c := range []struct {
		chat  string
		token *string
		field string
	}{
		{"-100123", str("bad token"), "token"},
		{"not a chat", str(testToken), "chat_id"},
		{"-100123", nil, "token"}, // no token stored yet
	} {
		if err := s.UpdateTelegram(ctx, actor, c.chat, c.token); !isValidation(err, c.field) {
			t.Errorf("%q: err = %v, want %s validation", c.chat, err, c.field)
		}
	}
	configureTelegram(t, s)
	tg, err := s.GetTelegram(ctx)
	if err != nil || tg != (Telegram{ChatID: "-100123", TokenSet: true}) {
		t.Fatalf("got %+v, %v", tg, err)
	}
	if err := s.UpdateTelegram(ctx, actor, "@my_channel", nil); err != nil { // nil keeps the token
		t.Fatal(err)
	}
	if tg, _ = s.GetTelegram(ctx); tg.ChatID != "@my_channel" || !tg.TokenSet {
		t.Fatalf("after keep = %+v", tg)
	}
	if a := allAudit(t, s); strings.Contains(a, testToken) || !strings.Contains(a, "settings.telegram") ||
		!strings.Contains(a, `"token_changed":true`) {
		t.Fatalf("audit = %s", a)
	}
	if err := s.UpdateTelegram(ctx, actor, "", str("")); err != nil {
		t.Fatal(err)
	}
	if tg, _ = s.GetTelegram(ctx); tg.TokenSet || tg.ChatID != "" {
		t.Fatalf("after clear = %+v", tg)
	}
}

func TestTelegramTokenEncrypted(t *testing.T) {
	s := newTestService(t)
	configureTelegram(t, s)
	var raw []byte
	if err := s.db.QueryRow(`SELECT value FROM settings WHERE key='telegram_token'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(testToken)) {
		t.Fatal("token stored in clear")
	}
	if plain, err := s.box.Open(raw); err != nil || string(plain) != testToken {
		t.Fatalf("open = %q, %v", plain, err)
	}
	ok, err := HasTelegramToken(s.db)
	if err != nil || !ok {
		t.Fatalf("HasTelegramToken = %v, %v", ok, err)
	}
}

func TestSendTelegramTest(t *testing.T) {
	s := newTestService(t)
	f := newFakeTelegram(t, s)
	if err := s.SendTelegramTest(ctx); !isValidation(err, "token") {
		t.Fatalf("unconfigured err = %v", err)
	}
	configureTelegram(t, s)
	if err := s.SendTelegramTest(ctx); err != nil {
		t.Fatal(err)
	}
	c := f.all()
	if len(c) != 1 || c[0].path != "/bot"+testToken+"/sendMessage" ||
		c[0].form.Get("chat_id") != "-100123" || c[0].form.Get("text") != "Croniche test message." {
		t.Fatalf("calls = %+v", c)
	}
}

func TestTelegramErrorHidesToken(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	s := newTestService(t)
	f := newFakeTelegram(t, s)
	configureTelegram(t, s)
	f.mu.Lock()
	f.status = 401
	f.mu.Unlock()
	err := s.SendTelegramTest(ctx)
	if err == nil || strings.Contains(err.Error(), testToken) || !strings.Contains(err.Error(), "401") {
		t.Fatalf("401 err = %v", err)
	}
	f.srv.Close() // connection refused: a *url.Error carrying the URL
	err = s.SendTelegramTest(ctx)
	if err == nil || strings.Contains(err.Error(), testToken) {
		t.Fatalf("closed err = %v", err)
	}
	// the alert path logs its failures too
	j := mustJob(t, s, "j")
	withRunner(s, func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
		return runner.Result{ExitCode: 1}, nil
	})
	s.RunNow(ctx, actor, j.ID)
	settle(s)
	if !strings.Contains(logs.String(), "send telegram alert") {
		t.Fatal("alert failure not logged")
	}
	if strings.Contains(logs.String(), testToken) {
		t.Fatalf("log contains token: %s", logs.String())
	}
}

func TestAlertOnFailure(t *testing.T) {
	run := func(t *testing.T, s *Service, jobID int64, res runner.Result, err error) []tgCall {
		t.Helper()
		f := newFakeTelegram(t, s)
		configureTelegram(t, s)
		withRunner(s, func(_ context.Context, _ runner.Request, out io.Writer) (runner.Result, error) {
			out.Write([]byte("JOBOUTPUT"))
			return res, err
		})
		if _, e := s.RunNow(ctx, actor, jobID); e != nil {
			t.Fatal(e)
		}
		settle(s)
		return f.all()
	}
	t.Run("failed", func(t *testing.T) {
		s := newTestService(t)
		j := mustJob(t, s, "backup")
		c := run(t, s, j.ID, runner.Result{ExitCode: 1}, nil)
		if len(c) != 1 {
			t.Fatalf("calls = %+v", c)
		}
		txt := c[0].form.Get("text")
		for _, w := range []string{`"backup"`, "failed", "Exit code: 1", "Run #1 at 2026-01-02 03:04 UTC"} {
			if !strings.Contains(txt, w) {
				t.Errorf("text %q lacks %q", txt, w)
			}
		}
		if strings.Contains(txt, "JOBOUTPUT") || strings.Contains(txt, "Reason:") {
			t.Errorf("text = %q", txt)
		}
	})
	t.Run("success", func(t *testing.T) {
		s := newTestService(t)
		if c := run(t, s, mustJob(t, s, "j").ID, runner.Result{}, nil); len(c) != 0 {
			t.Fatalf("calls = %+v", c)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		s := newTestService(t)
		c := run(t, s, mustJob(t, s, "j").ID, runner.Result{ExitCode: 143, TimedOut: true}, nil)
		if len(c) != 1 || !strings.Contains(c[0].form.Get("text"), "timeout") {
			t.Fatalf("calls = %+v", c)
		}
	})
	t.Run("interrupted", func(t *testing.T) {
		s := newTestService(t)
		c := run(t, s, mustJob(t, s, "j").ID, runner.Result{}, runner.ErrLost)
		if len(c) != 1 || !strings.Contains(c[0].form.Get("text"), "interrupted") ||
			!strings.Contains(c[0].form.Get("text"), "Reason: runner connection lost") {
			t.Fatalf("calls = %+v", c)
		}
	})
	t.Run("shutdown", func(t *testing.T) {
		var logs bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		t.Cleanup(func() { slog.SetDefault(old) })
		s := newTestService(t)
		f := newFakeTelegram(t, s)
		configureTelegram(t, s)
		j := mustJob(t, s, "j")
		started := make(chan struct{})
		withRunner(s, func(ctx context.Context, _ runner.Request, _ io.Writer) (runner.Result, error) {
			close(started)
			<-ctx.Done()
			return runner.Result{}, ctx.Err()
		})
		s.RunNow(ctx, actor, j.ID)
		<-started
		s.Shutdown()
		if c := f.all(); len(c) != 0 {
			t.Fatalf("calls = %+v", c)
		}
		if strings.Contains(logs.String(), "send telegram alert") {
			t.Fatalf("log = %s", logs.String())
		}
	})
	t.Run("failed before start", func(t *testing.T) {
		s := newTestService(t)
		v, _ := s.CreateVariable(ctx, actor, VariableInput{Name: "PW", Kind: "secret", Value: str("hunter2")})
		in := goodJob("j")
		in.VariableIDs = []int64{v.ID}
		j, _ := s.CreateJob(ctx, actor, in)
		mustExec(t, s, `UPDATE variables SET value=x'00' WHERE id=?`, v.ID)
		c := run(t, s, j.ID, runner.Result{}, nil)
		if len(c) != 1 || !strings.Contains(c[0].form.Get("text"), "cannot decrypt secret PW") {
			t.Fatalf("calls = %+v", c)
		}
	})
	t.Run("not configured", func(t *testing.T) {
		s := newTestService(t)
		f := newFakeTelegram(t, s)
		j := mustJob(t, s, "j")
		withRunner(s, func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
			return runner.Result{ExitCode: 1}, nil
		})
		s.RunNow(ctx, actor, j.ID)
		settle(s)
		if c := f.all(); len(c) != 0 {
			t.Fatalf("calls = %+v", c)
		}
	})
}

// An alert still being sent when shutdown starts is finished, not cut off.
func TestShutdownFlushesTelegram(t *testing.T) {
	s := newTestService(t)
	arrived, delivered := make(chan struct{}), make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(arrived)
		select {
		case <-time.After(time.Second): // a slow Bot API
			delivered <- struct{}{}
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	s.telegramAPI = srv.URL
	configureTelegram(t, s)
	j := mustJob(t, s, "j")
	withRunner(s, func(context.Context, runner.Request, io.Writer) (runner.Result, error) {
		return runner.Result{ExitCode: 1}, nil
	})
	if _, err := s.RunNow(ctx, actor, j.ID); err != nil {
		t.Fatal(err)
	}
	<-arrived
	s.Shutdown()
	select {
	case <-delivered:
	default:
		t.Fatal("alert cut off by shutdown")
	}
}
