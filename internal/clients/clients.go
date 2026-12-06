// Package clients define o cliente de API (quem integra com o notifica-api).
package clients

import (
	"errors"
	"slices"
)

// Escopos conhecidos. Cada chave de API carrega um subconjunto.
const (
	ScopeMessagesWrite = "messages:write"
	ScopeMessagesRead  = "messages:read"
	ScopeAdmin         = "admin"
)

// AllScopes é o conjunto aceito na criação de clientes.
var AllScopes = []string{ScopeMessagesWrite, ScopeMessagesRead, ScopeAdmin}

// ErrNotFound indica chave inexistente ou de cliente inativo (a API não diferencia os dois).
var ErrNotFound = errors.New("clients: cliente não encontrado ou inativo")

// Client é um sistema integrado (Torque, Meus Gastos, ...). Dados de um cliente nunca
// são visíveis para outro.
type Client struct {
	ID     string
	Name   string
	Scopes []string
}

// Has informa se o cliente tem o escopo (admin implica todos).
func (c Client) Has(scope string) bool {
	return slices.Contains(c.Scopes, scope) || slices.Contains(c.Scopes, ScopeAdmin)
}

// ValidScopes confere se todos os escopos são conhecidos e se há pelo menos um.
func ValidScopes(scopes []string) bool {
	if len(scopes) == 0 {
		return false
	}
	for _, s := range scopes {
		if !slices.Contains(AllScopes, s) {
			return false
		}
	}
	return true
}
