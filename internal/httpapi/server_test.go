package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Matheus-Henrique-Santos/notifica-api/internal/apikey"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/clients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/mailer"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
)

type fakeStore struct {
	byHash    map[string]clients.Client
	err       error
	templates map[string][]templates.Template // clientID/nome → versões
	messages  map[string]messages.Message
	seq       int
}

func (f *fakeStore) ClientByKeyHash(_ context.Context, hash []byte) (clients.Client, error) {
	if f.err != nil {
		return clients.Client{}, f.err
	}
	c, ok := f.byHash[string(hash)]
	if !ok {
		return clients.Client{}, clients.ErrNotFound
	}
	return c, nil
}

func (f *fakeStore) SaveTemplate(_ context.Context, clientID string, t templates.Template) (templates.Template, bool, error) {
	k := clientID + "/" + t.Name
	vs := f.templates[k]
	if n := len(vs); n > 0 && vs[n-1].SameContent(t) {
		return vs[n-1], false, nil
	}
	t.Version = len(vs) + 1
	t.CreatedAt = time.Now()
	f.templates[k] = append(vs, t)
	return t, true, nil
}

func (f *fakeStore) LatestTemplate(_ context.Context, clientID, name string) (templates.Template, error) {
	vs := f.templates[clientID+"/"+name]
	if len(vs) == 0 {
		return templates.Template{}, templates.ErrNotFound
	}
	return vs[len(vs)-1], nil
}

func (f *fakeStore) CreateMessage(_ context.Context, m messages.Message) (messages.Message, error) {
	f.seq++
	m.ID = fmt.Sprintf("00000000-0000-0000-0000-%012d", f.seq)
	m.CreatedAt = time.Now()
	f.messages[m.ID] = m
	return m, nil
}

func (f *fakeStore) FinishMessage(_ context.Context, clientID, id, status, errText string) (messages.Message, error) {
	m, ok := f.messages[id]
	if !ok || m.ClientID != clientID {
		return messages.Message{}, messages.ErrNotFound
	}
	m.Status, m.Error = status, errText
	f.messages[id] = m
	return m, nil
}

func (f *fakeStore) MessageByID(_ context.Context, clientID, id string) (messages.Message, error) {
	m, ok := f.messages[id]
	if !ok || m.ClientID != clientID {
		return messages.Message{}, messages.ErrNotFound
	}
	return m, nil
}

type fakeMail struct {
	sent []mailer.Email
	err  error
}

func (f *fakeMail) Send(_ context.Context, e mailer.Email) error {
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, e)
	return nil
}

type fakeDB struct{ err error }

func (f fakeDB) Ping(context.Context) error { return f.err }

const chaveTorque = "nt_torque_chave_de_teste"

func novo(t *testing.T, store *fakeStore, db fakeDB) (http.Handler, *bytes.Buffer) {
	t.Helper()
	logs := &bytes.Buffer{}
	return New(Deps{Store: store, DB: db, Mail: &fakeMail{}, From: "nao-responda@notifica.test", Log: slog.New(slog.NewJSONHandler(logs, nil))}), logs
}

func lojaPadrao() *fakeStore {
	return &fakeStore{
		byHash: map[string]clients.Client{
			string(apikey.Hash(chaveTorque)): {ID: "c1", Name: "Torque", Scopes: []string{clients.ScopeMessagesWrite}},
		},
		templates: map[string][]templates.Template{},
		messages:  map[string]messages.Message{},
	}
}

func do(h http.Handler, method, path, auth string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) problem {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type = %q", ct)
	}
	var p problem
	if err := json.NewDecoder(rec.Body).Decode(&p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestHealth(t *testing.T) {
	h, _ := novo(t, lojaPadrao(), fakeDB{})
	if rec := do(h, "GET", "/health", ""); rec.Code != 200 {
		t.Fatalf("health = %d", rec.Code)
	}
	h, _ = novo(t, lojaPadrao(), fakeDB{err: errors.New("conexão recusada")})
	rec := do(h, "GET", "/health", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("health com banco fora = %d", rec.Code)
	}
}

func TestMeSemChaveOuChaveErrada(t *testing.T) {
	h, _ := novo(t, lojaPadrao(), fakeDB{})
	for _, auth := range []string{"", "Bearer", "Basic abc", "Bearer nt_chave_que_nao_existe", "Bearer lg_dev_matheus_123"} {
		rec := do(h, "GET", "/v1/me", auth)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("auth %q: status %d", auth, rec.Code)
		}
		if rec.Header().Get("WWW-Authenticate") == "" {
			t.Fatalf("auth %q: sem WWW-Authenticate", auth)
		}
		if p := decodeProblem(t, rec); p.Code != "unauthorized" || p.Status != 401 {
			t.Fatalf("problema inesperado: %+v", p)
		}
	}
}

func TestRotaDesconhecidaTambemExigeChave(t *testing.T) {
	h, _ := novo(t, lojaPadrao(), fakeDB{})
	if rec := do(h, "GET", "/v1/qualquer", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d", rec.Code)
	}
	if rec := do(h, "GET", "/v1/qualquer", "Bearer "+chaveTorque); rec.Code != http.StatusNotFound {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestMeComChaveValida(t *testing.T) {
	h, _ := novo(t, lojaPadrao(), fakeDB{})
	rec := do(h, "GET", "/v1/me", "Bearer "+chaveTorque)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var me meResponse
	if err := json.NewDecoder(rec.Body).Decode(&me); err != nil {
		t.Fatal(err)
	}
	if me.ID != "c1" || me.Name != "Torque" || len(me.Scopes) != 1 {
		t.Fatalf("me = %+v", me)
	}
}

func TestFalhaDoBancoNaAutenticacaoNaoVazaChave(t *testing.T) {
	h, logs := novo(t, &fakeStore{err: errors.New("pool esgotado")}, fakeDB{})
	rec := do(h, "GET", "/v1/me", "Bearer "+chaveTorque)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d", rec.Code)
	}
	if bytes.Contains(logs.Bytes(), []byte(chaveTorque)) {
		t.Fatal("o log contém a chave inteira")
	}
}

func TestRequireScope(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	casos := []struct {
		scopes []string
		quer   int
	}{
		{[]string{clients.ScopeMessagesWrite}, 204},
		{[]string{clients.ScopeMessagesRead}, 403},
		{[]string{clients.ScopeAdmin}, 204},
	}
	for _, c := range casos {
		req := httptest.NewRequest("POST", "/v1/messages", nil)
		req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, clients.Client{ID: "x", Scopes: c.scopes}))
		rec := httptest.NewRecorder()
		RequireScope(clients.ScopeMessagesWrite, ok).ServeHTTP(rec, req)
		if rec.Code != c.quer {
			t.Errorf("escopos %v: status %d, esperado %d", c.scopes, rec.Code, c.quer)
		}
	}
	rec := httptest.NewRecorder()
	RequireScope(clients.ScopeAdmin, ok).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 401 {
		t.Fatalf("sem cliente no contexto: %d", rec.Code)
	}
}

func TestPanicViraProblema500(t *testing.T) {
	s := &server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h := s.recoverer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("bug") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 || decodeProblem(t, rec).Code != "internal_error" {
		t.Fatalf("status %d", rec.Code)
	}
}
