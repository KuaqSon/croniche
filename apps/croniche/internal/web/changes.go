package web

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/KuaqSon/croniche/apps/croniche/internal/runner"
	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

type changeRow struct {
	service.Change
	JobName  string // the job's name, or the proposed name for a create
	Proposer string
}

type changesData struct {
	pager
	Rows []changeRow
	All  bool
}

// diffRow is one field of a change: Current is what the job has now, Proposed what the agent wants.
type diffRow struct {
	Field             string
	Current, Proposed string
	Changed           bool
}

type changeData struct {
	Change           service.Change
	Proposer         string
	JobName          string
	JobGone          bool // an update or delete whose job no longer exists
	JobEdited        bool // the job was edited after the proposal
	ShowCur, ShowNew bool
	ShowSame         bool // label unchanged fields; meaningless when the job is gone
	Rows             []diffRow
	Added, Removed   []string // variable names
	Attached         []string // a delete's variables
	TagsAdded        []string
	TagsRemoved      []string
}

func (s *server) tokenNames(r *http.Request) (map[int64]string, error) {
	ts, err := s.svc.ListTokens(r.Context())
	if err != nil {
		return nil, err
	}
	m := make(map[int64]string, len(ts))
	for _, t := range ts {
		m[t.ID] = t.Name
	}
	return m, nil
}

func proposer(names map[int64]string, id int64) string {
	if n, ok := names[id]; ok {
		return n
	}
	return "token #" + strconv.FormatInt(id, 10)
}

func (s *server) changes(w http.ResponseWriter, r *http.Request) {
	all := r.FormValue("status") == "all"
	status, q := "pending", url.Values{}
	if all {
		status = ""
		q.Set("status", "all")
	}
	n := pageNum(r)
	cs, err := s.svc.ListChanges(r.Context(), status, pageSize+1, (n-1)*pageSize)
	if err != nil {
		fail(w, r, "list changes", err)
		return
	}
	names, err := s.tokenNames(r)
	if err != nil {
		fail(w, r, "list tokens", err)
		return
	}
	rows := make([]changeRow, min(len(cs), pageSize))
	for i := range rows {
		c := cs[i]
		rows[i] = changeRow{Change: c, JobName: c.Proposed.Name, Proposer: proposer(names, c.TokenID)}
		if c.JobID != nil {
			if j, err := s.svc.GetJob(r.Context(), *c.JobID); err == nil {
				rows[i].JobName = j.Name
			} else if !errors.Is(err, service.ErrNotFound) {
				fail(w, r, "get job", err)
				return
			} else if c.Action == "delete" {
				rows[i].JobName = "(deleted)"
			}
		}
	}
	s.page(w, r, http.StatusOK, "changes.html", "Approvals", "changes", changesData{newPager(n, len(cs), q), rows, all})
}

const (
	absent  = "—"
	jobGone = "job deleted"
)

func shown(v string) string {
	if v == "" {
		return "(empty)"
	}
	return v
}

// field is one job field for the diff. A kind-specific field (opt) is left
// out when both sides are empty, and an empty side shows as (empty).
type field struct {
	name, value string
	opt         bool
}

// fields lists the job fields in display order. The handler pairs the two
// sides by index, so the list has the same rows for every job.
func fields(in service.JobInput) []field {
	var h runner.HTTPSpec
	if in.HTTP != nil {
		h = *in.HTTP
	}
	expect := ""
	if in.HTTP != nil {
		expect = "2xx"
		if h.ExpectStatus != 0 {
			expect = strconv.Itoa(h.ExpectStatus)
		}
	}
	return []field{
		{"Name", in.Name, false}, {"Schedule", in.Schedule, false}, {"Timezone", in.Timezone, false},
		{"Type", cmp.Or(in.Kind, service.KindShell), false}, {"Command", in.Command, true}, {"Workdir", in.Workdir, false},
		{"Method", h.Method, true}, {"URL", h.URL, true}, {"Headers", formatHeaders(h.Headers), true},
		{"Body", h.Body, true}, {"Expected status", expect, true},
		{"Timeout (s)", strconv.Itoa(in.TimeoutSec), false}, {"Enabled", strconv.FormatBool(in.Enabled), false},
		{"Tags", strings.Join(in.Tags, " "), false}, {"Retries", strconv.Itoa(in.RetryMax), false},
		{"Retry delay (s)", strconv.Itoa(in.RetryBackoffSec), false},
	}
}

