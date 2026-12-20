package templates

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// number imprime números do JSON como a pessoa os escreveria. O encoding/json
// entrega todo número como float64, que o template imprimiria em notação
// científica a partir de sete dígitos (1234567 → 1.234567e+06). Comparações e
// printf continuam valendo, porque o tipo segue sendo um ponto flutuante.
//
// Inteiros acima de 2^53 perdem precisão já na leitura do JSON: identificadores
// longos devem vir como texto.
type number float64

func (n number) String() string { return strconv.FormatFloat(float64(n), 'f', -1, 64) }

// null representa um valor null do JSON. Sendo uma lista vazia, é falso em
// {{if}}, {{with}} e {{or}} (é assim que um template trata um campo opcional),
// mas imprimir o valor deixa a marca nullMark na saída, e o pedido é recusado em
// vez de mandar "<no value>" ao destinatário.
type null []struct{}

const nullMark = "notificaValorNulo7f3a9c"

func (null) String() string { return nullMark }

// normalize prepara os dados para o template sem alterar o original e devolve
// os caminhos dos campos null, para a mensagem de erro.
func normalize(data map[string]any) (map[string]any, []string) {
	var nulls []string
	out := make(map[string]any, len(data))
	for k, v := range data {
		out[k] = normalizeValue(v, k, &nulls)
	}
	sort.Strings(nulls)
	return out, nulls
}

func normalizeValue(v any, path string, nulls *[]string) any {
	switch v := v.(type) {
	case nil:
		*nulls = append(*nulls, path)
		return null(nil)
	case float64:
		return number(v)
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = normalizeValue(item, path+"."+k, nulls)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = normalizeValue(item, fmt.Sprintf("%s[%d]", path, i), nulls)
		}
		return out
	}
	return v
}

// checkNulls recusa a saída em que um valor null foi impresso.
func checkNulls(out string, nulls []string) error {
	if len(nulls) == 0 || !strings.Contains(out, nullMark) {
		return nil
	}
	return fmt.Errorf("%w: o template imprime um campo que veio null (%s); mande um valor ou trate com {{if}}",
		ErrMissingVariable, strings.Join(nulls, ", "))
}
