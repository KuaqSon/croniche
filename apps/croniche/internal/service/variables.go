package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxValueBytes  = 64 * 1024
	minSecretChars = 4
)

var variableName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

type VariableInput struct {
	Name, Kind, Description string
	Value                   *string // nil keeps the current value
}

type Variable struct {
	ID                   int64
	Name, Kind           string
	Description          string
	Value                string // always empty for secrets
	UsedBy               []int64
	CreatedAt, UpdatedAt time.Time
}

type varRow struct {
	Variable
	raw []byte // plain text, or ciphertext for secrets
}

func validateValue(kind, v string) error {
	if strings.ContainsRune(v, 0) {
		return invalid("value", "must not contain NUL bytes")
	}
	if !utf8.ValidString(v) {
		return invalid("value", notUTF8)
	}
	if len(v) > maxValueBytes {
		return invalid("value", "must be at most 64 KiB")
	}
	if kind == "secret" && len(strings.TrimSpace(v)) < minSecretChars {
		return invalid("value", "secret must be at least 4 characters")
	}
	return nil
}

func validateVariable(in VariableInput) error {
	if !variableName.MatchString(in.Name) {
		return invalid("name", "must match [A-Z_][A-Z0-9_]*")
	}
	if in.Kind != "plain" && in.Kind != "secret" {
		return invalid("kind", "must be plain or secret")
	}
	if !utf8.ValidString(in.Description) {
		return invalid("description", notUTF8)
	}
	return nil
}

func nameTaken(tx *sql.Tx, name string, exceptID int64) (bool, error) {
	var n int
	err := tx.QueryRow(`SELECT COUNT(*) FROM variables WHERE name=? AND id<>?`, name, exceptID).Scan(&n)
	return n > 0, err
}

func (r varRow) audit(withValue bool) map[string]any {
	m := map[string]any{"id": r.ID, "name": r.Name, "kind": r.Kind, "description": r.Description}
	if withValue {
		m["value"] = string(r.raw)
	}
	return m
}

func loadVariable(tx *sql.Tx, id int64) (varRow, error) {
	var r varRow
	var c, u int64
	err := tx.QueryRow(`SELECT id,name,kind,value,description,created_at,updated_at FROM variables WHERE id=?`, id).
		Scan(&r.ID, &r.Name, &r.Kind, &r.raw, &r.Description, &c, &u)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	r.CreatedAt, r.UpdatedAt = fromMS(c), fromMS(u)
	return r, err
}

func usedBy(tx *sql.Tx, id int64) ([]int64, error) {
	rows, err := tx.Query(`SELECT job_id FROM job_variables WHERE variable_id=? ORDER BY job_id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var j int64
		if err := rows.Scan(&j); err != nil {
			return nil, err
		}
		ids = append(ids, j)
	}
	return ids, rows.Err()
}

func (s *Service) CreateVariable(ctx context.Context, a Actor, in VariableInput) (Variable, error) {
	if err := validateVariable(in); err != nil {
		return Variable{}, err
	}
	if in.Value == nil {
		return Variable{}, invalid("value", "is required")
	}
	if err := validateValue(in.Kind, *in.Value); err != nil {
		return Variable{}, err
	}
	var out Variable
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if taken, err := nameTaken(tx, in.Name, 0); err != nil {
			return err
		} else if taken {
			return invalid("name", "already exists")
		}
		raw := []byte(*in.Value)
		if in.Kind == "secret" {
			raw = s.box.Seal(raw)
		}
		now := ms(s.now())
		res, err := tx.Exec(`INSERT INTO variables(name,kind,value,description,created_at,updated_at) VALUES(?,?,?,?,?,?)`,
			in.Name, in.Kind, raw, in.Description, now, now)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		r, err := loadVariable(tx, id)
		if err != nil {
			return err
		}
		if err := s.audit(tx, a, "variable.create", fmt.Sprintf("variable:%d", id), nil, r.audit(r.Kind == "plain")); err != nil {
			return err
		}
		out = s.public(r)
		return nil
	})
	return out, err
}

// public drops the stored bytes: plain values are shown, secrets never.
func (s *Service) public(r varRow) Variable {
	if r.Kind == "plain" {
		r.Value = string(r.raw)
	}
	return r.Variable
}

func (s *Service) UpdateVariable(ctx context.Context, a Actor, id int64, in VariableInput) (Variable, error) {
	if err := validateVariable(in); err != nil {
		return Variable{}, err
	}
	if in.Value != nil {
		if err := validateValue(in.Kind, *in.Value); err != nil {
			return Variable{}, err
		}
	}
	var out Variable
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		old, err := loadVariable(tx, id)
		if err != nil {
			return err
		}
		if taken, err := nameTaken(tx, in.Name, id); err != nil {
			return err
		} else if taken {
			return invalid("name", "already exists")
		}
		next := old
		next.Name, next.Kind, next.Description = in.Name, in.Kind, in.Description
		switch {
		case old.Kind == "plain" && in.Kind == "secret" &&
			(in.Value == nil || strings.TrimSpace(*in.Value) == strings.TrimSpace(string(old.raw))):
			// the audit log already holds the current value in clear text
			return invalid("value", "a new value is required when changing a plain variable to secret")
		case in.Value != nil && in.Kind == "secret":
			next.raw = s.box.Seal([]byte(*in.Value))
		case in.Value != nil:
			next.raw = []byte(*in.Value)
		case old.Kind == "secret" && in.Kind == "plain":
			return invalid("value", "a new value is required when changing a secret to plain")
		}
		now := ms(s.now())
		if _, err := tx.Exec(`UPDATE variables SET name=?,kind=?,value=?,description=?,updated_at=? WHERE id=?`,
			next.Name, next.Kind, next.raw, next.Description, now, id); err != nil {
			return err
		}
		next.UpdatedAt = fromMS(now)
		// Values are audited only when both sides are plain, so a secret never leaks, even mid-conversion.
		both := old.Kind == "plain" && next.Kind == "plain"
		after := next.audit(both)
		after["value_changed"] = in.Value != nil
		if err := s.audit(tx, a, "variable.update", fmt.Sprintf("variable:%d", id), old.audit(both), after); err != nil {
			return err
		}
		if next.UsedBy, err = usedBy(tx, id); err != nil {
			return err
		}
		out = s.public(next)
		return nil
	})
	return out, err
}

func (s *Service) DeleteVariable(ctx context.Context, a Actor, id int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		old, err := loadVariable(tx, id)
		if err != nil {
			return err
		}
		if jobs, err := usedBy(tx, id); err != nil {
			return err
		} else if len(jobs) > 0 {
			return ErrVariableInUse
		}
		if _, err := tx.Exec(`DELETE FROM variables WHERE id=?`, id); err != nil {
			return err
		}
		return s.audit(tx, a, "variable.delete", fmt.Sprintf("variable:%d", id), old.audit(old.Kind == "plain"), nil)
	})
}

func (s *Service) ListVariables(ctx context.Context) ([]Variable, error) {
	var out []Variable
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id FROM variables ORDER BY name`)
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			r, err := loadVariable(tx, id)
			if err != nil {
				return err
			}
			if r.UsedBy, err = usedBy(tx, id); err != nil {
				return err
			}
			out = append(out, s.public(r))
		}
		return nil
	})
	return out, err
}
