package web

import (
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
	Job      service.Job
	EnvKeys  []string
	VarNames []string
	Next     []string // in the job's own zone
	Runs     []service.Run
	pager
}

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
	d := jobDetail{Job: j, pager: newPager(n, len(runs), nil), Runs: runs[:min(len(runs), pageSize)]}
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
	Attempts  int // the most attempts the run's job allows now, at least the run's own
	Log       string
	Truncated bool
	Gone      bool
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
	switch {
	case errors.Is(err, service.ErrNotFound): // deleted since GetRun
		notFound(w)
		return
	case err != nil:
		fail(w, r, "get job", err)
		return
	}
	d := runDetail{Run: run, JobName: j.Name, Attempts: max(j.RetryMax+1, run.Attempt)}
	d.Log, d.Truncated, err = s.svc.ReadRunLogTail(r.Context(), id, logTail)
	switch {
	case errors.Is(err, service.ErrLogGone):
		d.Gone = true
	case errors.Is(err, service.ErrNotFound): // deleted since GetRun
		notFound(w)
		return
	case err != nil:
		fail(w, r, "read run log", err)
		return
	}
	n, err := s.svc.CountPendingChanges(r.Context())
	if err != nil {
		fail(w, r, "count changes", err)
		return
	}
	render(w, r, http.StatusOK, "run.html", page{Title: "Run " + strconv.FormatInt(id, 10), Nav: "jobs",
		User: userFrom(r.Context()), Data: d, Refresh: run.Status == "running" || run.Status == "stopping", PendingCount: n})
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

// stopRun stops a run in flight and returns to its page, which shows the
// outcome; a run that already ended is shown as it is.
func (s *server) stopRun(w http.ResponseWriter, r *http.Request) {
	id, ok := formID(r, "id")
	if !ok {
		notFound(w)
		return
	}
	if !parseForm(w, r) {
		return
	}
	switch err := s.svc.StopRun(r.Context(), actor(r), id); {
	case err == nil, errors.Is(err, service.ErrRunFinished), errors.Is(err, service.ErrStopPending):
		http.Redirect(w, r, fmt.Sprintf("/runs/%d", id), http.StatusSeeOther)
	case errors.Is(err, service.ErrNotFound):
		notFound(w)
	default:
		fail(w, r, "stop run", err)
	}
}
