// Package config carrega os arquivos de simulação do xptrace.
package config

import (
	"fmt"
	"os"
	"path/filepath"

	"sigs.k8s.io/yaml"
)

// DefaultFile é o arquivo de simulação usado quando nenhum é informado.
const DefaultFile = "xptrace.yaml"

// Simulation descreve o que renderizar e sob quais condições.
type Simulation struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind,omitempty"`

	// Composition é o caminho da Composition a renderizar.
	Composition string `json:"composition"`
	// XR é o caminho do XR base de onde todo cenário parte.
	XR string `json:"xr"`
	// XRD é o caminho opcional da XRD, usada pelo render para aplicar defaults.
	XRD string `json:"xrd,omitempty"`

	// CrossplaneVersion é a versão do engine do Crossplane usada no render.
	CrossplaneVersion string `json:"crossplaneVersion,omitempty"`
	// MaxSteps limita o número de reconciles simulados por cenário.
	MaxSteps int `json:"maxSteps,omitempty"`
	// Timeout é repassado ao crossplane composition render em cada passo.
	Timeout string `json:"timeout,omitempty"`

	// Mocks simulam o status que os providers escreveriam nos recursos compostos.
	Mocks []Mock `json:"mocks,omitempty"`

	// StatusFromSchemas gera o status dos MRs a partir dos schemas que o
	// crossplane CLI gerou em schemas/json para os providers do projeto.
	// Padrão true.
	StatusFromSchemas *bool `json:"statusFromSchemas,omitempty"`

	// FunctionNames sobrescreve o nome da functionRef de uma function embutida,
	// indexado pelo nome do diretório da function. Só é necessário se a regra
	// de nomes do crossplane CLI mudar.
	FunctionNames map[string]string `json:"functionNames,omitempty"`

	Scenarios []Scenario `json:"scenarios"`

	// Dir é o diretório do arquivo de simulação. Caminhos relativos são
	// resolvidos a partir dele.
	Dir string `json:"-"`
	// Path é o caminho absoluto do arquivo de simulação.
	Path string `json:"-"`
}

// Scenario é um conjunto de condições sob as quais a composition é renderizada.
type Scenario struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`

	// XR substitui o XR base neste cenário.
	XR string `json:"xr,omitempty"`
	// Patch é um JSON merge patch aplicado sobre o XR.
	Patch map[string]any `json:"patch,omitempty"`
	// Context inicializa o contexto da pipeline, indexado pela chave do contexto.
	Context map[string]any `json:"context,omitempty"`
	// RequiredResources são arquivos ou diretórios de recursos que a pipeline
	// pode pedir (extra/required resources).
	RequiredResources []string `json:"requiredResources,omitempty"`
	// ObservedResources são arquivos ou diretórios de recursos compostos que
	// já existem quando a simulação começa.
	ObservedResources []string `json:"observedResources,omitempty"`
	// Mocks são avaliados antes dos mocks globais.
	Mocks []Mock `json:"mocks,omitempty"`
}

// Mock simula o estado observado dos recursos compostos que casam com ele.
type Mock struct {
	Match Match `json:"match,omitempty"`
	// Status é mesclado (deep merge) no status do recurso observado. Valores
	// string podem usar os placeholders {{name}}, {{kind}} e {{id}}.
	Status map[string]any `json:"status,omitempty"`
	// ReadyAfter é quantos reconciles o recurso precisa depois de aparecer
	// para receber o status e ficar Ready. Padrão 1.
	ReadyAfter int `json:"readyAfter,omitempty"`
	// NeverReady mantém os recursos casados sempre não-ready, por exemplo para
	// simular uma falha do provider.
	NeverReady bool `json:"neverReady,omitempty"`
}

// Match seleciona recursos compostos. Campos vazios casam com qualquer valor.
type Match struct {
	APIVersion   string `json:"apiVersion,omitempty"`
	Kind         string `json:"kind,omitempty"`
	ResourceName string `json:"resourceName,omitempty"`
}

// Matches indica se um recurso composto casa com o Match.
func (m Match) Matches(apiVersion, kind, resourceName string) bool {
	return (m.APIVersion == "" || m.APIVersion == apiVersion) &&
		(m.Kind == "" || m.Kind == kind) &&
		(m.ResourceName == "" || m.ResourceName == resourceName)
}

// Load lê um arquivo de simulação.
func Load(path string) (*Simulation, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return nil, fmt.Errorf("cannot read simulation file: %w", err)
	}
	s := &Simulation{}
	if err := yaml.UnmarshalStrict(b, s); err != nil {
		return nil, fmt.Errorf("cannot parse simulation file %s: %w", abs, err)
	}
	s.Path = abs
	s.Dir = filepath.Dir(abs)
	if s.MaxSteps <= 0 {
		s.MaxSteps = 10
	}
	if s.CrossplaneVersion == "" {
		s.CrossplaneVersion = "v2.4.0"
	}
	if s.Timeout == "" {
		s.Timeout = "1m"
	}
	if s.Composition == "" || s.XR == "" {
		return nil, fmt.Errorf("%s: composition and xr are required", abs)
	}
	if len(s.Scenarios) == 0 {
		s.Scenarios = []Scenario{{Name: "default"}}
	}
	seen := map[string]bool{}
	for _, sc := range s.Scenarios {
		if sc.Name == "" {
			return nil, fmt.Errorf("%s: every scenario needs a name", abs)
		}
		if seen[sc.Name] {
			return nil, fmt.Errorf("%s: duplicate scenario %q", abs, sc.Name)
		}
		seen[sc.Name] = true
	}
	return s, nil
}

// Abs resolve um caminho relativo ao arquivo de simulação.
func (s *Simulation) Abs(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(s.Dir, p)
}
