// Package model é o documento JSON que o xptrace gera e o viewer lê.
package model

// Report é o resultado de simular todos os cenários de um arquivo de simulação.
type Report struct {
	Tool              string         `json:"tool"`
	GeneratedAt       string         `json:"generatedAt"`
	Project           string         `json:"project"`
	ProjectRoot       string         `json:"projectRoot"`
	Composition       string         `json:"composition"`
	CompositeKind     string         `json:"compositeKind"`
	CrossplaneVersion string         `json:"crossplaneVersion"`
	Functions         []Function     `json:"functions"`
	Pipeline          []PipelineStep `json:"pipeline"`
	Scenarios         []Scenario     `json:"scenarios"`
	Warnings          []Warning      `json:"warnings,omitempty"`
	DurationMs        int64          `json:"durationMs"`
}

// Function disponível para a pipeline.
type Function struct {
	Name    string `json:"name"`
	Origin  string `json:"origin"`
	Package string `json:"package"`
	Source  string `json:"source,omitempty"`
}

// PipelineStep da Composition.
type PipelineStep struct {
	Step     string `json:"step"`
	Function string `json:"function"`
}

// Scenario é o histórico simulado de um conjunto de condições.
type Scenario struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Patch       map[string]any `json:"patch,omitempty"`
	Context     map[string]any `json:"context,omitempty"`
	XRSpec      map[string]any `json:"xrSpec,omitempty"`

	Converged bool      `json:"converged"`
	Ready     bool      `json:"ready"`
	Error     string    `json:"error,omitempty"`
	Warnings  []Warning `json:"warnings,omitempty"`

	Steps     []Step     `json:"steps"`
	Resources []Resource `json:"resources"`
	Edges     []Edge     `json:"edges"`
}

// Change de um recurso composto entre dois passos consecutivos.
type Change string

// Tipos de Change.
const (
	Added     Change = "added"
	Changed   Change = "changed"
	Unchanged Change = "unchanged"
	Removed   Change = "removed"
)

// Step é um reconcile simulado.
type Step struct {
	Index      int             `json:"index"`
	DurationMs int64           `json:"durationMs"`
	Resources  []ResourceState `json:"resources"`
	Results    []Result        `json:"results"`
	XRStatus   map[string]any  `json:"xrStatus,omitempty"`
	XRReady    bool            `json:"xrReady"`
	Error      string          `json:"error,omitempty"`
}

// ResourceState é um recurso composto como desejado em um passo.
type ResourceState struct {
	Name         string   `json:"name"`
	Change       Change   `json:"change"`
	ChangedPaths []string `json:"changedPaths,omitempty"`
	// Ready indica se o recurso estava observado como Ready quando este passo
	// renderizou (ou seja, o que a pipeline viu).
	Ready    bool           `json:"ready"`
	Manifest map[string]any `json:"manifest,omitempty"`
}

// Resource resume um recurso composto ao longo do cenário inteiro.
type Resource struct {
	Name       string `json:"name"`
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	FirstStep  int    `json:"firstStep"`
	// RemovedStep é o passo em que o recurso deixou de ser desejado, ou 0.
	RemovedStep int `json:"removedStep,omitempty"`
	// ReadyStep é o primeiro passo em que a pipeline o viu Ready, ou 0.
	ReadyStep int `json:"readyStep,omitempty"`
}

// Edge é uma dependência inferida pelo xptrace entre dois recursos compostos.
type Edge struct {
	From      string   `json:"from"`
	To        string   `json:"to"`
	FromPath  string   `json:"fromPath"`
	ToPath    string   `json:"toPath"`
	FirstStep int      `json:"firstStep"`
	Kind      EdgeKind `json:"kind"`
}

// EdgeKind diz como a dependência foi inferida.
type EdgeKind string

// Tipos de Edge.
const (
	// EdgeValue: um valor do status (mockado) de From aparece no spec de To.
	EdgeValue EdgeKind = "value"
	// EdgeRef: um campo *Ref.name do spec de To é o metadata.name de From.
	EdgeRef EdgeKind = "ref"
	// EdgeSecret: To lê (…SecretRef.name) a secret que From grava
	// (spec.writeConnectionSecretToRef.name).
	EdgeSecret EdgeKind = "secret"
)

// Warning é um aviso sobre a simulação. Code e Detail deixam o viewer escrever o
// texto no idioma dele; Message é o texto em inglês do CLI.
type Warning struct {
	Code    string `json:"code"`
	Detail  string `json:"detail,omitempty"`
	Message string `json:"message"`
}

// Códigos de Warning.
const (
	// WarnNoSchema: um kind composto não tem schema; Detail = "apiVersion kind".
	WarnNoSchema = "no-schema"
	// WarnNoSchemasDir: providers declarados sem schemas/json; Detail = caminho.
	WarnNoSchemasDir = "no-schemas-dir"
)

// Result é um evento emitido pela pipeline.
type Result struct {
	Severity string `json:"severity"`
	Reason   string `json:"reason,omitempty"`
	Message  string `json:"message"`
	Step     string `json:"step,omitempty"`
}
