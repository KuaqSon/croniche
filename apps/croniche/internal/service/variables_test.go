package service

import (
	"errors"
	"strings"
	"testing"
)

func TestVariableValidation(t *testing.T) {
	s := newTestService(t)
	if _, err := s.CreateVariable(ctx, actor, VariableInput{Name: "_A1", Kind: "plain", Value: str("x")}); err != nil {
		t.Fatalf("_A1 should be accepted: %v", err)
	}
	cases := []struct {
		name  string
		in    VariableInput
		field string
	}{
		{"lower", VariableInput{Name: "lower", Kind: "plain", Value: str("x")}, "name"},
		{"digit first", VariableInput{Name: "1A", Kind: "plain", Value: str("x")}, "name"},
		{"dash", VariableInput{Name: "A-B", Kind: "plain", Value: str("x")}, "name"},
		{"duplicate", VariableInput{Name: "_A1", Kind: "plain", Value: str("x")}, "name"},
		{"bad kind", VariableInput{Name: "B", Kind: "weird", Value: str("x")}, "kind"},
		{"nul", VariableInput{Name: "B", Kind: "plain", Value: str("a\x00b")}, "value"},
		{"too big", VariableInput{Name: "B", Kind: "plain", Value: str(strings.Repeat("a", 64*1024+1))}, "value"},
		{"short secret", VariableInput{Name: "B", Kind: "secret", Value: str("abc")}, "value"},
		{"short secret trimmed", VariableInput{Name: "B", Kind: "secret", Value: str("abc\n")}, "value"},
		{"invalid utf-8 value", VariableInput{Name: "B", Kind: "secret", Value: str("pass\xffword")}, "value"},
		{"invalid utf-8 description", VariableInput{Name: "B", Kind: "plain", Description: "a\xff", Value: str("x")}, "description"},
		{"missing value", VariableInput{Name: "B", Kind: "plain"}, "value"},
	}
	for _, c := range cases {
		_, err := s.CreateVariable(ctx, actor, c.in)
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Field != c.field {
			t.Errorf("%s: want ValidationError on %q, got %v", c.name, c.field, err)
		}
	}
	// stored exactly as given
	v, err := s.CreateVariable(ctx, actor, VariableInput{Name: "PADDED", Kind: "plain", Value: str(" ab \n")})
	if err != nil || v.Value != " ab \n" {
		t.Fatalf("plain value not stored verbatim: %q %v", v.Value, err)
	}
}

func TestSecretNeverReadable(t *testing.T) {
	s := newTestService(t)
	v, err := s.CreateVariable(ctx, actor, VariableInput{Name: "TOKEN", Kind: "secret", Value: str("hunter2")})
	if err != nil || v.Value != "" {
		t.Fatalf("create: %+v %v", v, err)
	}
	list, err := s.ListVariables(ctx)
	if err != nil || len(list) != 1 || list[0].Value != "" {
		t.Fatalf("list: %+v %v", list, err)
	}
	if _, err := s.UpdateVariable(ctx, actor, v.ID, VariableInput{Name: "TOKEN", Kind: "secret", Value: str("hunter3")}); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := s.db.QueryRow(`SELECT value FROM variables WHERE id=?`, v.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "hunter") {
		t.Fatal("stored value is not encrypted")
	}
	a := allAudit(t, s)
	if strings.Contains(a, "hunter") {
		t.Fatalf("audit leaks secret:\n%s", a)
	}
	if !strings.Contains(a, `"value_changed":true`) {
		t.Fatalf("audit lacks value_changed:\n%s", a)
	}
	if !strings.Contains(a, "variable.create|variable:") || !strings.Contains(a, "variable.update|variable:") {
		t.Fatalf("unexpected action/target:\n%s", a)
	}
}

