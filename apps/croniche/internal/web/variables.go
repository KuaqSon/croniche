package web

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

type jobRef struct {
	ID   int64
	Name string
}

type variableRow struct {
	service.Variable
	Jobs []jobRef
}

// usedByJobs names the jobs that use v; ids with no job are skipped.
func usedByJobs(v service.Variable, names map[int64]string) []jobRef {
	var out []jobRef
	for _, id := range v.UsedBy {
		if n, ok := names[id]; ok {
			out = append(out, jobRef{id, n})
		}
	}
	return out
}

func (s *server) jobNames(r *http.Request) (map[int64]string, error) {
	jobs, err := s.svc.ListJobs(r.Context(), 0, 0)
	names := make(map[int64]string, len(jobs))
	for _, j := range jobs {
		names[j.ID] = j.Name
	}
	return names, err
}

func (s *server) variables(w http.ResponseWriter, r *http.Request) {
	vars, err := s.svc.ListVariables(r.Context())
	if err != nil {
		fail(w, r, "list variables", err)
		return
	}
	names, err := s.jobNames(r)
	if err != nil {
		fail(w, r, "list jobs", err)
		return
	}
	rows := make([]variableRow, len(vars))
	for i, v := range vars {
		rows[i] = variableRow{v, usedByJobs(v, names)}
	}
	s.page(w, r, http.StatusOK, "variables.html", "Variables", "variables", rows)
}

type variableFormData struct {
	Heading, Action string
	ID              int64
	Name, Kind      string
	Value           string // never set for secrets
	Description     string
	StoredSecret    bool // the saved value is a secret, so it cannot be shown
	Jobs            []jobRef
	Errors          map[string]string
	Error           string
}

var variableLabels = map[string]string{"name": "Name", "kind": "Kind", "value": "Value", "description": "Description"}

func (s *server) variableForm(w http.ResponseWriter, r *http.Request, status int, d variableFormData) {
	s.page(w, r, status, "variable_form.html", d.Heading, "variables", d)
}

func newVariableData() variableFormData {
	return variableFormData{Heading: "New variable", Action: "/variables", Kind: "plain"}
}

// storedVariable loads one variable and the form data describing it, answering 404 itself when missing.
func (s *server) storedVariable(w http.ResponseWriter, r *http.Request) (variableFormData, bool) {
	id, ok := formID(r, "id")
	if !ok {
		notFound(w)
		return variableFormData{}, false
	}
	vars, err := s.svc.ListVariables(r.Context())
	if err != nil {
		fail(w, r, "list variables", err)
		return variableFormData{}, false
	}
	names, err := s.jobNames(r)
	if err != nil {
		fail(w, r, "list jobs", err)
		return variableFormData{}, false
	}
	for _, v := range vars {
		if v.ID == id {
			return variableFormData{Heading: "Edit variable", Action: fmt.Sprintf("/variables/%d", id), ID: id,
				Name: v.Name, Kind: v.Kind, Value: v.Value, Description: v.Description,
				StoredSecret: v.Kind == "secret", Jobs: usedByJobs(v, names)}, true
		}
	}
	notFound(w)
	return variableFormData{}, false
}

func (s *server) newVariable(w http.ResponseWriter, r *http.Request) {
	s.variableForm(w, r, http.StatusOK, newVariableData())
}

func (s *server) editVariable(w http.ResponseWriter, r *http.Request) {
	if d, ok := s.storedVariable(w, r); ok {
		s.variableForm(w, r, http.StatusOK, d)
	}
}

// saveVariable handles create and update; on update d describes the stored variable.
func (s *server) saveVariable(w http.ResponseWriter, r *http.Request, d variableFormData) {
	if !parseForm(w, r) {
		return
	}
	f := r.PostForm
	d.Name, d.Kind, d.Description = f.Get("name"), f.Get("kind"), f.Get("description")
	value := strings.ReplaceAll(f.Get("value"), "\r\n", "\n")
	in := service.VariableInput{Name: d.Name, Kind: d.Kind, Description: d.Description, Value: &value}
	if d.StoredSecret && value == "" {
		in.Value = nil
	}
	var err error
	if d.ID == 0 {
		_, err = s.svc.CreateVariable(r.Context(), actor(r), in)
	} else {
		_, err = s.svc.UpdateVariable(r.Context(), actor(r), d.ID, in)
	}
	switch field, msg, ok := formErr(err); {
	case err == nil:
		http.Redirect(w, r, "/variables", http.StatusSeeOther)
	case ok:
		switch {
		case d.Kind != "plain":
			d.Value = "" // secrets are never shown back
		case value != "":
			d.Value = value
		}
		if label := variableLabels[field]; label != "" {
			msg = label + " " + msg
		}
		d.Errors = map[string]string{field: msg}
		s.variableForm(w, r, http.StatusUnprocessableEntity, d)
	case errors.Is(err, service.ErrNotFound):
		notFound(w)
	default:
		fail(w, r, "save variable", err)
	}
}

func (s *server) createVariable(w http.ResponseWriter, r *http.Request) {
	s.saveVariable(w, r, newVariableData())
}

func (s *server) updateVariable(w http.ResponseWriter, r *http.Request) {
	if d, ok := s.storedVariable(w, r); ok {
		s.saveVariable(w, r, d)
	}
}

func (s *server) deleteVariable(w http.ResponseWriter, r *http.Request) {
	d, ok := s.storedVariable(w, r)
	if !ok {
		return
	}
	switch err := s.svc.DeleteVariable(r.Context(), actor(r), d.ID); {
	case errors.Is(err, service.ErrVariableInUse):
		d.Error = "This variable is used by jobs. Remove it from them before deleting it."
		s.variableForm(w, r, http.StatusConflict, d)
	case errors.Is(err, service.ErrNotFound):
		notFound(w)
	case err != nil:
		fail(w, r, "delete variable", err)
	default:
		http.Redirect(w, r, "/variables", http.StatusSeeOther)
	}
}
