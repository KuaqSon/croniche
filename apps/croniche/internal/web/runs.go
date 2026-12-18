package web

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/KuaqSon/croniche/apps/croniche/internal/schedule"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

// logTail is how much of a log the run page shows; the download has all of it.
const logTail = 256 << 10

type jobDetail struct {
	Job              service.Job
	EnvKeys          []string
	VarNames         []string
	Next             []string // in the job's own zone
	Runs             []service.Run
	Page             int
	HasPrev, HasNext bool
}

func (d jobDetail) Prev() int { return d.Page - 1 }
func (d jobDetail) More() int { return d.Page + 1 }

func (s *server) jobDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := formID(r, "id")
	if !ok {
		notFound(w)
		return
	}
	j, err := s.svc.GetJob(r.Context(), id)
	switch {
	case errors.Is(err, service.ErrNotFound):
		notFound(w)
		return
	case err != nil:
		fail(w, r, "get job", err)
		return
	}
	n := pageNum(r)
	runs, err := s.svc.ListRuns(r.Context(), id, pageSize+1, (n-1)*pageSize)
	if err != nil {
		fail(w, r, "list runs", err)
		return
	}
	d := jobDetail{Job: j, Page: n, HasPrev: n > 1, HasNext: len(runs) > pageSize, Runs: runs[:min(len(runs), pageSize)]}
	for k := range j.Env {
		d.EnvKeys = append(d.EnvKeys, k)
	}
	slices.Sort(d.EnvKeys)
	if len(j.VariableIDs) > 0 {
		vars, err := s.svc.ListVariables(r.Context())
		if err != nil {
			fail(w, r, "list variables", err)
			return
		}
		for _, v := range vars {
			if slices.Contains(j.VariableIDs, v.ID) {
				d.VarNames = append(d.VarNames, v.Name)
			}
		}
	}
	if loc, err := time.LoadLocation(j.Timezone); err == nil {
		if times, err := schedule.Next(j.Schedule, j.Timezone, s.now(), previewCount); err == nil {
			for _, t := range times {
				d.Next = append(d.Next, t.In(loc).Format("2006-01-02 15:04 MST"))
			}
		}
	}
	s.page(w, r, http.StatusOK, "job.html", j.Name, "jobs", d)
}

type runDetail struct {
	Run       service.Run
	JobName   string
	Log       string
	Truncated bool
	Gone      bool
}

// readTail returns at most the last logTail bytes of a log, cut at a line start.
func readTail(rd io.Reader) (text string, truncated bool, err error) {
	if sk, ok := rd.(io.Seeker); ok {
		size, err := sk.Seek(0, io.SeekEnd)
		if err != nil {
			return "", false, err
		}
		if truncated = size > logTail; truncated {
			size -= logTail
		} else {
			size = 0
		}
		if _, err := sk.Seek(size, io.SeekStart); err != nil {
			return "", false, err
		}
	}
	b, err := io.ReadAll(rd)
	if err != nil {
		return "", false, err
	}
	if len(b) > logTail { // a reader that cannot seek
		b, truncated = b[len(b)-logTail:], true
	}
	if truncated {
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return string(b), truncated, nil
}

func (s *server) runDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := formID(r, "id")
	if !ok {
		notFound(w)
		return
	}
	run, err := s.svc.GetRun(r.Context(), id)
	switch {
	case errors.Is(err, service.ErrNotFound):
		notFound(w)
		return
	case err != nil:
		fail(w, r, "get run", err)
		return
	}
	j, err := s.svc.GetJob(r.Context(), run.JobID)
	if err != nil {
		fail(w, r, "get job", err)
		return
	}
	d := runDetail{Run: run, JobName: j.Name}
	rd, err := s.svc.OpenRunLog(r.Context(), id)
	switch {
	case errors.Is(err, service.ErrLogGone):
		d.Gone = true
	case err != nil:
		fail(w, r, "open run log", err)
		return
	default:
		defer rd.Close()
		if d.Log, d.Truncated, err = readTail(rd); err != nil {
			fail(w, r, "read run log", err)
			return
		}
	}
	render(w, r, http.StatusOK, "run.html", page{Title: "Run " + strconv.FormatInt(id, 10), Nav: "jobs",
		User: userFrom(r.Context()), Data: d, Refresh: run.Status == "running"})
}

func (s *server) runLog(w http.ResponseWriter, r *http.Request) {
	id, ok := formID(r, "id")
	if !ok {
		notFound(w)
		return
	}
	rd, err := s.svc.OpenRunLog(r.Context(), id)
	switch {
	case errors.Is(err, service.ErrNotFound), errors.Is(err, service.ErrLogGone):
		notFound(w)
		return
	case err != nil:
		fail(w, r, "open run log", err)
		return
	}
	defer rd.Close()
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="run-%d.log"`, id))
	io.Copy(w, rd) // a failed copy is a client that went away
}
