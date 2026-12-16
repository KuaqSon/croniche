package service

import (
	"database/sql"
	"encoding/json"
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
