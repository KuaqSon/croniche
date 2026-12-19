package mcpserver

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
	"github.com/KuaqSon/croniche/apps/croniche/internal/schedule"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

const (
	pageSize       = 50
	defaultLogTail = 64 << 10
	maxLogTail     = 256 << 10
)

// toolErr is a message meant for the agent.
type toolErr string

func (e toolErr) Error() string { return string(e) }

// shown passes on errors the agent can act on and hides the rest, which are logged.
func shown(ctx context.Context, tool string, err error) error {
	var te toolErr
	var ve *service.ValidationError
	switch {
	case err == nil, errors.As(err, &te), errors.As(err, &ve),
		errors.Is(err, service.ErrNotFound), errors.Is(err, service.ErrJobRunning),
		errors.Is(err, service.ErrShuttingDown), errors.Is(err, service.ErrLogGone),
		errors.Is(err, service.ErrChangeStale), errors.Is(err, service.ErrChangeClosed), errors.Is(err, service.ErrBaseStale),
		errors.Is(err, service.ErrRunFinished):
		return err
	}
	if ctx.Err() == nil {
		slog.Error("mcp tool", "tool", tool, "err", err)
	}
	return errors.New("internal error")
}

// add registers a tool on srv when scope reaches need. The handler checks the
// caller's scope again, so a tool on the wrong server still refuses.
func add[In, Out any](srv *mcp.Server, scope, need, name, desc string, h func(ctx context.Context, a service.Actor, in In) (Out, error)) {
	if !service.ScopeAllows(scope, need) {
		return
	}
	mcp.AddTool(srv, &mcp.Tool{Name: name, Description: desc}, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		id, have, ok := caller(ctx)
		if !ok || !service.ScopeAllows(have, need) {
			var zero Out
			return nil, zero, toolErr("insufficient scope")
		}
		out, err := h(ctx, service.Actor{Type: "token", ID: id}, in)
		return nil, out, shown(ctx, name, err)
	})
}

type idIn struct {
	ID int64 `json:"id" jsonschema:"job id"`
}

type listJobsIn struct {
	Enabled *bool  `json:"enabled,omitempty" jsonschema:"only enabled (true) or only disabled (false) jobs"`
	Tag     string `json:"tag,omitempty" jsonschema:"only jobs with this tag"`
	Query   string `json:"query,omitempty" jsonschema:"only jobs whose name or command contains this text, ignoring case"`
	Page    int    `json:"page,omitempty" jsonschema:"page number, from 1; 50 jobs a page"`
}

type runRef struct {
	ID        int64     `json:"id"`
	Status    string    `json:"status"`
	StartedAt time.Time `json:"started_at"`
}

type jobItem struct {
	ID       int64      `json:"id"`
	Name     string     `json:"name"`
	Schedule string     `json:"schedule"`
	Timezone string     `json:"timezone"`
	Enabled  bool       `json:"enabled"`
	Tags     []string   `json:"tags"`
	LastRun  *runRef    `json:"last_run,omitempty"`
	NextRun  *time.Time `json:"next_run,omitempty"`
}

type listJobsOut struct {
	Jobs    []jobItem `json:"jobs"`
	HasMore bool      `json:"has_more"`
}

type jobOut struct {
	ID              int64             `json:"id"`
	Name            string            `json:"name"`
	Schedule        string            `json:"schedule"`
	Timezone        string            `json:"timezone"`
	Kind            string            `json:"kind" jsonschema:"shell or http"`
	Command         string            `json:"command"`
	Workdir         string            `json:"workdir"`
	HTTP            *httpOut          `json:"http,omitempty" jsonschema:"the request of an http job"`
	Env             map[string]string `json:"env"`
	TimeoutSec      int               `json:"timeout_sec"`
	Enabled         bool              `json:"enabled"`
	Variables       []string          `json:"variables" jsonschema:"names of the variables the job gets; values are never shown"`
	RetryMax        int               `json:"retry_max" jsonschema:"extra attempts after a failed or timed-out run"`
	RetryBackoffSec int               `json:"retry_backoff_sec" jsonschema:"seconds before the first retry; doubles for each further one, at most 6 hours"`
	Tags            []string          `json:"tags"`
	UpdatedAt       time.Time         `json:"updated_at"`
}

type httpOut struct {
	Method       string            `json:"method"`
	URL          string            `json:"url"`
	Headers      map[string]string `json:"headers"`
	Body         string            `json:"body"`
	ExpectStatus int               `json:"expect_status"`
}

type listRunsIn struct {
	JobID int64 `json:"job_id"`
	Page  int   `json:"page,omitempty" jsonschema:"page number, from 1; 50 runs a page, newest first"`
}

