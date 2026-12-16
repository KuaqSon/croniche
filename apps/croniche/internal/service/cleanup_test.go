package service

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
)

const day = 24 * time.Hour

func TestSettings(t *testing.T) {
	s := newTestService(t)
	got, err := s.GetSettings(ctx)
	if err != nil || got != (Settings{RetentionDays: 30, LogTotalMaxBytes: 1 << 30}) {
		t.Fatalf("defaults = %+v, %v", got, err)
	}
	for _, bad := range []Settings{
		{0, 1 << 30}, {3651, 1 << 30}, {30, 10<<20 - 1},
	} {
		var ve *ValidationError
		if err := s.UpdateSettings(ctx, actor, bad); !errors.As(err, &ve) {
			t.Fatalf("%+v: want ValidationError, got %v", bad, err)
		}
	}
	want := Settings{RetentionDays: 7, LogTotalMaxBytes: 20 << 20}
	if err := s.UpdateSettings(ctx, actor, want); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetSettings(ctx); got != want {
		t.Fatalf("got %+v", got)
	}
	if a := allAudit(t, s); strings.Count(a, "settings.update|") != 1 ||
		!strings.Contains(a, `"RetentionDays":30`) || !strings.Contains(a, `"RetentionDays":7`) {
		t.Fatalf("audit = %q", a)
	}
	if err := s.UpdateSettings(ctx, actor, want); err != nil { // unchanged
		t.Fatal(err)
	}
	if n := strings.Count(allAudit(t, s), "settings.update|"); n != 1 {
		t.Fatalf("unchanged update wrote audit: %d", n)
	}
}

// addRun inserts a run row, plus a sparse log file of size bytes when size > 0.
func addRun(t *testing.T, s *Service, jobID int64, status string, finished *time.Time, size int64) (id int64, path string) {
	t.Helper()
	var fin any
	if finished != nil {
		fin = ms(*finished)
	}
	res, err := s.db.Exec(`INSERT INTO runs(job_id,trigger,started_at,finished_at,status) VALUES(?,?,?,?,?)`,
		jobID, "manual", ms(s.now().Add(-100*day)), fin, status)
	if err != nil {
		t.Fatal(err)
	}
	id, _ = res.LastInsertId()
	if size > 0 {
		rel := logRel(jobID, id)
		path = filepath.Join(s.dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		f.Truncate(size)
		f.Close()
		mustExec(t, s, `UPDATE runs SET log_path=?,log_bytes=? WHERE id=?`, rel, size, id)
	}
	return id, path
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func rowCount(t *testing.T, s *Service, id int64) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM runs WHERE id=?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCleanupByAge(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	old, young := s.now().Add(-31*day), s.now().Add(-29*day)
	oldID, oldPath := addRun(t, s, j.ID, "success", &old, 10)
	youngID, youngPath := addRun(t, s, j.ID, "failed", &young, 10)
	skipID, _ := addRun(t, s, j.ID, "skipped", &old, 0)
	missID, _ := addRun(t, s, j.ID, "missed", &old, 0)
	runID, runPath := addRun(t, s, j.ID, "running", nil, 10) // started long ago, never finished

	if err := s.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{oldID, skipID, missID} {
		if rowCount(t, s, id) != 0 {
			t.Fatalf("run %d should be gone", id)
		}
	}
	if exists(oldPath) {
		t.Fatal("old log file kept")
	}
	if rowCount(t, s, youngID) != 1 || !exists(youngPath) || rowCount(t, s, runID) != 1 || !exists(runPath) {
		t.Fatal("recent or running run was removed")
	}
}

func TestCleanupByTotalSize(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	if err := s.UpdateSettings(ctx, actor, Settings{RetentionDays: 30, LogTotalMaxBytes: 10 << 20}); err != nil {
		t.Fatal(err)
	}
	var ids []int64
	var paths []string
	for i := 0; i < 3; i++ {
		fin := s.now().Add(-time.Duration(3-i) * time.Hour)
		id, p := addRun(t, s, j.ID, "success", &fin, 6<<20)
		ids, paths = append(ids, id), append(paths, p)
	}
	runID, runPath := addRun(t, s, j.ID, "running", nil, 6<<20)
	mustExec(t, s, `UPDATE runs SET log_bytes=0 WHERE id=?`, runID) // size is only recorded when a run ends

	if err := s.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if exists(paths[i]) {
			t.Fatalf("log %d kept", i)
		}
		var bytes int64
		if err := s.db.QueryRow(`SELECT log_bytes FROM runs WHERE id=?`, ids[i]).Scan(&bytes); err != nil || bytes != 0 {
			t.Fatalf("row %d: bytes=%d err=%v", i, bytes, err)
		}
		if _, err := s.OpenRunLog(ctx, ids[i]); !errors.Is(err, ErrLogGone) {
			t.Fatalf("OpenRunLog = %v", err)
		}
	}
	if !exists(paths[2]) || !exists(runPath) || rowCount(t, s, runID) != 1 {
		t.Fatal("newest or running log removed")
	}
}

func TestCleanupMissingFile(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	old := s.now().Add(-40 * day)
	id, p := addRun(t, s, j.ID, "success", &old, 10)
	os.Remove(p)
	if err := s.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if rowCount(t, s, id) != 0 {
		t.Fatal("row kept")
	}
}

func TestCleanupKeepsRowWhenFileCannotBeDeleted(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	old := s.now().Add(-40 * day)
	stuckID, stuck := addRun(t, s, j.ID, "success", &old, 10)
	os.Remove(stuck) // a non-empty directory cannot be removed
	os.MkdirAll(filepath.Join(stuck, "x"), 0o755)
	okID, okPath := addRun(t, s, j.ID, "success", &old, 10)

	if err := s.Cleanup(ctx); err == nil {
		t.Fatal("want the failure reported")
	}
	if rowCount(t, s, stuckID) != 1 {
		t.Fatal("row of undeletable file removed")
	}
	if rowCount(t, s, okID) != 0 || exists(okPath) {
		t.Fatal("other run not cleaned")
	}
}

func TestConcurrentSizeChecksDeleteOnlyWhatIsNeeded(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	if err := s.UpdateSettings(ctx, actor, Settings{RetentionDays: 30, LogTotalMaxBytes: 10 << 20}); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for i := 0; i < 3; i++ {
		fin := s.now().Add(-time.Duration(3-i) * time.Hour)
		_, p := addRun(t, s, j.ID, "success", &fin, 6<<20)
		paths = append(paths, p)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); s.trimLogs(ctx) }()
	}
	wg.Wait()
	if !exists(paths[2]) {
		t.Fatal("newest log removed: deleted more than needed")
	}
}

func TestSizeCheckRunsAfterRun(t *testing.T) {
	s := newTestService(t)
	j := mustJob(t, s, "j")
	if err := s.UpdateSettings(ctx, actor, Settings{RetentionDays: 30, LogTotalMaxBytes: 10 << 20}); err != nil {
		t.Fatal(err)
	}
	fin := s.now().Add(-time.Hour)
	_, oldPath := addRun(t, s, j.ID, "success", &fin, 11<<20)
	withRunner(s, func(_ context.Context, _ runner.Request, out io.Writer) (runner.Result, error) {
		out.Write([]byte("hi\n"))
		return runner.Result{}, nil
	})
	id, err := s.RunNow(ctx, actor, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	settle(s)
	if exists(oldPath) {
		t.Fatal("old log kept after run")
	}
	if rs := runsOf(t, s, j.ID); len(rs) != 2 || rs[0].ID != id || rs[0].Status != "success" {
		t.Fatalf("runs = %+v", rs)
	}
}
