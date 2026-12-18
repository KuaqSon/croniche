package web

import (
	"net/url"
	"strings"
	"testing"

	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

func varForm(name, kind, value string) url.Values {
	return url.Values{"name": {name}, "kind": {kind}, "value": {value}, "description": {"d-" + name}}
}

func TestVariableCRUD(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	if w := e.do("POST", "/variables", varForm("REGION", "plain", "eu-west-1"), c); w.Code != 303 || location(w) != "/variables" {
		t.Fatalf("create: %d %q %s", w.Code, location(w), w.Body)
	}
	w := e.do("GET", "/variables", nil, c)
	body := w.Body.String()
	for _, want := range []string{"REGION", "plain", "d-REGION"} {
		if w.Code != 200 || !strings.Contains(body, want) {
			t.Fatalf("list missing %q: %d %s", want, w.Code, body)
		}
	}
	if strings.Contains(body, "eu-west-1") {
		t.Fatal("list shows the value")
	}
	f := varForm("REGION", "plain", "eu-west-1")
	f.Set("description", "changed")
	if w = e.do("POST", "/variables/1", f, c); w.Code != 303 {
		t.Fatalf("update: %d %s", w.Code, w.Body)
	}
	vs, _ := e.svc.ListVariables(t.Context())
	if len(vs) != 1 || vs[0].Value != "eu-west-1" || vs[0].Description != "changed" {
		t.Fatalf("after update: %+v", vs)
	}
	if w = e.do("POST", "/variables/1/delete", nil, c); w.Code != 303 || location(w) != "/variables" {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if w = e.do("GET", "/variables/1/edit", nil, c); w.Code != 404 {
		t.Fatalf("edit after delete: %d", w.Code)
	}
}

func TestSecretNeverRendered(t *testing.T) {
	const secret = "s3cr3t-value"
	e := newEnv(t)
	c := withCookie(e.login())
	if w := e.do("POST", "/variables", varForm("TOKEN", "secret", secret), c); w.Code != 303 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	for _, r := range []struct{ method, path string }{{"GET", "/variables"}, {"GET", "/variables/1/edit"}} {
		if w := e.do(r.method, r.path, nil, c); w.Code != 200 || strings.Contains(w.Body.String(), secret) {
			t.Fatalf("%s %s: %d leaked or failed", r.method, r.path, w.Code)
		}
	}
	w := e.do("POST", "/variables/1", varForm("bad name", "secret", secret), c)
	if w.Code != 422 || strings.Contains(w.Body.String(), secret) {
		t.Fatalf("update error: %d leaked or wrong status", w.Code)
	}
	w = e.do("POST", "/variables", varForm("bad name", "secret", secret+"2"), c)
	if w.Code != 422 || strings.Contains(w.Body.String(), secret) {
		t.Fatalf("create error: %d leaked or wrong status", w.Code)
	}
}

func TestPlainValueShownOnEdit(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	e.do("POST", "/variables", varForm("REGION", "plain", "eu-west-1"), c)
	if w := e.do("GET", "/variables/1/edit", nil, c); !strings.Contains(w.Body.String(), ">\neu-west-1</textarea>") {
		t.Fatalf("edit page: %s", w.Body)
	}
	// a rejected plain form keeps what was typed
	w := e.do("POST", "/variables", varForm("bad name", "plain", "typed-back"), c)
	if w.Code != 422 || !strings.Contains(w.Body.String(), ">\ntyped-back</textarea>") || !strings.Contains(w.Body.String(), "Name must match") {
		t.Fatalf("422: %d %s", w.Code, w.Body)
	}
}

func TestVariableKindChangeNeedsValue(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	e.do("POST", "/variables", varForm("REGION", "plain", "eu-west-1"), c)
	e.do("POST", "/variables", varForm("TOKEN", "secret", "s3cr3t-value"), c)
	if w := e.do("POST", "/variables/1", varForm("REGION", "secret", "eu-west-1"), c); w.Code != 422 || !strings.Contains(w.Body.String(), "new value is required") {
		t.Fatalf("plain to secret: %d %s", w.Code, w.Body)
	}
	if w := e.do("POST", "/variables/2", varForm("TOKEN", "plain", ""), c); w.Code != 422 || !strings.Contains(w.Body.String(), "new value is required") {
		t.Fatalf("secret to plain: %d %s", w.Code, w.Body)
	}
}

func TestVariableCRLF(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	e.do("POST", "/variables", varForm("MULTI", "plain", "a\r\nb"), c)
	if vs, _ := e.svc.ListVariables(t.Context()); len(vs) != 1 || vs[0].Value != "a\nb" {
		t.Fatalf("stored: %+v", vs)
	}
	e.do("POST", "/variables/1", varForm("MULTI", "plain", "c\r\nd"), c)
	if vs, _ := e.svc.ListVariables(t.Context()); vs[0].Value != "c\nd" {
		t.Fatalf("updated: %+v", vs)
	}
}

func TestVariableInUse(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	v, err := e.svc.CreateVariable(t.Context(), user1, service.VariableInput{Name: "REGION", Kind: "plain", Value: new(string)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.svc.CreateJob(t.Context(), user1, service.JobInput{Name: "backup", Schedule: "0 12 * * *", Timezone: "UTC",
		Command: "true", TimeoutSec: 60, Enabled: true, VariableIDs: []int64{v.ID}, RetryBackoffSec: 60}); err != nil {
		t.Fatal(err)
	}
	if w := e.do("GET", "/variables", nil, c); !strings.Contains(w.Body.String(), `href="/jobs/1"`) || !strings.Contains(w.Body.String(), "backup") {
		t.Fatalf("list: %s", w.Body)
	}
	w := e.do("POST", "/variables/1/delete", nil, c)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "backup") || !strings.Contains(w.Body.String(), "used by") {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if vs, _ := e.svc.ListVariables(t.Context()); len(vs) != 1 {
		t.Fatal("variable was deleted")
	}
}

func TestVariableEmptyValueOnUpdate(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	e.do("POST", "/variables", varForm("REGION", "plain", "eu-west-1"), c)
	e.do("POST", "/variables", varForm("TOKEN", "secret", "s3cr3t-value"), c)
	if w := e.do("POST", "/variables/1", varForm("REGION", "plain", ""), c); w.Code != 303 {
		t.Fatalf("plain clear: %d %s", w.Code, w.Body)
	}
	if vs, _ := e.svc.ListVariables(t.Context()); vs[0].Value != "" {
		t.Fatalf("plain value not cleared: %+v", vs[0])
	}
	if w := e.do("POST", "/variables/2", varForm("TOKEN", "secret", ""), c); w.Code != 303 {
		t.Fatalf("secret keep: %d %s", w.Code, w.Body)
	}
	if w := e.do("POST", "/variables/2", varForm("TOKEN", "plain", ""), c); w.Code != 422 {
		t.Fatalf("secret to plain empty: %d", w.Code)
	}
	if w := e.do("POST", "/variables/1", varForm("REGION", "secret", ""), c); w.Code != 422 {
		t.Fatalf("plain to secret empty: %d", w.Code)
	}
}

func TestTextareaLeadingNewlineKept(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	e.do("POST", "/variables", varForm("NL", "plain", "\nx"), c)
	if w := e.do("GET", "/variables/1/edit", nil, c); !strings.Contains(w.Body.String(), ">\n\nx</textarea>") {
		t.Fatalf("edit page: %s", w.Body)
	}
}

func TestPlainClearedValueStaysClearedOn422(t *testing.T) {
	e := newEnv(t)
	c := withCookie(e.login())
	e.do("POST", "/variables", varForm("REGION", "plain", "eu-west-1"), c)
	w := e.do("POST", "/variables/1", varForm("bad name", "plain", ""), c)
	if w.Code != 422 || strings.Contains(w.Body.String(), "eu-west-1") {
		t.Fatalf("422: %d %s", w.Code, w.Body)
	}
}
