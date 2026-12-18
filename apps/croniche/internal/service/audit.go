package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// audit records one action inside the caller's transaction, so the change and
// its audit entry commit or roll back together. before and after may be nil.
func (s *Service) audit(tx *sql.Tx, a Actor, action, target string, before, after any) error {
	enc := func(v any) (any, error) {
		if v == nil {
			return nil, nil
		}
		b, err := json.Marshal(v)
		return string(b), err
	}
	b, err := enc(before)
	if err != nil {
		return err
	}
	af, err := enc(after)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO audit_log(actor_type, actor_id, action, target, before, after, created_at)
		VALUES(?,?,?,?,?,?,?)`, a.Type, a.ID, action, target, b, af, ms(s.now()))
	return err
}

type AuditEntry struct {
	ID             int64
	ActorType      string
	ActorID        int64
	Action, Target string
	Before, After  string // raw JSON, empty when there is none
	CreatedAt      time.Time
}

// AuditFilter narrows ListAudit; an empty field matches everything.
type AuditFilter struct{ Target, ActorType string }

// ListAudit returns audit entries, newest first; limit <= 0 means no limit.
func (s *Service) ListAudit(ctx context.Context, f AuditFilter, limit, offset int) ([]AuditEntry, error) {
	if limit <= 0 {
		limit = -1
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,actor_type,actor_id,action,target,COALESCE(before,''),COALESCE(after,''),created_at
		FROM audit_log WHERE (?1='' OR target=?1) AND (?2='' OR actor_type=?2)
		ORDER BY id DESC LIMIT ?3 OFFSET ?4`, f.Target, f.ActorType, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		var at int64
		if err := rows.Scan(&e.ID, &e.ActorType, &e.ActorID, &e.Action, &e.Target, &e.Before, &e.After, &at); err != nil {
			return nil, err
		}
		e.CreatedAt = fromMS(at)
		out = append(out, e)
	}
	return out, rows.Err()
}