type runItem struct {
	ID         int64      `json:"id"`
	Trigger    string     `json:"trigger"`
	Status     string     `json:"status"`
	Reason     string     `json:"reason"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

type listRunsOut struct {
	Runs    []runItem `json:"runs"`
	HasMore bool      `json:"has_more"`
}

type runLogIn struct {
	RunID    int64 `json:"run_id"`
	MaxBytes int   `json:"max_bytes,omitempty" jsonschema:"how much of the end of the log to return; default 65536, at most 262144"`
}

type runLogOut struct {
	Log       string `json:"log"`
	Truncated bool   `json:"truncated"`
}

type variableItem struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Description string `json:"description"`
}

type listVariablesOut struct {
	Variables []variableItem `json:"variables"`
}

type enabledOut struct {
	ID      int64 `json:"id"`
	Enabled bool  `json:"enabled"`
}

type runNowOut struct {
	RunID int64 `json:"run_id"`
}

type stopRunIn struct {
	RunID int64 `json:"run_id"`
}

type stopRunOut struct {
	RunID  int64  `json:"run_id"`
	Status string `json:"status"`
}

// addTools registers the tools a token of scope may use.
func addTools(srv *mcp.Server, scope string, d *deps) {
	add(srv, scope, "read", "list_jobs", "List jobs by name with their last run and next scheduled run.", d.listJobs)
	add(srv, scope, "read", "get_job", "Show one job. Variables are listed by name only.", d.getJob)
	add(srv, scope, "read", "list_runs", "List a job's runs, newest first.", d.listRuns)
	add(srv, scope, "read", "get_run_log", "Return the end of a run's log.", d.getRunLog)
	add(srv, scope, "read", "list_variables", "List variables: name, kind and description, never values.", d.listVariables)
	add(srv, scope, "operate", "enable_job", "Enable a job so it runs on schedule.", d.setEnabled(true))
	add(srv, scope, "operate", "disable_job", "Disable a job so it no longer runs on schedule.", d.setEnabled(false))
	add(srv, scope, "operate", "run_job_now", "Start a run of a job now, even when it is disabled.", d.runNow)
	add(srv, scope, "operate", "stop_run", "Stop a running run: its process gets SIGTERM, then SIGKILL after 5 seconds, and the run ends interrupted, which is not retried. Until the process has exited the run shows as \"stopping\" and the job starts no new run; status is \"stopping\" when it has not ended within 5 seconds.", d.stopRun)
	add(srv, scope, "write", "create_job", "Propose a new job, a shell command or an http request (kind http). It is created only after a user approves it in the Croniche UI. In http jobs ${NAME} in the url, headers and body is replaced by the job's variables and env; keep tokens in a secret variable, not literally in a header.", d.createJob)
	add(srv, scope, "write", "update_job", "Propose changes to a job; fields left out keep their current value (http replaces the whole request). Applied only after a user approves it. In http jobs ${NAME} is replaced by the job's variables and env; keep tokens in a secret variable, not literally in a header.", d.updateJob)
	add(srv, scope, "write", "delete_job", "Propose deleting a job. Applied only after a user approves it.", d.deleteJob)
	add(srv, scope, "write", "get_change", "Show the status of a change you proposed: pending, approved, rejected or stale.", d.getChange)
}

func pageOf(p int) int { return max(p, 1) }

func (d *deps) listJobs(ctx context.Context, _ service.Actor, in listJobsIn) (listJobsOut, error) {
	query := strings.TrimSpace(in.Query)
	if rs := []rune(query); len(rs) > 100 {
		query = string(rs[:100])
	}
	tag, ok := service.NormalizeTag(strings.TrimSpace(in.Tag))
	if tag != "" && !ok {
		return listJobsOut{}, &service.ValidationError{Field: "tag", Message: "must be " + service.TagRule}
	}
	// ponytail: pages in memory over the filtered jobs; SQL paging when job counts reach thousands
	all, err := d.svc.ListJobs(ctx, service.JobFilter{Tag: tag, Query: query, Enabled: in.Enabled}, 0, 0)
	if err != nil {
		return listJobsOut{}, err
	}
	from := min((pageOf(in.Page)-1)*pageSize, len(all))
	jobs := all[from:min(from+pageSize, len(all))]
	out := listJobsOut{Jobs: make([]jobItem, 0, len(jobs)), HasMore: from+pageSize < len(all)}
	ids := make([]int64, len(jobs))
	for i, j := range jobs {
		ids[i] = j.ID
	}
	latest, err := d.svc.LatestRuns(ctx, ids)
	if err != nil {
		return listJobsOut{}, err
	}
	now := d.now()
	for _, j := range jobs {
		it := jobItem{ID: j.ID, Name: j.Name, Schedule: j.Schedule, Timezone: j.Timezone, Enabled: j.Enabled, Tags: j.Tags}
		if r, ok := latest[j.ID]; ok {
			it.LastRun = &runRef{ID: r.ID, Status: r.Status, StartedAt: r.StartedAt}
		}
		if j.Enabled {
			if next, err := schedule.Next(j.Schedule, j.Timezone, now, 1); err == nil && len(next) == 1 {
				t := next[0].UTC()
				it.NextRun = &t
			}
		}
		out.Jobs = append(out.Jobs, it)
	}
	return out, nil
}

func (d *deps) getJob(ctx context.Context, _ service.Actor, in idIn) (jobOut, error) {
	j, err := d.svc.GetJob(ctx, in.ID)
	if err != nil {
		return jobOut{}, err
	}
	out := jobOut{ID: j.ID, Name: j.Name, Schedule: j.Schedule, Timezone: j.Timezone, Kind: j.Kind, Command: j.Command, Workdir: j.Workdir,
		Env: j.Env, TimeoutSec: j.TimeoutSec, Enabled: j.Enabled, Variables: []string{},
		RetryMax: j.RetryMax, RetryBackoffSec: j.RetryBackoffSec, Tags: j.Tags, UpdatedAt: j.UpdatedAt}
	if out.Kind == "" {
		out.Kind = service.KindShell
	}
	if h := j.HTTP; h != nil {
		out.HTTP = &httpOut{Method: h.Method, URL: h.URL, Headers: h.Headers, Body: h.Body, ExpectStatus: h.ExpectStatus}
	}
	if out.Env == nil {
		out.Env = map[string]string{}
	}
	if len(j.VariableIDs) > 0 {
		vars, err := d.svc.ListVariables(ctx)
		if err != nil {
			return jobOut{}, err
		}
		for _, v := range vars {
			if slices.Contains(j.VariableIDs, v.ID) {
				out.Variables = append(out.Variables, v.Name)
			}
		}
	}
	return out, nil
}

func (d *deps) listRuns(ctx context.Context, _ service.Actor, in listRunsIn) (listRunsOut, error) {
	if _, err := d.svc.GetJob(ctx, in.JobID); err != nil {
		return listRunsOut{}, err
	}
	runs, err := d.svc.ListRuns(ctx, in.JobID, pageSize+1, (pageOf(in.Page)-1)*pageSize)
	if err != nil {
		return listRunsOut{}, err
	}
	out := listRunsOut{Runs: make([]runItem, 0, len(runs)), HasMore: len(runs) > pageSize}
	for _, r := range runs[:min(len(runs), pageSize)] {
		out.Runs = append(out.Runs, runItem{ID: r.ID, Trigger: r.Trigger, Status: r.Status, Reason: r.Reason,
			ExitCode: r.ExitCode, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt})
	}
	return out, nil
}

func (d *deps) getRunLog(ctx context.Context, _ service.Actor, in runLogIn) (runLogOut, error) {
	n := in.MaxBytes
	if n <= 0 {
		n = defaultLogTail
	}
	log, truncated, err := d.svc.ReadRunLogTail(ctx, in.RunID, min(n, maxLogTail))
	return runLogOut{Log: log, Truncated: truncated}, err
}

func (d *deps) listVariables(ctx context.Context, _ service.Actor, _ struct{}) (listVariablesOut, error) {
	vars, err := d.svc.ListVariables(ctx)
	if err != nil {
		return listVariablesOut{}, err
	}
	out := listVariablesOut{Variables: make([]variableItem, 0, len(vars))}
	for _, v := range vars {
		out.Variables = append(out.Variables, variableItem{ID: v.ID, Name: v.Name, Kind: v.Kind, Description: v.Description})
	}
	return out, nil
}

func (d *deps) setEnabled(enabled bool) func(context.Context, service.Actor, idIn) (enabledOut, error) {
	return func(ctx context.Context, a service.Actor, in idIn) (enabledOut, error) {
		err := d.svc.SetEnabled(ctx, a, []int64{in.ID}, enabled)
		return enabledOut{ID: in.ID, Enabled: enabled}, err
	}
}

func (d *deps) runNow(ctx context.Context, a service.Actor, in idIn) (runNowOut, error) {
	if err := d.takeRun(a.ID); err != nil {
		return runNowOut{}, err
	}
	id, err := d.svc.RunNow(ctx, a, in.ID)
	return runNowOut{RunID: id}, err
}

func (d *deps) stopRun(ctx context.Context, a service.Actor, in stopRunIn) (stopRunOut, error) {
	switch err := d.svc.StopRun(ctx, a, in.RunID); {
	case errors.Is(err, service.ErrStopPending): // the run has not ended yet
		return stopRunOut{RunID: in.RunID, Status: "stopping"}, nil
	case err != nil:
		return stopRunOut{}, err
	}
	return stopRunOut{RunID: in.RunID, Status: "interrupted"}, nil
}

type createJobIn struct {
	Name            string            `json:"name"`
	Schedule        string            `json:"schedule" jsonschema:"5-field cron expression"`
	Timezone        string            `json:"timezone,omitempty" jsonschema:"IANA time zone; default UTC"`
	Kind            string            `json:"kind,omitempty" jsonschema:"shell (default) or http"`
	Command         string            `json:"command,omitempty" jsonschema:"the shell command; required when kind is shell"`
	HTTP            *httpIn           `json:"http,omitempty" jsonschema:"the request; required when kind is http"`
	Workdir         string            `json:"workdir,omitempty" jsonschema:"absolute path; shell jobs only"`
	Env             map[string]string `json:"env,omitempty"`
	TimeoutSec      int               `json:"timeout_sec,omitempty" jsonschema:"default 3600"`
	Enabled         *bool             `json:"enabled,omitempty" jsonschema:"default true"`
	Variables       []string          `json:"variables,omitempty" jsonschema:"names of variables the job gets"`
	RetryMax        int               `json:"retry_max,omitempty" jsonschema:"extra attempts after a failed or timed-out run, 0 to 10; default 0"`
	RetryBackoffSec int               `json:"retry_backoff_sec,omitempty" jsonschema:"seconds before the first retry, 1 to 3600, doubling for each further one; default 60"`
	Tags            []string          `json:"tags,omitempty" jsonschema:"up to 10 labels of a-z, 0-9, dot, underscore and dash; upper case becomes lower case"`
}

// httpIn is the request of an http job.
type httpIn struct {
	Method       string            `json:"method,omitempty" jsonschema:"GET (default), POST, PUT, PATCH, DELETE, HEAD or OPTIONS"`
	URL          string            `json:"url" jsonschema:"http or https URL; ${NAME} is replaced by the job's variable or env NAME"`
	Headers      map[string]string `json:"headers,omitempty" jsonschema:"request headers; values may use ${NAME}. Put tokens in a secret variable and write Bearer ${NAME}, not the token itself"`
	Body         string            `json:"body,omitempty" jsonschema:"request body; may use ${NAME}"`
	ExpectStatus int               `json:"expect_status,omitempty" jsonschema:"status code that counts as success; default any 2xx"`
}

func (h *httpIn) spec() *runner.HTTPSpec {
	if h == nil {
		return nil
	}
	return &runner.HTTPSpec{Method: h.Method, URL: h.URL, Headers: h.Headers, Body: h.Body, ExpectStatus: h.ExpectStatus}
}

// updateJobIn sends only what changes; nil means keep the current value.
type updateJobIn struct {
	ID              int64              `json:"id" jsonschema:"job id"`
	Name            *string            `json:"name,omitempty"`
	Schedule        *string            `json:"schedule,omitempty"`
	Timezone        *string            `json:"timezone,omitempty"`
	Kind            *string            `json:"kind,omitempty" jsonschema:"shell or http; switching to http needs http, to shell needs command"`
	Command         *string            `json:"command,omitempty"`
	HTTP            *httpIn            `json:"http,omitempty" jsonschema:"replaces the whole request of an http job"`
	Workdir         *string            `json:"workdir,omitempty"`
	Env             *map[string]string `json:"env,omitempty" jsonschema:"replaces all env values; {} clears"`
	TimeoutSec      *int               `json:"timeout_sec,omitempty"`
	Enabled         *bool              `json:"enabled,omitempty"`
	Variables       *[]string          `json:"variables,omitempty" jsonschema:"replaces the variable names; [] removes all"`
	RetryMax        *int               `json:"retry_max,omitempty" jsonschema:"0 to 10"`
	RetryBackoffSec *int               `json:"retry_backoff_sec,omitempty" jsonschema:"1 to 3600"`
	Tags            *[]string          `json:"tags,omitempty" jsonschema:"replaces all tags; [] removes all"`
}

type proposedOut struct {
	ChangeID int64  `json:"change_id"`
	Status   string `json:"status"`
	Message  string `json:"message"`
}

type changeOut struct {
	ID         int64      `json:"id"`
	Action     string     `json:"action"`
	JobID      *int64     `json:"job_id,omitempty"`
	Status     string     `json:"status"`
	Reason     string     `json:"reason"`
	CreatedAt  time.Time  `json:"created_at"`
	ReviewedAt *time.Time `json:"reviewed_at,omitempty"`
}

func proposed(c service.Change, err error) (proposedOut, error) {
	if err != nil {
		return proposedOut{}, err
	}
	return proposedOut{ChangeID: c.ID, Status: c.Status, Message: "Waiting for approval in the Croniche UI."}, nil
}

// variableIDs maps variable names to ids.
func (d *deps) variableIDs(ctx context.Context, names []string) ([]int64, error) {
	ids := []int64{}
	if len(names) == 0 {
		return ids, nil
	}
	vars, err := d.svc.ListVariables(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		i := slices.IndexFunc(vars, func(v service.Variable) bool { return v.Name == n })
		if i < 0 {
			return nil, toolErr("unknown variable " + n)
		}
		ids = append(ids, vars[i].ID)
	}
	return ids, nil
}

func (d *deps) createJob(ctx context.Context, a service.Actor, in createJobIn) (proposedOut, error) {
	ids, err := d.variableIDs(ctx, in.Variables)
	if err != nil {
		return proposedOut{}, err
	}
	job := service.JobInput{Name: in.Name, Schedule: in.Schedule, Timezone: in.Timezone, Kind: in.Kind, Command: in.Command, Workdir: in.Workdir, HTTP: in.HTTP.spec(),
		Env: in.Env, TimeoutSec: in.TimeoutSec, Enabled: in.Enabled == nil || *in.Enabled, VariableIDs: ids,
		RetryMax: in.RetryMax, RetryBackoffSec: in.RetryBackoffSec, Tags: in.Tags}
	if job.Kind == "" && job.HTTP != nil {
		job.Kind = service.KindHTTP
	}
	if job.Timezone == "" {
		job.Timezone = "UTC"
	}
	if job.TimeoutSec == 0 {
		job.TimeoutSec = 3600
	}
	if job.RetryBackoffSec == 0 {
		job.RetryBackoffSec = service.DefaultRetryBackoffSec
	}
	return proposed(d.svc.ProposeCreate(ctx, a, job))
}

func (d *deps) updateJob(ctx context.Context, a service.Actor, in updateJobIn) (proposedOut, error) {
	cur, err := d.svc.GetJob(ctx, in.ID)
	if err != nil {
		return proposedOut{}, err
	}
	job := cur.JobInput
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = *v
		}
	}
	set(&job.Name, in.Name)
	set(&job.Schedule, in.Schedule)
	set(&job.Timezone, in.Timezone)
	set(&job.Kind, in.Kind)
	set(&job.Command, in.Command)
	if in.HTTP != nil {
		job.HTTP = in.HTTP.spec()
		if in.Kind == nil {
			job.Kind = service.KindHTTP
		}
	}
	set(&job.Workdir, in.Workdir)
	if in.Env != nil {
		job.Env = *in.Env
	}
	if in.TimeoutSec != nil {
		job.TimeoutSec = *in.TimeoutSec
	}
	if in.RetryMax != nil {
		job.RetryMax = *in.RetryMax
	}
	if in.RetryBackoffSec != nil {
		job.RetryBackoffSec = *in.RetryBackoffSec
	}
	if in.Enabled != nil {
		job.Enabled = *in.Enabled
	}
	if in.Tags != nil {
		job.Tags = *in.Tags
	}
	if in.Variables != nil {
		if job.VariableIDs, err = d.variableIDs(ctx, *in.Variables); err != nil {
			return proposedOut{}, err
		}
	}
	return proposed(d.svc.ProposeUpdate(ctx, a, in.ID, cur.UpdatedAt, job))
}

func (d *deps) deleteJob(ctx context.Context, a service.Actor, in idIn) (proposedOut, error) {
	return proposed(d.svc.ProposeDelete(ctx, a, in.ID))
}

// getChange hides other tokens' changes as not found.
func (d *deps) getChange(ctx context.Context, a service.Actor, in idIn) (changeOut, error) {
	c, err := d.svc.GetChange(ctx, in.ID)
	if err == nil && c.TokenID != a.ID {
		err = service.ErrNotFound
	}
	if err != nil {
		return changeOut{}, err
	}
	return changeOut{ID: c.ID, Action: c.Action, JobID: c.JobID, Status: c.Status, Reason: c.Reason, CreatedAt: c.CreatedAt, ReviewedAt: c.ReviewedAt}, nil
}
