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
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/messages"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/recipients"
	"github.com/Matheus-Henrique-Santos/notifica-api/internal/templates"
)

type fakeStore struct {
	byHash    map[string]clients.Client
	err       error
	templates map[string][]templates.Template // clientID/nome → versões
	messages  map[string]messages.Message
	dest      map[string]recipients.Recipient // clientID/external_id
	seq       int
}

func (f *fakeStore) UpsertRecipient(_ context.Context, clientID string, r recipients.Recipient) (recipients.Recipient, bool, error) {
	k := clientID + "/" + r.ExternalID
	cur, ok := f.dest[k]
	if !ok {
		cur = recipients.Recipient{ExternalID: r.ExternalID, Channels: recipients.AllOn, CreatedAt: time.Now()}
	}
	cur.Email, cur.Phone, cur.Timezone, cur.UpdatedAt = r.Email, r.Phone, r.Timezone, time.Now()
	f.dest[k] = cur
	return cur, !ok, nil
}

func (f *fakeStore) Recipient(_ context.Context, clientID, externalID string) (recipients.Recipient, error) {
	r, ok := f.dest[clientID+"/"+externalID]
	if !ok {
		return recipients.Recipient{}, recipients.ErrNotFound
	}
	return r, nil
}

func (f *fakeStore) UpdatePreferences(_ context.Context, clientID, externalID string, p recipients.PreferencesPatch) (recipients.Recipient, error) {
	r, ok := f.dest[clientID+"/"+externalID]
	if !ok {
		return recipients.Recipient{}, recipients.ErrNotFound
	}
	for dst, src := range map[*bool]*bool{&r.Channels.Email: p.Email, &r.Channels.WhatsApp: p.WhatsApp, &r.Channels.Push: p.Push} {
		if src != nil {
			*dst = *src
		}
	}
	if p.SetQuiet {
		r.Quiet = p.Quiet
	}
	f.dest[clientID+"/"+externalID] = r
	return r, nil
}

func (f *fakeStore) DisableChannel(_ context.Context, clientID, externalID, channel string) (recipients.Recipient, error) {
	r, ok := f.dest[clientID+"/"+externalID]
	if !ok {
		return recipients.Recipient{}, recipients.ErrNotFound
	}
	if channel == recipients.ChannelEmail {
		r.Channels.Email = false
	}
	f.dest[clientID+"/"+externalID] = r
	return r, nil
}

func (f *fakeStore) ClientName(_ context.Context, clientID string) (string, error) {
	for _, c := range f.byHash {
		if c.ID == clientID {
			return c.Name, nil
		}
	}
	return "", errors.New("não existe")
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

// Enqueue imita a fila: grava como queued e respeita a dedupe_key por cliente.
func (f *fakeStore) Enqueue(_ context.Context, m messages.Message) (messages.Message, bool, error) {
	if m.DedupeKey != "" {
		for _, e := range f.messages {
			if e.ClientID == m.ClientID && e.DedupeKey == m.DedupeKey {
				return e, false, nil
			}
		}
	}
	f.seq++
	m.ID = fmt.Sprintf("00000000-0000-0000-0000-%012d", f.seq)
	m.CreatedAt = time.Now()
	f.messages[m.ID] = m
	return m, true, nil
}

func (f *fakeStore) MessageByID(_ context.Context, clientID, id string) (messages.Message, error) {
	m, ok := f.messages[id]
	if !ok || m.ClientID != clientID {
		return messages.Message{}, messages.ErrNotFound
	}
	return m, nil
}

func (f *fakeStore) MessageByDedupeKey(_ context.Context, clientID, key string) (messages.Message, error) {
	for _, m := range f.messages {
		if m.ClientID == clientID && m.DedupeKey == key {
			return m, nil
		}
	}
	return messages.Message{}, messages.ErrNotFound
}

type fakeDB struct{ err error }

func (f fakeDB) Ping(context.Context) error { return f.err }

const chaveTorque = "nt_torque_chave_de_teste"

func novo(t *testing.T, store *fakeStore, db fakeDB) (http.Handler, *bytes.Buffer) {
	t.Helper()
	logs := &bytes.Buffer{}
	return New(Deps{Store: store, Queue: store, DB: db, Log: slog.New(slog.NewJSONHandler(logs, nil))}), logs
}

func lojaPadrao() *fakeStore {
	return &fakeStore{
		byHash: map[string]clients.Client{
			string(apikey.Hash(chaveTorque)): {ID: "c1", Name: "Torque", Scopes: []string{clients.ScopeMessagesWrite}},
		},
		templates: map[string][]templates.Template{},
		messages:  map[string]messages.Message{},
		dest:      map[string]recipients.Recipient{},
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

func TestChaveBloqueadaNaoAutenticaMesmoNoBanco(t *testing.T) {
	const dev = "nt_dev_matheus_123"
	loja := lojaPadrao()
	loja.byHash[string(apikey.Hash(dev))] = clients.Client{ID: "dev", Name: "Matheus", Scopes: []string{clients.ScopeAdmin}}

	liberado := New(Deps{Store: loja, Queue: loja, DB: fakeDB{}, Log: slog.New(slog.NewJSONHandler(io.Discard, nil))})
	if rec := do(liberado, "GET", "/v1/me", "Bearer "+dev); rec.Code != http.StatusOK {
		t.Fatalf("fora de production a chave dev vale: %d", rec.Code)
	}

	producao := New(Deps{Store: loja, Queue: loja, DB: fakeDB{}, Log: slog.New(slog.NewJSONHandler(io.Discard, nil)), BlockedKeys: []string{dev}})
	rec := do(producao, "GET", "/v1/me", "Bearer "+dev)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("chave dev em production: %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != "unauthorized" {
		t.Fatalf("problem: %+v", p)
	}
	if rec := do(producao, "GET", "/v1/me", "Bearer "+chaveTorque); rec.Code != http.StatusOK {
		t.Fatalf("outras chaves seguem valendo: %d", rec.Code)
	}
}
