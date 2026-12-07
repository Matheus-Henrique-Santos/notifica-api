package httpapi

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"net/http"
	"strings"
)

// openAPISpec é a especificação OpenAPI 3.1 versionada junto do código. O
// teste TestOpenAPICobreAsRotas garante que ela descreve exatamente as rotas
// registradas em newHandler (nem rota sem documentação, nem documentação órfã).
//
//go:embed openapi.json
var openAPISpec []byte

func serveOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write(openAPISpec)
}

// Swagger UI vem do jsDelivr com versão fixa e Subresource Integrity; o único
// script inline (a inicialização) é liberado na CSP pelo hash, sem 'unsafe-inline'.
const (
	swaggerUIVersion = "5.35.1"
	swaggerUIBase    = "https://cdn.jsdelivr.net/npm/swagger-ui-dist@" + swaggerUIVersion
	swaggerUIJSSRI   = "sha384-J5eKRXKO1KzUTPkO0GRmGH2WEYUg6SSZlufilxvTwI6nmhLumjNWFMby3QQnyobZ"
	swaggerUICSSSRI  = "sha384-WlYgdmXYOOBWL5apwjDEZwN+U3HmXSSu5R6V5aGxEcf7z+KuRNwBhoxKVN1i3D5I"
	docsInitScript   = `window.ui = SwaggerUIBundle({ url: "/openapi.json", dom_id: "#swagger-ui", deepLinking: true, persistAuthorization: false });`
)

var (
	docsPage = strings.NewReplacer("{{base}}", swaggerUIBase, "{{jsSRI}}", swaggerUIJSSRI,
		"{{cssSRI}}", swaggerUICSSSRI, "{{init}}", docsInitScript).Replace(`<!doctype html>
<html lang="pt-BR">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>notifica-api — documentação da API</title>
<link rel="stylesheet" href="{{base}}/swagger-ui.css" integrity="{{cssSRI}}" crossorigin="anonymous">
</head>
<body>
<div id="swagger-ui"></div>
<script src="{{base}}/swagger-ui-bundle.js" integrity="{{jsSRI}}" crossorigin="anonymous"></script>
<script>{{init}}</script>
</body>
</html>
`)
	docsCSP = func() string {
		sum := sha256.Sum256([]byte(docsInitScript))
		return "default-src 'none'; connect-src 'self'; img-src 'self' data: https://cdn.jsdelivr.net; " +
			"style-src https://cdn.jsdelivr.net 'unsafe-inline'; " +
			"script-src https://cdn.jsdelivr.net 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'; " +
			"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	}()
)

func serveDocs(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", docsCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	_, _ = w.Write([]byte(docsPage))
}
