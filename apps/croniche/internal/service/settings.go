package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

type Settings struct {
	RetentionDays    int
	LogTotalMaxBytes int64
}

const minLogTotalMax = 10 << 20

var defaultSettings = Settings{RetentionDays: 30, LogTotalMaxBytes: 1 << 30}

const (
	keyRetention = "retention_days"
	keyLogMax    = "log_total_max_bytes"
)

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// settingInt reads one stored integer; ok is false when the key is unset.
func settingInt(ctx context.Context, q queryer, key string) (v int64, ok bool, err error) {
	var raw []byte
	err = q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key=?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err == nil {
		v, err = strconv.ParseInt(string(raw), 10, 64)
	}
	if err != nil {
		return 0, false, fmt.Errorf("read setting %s: %w", key, err)
	}
	return v, true, nil
}

func loadSettings(ctx context.Context, q queryer) (Settings, error) {
	st := defaultSettings
	if v, ok, err := settingInt(ctx, q, keyRetention); err != nil {
		return st, err
	} else if ok {
		st.RetentionDays = int(v)
	}
	if v, ok, err := settingInt(ctx, q, keyLogMax); err != nil {
		return st, err
	} else if ok {
		st.LogTotalMaxBytes = v
	}
	return st, nil
}

func (s *Service) GetSettings(ctx context.Context) (Settings, error) {
	return loadSettings(ctx, s.db)
}

// UpdateSettings stores both settings and one audit entry; an unchanged update writes nothing.
func (s *Service) UpdateSettings(ctx context.Context, a Actor, in Settings) error {
	if in.RetentionDays < 1 || in.RetentionDays > 3650 {
		return invalid("retention_days", "must be between 1 and 3650")
	}
	if in.LogTotalMaxBytes < minLogTotalMax {
		return invalid("log_total_max_bytes", "must be at least 10 MiB")
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		before, err := loadSettings(ctx, tx)
		if err != nil || before == in {
			return err
		}
		for key, v := range map[string]int64{keyRetention: int64(in.RetentionDays), keyLogMax: in.LogTotalMaxBytes} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES(?,?)
				ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, []byte(strconv.FormatInt(v, 10))); err != nil {
				return err
			}
		}
		return s.audit(tx, a, "settings.update", "settings", before, in)
	})
}
