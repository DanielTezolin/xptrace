// Package report gera o viewer HTML autocontido.
package report

import (
	_ "embed"
	"encoding/json"
	"strings"

	"github.com/DanielTezolin/xptrace/internal/model"
)

//go:embed viewer.html
var viewer string

// HTML retorna uma página independente com o relatório embutido.
func HTML(r *model.Report) ([]byte, error) {
	// encoding/json escapa <, > e &, então os dados não fecham a tag script.
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	s := strings.Replace(viewer, "__XPTRACE_DATA__", string(b), 1)
	s = strings.Replace(s, "__XPTRACE_LIVE__", "false", 1)
	return []byte(s), nil
}

// LiveHTML retorna a página que consulta um `xptrace serve` em execução.
func LiveHTML() []byte {
	s := strings.Replace(viewer, "__XPTRACE_DATA__", "null", 1)
	s = strings.Replace(s, "__XPTRACE_LIVE__", "true", 1)
	return []byte(s)
}
