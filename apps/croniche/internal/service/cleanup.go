package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const cleanupBatch = 100

type logRow struct {
	id, finished, bytes int64
	path                string
}

// removeLog deletes a run's log file; a file that is already gone is fine.
func (s *Service) removeLog(rel string) error {
	if rel == "" {
		return nil
	}
	if err := os.Remove(filepath.Join(s.dir, rel)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Cleanup removes finished runs older than the retention period, then removes
// the oldest logs until the total is within the cap. It reports files it could
// not delete; their rows are kept.
func (s *Service) Cleanup(ctx context.Context) error {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	// A failure here must not stop the log cleanup, so it is joined in at the end.
	_, sessErr := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at<=?`, ms(s.now()))
	st, err := s.GetSettings(ctx)
	if err != nil {
		return errors.Join(sessErr, err)
	}
	cutoff := ms(s.now().Add(-time.Duration(st.RetentionDays) * 24 * time.Hour))
	return errors.Join(sessErr, s.deleteOld(ctx, cutoff), s.trim(ctx, st.LogTotalMaxBytes))
}

// trimLogs runs only the size check.
func (s *Service) trimLogs(ctx context.Context) error {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	st, err := s.GetSettings(ctx)
	if err != nil {
		return err
	}
	return s.trim(ctx, st.LogTotalMaxBytes)
}

// batch reads up to cleanupBatch rows and closes the cursor before returning,
// because the pool has a single connection.
func (s *Service) batch(ctx context.Context, q string, args ...any) ([]logRow, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []logRow
	for rows.Next() {
		var r logRow
		if err := rows.Scan(&r.id, &r.finished, &r.path, &r.bytes); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// deleteOld removes runs finished before cutoff, in id order. The cursor moves
// past rows whose file could not be deleted, so the loop always ends.
func (s *Service) deleteOld(ctx context.Context, cutoff int64) error {
	var errs []error
	for last := int64(0); ; {
		rows, err := s.batch(ctx, `SELECT id,finished_at,log_path,log_bytes FROM runs
			WHERE finished_at IS NOT NULL AND finished_at<? AND id>? ORDER BY id LIMIT ?`, cutoff, last, cleanupBatch)
		if err != nil || len(rows) == 0 {
			return errors.Join(append(errs, err)...)
		}
		for _, r := range rows {
			last = r.id
			if err := s.removeLog(r.path); err != nil {
				errs = append(errs, fmt.Errorf("run %d: %w", r.id, err))
				continue
			}
			if _, err := s.db.ExecContext(ctx, `DELETE FROM runs WHERE id=?`, r.id); err != nil {
				return errors.Join(append(errs, err)...)
			}
		}
	}
}

// trim removes the oldest finished runs' logs until SUM(log_bytes) is within max.
// The rows stay, with log_bytes 0. Callers hold cleanupMu.
func (s *Service) trim(ctx context.Context, max int64) error {
	var total int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(log_bytes),0) FROM runs`).Scan(&total); err != nil {
		return err
	}
	var errs []error
	for fin, last := int64(-1), int64(0); total > max; {
		rows, err := s.batch(ctx, `SELECT id,finished_at,log_path,log_bytes FROM runs
			WHERE finished_at IS NOT NULL AND log_bytes>0 AND (finished_at,id)>(?,?)
			ORDER BY finished_at,id LIMIT ?`, fin, last, cleanupBatch)
		if err != nil || len(rows) == 0 {
			return errors.Join(append(errs, err)...)
		}
		for _, r := range rows {
			if total <= max {
				break
			}
			fin, last = r.finished, r.id
			if err := s.removeLog(r.path); err != nil {
				errs = append(errs, fmt.Errorf("run %d: %w", r.id, err))
				continue
			}
			if _, err := s.db.ExecContext(ctx, `UPDATE runs SET log_bytes=0 WHERE id=?`, r.id); err != nil {
				return errors.Join(append(errs, err)...)
			}
			total -= r.bytes
		}
	}
	return errors.Join(errs...)
}
