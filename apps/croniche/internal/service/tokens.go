package service

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"
)

// Token describes an API token. The secret itself is never stored.
type Token struct {
	ID                    int64
	Name, Scope           string
	CreatedAt             time.Time
	LastUsedAt, RevokedAt *time.Time
}

const (
	tokenPrefix   = "cnch_"
	maxTokenName  = 64
	lastUsedEvery = time.Minute
)

// scopeRank orders the scopes: write includes operate, which includes read.
var scopeRank = map[string]int{"read": 1, "operate": 2, "write": 3}

// ScopeAllows reports whether a token of scope have may do what need requires.
func ScopeAllows(have, need string) bool {
	return scopeRank[have] > 0 && scopeRank[have] >= scopeRank[need]
}

func tokenTarget(id int64) string { return fmt.Sprintf("token:%d", id) }

// CreateToken makes a token and returns its secret, which is shown once and never stored.
func (s *Service) CreateToken(ctx context.Context, a Actor, name, scope string) (Token, string, error) {
	name = strings.TrimSpace(name)
	if n := utf8.RuneCountInString(name); n < 1 || n > maxTokenName || !utf8.ValidString(name) {
		return Token{}, "", invalid("name", "must be 1 to 64 characters")
	}
	if scopeRank[scope] == 0 {
		return Token{}, "", invalid("scope", "must be read, operate or write")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return Token{}, "", err
	}
	secret := tokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	now := s.now()
	t := Token{Name: name, Scope: scope, CreatedAt: fromMS(ms(now))}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO api_tokens(name, token_hash, scope, created_at) VALUES(?,?,?,?)`,
			name, tokenHash(secret), scope, ms(now))
		if err != nil {
			return err
		}
		if t.ID, err = res.LastInsertId(); err != nil {
			return err
		}
		return s.audit(tx, a, "token.create", tokenTarget(t.ID), nil, map[string]any{"id": t.ID, "name": name, "scope": scope})
	})
	if err != nil {
		return Token{}, "", err
	}
	return t, secret, nil
}

func scanToken(sc interface{ Scan(...any) error }) (Token, error) {
	var t Token
	var created int64
	var used, revoked sql.NullInt64
	if err := sc.Scan(&t.ID, &t.Name, &t.Scope, &created, &used, &revoked); err != nil {
		return Token{}, err
	}
	t.CreatedAt = fromMS(created)
	if used.Valid {
		v := fromMS(used.Int64)
		t.LastUsedAt = &v
	}
	if revoked.Valid {
		v := fromMS(revoked.Int64)
		t.RevokedAt = &v
	}
	return t, nil
}

const tokenCols = `id, name, scope, created_at, last_used_at, revoked_at`

// ListTokens returns every token, revoked ones included, newest first.
func (s *Service) ListTokens(ctx context.Context) ([]Token, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+tokenCols+` FROM api_tokens ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeToken disables a token for good and rejects its pending changes.
// Revoking a revoked token does nothing.
func (s *Service) RevokeToken(ctx context.Context, a Actor, id int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var name, scope string
		var revoked sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT name, scope, revoked_at FROM api_tokens WHERE id=?`, id).Scan(&name, &scope, &revoked)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil || revoked.Valid {
			return err
		}
		now := ms(s.now())
		if _, err := tx.ExecContext(ctx, `UPDATE api_tokens SET revoked_at=? WHERE id=?`, now, id); err != nil {
			return err
		}
		if err := s.audit(tx, a, "token.revoke", tokenTarget(id), map[string]any{"id": id, "name": name, "scope": scope}, nil); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `UPDATE pending_changes SET status='rejected',reason='token revoked',reviewed_at=?
			WHERE proposed_by_token=? AND status='pending' RETURNING id`, now, id)
		if err != nil {
			return err
		}
		var changes []int64
		for rows.Next() {
			var c int64
			if err := rows.Scan(&c); err != nil {
				rows.Close()
				return err
			}
			changes = append(changes, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, c := range changes {
			if err := s.audit(tx, a, "change.reject", changeTarget(c), nil, map[string]any{"reason": "token revoked"}); err != nil {
				return err
			}
		}
		return nil
	})
}

// VerifyToken returns the live token for secret, or ErrNoSession. It records
// the use at most once a minute; failing to record it is logged, not fatal,
// because the token itself was verified.
func (s *Service) VerifyToken(ctx context.Context, secret string) (Token, error) {
	t, err := scanToken(s.db.QueryRowContext(ctx, `SELECT `+tokenCols+` FROM api_tokens WHERE token_hash=? AND revoked_at IS NULL`, tokenHash(secret)))
	if errors.Is(err, sql.ErrNoRows) {
		return Token{}, ErrNoSession
	}
	if err != nil {
		return Token{}, err
	}
	now := s.now()
	cutoff := now.Add(-lastUsedEvery)
	if t.LastUsedAt != nil && t.LastUsedAt.After(cutoff) {
		return t, nil
	}
	// the WHERE repeats the check for concurrent requests
	if _, err := s.db.ExecContext(ctx, `UPDATE api_tokens SET last_used_at=? WHERE id=? AND (last_used_at IS NULL OR last_used_at<=?)`,
		ms(now), t.ID, ms(cutoff)); err != nil && ctx.Err() == nil {
		slog.Error("record token use", "token", t.ID, "err", err)
	}
	return t, nil
}
