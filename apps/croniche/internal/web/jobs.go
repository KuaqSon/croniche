package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
	"github.com/KuaqSon/croniche/apps/croniche/internal/schedule"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

const (
	pageSize        = 50
	maxPage         = 1_000_000 // keeps (page-1)*pageSize far from overflow
	maxJobFormBytes = 1 << 20   // the command alone may be 100 KiB
	previewCount    = 5
	defaultTimeout  = 3600
	defaultTimezone = "UTC"
)

// formID reads the {name} path value; anything but a positive integer is a 404.
func formID(r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	return id, err == nil && id > 0
}

// pageNum is the 1-based ?page value, 1 when missing or invalid.
func pageNum(r *http.Request) int {
	n, err := strconv.Atoi(r.FormValue("page"))
	if err != nil || n < 1 {
		return 1
	}
	return min(n, maxPage)
}

// formErr extracts a field error that should be shown beside the form.
func formErr(err error) (field, msg string, ok bool) {
	var ve *service.ValidationError
	if errors.As(err, &ve) {
		return ve.Field, ve.Message, true
	}
	return "", "", false
}

func notFound(w http.ResponseWriter) { http.Error(w, "Not Found", http.StatusNotFound) }

// parseForm reads a POST body, answering 413 or 400 itself when it cannot.
func parseForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxJobFormBytes)
	if err := r.ParseForm(); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, http.StatusText(http.StatusRequestEntityTooLarge), http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		}
		return false
	}
	return true
}

func actor(r *http.Request) service.Actor {
	return service.Actor{Type: "user", ID: userFrom(r.Context()).ID}
}

// parseEnv reads one KEY=VALUE per line, splitting at the first "=".
func parseEnv(s string) (map[string]string, error) {
	env := map[string]string{}
	for i, line := range strings.Split(s, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, &service.ValidationError{Field: "env", Message: fmt.Sprintf("line %d: expected KEY=VALUE", i+1)}
		}
		env[k] = v
	}
	return env, nil
}

