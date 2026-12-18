package web

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

type auditData struct {
	pager
	Rows          []auditRow
	Target, Actor string
}

// auditActors are the actor types the filter offers.
var auditActors = []string{"user", "cli", "token"}

type auditRow struct {
	service.AuditEntry
	Actor string // user, cli or token #N
	JobID int64  // set when the target is job:N
}

func newAuditRow(e service.AuditEntry, tokens map[int64]string) auditRow {
	r := auditRow{AuditEntry: e, Actor: e.ActorType}
	if e.ActorType == "token" {
		r.Actor = "token #" + strconv.FormatInt(e.ActorID, 10)
		if name, ok := tokens[e.ActorID]; ok {
			r.Actor = "token " + name + " (#" + strconv.FormatInt(e.ActorID, 10) + ")"
		}
	}
	if n, ok := strings.CutPrefix(e.Target, "job:"); ok {
		r.JobID, _ = strconv.ParseInt(n, 10, 64)
	}
	return r
}

func rowsOf(es []service.AuditEntry, tokens map[int64]string) []auditRow {
	out := make([]auditRow, min(len(es), pageSize))
	for i := range out {
		out[i] = newAuditRow(es[i], tokens)
	}
	return out
}

func (s *server) audit(w http.ResponseWriter, r *http.Request) {
	f := service.AuditFilter{Target: strings.TrimSpace(r.FormValue("target")), ActorType: r.FormValue("actor")}
	if !slices.Contains(auditActors, f.ActorType) {
		f.ActorType = ""
	}
	n := pageNum(r)
	rows, err := s.svc.ListAudit(r.Context(), f, pageSize+1, (n-1)*pageSize)
	if err != nil {
		fail(w, r, "list audit", err)
		return
	}
	tokens, err := s.changeNames(r)
	if err != nil {
		fail(w, r, "list tokens", err)
		return
	}
	q := url.Values{}
	if f.Target != "" {
		q.Set("target", f.Target)
	}
	if f.ActorType != "" {
		q.Set("actor", f.ActorType)
	}
	d := auditData{pager: newPager(n, len(rows), q), Rows: rowsOf(rows, tokens), Target: f.Target, Actor: f.ActorType}
	s.page(w, r, http.StatusOK, "audit.html", "Audit log", "audit", d)
}
