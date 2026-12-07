package httpapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

type openAPIDoc struct {
	OpenAPI    string                          `json:"openapi"`
	Paths      map[string]map[string]openAPIOp `json:"paths"`
	Webhooks   map[string]map[string]openAPIOp `json:"webhooks"`
	Components struct {
		SecuritySchemes map[string]json.RawMessage `json:"securitySchemes"`
		Schemas         map[string]json.RawMessage `json:"schemas"`
		Responses       map[string]json.RawMessage `json:"responses"`
	} `json:"components"`
}

type openAPIOp struct {
	OperationID string                     `json:"operationId"`
	Security    *[]map[string][]string     `json:"security"`
	Responses   map[string]json.RawMessage `json:"responses"`
}

func lerSpec(t *testing.T) openAPIDoc {
	t.Helper()
	var doc openAPIDoc
	if err := json.Unmarshal(openAPISpec, &doc); err != nil {
		t.Fatalf("openapi.json inválido: %v", err)
	}
	return doc
}

// handlerCompleto liga todas as rotas opcionais (WhatsApp, caixa de saída dev,
// webhooks e callback da Meta), como no ambiente de desenvolvimento.
func handlerCompleto(t *testing.T) (http.Handler, []string) {
	t.Helper()
	fw := &fakeWebhooks{}
	return newHandler(Deps{Store: lojaPadrao(), Queue: lojaPadrao(), DB: fakeDB{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		WhatsApp: WhatsAppDeps{Store: &fakeWhatsAppStore{}, DevOutbox: true},
		Webhooks: WebhookDeps{Store: fw, Meta: fw, AppSecret: "segredo", VerifyToken: "token"}})
}

// docOnly são rotas que servem a própria documentação e não entram na especificação.
var docOnly = []string{"GET /openapi.json", "GET /docs"}

func TestOpenAPICobreAsRotas(t *testing.T) {
	doc := lerSpec(t)
	if doc.OpenAPI != "3.1.0" {
		t.Fatalf("openapi = %q, quero 3.1.0", doc.OpenAPI)
	}
	documentadas := map[string]bool{}
	ids := map[string]bool{}
	for path, ops := range doc.Paths {
		for method, op := range ops {
			documentadas[strings.ToUpper(method)+" "+path] = true
			if op.OperationID == "" || ids[op.OperationID] {
				t.Errorf("%s %s: operationId vazio ou repetido (%q)", method, path, op.OperationID)
			}
			ids[op.OperationID] = true
			if len(op.Responses) == 0 {
				t.Errorf("%s %s: sem respostas documentadas", method, path)
			}
		}
	}

	_, rotas := handlerCompleto(t)
	registradas := map[string]bool{}
	for _, r := range rotas {
		if slices.Contains(docOnly, r) {
			continue
		}
		registradas[r] = true
		if !documentadas[r] {
			t.Errorf("rota %q não está no openapi.json", r)
		}
	}
	for d := range documentadas {
		if !registradas[d] {
			t.Errorf("openapi.json documenta %q, que não existe no servidor", d)
		}
	}
	if _, ok := doc.Components.SecuritySchemes["bearerAuth"]; !ok {
		t.Error("securitySchemes.bearerAuth ausente")
	}
	if _, ok := doc.Webhooks["messageStatus"]["post"]; !ok {
		t.Error("webhooks.messageStatus (evento de status) ausente")
	}
}

// Toda $ref precisa existir em components (um erro de digitação quebra o Swagger UI).
func TestOpenAPIReferenciasResolvem(t *testing.T) {
	doc := lerSpec(t)
	var raw any
	if err := json.Unmarshal(openAPISpec, &raw); err != nil {
		t.Fatal(err)
	}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if ref, ok := x["$ref"].(string); ok {
				nome := ref[strings.LastIndex(ref, "/")+1:]
				var ok2 bool
				switch {
				case strings.HasPrefix(ref, "#/components/schemas/"):
					_, ok2 = doc.Components.Schemas[nome]
				case strings.HasPrefix(ref, "#/components/responses/"):
					_, ok2 = doc.Components.Responses[nome]
				}
				if !ok2 {
					t.Errorf("$ref sem destino: %s", ref)
				}
			}
			for _, e := range x {
				walk(e)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(raw)
}

// A segurança declarada bate com o servidor: rota com bearerAuth recusa sem
// chave (401) e rota pública (security: []) não pede autenticação.
func TestOpenAPISegurancaConfereComOServidor(t *testing.T) {
	doc := lerSpec(t)
	h, _ := handlerCompleto(t)
	exemplo := strings.NewReplacer("{id}", "11111111-1111-1111-1111-111111111111", "{name}", "lembrete",
		"{external_id}", "cliente-1", "{token}", "token-invalido")
	for path, ops := range doc.Paths {
		for method, op := range ops {
			publica := op.Security != nil && len(*op.Security) == 0
			req := httptest.NewRequest(strings.ToUpper(method), exemplo.Replace(path), strings.NewReader("{}"))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if publica && rec.Code == http.StatusUnauthorized && path != "/v1/whatsapp/webhook" {
				t.Errorf("%s %s é pública no openapi.json mas respondeu 401", method, path)
			}
			if !publica && rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s exige chave no openapi.json mas respondeu %d sem Authorization", method, path, rec.Code)
			}
		}
	}
}

func TestDocsServeSpecESwaggerUI(t *testing.T) {
	h := New(Deps{Store: lojaPadrao(), Queue: lojaPadrao(), DB: fakeDB{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("/openapi.json: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if !json.Valid(rec.Body.Bytes()) {
		t.Fatal("/openapi.json não é JSON válido")
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docs", nil))
	corpo := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(corpo, `id="swagger-ui"`) || !strings.Contains(corpo, `url: "/openapi.json"`) {
		t.Fatalf("/docs: %d\n%s", rec.Code, corpo)
	}
	if !strings.Contains(corpo, `integrity="sha384-`) {
		t.Error("/docs sem Subresource Integrity nos recursos do CDN")
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "'sha256-") || strings.Contains(csp, "script-src https://cdn.jsdelivr.net 'unsafe-inline'") {
		t.Errorf("CSP deve liberar o script inline só pelo hash: %q", csp)
	}
}
