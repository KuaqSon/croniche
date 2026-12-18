package web

import (
	"errors"
	"net/http"

	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
)

type tokenForm struct {
	Name, Scope string
	Error       string
}

type tokensData struct {
	Tokens []service.Token
	Form   tokenForm
}

func (s *server) tokensPage(w http.ResponseWriter, r *http.Request, status int, f tokenForm) {
	ts, err := s.svc.ListTokens(r.Context())
	if err != nil {
		fail(w, r, "list tokens", err)
		return
	}
	s.page(w, r, status, "tokens.html", "Tokens", "tokens", tokensData{ts, f})
}

func (s *server) tokens(w http.ResponseWriter, r *http.Request) {
	s.tokensPage(w, r, http.StatusOK, tokenForm{Scope: "read"})
}

func (s *server) createToken(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	f := tokenForm{Name: r.PostForm.Get("name"), Scope: r.PostForm.Get("scope")}
	t, secret, err := s.svc.CreateToken(r.Context(), actor(r), f.Name, f.Scope)
	if field, msg, ok := formErr(err); ok {
		f.Error = fieldLabels[field] + " " + msg
		s.tokensPage(w, r, http.StatusUnprocessableEntity, f)
		return
	} else if err != nil {
		fail(w, r, "create token", err)
		return
	}
	s.page(w, r, http.StatusOK, "token_created.html", "Token created", "tokens", struct {
		Token  service.Token
		Secret string
	}{t, secret})
}

func (s *server) revokeToken(w http.ResponseWriter, r *http.Request) {
	id, ok := formID(r, "id")
	if !ok {
		notFound(w)
		return
	}
	switch err := s.svc.RevokeToken(r.Context(), actor(r), id); {
	case err == nil:
		http.Redirect(w, r, "/tokens", http.StatusSeeOther)
	case errors.Is(err, service.ErrNotFound):
		notFound(w)
	default:
		fail(w, r, "revoke token", err)
	}
}
