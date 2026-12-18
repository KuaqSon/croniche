package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	keyTelegramChat  = "telegram_chat_id"
	keyTelegramToken = "telegram_token"
	defaultTelegram  = "https://api.telegram.org"
)

var (
	chatIDRe        = regexp.MustCompile(`^(-?[0-9]{1,20}|@[A-Za-z0-9_]{5,32})$`)
	telegramTokenRe = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{30,100}$`)
	telegramClient  = &http.Client{Timeout: 10 * time.Second}
)

// Telegram is the public view of the alert settings; the token is never returned.
type Telegram struct {
	ChatID   string
	TokenSet bool
}

type telegramAudit struct {
	ChatID       string `json:"chat_id"`
	TokenSet     bool   `json:"token_set"`
	TokenChanged *bool  `json:"token_changed,omitempty"`
}

// HasTelegramToken reports whether a bot token is stored, which needs the secret key to read.
func HasTelegramToken(db *sql.DB) (has bool, err error) {
	err = db.QueryRow(`SELECT EXISTS (SELECT 1 FROM settings WHERE key=?)`, keyTelegramToken).Scan(&has)
	return
}

func settingRaw(ctx context.Context, q queryer, key string) ([]byte, error) {
	var raw []byte
	err := q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key=?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return raw, err
}

func loadTelegram(ctx context.Context, q queryer) (Telegram, error) {
	chat, err := settingRaw(ctx, q, keyTelegramChat)
	if err != nil {
		return Telegram{}, err
	}
	tok, err := settingRaw(ctx, q, keyTelegramToken)
	return Telegram{ChatID: string(chat), TokenSet: tok != nil}, err
}

func (s *Service) GetTelegram(ctx context.Context) (Telegram, error) {
	return loadTelegram(ctx, s.db)
}

// UpdateTelegram stores the chat ID and token. A nil token keeps the stored one;
// an empty chat ID with an empty token removes the configuration.
func (s *Service) UpdateTelegram(ctx context.Context, a Actor, chatID string, token *string) error {
	chatID = strings.TrimSpace(chatID)
	if token != nil {
		t := strings.TrimSpace(*token)
		token = &t
	}
	if chatID != "" && !chatIDRe.MatchString(chatID) {
		return invalid("chat_id", "must be a number or @channelname")
	}
	if token != nil && *token != "" && !telegramTokenRe.MatchString(*token) {
		return invalid("token", "is not a valid bot token")
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		before, err := loadTelegram(ctx, tx)
		if err != nil {
			return err
		}
		tokenSet := before.TokenSet
		if token != nil {
			tokenSet = *token != ""
		}
		if chatID != "" && !tokenSet {
			return invalid("token", "is required")
		}
		if chatID == "" && tokenSet {
			return invalid("chat_id", "is required")
		}
		changed := token != nil && *token != ""
		if !changed && chatID == before.ChatID && tokenSet == before.TokenSet {
			return nil
		}
		if chatID == "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key IN (?,?)`, keyTelegramChat, keyTelegramToken); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES(?,?)
				ON CONFLICT(key) DO UPDATE SET value=excluded.value`, keyTelegramChat, []byte(chatID)); err != nil {
				return err
			}
			if changed {
				if _, err := tx.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES(?,?)
					ON CONFLICT(key) DO UPDATE SET value=excluded.value`, keyTelegramToken, s.box.Seal([]byte(*token))); err != nil {
					return err
				}
			}
		}
		return s.audit(tx, a, "settings.telegram", "settings",
			telegramAudit{before.ChatID, before.TokenSet, nil},
			telegramAudit{chatID, tokenSet, &changed})
	})
}

// telegramConfig returns the chat ID and decrypted token; ok is false when unconfigured.
func (s *Service) telegramConfig(ctx context.Context) (chat, token string, ok bool, err error) {
	c, err := settingRaw(ctx, s.db, keyTelegramChat)
	if err != nil || c == nil {
		return "", "", false, err
	}
	raw, err := settingRaw(ctx, s.db, keyTelegramToken)
	if err != nil || raw == nil {
		return "", "", false, err
	}
	plain, err := s.box.Open(raw)
	if err != nil {
		return "", "", false, errors.New("cannot decrypt the Telegram token")
	}
	return string(c), string(plain), true, nil
}

// SendTelegramTest sends a fixed message to the configured chat.
func (s *Service) SendTelegramTest(ctx context.Context) error {
	chat, token, ok, err := s.telegramConfig(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return invalid("token", "Telegram is not configured")
	}
	return s.sendTelegram(ctx, chat, token, "Croniche test message.")
}

