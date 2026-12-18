package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"regexp"
	"runtime/debug"
	"time"
)

type User struct {
	ID       int64
	Username string
}

var (
	ErrBadLogin  = errors.New("wrong username or password")
	ErrNoSession = errors.New("no valid session")
	ErrBusy      = errors.New("too many logins in progress")
)

const (
	sessionTTL    = 7 * 24 * time.Hour
	hashWait      = 5 * time.Second
	minPasswordLn = 12
	maxPasswordLn = 1024
	adminTarget   = "user:1"
)

var usernameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// dummyHash has the current parameters. Login verifies against it when the
// username is wrong, so a wrong username costs the same as a wrong password.
const dummyHash = "$argon2id$v=19$m=19456,t=2,p=1$5p2DMTCfMbVfRa/RNQmPQw$e0+iE/yfkDKV9pXybgClq3YPMMIlivdMQApM6Hlyq0g"

var (
	cliActor   = Actor{Type: "cli", ID: 0}
	adminActor = Actor{Type: "user", ID: 1}
)

// acquireHash waits for the single hash slot, so concurrent logins never hold
// more than one argon2 buffer in memory.
func (s *Service) acquireHash(ctx context.Context) error {
	t := time.NewTimer(hashWait)
	defer t.Stop()
	select {
	case s.hashSlot <- struct{}{}:
		return nil
	case <-t.C:
	case <-ctx.Done():
	}
	return ErrBusy
}

// releaseHash frees the slot. The hash buffer is 19 MiB, and without a forced
// collection the runtime keeps several of them after consecutive logins.
func (s *Service) releaseHash() {
	debug.FreeOSMemory()
	<-s.hashSlot
}

func validPassword(pw string) bool {
	if len(pw) < minPasswordLn || len(pw) > maxPasswordLn {
		return false
	}
	for i := 0; i < len(pw); i++ {
		if pw[i] < 0x20 || pw[i] > 0x7e {
			return false
		}
	}
	return true
}

// ValidateUsername applies the rule SetAdmin enforces, for callers that check before asking for a password.
func ValidateUsername(username string) error {
	if !usernameRE.MatchString(username) {
		return invalid("username", "use 1 to 64 letters, digits, dots, dashes or underscores")
	}
	return nil
}

// SetAdmin creates the one account, or resets its username and password and
// ends every session. created reports which of the two happened.
func (s *Service) SetAdmin(ctx context.Context, username, password string) (created bool, err error) {
	if err := ValidateUsername(username); err != nil {
		return false, err
	}
	if !validPassword(password) {
		return false, invalid("password", "use 12 to 1024 printable ASCII characters")
	}
	if err := s.acquireHash(ctx); err != nil {
		return false, err
	}
	hash, err := hashPassword(password)
	s.releaseHash()
	if err != nil {
		return false, err
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		var old string
		switch err := tx.QueryRowContext(ctx, `SELECT username FROM users WHERE id=1`).Scan(&old); {
		case errors.Is(err, sql.ErrNoRows):
			created = true
		case err != nil:
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO users(id, username, password_hash, created_at) VALUES(1,?,?,?)
			ON CONFLICT(id) DO UPDATE SET username=excluded.username, password_hash=excluded.password_hash`,
			username, hash, ms(s.now())); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions`); err != nil {
			return err
		}
		if created {
			return s.audit(tx, cliActor, "user.create", adminTarget, nil, map[string]any{"username": username})
		}
		// The flag shows a reset even when the username is unchanged.
		return s.audit(tx, cliActor, "user.update", adminTarget, map[string]string{"username": old},
			map[string]any{"username": username, "password_changed": true})
	})
	return created && err == nil, err
}

func (s *Service) HasAdmin(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n > 0, err
}

func tokenHash(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// Login checks the credentials and starts a session. Every failure to match
// returns ErrBadLogin and writes nothing.
func (s *Service) Login(ctx context.Context, username, password string) (token string, expires time.Time, err error) {
	if len(password) > maxPasswordLn {
		return "", time.Time{}, ErrBadLogin
	}
	if err := s.acquireHash(ctx); err != nil {
		return "", time.Time{}, err
	}
	var name, stored string
	err = s.db.QueryRowContext(ctx, `SELECT username, password_hash FROM users WHERE id=1`).Scan(&name, &stored)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.releaseHash()
		return "", time.Time{}, err
	}
	match := found && name == username
	hash := dummyHash
	if match {
		hash = stored
	}
	ok, err := verifyPassword(hash, password)
	s.releaseHash()
	if err != nil {
		return "", time.Time{}, err
	}
	if !ok || !match {
		return "", time.Time{}, ErrBadLogin
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, err
	}
	token = base64.RawURLEncoding.EncodeToString(raw)
	expires = s.now().Add(sessionTTL).UTC()
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		// The password may have been reset while this login was hashing.
		res, err := tx.ExecContext(ctx, `INSERT INTO sessions(token_hash, user_id, expires_at)
			SELECT ?, id, ? FROM users WHERE id=1 AND password_hash=?`, tokenHash(token), ms(expires), stored)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrBadLogin
		}
		return s.audit(tx, adminActor, "user.login", adminTarget, nil, nil)
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return token, expires, nil
}

// Authenticate returns the user a live session belongs to, or ErrNoSession.
// Database errors are returned as they are.
func (s *Service) Authenticate(ctx context.Context, token string) (User, error) {
	var u User
	err := s.db.QueryRowContext(ctx, `SELECT u.id, u.username FROM sessions x JOIN users u ON u.id=x.user_id
		WHERE x.token_hash=? AND x.expires_at>?`, tokenHash(token), ms(s.now())).Scan(&u.ID, &u.Username)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNoSession
	}
	return u, err
}

// Logout ends a session. An unknown token is not an error.
func (s *Service) Logout(ctx context.Context, token string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash=?`, tokenHash(token))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		return s.audit(tx, adminActor, "user.logout", adminTarget, nil, nil)
	})
}

// ChangePassword replaces the password after checking the current one, and
// ends every session except keepToken. ErrBadLogin means the current password is wrong.
func (s *Service) ChangePassword(ctx context.Context, keepToken, current, next string) error {
	if !validPassword(next) {
		return invalid("password", "must be 12 to 1024 printable ASCII characters")
	}
	if len(current) > maxPasswordLn {
		return ErrBadLogin
	}
	if err := s.acquireHash(ctx); err != nil {
		return err
	}
	var stored, hash string
	ok := false
	err := s.db.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id=1`).Scan(&stored)
	if err == nil {
		if ok, err = verifyPassword(stored, current); err == nil && ok {
			hash, err = hashPassword(next)
		}
	}
	s.releaseHash()
	if err != nil {
		return err
	}
	if !ok {
		return ErrBadLogin
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		// The password may have been reset while this call was hashing.
		res, err := tx.ExecContext(ctx, `UPDATE users SET password_hash=? WHERE id=1 AND password_hash=?`, hash, stored)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrBadLogin
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash<>?`, tokenHash(keepToken)); err != nil {
			return err
		}
		return s.audit(tx, adminActor, "user.password_change", adminTarget, nil, map[string]bool{"password_changed": true})
	})
}
