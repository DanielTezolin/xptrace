// Package schema lê os JSON schemas que o crossplane CLI gera em schemas/json
// para as dependências tipadas do projeto (`crossplane dependency add`) e, a
// partir deles, monta o status que um provider escreveria num MR.
//
// A regra imita um provider upjet: todo campo de status.atProvider que também
// existe em spec.forProvider é só um espelho do spec e recebe o mesmo valor;
// campos que existem só no status (arn, ownerId, endpoint…) são saídas
// computadas pelo provider e recebem um valor falso, determinístico e único.
package schema

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Node é o pedaço do JSON schema que importa para gerar status.
type Node struct {
	Type                 string           `json:"type"`
	Properties           map[string]*Node `json:"properties"`
	Items                *Node            `json:"items"`
	AdditionalProperties json.RawMessage  `json:"additionalProperties"`
}

type crd struct {
	apiVersion  string
	kind        string
	atProvider  *Node
	forProvider *Node
}

// Index encontra o schema de um apiVersion/kind sob demanda.
type Index struct {
	dir string

	mu     sync.Mutex
	byKey  map[string]*crd // apiVersion|kind → schema (nil = não existe)
	byFile map[string]bool // arquivos já lidos
}

// Open abre o diretório schemas/json de um projeto. Retorna nil, sem erro,
// quando o diretório não existe.
func Open(dir string) (*Index, error) {
	st, err := os.Stat(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, nil
	}
	return &Index{dir: dir, byKey: map[string]*crd{}, byFile: map[string]bool{}}, nil
}

// FileName é o nome que o crossplane CLI dá ao schema de um apiVersion/kind:
// o grupo invertido, separado por "-", depois a versão e o kind. Por exemplo
// ec2.aws.m.upbound.io/v1beta1 VPC → io-upbound-m-aws-ec2-v1beta1-VPC.schema.json.
func FileName(apiVersion, kind string) string {
	group, version, ok := strings.Cut(apiVersion, "/")
	if !ok {
		return ""
	}
	parts := strings.Split(group, ".")
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, "-") + "-" + version + "-" + kind + ".schema.json"
}

// Has indica se existe schema para o apiVersion/kind.
func (x *Index) Has(apiVersion, kind string) bool {
	return x != nil && x.lookup(apiVersion, kind) != nil
}

func (x *Index) lookup(apiVersion, kind string) *crd {
	x.mu.Lock()
	defer x.mu.Unlock()
	key := apiVersion + "|" + kind
	if c, ok := x.byKey[key]; ok {
		return c
	}
	// Caminho rápido: o nome do arquivo deriva do apiVersion/kind.
	if f := FileName(apiVersion, kind); f != "" {
		x.load(filepath.Join(x.dir, f))
	}
	if c, ok := x.byKey[key]; ok {
		return c
	}
	x.byKey[key] = nil
	return nil
}

// load lê um arquivo de schema e o indexa pelo apiVersion/kind que ele declara.
func (x *Index) load(path string) {
	if x.byFile[path] {
		return
	}
	x.byFile[path] = true
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var doc struct {
		Properties struct {
			APIVersion struct {
				Enum []string `json:"enum"`
			} `json:"apiVersion"`
			Kind struct {
				Enum []string `json:"enum"`
			} `json:"kind"`
			Spec   *Node `json:"spec"`
			Status *Node `json:"status"`
		} `json:"properties"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return
	}
	p := doc.Properties
	if len(p.APIVersion.Enum) != 1 || len(p.Kind.Enum) != 1 {
		return
	}
	c := &crd{apiVersion: p.APIVersion.Enum[0], kind: p.Kind.Enum[0]}
	c.atProvider = child(p.Status, "atProvider")
	c.forProvider = child(p.Spec, "forProvider")
	x.byKey[c.apiVersion+"|"+c.kind] = c
}

func child(n *Node, name string) *Node {
	if n == nil || n.Properties == nil {
		return nil
	}
	return n.Properties[name]
}

// Generated é um valor falso que o Index inventou para uma saída computada.
type Generated struct {
	Path  string // relativo a status, ex.: atProvider.arn
	Value string
}

// AtProvider monta status.atProvider de um MR com o spec desejado. fake gera o
// valor de um campo computado a partir do seu path (ex.: "arn"). Retorna nil
// quando não há schema para o apiVersion/kind.
func (x *Index) AtProvider(apiVersion, kind string, spec map[string]any, fake func(path string) string) (map[string]any, []Generated) {
	if x == nil {
		return nil, nil
	}
	c := x.lookup(apiVersion, kind)
	if c == nil || c.atProvider == nil {
		return nil, nil
	}
	forProvider, _ := spec["forProvider"].(map[string]any)
	var gen []Generated
	out := build(c.atProvider, c.forProvider, forProvider, "", fake, &gen)
	if out == nil {
		out = map[string]any{}
	}
	sort.Slice(gen, func(i, j int) bool { return gen[i].Path < gen[j].Path })
	return out, gen
}

// build percorre o schema de atProvider. mirror é o schema correspondente em
// forProvider (nil se o campo não existe lá) e value é o valor desejado.
func build(at, mirror *Node, value map[string]any, path string, fake func(string) string, gen *[]Generated) map[string]any {
	out := map[string]any{}
	for _, name := range sortedNames(at.Properties) {
		n := at.Properties[name]
		p := joinPath(path, name)
		var m *Node
		if mirror != nil && mirror.Properties != nil {
			m = mirror.Properties[name]
		}
		v, has := value[name]

		switch {
		case m != nil:
			// Espelho do spec: o provider reporta o que foi aplicado.
			if n.Type == "object" && n.Properties != nil {
				sub, _ := v.(map[string]any)
				if o := build(n, m, sub, p, fake, gen); len(o) > 0 {
					out[name] = o
				}
			} else if has {
				out[name] = v
			}
		case n.Type == "string":
			s := fake(p)
			out[name] = s
			*gen = append(*gen, Generated{Path: "atProvider." + p, Value: s})
		case n.Type == "object" && n.Properties != nil:
			if o := build(n, nil, nil, p, fake, gen); len(o) > 0 {
				out[name] = o
			}
		}
		// Números, booleanos, arrays e maps computados ficam de fora: não há
		// como inventar um valor útil sem conhecer o provider.
	}
	return out
}

func joinPath(a, b string) string {
	if a == "" {
		return b
	}
	return a + "." + b
}

func sortedNames(m map[string]*Node) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
