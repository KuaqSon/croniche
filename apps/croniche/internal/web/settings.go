package web

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/iplimit"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

const mib = 1 << 20

// savedMessages are the confirmations a redirect can ask for with ?saved=.
var savedMessages = map[string]string{
	"retention": "Retention settings saved.",
	"telegram":  "Telegram settings saved.",
	"test":      "Test message sent.",
	"password":  "Password changed. Other sessions were signed out.",
}

type settingsData struct {
	Saved         string
	Days, MiB     string
	ChatID        string
	TokenSet      bool
	Errors        map[string]string
	TelegramError string // a failed test message
}

var settingsLabels = map[string]string{"password": "Password"}

// settingsForm shows the stored settings, with over replacing fields the user just submitted.
func (s *server) settingsForm(w http.ResponseWriter, r *http.Request, status int, over func(*settingsData)) {
	st, err := s.svc.GetSettings(r.Context())
	if err != nil {
		fail(w, r, "get settings", err)
		return
	}
	tg, err := s.svc.GetTelegram(r.Context())
	if err != nil {
		fail(w, r, "get telegram", err)
		return
	}
	d := settingsData{Days: strconv.Itoa(st.RetentionDays), MiB: strconv.FormatInt(st.LogTotalMaxBytes/mib, 10),
		ChatID: tg.ChatID, TokenSet: tg.TokenSet}
	if over != nil {
		over(&d)
	}
	s.page(w, r, status, "settings.html", "Settings", "settings", d)
}

func (s *server) settings(w http.ResponseWriter, r *http.Request) {
	saved := savedMessages[r.URL.Query().Get("saved")]
	s.settingsForm(w, r, http.StatusOK, func(d *settingsData) { d.Saved = saved })
}

func savedRedirect(w http.ResponseWriter, r *http.Request, key string) {
	http.Redirect(w, r, "/settings?saved="+key, http.StatusSeeOther)
}

// invalidField reports a ValidationError beside its field and answers 422; other errors are 500.
func (s *server) invalidField(w http.ResponseWriter, r *http.Request, what string, err error, over func(*settingsData), fields map[string]string) {
	field, msg, ok := formErr(err)
	if !ok {
		fail(w, r, what, err)
		return
	}
	if f, ok := fields[field]; ok {
		field = f
	}
	if label := settingsLabels[field]; label != "" {
		msg = label + " " + msg
	}
	s.settingsForm(w, r, http.StatusUnprocessableEntity, func(d *settingsData) {
		over(d)
		d.Errors = map[string]string{field: msg}
	})
}

func (s *server) saveRetention(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	days, mibs := strings.TrimSpace(r.PostForm.Get("retention_days")), strings.TrimSpace(r.PostForm.Get("log_total_max_mib"))
	over := func(d *settingsData) { d.Days, d.MiB = days, mibs }
	n, err := strconv.Atoi(days)
	if err != nil {
		err = &service.ValidationError{Field: "retention_days", Message: "must be a whole number"}
	}
	var m int64
	if err == nil {
		if m, err = strconv.ParseInt(mibs, 10, 64); err != nil || m < 0 || m > 1<<40 {
			err = &service.ValidationError{Field: "log_total_max_bytes", Message: "must be a whole number of MiB"}
		}
	}
	if err == nil {
		err = s.svc.UpdateSettings(r.Context(), actor(r), service.Settings{RetentionDays: n, LogTotalMaxBytes: m * mib})
	}
	if err != nil {
		s.invalidField(w, r, "update settings", err, over, map[string]string{"log_total_max_bytes": "log_total_max_mib"})
		return
	}
	savedRedirect(w, r, "retention")
}

func (s *server) saveTelegram(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	f := r.PostForm
	chat, token := f.Get("chat_id"), f.Get("token")
	var tok *string
	switch {
	case f.Get("clear") != "":
		empty := ""
		chat, tok = "", &empty
	case strings.TrimSpace(token) != "":
		tok = &token
	}
	if err := s.svc.UpdateTelegram(r.Context(), actor(r), chat, tok); err != nil {
		s.invalidField(w, r, "update telegram", err, func(d *settingsData) { d.ChatID = chat }, nil) // the token is never shown back
		return
	}
	savedRedirect(w, r, "telegram")
}

func (s *server) telegramTest(w http.ResponseWriter, r *http.Request) {
	err := s.svc.SendTelegramTest(r.Context())
	if err == nil {
		savedRedirect(w, r, "test")
		return
	}
	if _, msg, ok := formErr(err); ok {
		s.settingsForm(w, r, http.StatusUnprocessableEntity, func(d *settingsData) { d.TelegramError = msg })
		return
	}
	if r.Context().Err() != nil || !strings.HasPrefix(err.Error(), "telegram:") {
		fail(w, r, "telegram test", err)
		return
	}
	// Send errors never contain the token.
	s.settingsForm(w, r, http.StatusBadGateway, func(d *settingsData) { d.TelegramError = "Could not send the message: " + err.Error() })
}

func (s *server) changePassword(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	f := r.PostForm
	current, next := f.Get("current"), f.Get("password")
	fail422 := func(field, msg string) {
		s.settingsForm(w, r, http.StatusUnprocessableEntity, func(d *settingsData) { d.Errors = map[string]string{field: msg} })
	}
	if next != f.Get("confirm") {
		fail422("confirm", "Passwords do not match")
		return
	}
	keep := ""
	if c, err := r.Cookie(cookieName); err == nil {
		keep = c.Value
	}
	ip := iplimit.ClientIP(r)
	if wait, ok := s.lim.Take(ip); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
		s.settingsForm(w, r, http.StatusTooManyRequests, func(d *settingsData) {
			d.Errors = map[string]string{"password": "Too many failed attempts. Try again later."}
		})
		return
	}
	switch err := s.svc.ChangePassword(r.Context(), keep, current, next); {
	case err == nil:
		s.lim.Clear(ip)
		savedRedirect(w, r, "password")
	case errors.Is(err, service.ErrBadLogin):
		slog.Warn("password change failed", "ip", ip.String())
		fail422("current", "Current password is wrong")
	case errors.Is(err, service.ErrBusy):
		s.lim.GiveBack(ip)
		w.Header().Set("Retry-After", "5")
		s.settingsForm(w, r, http.StatusServiceUnavailable, func(d *settingsData) {
			d.Errors = map[string]string{"password": "The server is busy. Try again in a moment."}
		})
	default:
		s.lim.GiveBack(ip)
		s.invalidField(w, r, "change password", err, func(*settingsData) {}, nil)
	}
}
