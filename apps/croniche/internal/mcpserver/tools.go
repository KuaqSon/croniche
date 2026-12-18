package mcpserver

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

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
		errors.Is(err, service.ErrShuttingDown), errors.Is(err, service.ErrLogGone):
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
	Enabled *bool `json:"enabled,omitempty" jsonschema:"only enabled (true) or only disabled (false) jobs"`
	Page    int   `json:"page,omitempty" jsonschema:"page number, from 1; 50 jobs a page"`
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
	LastRun  *runRef    `json:"last_run,omitempty"`
	NextRun  *time.Time `json:"next_run,omitempty"`
}

type listJobsOut struct {
	Jobs    []jobItem `json:"jobs"`
	HasMore bool      `json:"has_more"`
}

type jobOut struct {
	ID         int64             `json:"id"`
	Name       string            `json:"name"`
	Schedule   string            `json:"schedule"`
	Timezone   string            `json:"timezone"`
	Command    string            `json:"command"`
	Workdir    string            `json:"workdir"`
	Env        map[string]string `json:"env"`
	TimeoutSec int               `json:"timeout_sec"`
	Enabled    bool              `json:"enabled"`
	Variables  []string          `json:"variables" jsonschema:"names of the variables the job gets; values are never shown"`
	UpdatedAt  time.Time         `json:"updated_at"`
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
}

func pageOf(p int) int { return max(p, 1) }

func (d *deps) listJobs(ctx context.Context, _ service.Actor, in listJobsIn) (listJobsOut, error) {
	// ponytail: filters in memory over every job; a SQL filter when job counts reach thousands
	all, err := d.svc.ListJobs(ctx, 0, 0)
	if err != nil {
		return listJobsOut{}, err
	}
	if in.Enabled != nil {
		all = slices.DeleteFunc(all, func(j service.Job) bool { return j.Enabled != *in.Enabled })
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
		it := jobItem{ID: j.ID, Name: j.Name, Schedule: j.Schedule, Timezone: j.Timezone, Enabled: j.Enabled}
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
	out := jobOut{ID: j.ID, Name: j.Name, Schedule: j.Schedule, Timezone: j.Timezone, Command: j.Command, Workdir: j.Workdir,
		Env: j.Env, TimeoutSec: j.TimeoutSec, Enabled: j.Enabled, Variables: []string{}, UpdatedAt: j.UpdatedAt}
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