// formatEnv is parseEnv's inverse, sorted by name.
func formatEnv(env map[string]string) string {
	lines := make([]string, 0, len(env))
	for k, v := range env {
		lines = append(lines, k+"="+v)
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// parseHeaders reads one "Name: value" per line, splitting at the first ":".
func parseHeaders(s string) (map[string]string, error) {
	h := map[string]string{}
	seen := map[string]bool{}
	for i, line := range strings.Split(s, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		k = strings.TrimSpace(k)
		if !ok {
			return nil, &service.ValidationError{Field: "headers", Message: fmt.Sprintf("line %d: expected Name: value", i+1)}
		}
		if seen[strings.ToLower(k)] {
			return nil, &service.ValidationError{Field: "headers", Message: fmt.Sprintf("line %d: %s is already set", i+1, k)}
		}
		seen[strings.ToLower(k)] = true
		h[k] = strings.TrimSpace(v)
	}
	return h, nil
}

// formatHeaders is parseHeaders' inverse, sorted by name.
func formatHeaders(h map[string]string) string {
	lines := make([]string, 0, len(h))
	for k, v := range h {
		lines = append(lines, k+": "+v)
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

type jobRow struct {
	service.Job
	Last *service.Run
	Next string // in the job's own zone; empty when disabled or unschedulable
}

type jobList struct {
	pager
	Rows     []jobRow
	Error    string
	Tag, Q   string   // the active filters
	Tags     []string // every tag in use
	Filtered bool
}

const maxSearchRunes = 100

// listFilter reads ?tag= and ?q=. The tag is lower-cased and dropped when it
// is not a valid tag; q is trimmed and capped.
func listFilter(r *http.Request) (tag, q string) {
	tag, ok := service.NormalizeTag(strings.TrimSpace(r.FormValue("tag")))
	if !ok {
		tag = ""
	}
	q = strings.TrimSpace(r.FormValue("q"))
	if rs := []rune(q); len(rs) > maxSearchRunes {
		q = strings.TrimSpace(string(rs[:maxSearchRunes]))
	}
	return tag, q
}

// pager is the state of a paged list. Query is the filter part of the page links, "" or "k=v&".
type pager struct {
	Page             int
	HasPrev, HasNext bool
	Query            string
}

func newPager(n, got int, query url.Values) pager {
	p := pager{Page: n, HasPrev: n > 1, HasNext: got > pageSize}
	if len(query) > 0 {
		p.Query = query.Encode() + "&"
	}
	return p
}

func (p pager) PrevURL() string { return "?" + p.Query + "page=" + strconv.Itoa(p.Page-1) }
func (p pager) NextURL() string { return "?" + p.Query + "page=" + strconv.Itoa(p.Page+1) }

func (s *server) nextRun(j service.Job) string {
	if !j.Enabled {
		return ""
	}
	loc, err := time.LoadLocation(j.Timezone)
	if err != nil {
		return ""
	}
	t, err := schedule.Next(j.Schedule, j.Timezone, s.now(), 1)
	if err != nil || len(t) == 0 {
		return ""
	}
	return t[0].In(loc).Format("2006-01-02 15:04 MST")
}

// listErrors are the banners a redirect to the list can ask for with ?error=.
var listErrors = map[string]string{
	"running":       "That job is already running.",
	"shutting-down": "Croniche is shutting down. Try again shortly.",
}

func (s *server) listPage(w http.ResponseWriter, r *http.Request, msg string) {
	n := pageNum(r)
	tag, q := listFilter(r)
	jobs, err := s.svc.ListJobs(r.Context(), service.JobFilter{Tag: tag, Query: q}, pageSize+1, (n-1)*pageSize)
	if err != nil {
		fail(w, r, "list jobs", err)
		return
	}
	keep := url.Values{}
	if tag != "" {
		keep.Set("tag", tag)
	}
	if q != "" {
		keep.Set("q", q)
	}
	l := jobList{pager: newPager(n, len(jobs), keep), Error: msg, Tag: tag, Q: q, Filtered: len(keep) > 0}
	if l.Tags, err = s.svc.ListTags(r.Context()); err != nil {
		fail(w, r, "list tags", err)
		return
	}
	jobs = jobs[:min(len(jobs), pageSize)]
	ids := make([]int64, len(jobs))
	for i, j := range jobs {
		ids[i] = j.ID
	}
	latest, err := s.svc.LatestRuns(r.Context(), ids)
	if err != nil {
		fail(w, r, "latest runs", err)
		return
	}
	for _, j := range jobs {
		row := jobRow{Job: j, Next: s.nextRun(j)}
		if run, ok := latest[j.ID]; ok {
			row.Last = &run
		}
		l.Rows = append(l.Rows, row)
	}
	s.page(w, r, http.StatusOK, "jobs.html", "Jobs", "jobs", l)
}

func (s *server) jobs(w http.ResponseWriter, r *http.Request) {
	s.listPage(w, r, listErrors[r.URL.Query().Get("error")])
}

type previewData struct {
	Times []time.Time
	Error string
}

func (s *server) preview(spec, tz string) previewData {
	spec, tz = strings.TrimSpace(spec), strings.TrimSpace(tz)
	if spec == "" {
		return previewData{}
	}
	if schedule.Validate("* * * * *", tz) != nil {
		return previewData{Error: "Not a valid time zone."}
	}
	t, err := schedule.Next(spec, tz, s.now(), previewCount)
	if err != nil {
		return previewData{Error: "Not a supported cron schedule."}
	}
	return previewData{Times: t}
}

func (s *server) schedulePreview(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	render(w, r, http.StatusOK, "schedule-preview", s.preview(q.Get("schedule"), q.Get("timezone")))
}

// fieldLabels name the form fields in error messages; env messages are whole sentences already.
var fieldLabels = map[string]string{
	"name": "Name", "schedule": "Schedule", "timezone": "Timezone", "command": "Command",
	"workdir": "Working directory", "timeout_sec": "Timeout", "variable_ids": "Variables",
	"tags": "Tags", "retry_max": "Retries", "retry_backoff_sec": "Retry delay",
	"kind": "Kind", "method": "Method", "url": "URL", "headers": "Headers", "body": "Body",
	"expect_status": "Expected status", "scope": "Scope", "value": "Value", "description": "Description",
}

type jobFormData struct {
	Heading, Action  string
	ID               int64
	Name, Schedule   string
	Timezone         string
	Kind             string // shell or http; empty is shell
	Command, Workdir string
	Method, URL      string
	Headers, Body    string
	Expect           string // blank means any 2xx
	Methods          []string
	Env, Timeout     string
	Retries, Backoff string
	Tags             string // as typed: commas and/or spaces
	Enabled          bool
	Selected         map[int64]bool
	Variables        []service.Variable
	Errors           map[string]string
	Preview          previewData
}

func (s *server) showForm(w http.ResponseWriter, r *http.Request, status int, d jobFormData) {
	vars, err := s.svc.ListVariables(r.Context())
	if err != nil {
		fail(w, r, "list variables", err)
		return
	}
	d.Variables, d.Methods = vars, service.HTTPMethods
	d.Preview = s.preview(d.Schedule, d.Timezone)
	s.page(w, r, status, "job_form.html", d.Heading, "jobs", d)
}

// formFromJob is the one place a stored job becomes form data; callers set the heading and action.
func formFromJob(j service.Job) jobFormData {
	d := jobFormData{ID: j.ID, Name: j.Name, Schedule: j.Schedule,
		Timezone: j.Timezone, Command: j.Command, Workdir: j.Workdir, Env: formatEnv(j.Env),
		Timeout: strconv.Itoa(j.TimeoutSec), Retries: strconv.Itoa(j.RetryMax), Backoff: strconv.Itoa(j.RetryBackoffSec),
		Tags: strings.Join(j.Tags, " "), Enabled: j.Enabled, Selected: map[int64]bool{}, Kind: j.Kind}
	if h := j.HTTP; h != nil {
		d.Method, d.URL, d.Headers, d.Body = h.Method, h.URL, formatHeaders(h.Headers), h.Body
		if h.ExpectStatus != 0 {
			d.Expect = strconv.Itoa(h.ExpectStatus)
		}
	}
	for _, v := range j.VariableIDs {
		d.Selected[v] = true
	}
	return d
}

// getJobForm loads the job named by id, answering 404 or 500 itself when it cannot.
func (s *server) getJobForm(w http.ResponseWriter, r *http.Request, id int64, ok bool) (jobFormData, bool) {
	if !ok {
		notFound(w)
		return jobFormData{}, false
	}
	j, err := s.svc.GetJob(r.Context(), id)
	switch {
	case errors.Is(err, service.ErrNotFound):
		notFound(w)
		return jobFormData{}, false
	case err != nil:
		fail(w, r, "get job", err)
		return jobFormData{}, false
	}
	return formFromJob(j), true
}

// newJob shows an empty form, or with ?from=<id> a copy of that job (disabled, name suffixed).
func (s *server) newJob(w http.ResponseWriter, r *http.Request) {
	d := jobFormData{Timezone: defaultTimezone, Timeout: strconv.Itoa(defaultTimeout), Retries: "0",
		Backoff: strconv.Itoa(service.DefaultRetryBackoffSec), Enabled: true}
	if from := r.URL.Query().Get("from"); from != "" {
		id, err := strconv.ParseInt(from, 10, 64)
		var ok bool
		if d, ok = s.getJobForm(w, r, id, err == nil && id > 0); !ok {
			return
		}
		d.ID, d.Name, d.Enabled = 0, d.Name+" (copy)", false
	}
	d.Heading, d.Action = "New job", "/jobs"
	s.showForm(w, r, http.StatusOK, d)
}

func (s *server) editJob(w http.ResponseWriter, r *http.Request) {
	id, ok := formID(r, "id")
	d, ok := s.getJobForm(w, r, id, ok)
	if !ok {
		return
	}
	d.Heading, d.Action = "Edit job", fmt.Sprintf("/jobs/%d", id)
	s.showForm(w, r, http.StatusOK, d)
}

// readJob turns the submitted form into a job; the form data keeps exactly what was typed.
func readJob(r *http.Request, d *jobFormData) (service.JobInput, error) {
	f := r.PostForm
	d.Name, d.Schedule, d.Timezone = f.Get("name"), f.Get("schedule"), f.Get("timezone")
	d.Command, d.Workdir, d.Env, d.Timeout = f.Get("command"), f.Get("workdir"), f.Get("env"), f.Get("timeout_sec")
	d.Retries, d.Backoff = f.Get("retry_max"), f.Get("retry_backoff_sec")
	d.Tags = f.Get("tags")
	d.Kind, d.Method, d.URL, d.Headers, d.Body, d.Expect = f.Get("kind"), f.Get("method"), f.Get("url"), f.Get("headers"), f.Get("body"), f.Get("expect_status")
	d.Enabled = f.Get("enabled") != ""
	d.Selected = map[int64]bool{}
	in := service.JobInput{Name: d.Name, Schedule: d.Schedule, Timezone: d.Timezone, Kind: d.Kind, Enabled: d.Enabled,
		Tags: strings.FieldsFunc(d.Tags, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })}
	// Both fieldsets are sent when JS is off; only the chosen kind's is read. No kind (an old form) is shell.
	if d.Kind != service.KindHTTP {
		in.Command, in.Workdir = d.Command, strings.TrimSpace(d.Workdir)
	}
	for _, v := range f["variable_id"] {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return in, &service.ValidationError{Field: "variable_ids", Message: "contain an invalid choice"}
		}
		d.Selected[id] = true
		in.VariableIDs = append(in.VariableIDs, id)
	}
	var err error
	if in.TimeoutSec, err = strconv.Atoi(strings.TrimSpace(d.Timeout)); err != nil {
		return in, &service.ValidationError{Field: "timeout_sec", Message: "must be a whole number"}
	}
	// a form from before retries existed has neither field
	if in.RetryMax, err = intOr(d.Retries, 0); err != nil {
		return in, &service.ValidationError{Field: "retry_max", Message: "must be a whole number"}
	}
	if in.RetryBackoffSec, err = intOr(d.Backoff, service.DefaultRetryBackoffSec); err != nil {
		return in, &service.ValidationError{Field: "retry_backoff_sec", Message: "must be a whole number"}
	}
	if d.Kind == service.KindHTTP {
		in.HTTP = &runner.HTTPSpec{Method: d.Method, URL: d.URL, Body: strings.ReplaceAll(d.Body, "\r\n", "\n")}
		if in.HTTP.ExpectStatus, err = intOr(d.Expect, 0); err != nil {
			return in, &service.ValidationError{Field: "expect_status", Message: "must be a whole number"}
		}
		if in.HTTP.Headers, err = parseHeaders(d.Headers); err != nil {
			return in, err
		}
	}
	in.Env, err = parseEnv(d.Env)
	return in, err
}

// intOr parses a whole number, or returns def for a blank field.
func intOr(s string, def int) (int, error) {
	if s = strings.TrimSpace(s); s == "" {
		return def, nil
	}
	return strconv.Atoi(s)
}

// saveJob handles create (id == 0) and update.
func (s *server) saveJob(w http.ResponseWriter, r *http.Request, id int64) {
	if !parseForm(w, r) {
		return
	}
	d := jobFormData{Heading: "New job", Action: "/jobs"}
	if id != 0 {
		d = jobFormData{Heading: "Edit job", Action: fmt.Sprintf("/jobs/%d", id), ID: id}
	}
	in, err := readJob(r, &d)
	if err == nil {
		var j service.Job
		if id == 0 {
			j, err = s.svc.CreateJob(r.Context(), actor(r), in)
		} else {
			j, err = s.svc.UpdateJob(r.Context(), actor(r), id, in)
		}
		if err == nil {
			http.Redirect(w, r, fmt.Sprintf("/jobs/%d", j.ID), http.StatusSeeOther)
			return
		}
	}
	switch field, msg, ok := formErr(err); {
	case ok:
		if label := fieldLabels[field]; label != "" {
			msg = label + " " + msg
		}
		d.Errors = map[string]string{field: msg}
		s.showForm(w, r, http.StatusUnprocessableEntity, d)
	case errors.Is(err, service.ErrNotFound):
		notFound(w)
	default:
		fail(w, r, "save job", err)
	}
}

func (s *server) createJob(w http.ResponseWriter, r *http.Request) { s.saveJob(w, r, 0) }

func (s *server) updateJob(w http.ResponseWriter, r *http.Request) {
	id, ok := formID(r, "id")
	if !ok {
		notFound(w)
		return
	}
	s.saveJob(w, r, id)
}

func (s *server) deleteJob(w http.ResponseWriter, r *http.Request) {
	id, ok := formID(r, "id")
	if !ok {
		notFound(w)
		return
	}
	switch err := s.svc.DeleteJob(r.Context(), actor(r), id); {
	case errors.Is(err, service.ErrNotFound):
		notFound(w)
	case err != nil:
		fail(w, r, "delete job", err)
	default:
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

// backToList returns to the list page the action came from.
// flag, when set, asks the list for an error banner.
func backToList(w http.ResponseWriter, r *http.Request, flag string) {
	q := url.Values{}
	if n := pageNum(r); n > 1 {
		q.Set("page", strconv.Itoa(n))
	}
	tag, text := listFilter(r)
	if tag != "" {
		q.Set("tag", tag)
	}
	if text != "" {
		q.Set("q", text)
	}
	if flag != "" {
		q.Set("error", flag)
	}
	to := "/"
	if len(q) > 0 {
		to += "?" + q.Encode()
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *server) setEnabled(w http.ResponseWriter, r *http.Request, ids []int64, enabled bool, backTo string) {
	switch err := s.svc.SetEnabled(r.Context(), actor(r), ids, enabled); {
	case errors.Is(err, service.ErrNotFound):
		notFound(w)
	case err != nil:
		fail(w, r, "set enabled", err)
	case backTo != "":
		http.Redirect(w, r, backTo, http.StatusSeeOther)
	default:
		backToList(w, r, "")
	}
}

func (s *server) toggle(enabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := formID(r, "id")
		if !ok {
			notFound(w)
			return
		}
		if !parseForm(w, r) {
			return
		}
		// The job page asks to come back to itself; any other value means the list.
		backTo := ""
		if r.PostForm.Get("return") == fmt.Sprintf("/jobs/%d", id) {
			backTo = r.PostForm.Get("return")
		}
		s.setEnabled(w, r, []int64{id}, enabled, backTo)
	}
}

func (s *server) bulk(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	var enabled bool
	switch r.PostForm.Get("action") {
	case "enable":
		enabled = true
	case "disable":
	default:
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	var ids []int64
	for _, v := range r.PostForm["id"] {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id < 1 {
			notFound(w)
			return
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		backToList(w, r, "")
		return
	}
	s.setEnabled(w, r, ids, enabled, "")
}

func (s *server) runNow(w http.ResponseWriter, r *http.Request) {
	id, ok := formID(r, "id")
	if !ok {
		notFound(w)
		return
	}
	if !parseForm(w, r) {
		return
	}
	runID, err := s.svc.RunNow(r.Context(), actor(r), id)
	switch {
	case err == nil:
		http.Redirect(w, r, fmt.Sprintf("/runs/%d", runID), http.StatusSeeOther)
	case errors.Is(err, service.ErrNotFound):
		notFound(w)
	case errors.Is(err, service.ErrJobRunning):
		backToList(w, r, "running")
	case errors.Is(err, service.ErrShuttingDown):
		backToList(w, r, "shutting-down")
	default:
		fail(w, r, "run now", err)
	}
}