// sendTelegram never returns the request URL, which contains the token.
func (s *Service) sendTelegram(ctx context.Context, chat, token, text string) error {
	base := s.telegramAPI
	if base == "" {
		base = defaultTelegram
	}
	form := url.Values{"chat_id": {chat}, "text": {text}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/bot"+token+"/sendMessage", strings.NewReader(form.Encode()))
	if err != nil {
		return errors.New("telegram: cannot build request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := telegramClient.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("telegram: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("telegram: HTTP %d", resp.StatusCode)
	}
	return nil
}

// flushTimeout is how long shutdown leaves a message being sent to finish.
const flushTimeout = 3 * time.Second

// sendAsync sends a message in the background, giving up after 10 s, or
// flushTimeout once shutdown starts. The caller must hold a wg count, so the
// Add below cannot race with Shutdown's Wait. Failures are only logged.
func (s *Service) sendAsync(logMsg, idKey string, id int64, send func(context.Context) error) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		stop := context.AfterFunc(s.runCtx, func() {
			t := time.NewTimer(flushTimeout)
			defer t.Stop()
			select {
			case <-t.C:
				cancel()
			case <-ctx.Done():
			}
		})
		defer stop()
		if err := send(ctx); err != nil {
			slog.Error(logMsg, idKey, id, "err", err)
		}
	}()
}

// alert sends a message for a run that ended failed, timeout or interrupted and
// will not be retried; the caller decides that and holds a wg count.
func (s *Service) alert(runID int64) {
	s.sendAsync("send telegram alert", "run", runID, func(ctx context.Context) error { return s.sendAlert(ctx, runID) })
}

// noticeEvery is how often one token's proposals may send a message.
const noticeEvery = time.Minute

// notice is the last proposal message sent for a token.
type notice struct {
	sentAt time.Time
	held   int // proposals since then that sent nothing
}

// clip cuts a name to 64 runes, so a message stays within Telegram's limits.
func clip(name string) string {
	if r := []rune(name); len(r) > 64 {
		return string(r[:63]) + "…"
	}
	return name
}

// notifyChange tells the Telegram chat, when one is configured, about change
// id in the background; during shutdown it sends nothing. Each token sends at
// most one message per noticeEvery; the next one counts those held back.
// Run alerts do not go through here, so a burst of proposals never holds one up.
func (s *Service) notifyChange(tokenID, id int64, text string) {
	now := s.now()
	s.runMu.Lock()
	n := s.notices[tokenID]
	send := !s.closing
	switch {
	case !send:
	case n != nil && now.Sub(n.sentAt) < noticeEvery:
		n.held++
		send = false
	default:
		if n != nil && n.held > 0 {
			text += fmt.Sprintf(" (+%d more since the last message)", n.held)
		}
		// ponytail: one entry per token that ever proposed; there are only a handful
		s.notices[tokenID] = &notice{sentAt: now}
		s.wg.Add(1) // held until sendAsync has made its own count
	}
	s.runMu.Unlock()
	if !send {
		return
	}
	defer s.wg.Done()
	s.sendAsync("send telegram change notice", "change", id, func(ctx context.Context) error {
		chat, token, ok, err := s.telegramConfig(ctx)
		if err != nil || !ok {
			return err
		}
		return s.sendTelegram(ctx, chat, token, text)
	})
}

func (s *Service) sendAlert(ctx context.Context, runID int64) error {
	chat, token, ok, err := s.telegramConfig(ctx)
	if err != nil || !ok {
		return err
	}
	r, err := s.GetRun(ctx, runID)
	if errors.Is(err, ErrNotFound) {
		return nil // the job was deleted, taking its runs with it
	}
	if err != nil {
		return err
	}
	var name string
	err = s.db.QueryRowContext(ctx, `SELECT name FROM jobs WHERE id=?`, r.JobID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Croniche: job %q %s\n", name, r.Status)
	if r.ExitCode != nil {
		fmt.Fprintf(&b, "Exit code: %d\n", *r.ExitCode)
	}
	if r.Reason != "" {
		fmt.Fprintf(&b, "Reason: %s\n", r.Reason)
	}
	fmt.Fprintf(&b, "Run #%d at %s", r.ID, r.StartedAt.Format("2006-01-02 15:04")+" UTC")
	return s.sendTelegram(ctx, chat, token, b.String())
}
