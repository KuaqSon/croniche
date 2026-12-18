package service

import "testing"

func TestListAudit(t *testing.T) {
	s := newTestService(t)
	for _, n := range []string{"a", "b", "c"} {
		mustJob(t, s, n)
	}
	got, err := s.ListAudit(ctx, AuditFilter{}, 0, 0)
	if err != nil || len(got) != 3 || got[0].ID < got[2].ID || got[0].Action != "job.create" {
		t.Fatalf("all: %+v, %v", got, err)
	}
	if got[0].Before != "" || got[0].After == "" {
		t.Fatalf("before/after = %q/%q", got[0].Before, got[0].After)
	}
	if got, _ = s.ListAudit(ctx, AuditFilter{Target: "job:2"}, 0, 0); len(got) != 1 || got[0].Target != "job:2" {
		t.Fatalf("target: %+v", got)
	}
	if got, _ = s.ListAudit(ctx, AuditFilter{ActorType: "cli"}, 0, 0); len(got) != 0 {
		t.Fatalf("actor: %+v", got)
	}
	if got, _ = s.ListAudit(ctx, AuditFilter{ActorType: "user"}, 1, 1); len(got) != 1 || got[0].Target != "job:2" {
		t.Fatalf("page: %+v", got)
	}
}
