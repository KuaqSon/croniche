package web

import (
	"net/url"
	"strings"
	"testing"

	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

func TestAuditPage(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	e.do("POST", "/jobs", jobForm("first"), c)
	e.do("POST", "/jobs", jobForm("second"), c)
	e.do("POST", "/variables", varForm("REGION", "plain", "eu"), c)
	w := e.do("GET", "/audit", nil, c)
	b := w.Body.String()
	if w.Code != 200 || !strings.Contains(b, `href="/jobs/1"`) || !strings.Contains(b, `href="/jobs/2"`) || !strings.Contains(b, ">user<") {
		t.Fatalf("audit: %d %s", w.Code, b)
	}
	if strings.Index(b, "variable.create") > strings.Index(b, `href="/jobs/2"`) || strings.Index(b, `href="/jobs/2"`) > strings.Index(b, `href="/jobs/1"`) {
		t.Fatal("not newest first")
	}
	b = e.do("GET", "/audit?target=job:1", nil, c).Body.String()
	if !strings.Contains(b, `href="/jobs/1"`) || strings.Contains(b, `href="/jobs/2"`) || strings.Contains(b, "variable.create") {
		t.Fatalf("target filter: %s", b)
	}
	if b = e.do("GET", "/audit?actor=cli", nil, c).Body.String(); strings.Contains(b, `href="/jobs/1"`) || !strings.Contains(b, "user.create") || strings.Contains(b, "job.create") {
		t.Fatalf("actor filter: %s", b)
	}
}

func TestAuditPaging(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	for i := range 51 {
		if err := e.svc.UpdateSettings(t.Context(), service.Actor{Type: "user", ID: 1}, service.Settings{RetentionDays: 5 + i, LogTotalMaxBytes: 100 << 20}); err != nil {
			t.Fatal(err)
		}
	}
	b := e.do("GET", "/audit?target=settings", nil, c).Body.String()
	if !strings.Contains(b, "target=settings&amp;page=2") {
		t.Fatalf("no next link keeping the filter: %s", b)
	}
	b = e.do("GET", "/audit?target=settings&page=2", nil, c).Body.String()
	if strings.Count(b, "settings.update") != 1 || !strings.Contains(b, "page=1") {
		t.Fatalf("page 2: %d rows", strings.Count(b, "settings.update"))
	}
}

func TestAuditHidesNothingSecret(t *testing.T) {
	const secretVal = "s3cr3t-value"
	e := newEnv(t)
	c := withCookie(e.login())
	e.do("POST", "/variables", varForm("TOKEN", "secret", secretVal), c)
	e.do("POST", "/settings/telegram", url.Values{"chat_id": {"12345"}, "token": {testToken}}, c)
	b := e.do("GET", "/audit", nil, c).Body.String()
	if !strings.Contains(b, "variable.create") || !strings.Contains(b, "settings.telegram") {
		t.Fatalf("entries missing: %s", b)
	}
	if strings.Contains(b, secretVal) || strings.Contains(b, testToken) {
		t.Fatal("audit page leaks a secret")
	}
}