func (s *server) change(w http.ResponseWriter, r *http.Request) {
	id, ok := formID(r, "id")
	if !ok {
		notFound(w)
		return
	}
	c, err := s.svc.GetChange(r.Context(), id)
	if errors.Is(err, service.ErrNotFound) {
		notFound(w)
		return
	} else if err != nil {
		fail(w, r, "get change", err)
		return
	}
	names, err := s.tokenNames(r)
	if err != nil {
		fail(w, r, "list tokens", err)
		return
	}
	vars, err := s.svc.ListVariables(r.Context())
	if err != nil {
		fail(w, r, "list variables", err)
		return
	}
	vname := map[int64]string{}
	for _, v := range vars {
		vname[v.ID] = v.Name
	}
	varName := func(id int64) string {
		if n, ok := vname[id]; ok {
			return n
		}
		return fmt.Sprintf("#%d (deleted)", id)
	}
	d := changeData{Change: c, Proposer: proposer(names, c.TokenID), JobName: c.Proposed.Name,
		ShowCur: c.Action != "create", ShowNew: c.Action != "delete"}
	d.ShowSame = d.ShowCur && d.ShowNew
	var cur service.JobInput
	if c.JobID != nil && c.Action != "create" {
		j, err := s.svc.GetJob(r.Context(), *c.JobID)
		switch {
		case err == nil:
			cur, d.JobName = j.JobInput, j.Name
			d.JobEdited = c.BaseUpdatedAt != nil && c.Status == "pending" && j.UpdatedAt.UnixMilli() != c.BaseUpdatedAt.UnixMilli()
		case errors.Is(err, service.ErrNotFound):
			d.JobGone, d.ShowSame = true, false
		default:
			fail(w, r, "get job", err)
			return
		}
	}
	prop := c.Proposed
	if c.Action == "delete" {
		prop = cur
	}
	cf, pf := fields(cur), fields(prop)
	for i := range pf {
		row := diffRow{Field: pf[i].name, Current: cf[i].value, Proposed: pf[i].value}
		if pf[i].opt { // a create's current side is the zero job, so empty here
			if row.Current == "" && row.Proposed == "" {
				continue
			}
			row.Current, row.Proposed = shown(row.Current), shown(row.Proposed)
		}
		if c.Action == "create" {
			row.Current = ""
		}
		if d.JobGone {
			row.Current = jobGone
		}
		row.Changed = c.Action == "update" && !d.JobGone && row.Current != row.Proposed
		d.Rows = append(d.Rows, row)
	}
	if c.Action != "delete" {
		for _, t := range prop.Tags {
			if !slices.Contains(cur.Tags, t) {
				d.TagsAdded = append(d.TagsAdded, t)
			}
		}
		if c.Action == "update" {
			for _, t := range cur.Tags {
				if !slices.Contains(prop.Tags, t) {
					d.TagsRemoved = append(d.TagsRemoved, t)
				}
			}
		}
	}
	d.Rows = append(d.Rows, envRows(c.Action, d.JobGone, cur.Env, prop.Env)...)
	if c.Action == "update" || c.Action == "create" {
		for _, vid := range prop.VariableIDs {
			if !slices.Contains(cur.VariableIDs, vid) || c.Action == "create" {
				d.Added = append(d.Added, varName(vid))
			}
		}
		if c.Action == "update" {
			for _, vid := range cur.VariableIDs {
				if !slices.Contains(prop.VariableIDs, vid) {
					d.Removed = append(d.Removed, varName(vid))
				}
			}
		}
	} else {
		for _, vid := range cur.VariableIDs {
			d.Attached = append(d.Attached, varName(vid))
		}
	}
	s.page(w, r, http.StatusOK, "change.html", fmt.Sprintf("Change #%d", c.ID), "changes", d)
}

// envRows gives one row per key of either side; an unset side shows a dash.
func envRows(action string, gone bool, cur, prop map[string]string) []diffRow {
	keys := map[string]bool{}
	for k := range cur {
		keys[k] = true
	}
	for k := range prop {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	var out []diffRow
	for _, k := range sorted {
		cv, cok := cur[k]
		pv, pok := prop[k]
		row := diffRow{Field: "env " + k, Current: absent, Proposed: absent}
		if cok {
			row.Current = shown(cv)
		}
		if pok {
			row.Proposed = shown(pv)
		}
		if gone {
			row.Current = jobGone
		}
		row.Changed = action == "update" && !gone && (cok != pok || cv != pv)
		out = append(out, row)
	}
	return out
}

func (s *server) decide(approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := formID(r, "id")
		if !ok {
			notFound(w)
			return
		}
		var err error
		if approve {
			_, err = s.svc.ApproveChange(r.Context(), actor(r), id)
		} else {
			err = s.svc.RejectChange(r.Context(), actor(r), id)
		}
		switch {
		case err == nil, errors.Is(err, service.ErrChangeStale), errors.Is(err, service.ErrChangeRevoked):
			http.Redirect(w, r, fmt.Sprintf("/changes/%d", id), http.StatusSeeOther)
		case errors.Is(err, service.ErrNotFound):
			notFound(w)
		case errors.Is(err, service.ErrChangeClosed):
			http.Error(w, "This change is no longer pending.", http.StatusConflict)
		case errors.Is(err, service.ErrJobRunning):
			http.Error(w, "The job is running. Try again when it has finished.", http.StatusConflict)
		default:
			fail(w, r, "decide change", err)
		}
	}
}