func TestPlainValueInAudit(t *testing.T) {
	s := newTestService(t)
	v, _ := s.CreateVariable(ctx, actor, VariableInput{Name: "REGION", Kind: "plain", Value: str("eu-west")})
	if _, err := s.UpdateVariable(ctx, actor, v.ID, VariableInput{Name: "REGION", Kind: "plain", Value: str("us-east")}); err != nil {
		t.Fatal(err)
	}
	a := allAudit(t, s)
	if !strings.Contains(a, "eu-west") || !strings.Contains(a, "us-east") {
		t.Fatalf("plain values should be audited:\n%s", a)
	}
}

func TestKindChangeNeedsNewValue(t *testing.T) {
	s := newTestService(t)
	v, _ := s.CreateVariable(ctx, actor, VariableInput{Name: "S", Kind: "secret", Value: str("hunter2")})
	_, err := s.UpdateVariable(ctx, actor, v.ID, VariableInput{Name: "S", Kind: "plain"})
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want ValidationError, got %v", err)
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Fatal("error leaks value")
	}

	p, _ := s.CreateVariable(ctx, actor, VariableInput{Name: "P", Kind: "plain", Value: str("topsecretvalue")})
	for name, val := range map[string]*string{"no value": nil, "same value": str("topsecretvalue"), "same but for spaces": str("topsecretvalue\n")} {
		_, err := s.UpdateVariable(ctx, actor, p.ID, VariableInput{Name: "P", Kind: "secret", Value: val})
		if !errors.As(err, &ve) || ve.Field != "value" || strings.Contains(err.Error(), "topsecretvalue") {
			t.Fatalf("plain->secret with %s: %v", name, err)
		}
	}
	got, err := s.UpdateVariable(ctx, actor, p.ID, VariableInput{Name: "P", Kind: "secret", Value: str("rotatedvalue")})
	if err != nil || got.Kind != "secret" || got.Value != "" {
		t.Fatalf("plain->secret: %+v %v", got, err)
	}
	var raw []byte
	s.db.QueryRow(`SELECT value FROM variables WHERE id=?`, p.ID).Scan(&raw)
	if opened, err := s.box.Open(raw); err != nil || string(opened) != "rotatedvalue" {
		t.Fatalf("new value not stored encrypted: %q %v", opened, err)
	}
	a := allAudit(t, s)
	if strings.Contains(a, "rotatedvalue") {
		t.Fatalf("audit leaks the secret:\n%s", a)
	}
	for _, line := range strings.Split(a, "\n") {
		if strings.HasPrefix(line, "variable.update") && strings.Contains(line, "topsecretvalue") {
			t.Fatalf("update audit leaks value on plain->secret:\n%s", line)
		}
	}
}

func TestDeleteVariableInUse(t *testing.T) {
	s := newTestService(t)
	v, _ := s.CreateVariable(ctx, actor, VariableInput{Name: "V", Kind: "plain", Value: str("x")})
	mustExec(t, s, `INSERT INTO jobs(name,schedule,timezone,command,workdir,env,timeout_sec,enabled,last_scheduled_at,created_at,updated_at)
		VALUES('j','@daily','UTC','true','','{}',60,1,0,0,0)`)
	mustExec(t, s, `INSERT INTO job_variables(job_id,variable_id) VALUES(1,?)`, v.ID)
	if err := s.DeleteVariable(ctx, actor, v.ID); !errors.Is(err, ErrVariableInUse) {
		t.Fatalf("want ErrVariableInUse, got %v", err)
	}
	list, _ := s.ListVariables(ctx)
	if len(list) != 1 || len(list[0].UsedBy) != 1 || list[0].UsedBy[0] != 1 {
		t.Fatalf("UsedBy: %+v", list)
	}
	mustExec(t, s, `DELETE FROM job_variables`)
	if err := s.DeleteVariable(ctx, actor, v.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteVariable(ctx, actor, v.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestAuditAtomic(t *testing.T) {
	s := newTestService(t)
	mustExec(t, s, `DROP TABLE audit_log`)
	if _, err := s.CreateVariable(ctx, actor, VariableInput{Name: "V", Kind: "plain", Value: str("x")}); err == nil {
		t.Fatal("want error when audit insert fails")
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM variables`).Scan(&n)
	if n != 0 {
		t.Fatalf("variable created despite audit failure: %d", n)
	}
}
