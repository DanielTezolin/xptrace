// Package sim simula reconciles sucessivos de um composite resource.
//
// Cada passo renderiza o XR recebendo, como recursos observados, os recursos
// compostos que os passos anteriores desejaram. Os providers são simulados por
// mocks: depois que um recurso existe por ReadyAfter reconciles, ele ganha um
// status e a condição Ready. O status vem do schema do CRD (schemas/json do
// projeto) quando existe: campos espelhados do spec recebem o valor do spec e
// saídas computadas (arn, endpoint…) recebem valores falsos únicos. Sem schema,
// só status.atProvider.id. O que o mock definir é mesclado por cima. O loop para num ponto fixo: quando o próximo render veria
// exatamente as mesmas entradas do último.
package sim

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/DanielTezolin/xptrace/internal/config"
	"github.com/DanielTezolin/xptrace/internal/model"
	"github.com/DanielTezolin/xptrace/internal/render"
	"github.com/DanielTezolin/xptrace/internal/schema"
)

// Simulator roda os cenários de um arquivo de simulação.
type Simulator struct {
	Sim           *config.Simulation
	Renderer      *render.Renderer
	FunctionsFile string
	// Schemas dá o status que cada provider escreveria. Pode ser nil.
	Schemas *schema.Index
	Log     func(format string, args ...any)
}

type tracked struct {
	name      string
	firstStep int
	desired   map[string]any
	seeded    bool // fornecido pelo cenário como já existente
	readyStep int
}

type valueRef struct {
	resource string
	path     string
}

// Run simula um cenário.
func (s *Simulator) Run(ctx context.Context, sc config.Scenario) model.Scenario {
	res := model.Scenario{Name: sc.Name, Description: sc.Description, Patch: sc.Patch, Context: sc.Context}
	logf := s.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}

	xr, err := s.loadXR(sc)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.XRSpec, _ = xr["spec"].(map[string]any)

	mocks := append(append([]config.Mock{}, sc.Mocks...), s.Sim.Mocks...)
	required := make([]string, 0, len(sc.RequiredResources))
	for _, r := range sc.RequiredResources {
		required = append(required, s.Sim.Abs(r))
	}

	state := map[string]*tracked{}
	for _, f := range sc.ObservedResources {
		objs, err := render.ReadYAMLObjects(s.Sim.Abs(f))
		if err != nil {
			res.Error = fmt.Sprintf("observedResources: %v", err)
			return res
		}
		for _, o := range objs {
			n := render.ResourceName(o)
			if n == "" {
				res.Error = fmt.Sprintf("observedResources: object without %s annotation", render.AnnotationResourceName)
				return res
			}
			state[n] = &tracked{name: n, desired: o, seeded: true}
		}
	}

	values := map[string]valueRef{}
	edges := map[string]model.Edge{}
	summary := map[string]*model.Resource{}
	var order []string
	prevInputs := ""
	noSchema := map[string]bool{}

	for i := 1; i <= s.Sim.MaxSteps; i++ {
		observed, ready, pending := s.observe(state, mocks, i, values, noSchema)
		inputs := hashOf(xr, observed)
		// Entradas iguais às do último render só significam fim se nenhum
		// provider simulado ainda vai mudar o status (readyAfter em curso): um
		// RDS "Creating" por vários reconciles dá entradas iguais seguidas.
		if inputs == prevInputs && !pending {
			res.Converged = true
			break
		}
		prevInputs = inputs

		start := time.Now()
		out, err := s.Renderer.Render(ctx, render.Input{
			XR:                xr,
			Composition:       s.Sim.Abs(s.Sim.Composition),
			FunctionsFile:     s.FunctionsFile,
			XRD:               s.Sim.Abs(s.Sim.XRD),
			Observed:          observed,
			RequiredResources: required,
			Context:           sc.Context,
			Timeout:           s.Sim.Timeout,
		})
		step := model.Step{Index: i, DurationMs: time.Since(start).Milliseconds()}
		if err != nil {
			step.Error = err.Error()
			res.Steps = append(res.Steps, step)
			res.Error = fmt.Sprintf("step %d: %v", i, err)
			break
		}
		logf("  [%s] step %d: %d desired resource(s) (%dms)", sc.Name, i, len(out.Composed), step.DurationMs)

		// Recursos removidos: desejados antes, não mais.
		for _, n := range sortedKeys(state) {
			t := state[n]
			if _, still := out.Composed[n]; still || t.seeded {
				continue
			}
			step.Resources = append(step.Resources, model.ResourceState{Name: n, Change: model.Removed, Ready: ready[n], Manifest: t.desired})
			if r := summary[n]; r != nil {
				r.RemovedStep = i
			}
			delete(state, n)
		}

		for _, n := range sortedKeys(out.Composed) {
			obj := out.Composed[n]
			rs := model.ResourceState{Name: n, Ready: ready[n], Manifest: obj}
			t, ok := state[n]
			switch {
			case !ok:
				rs.Change = model.Added
				t = &tracked{name: n, firstStep: i}
				state[n] = t
			case t.seeded:
				rs.Change = model.Changed
				rs.ChangedPaths = diffPaths("", withoutStatus(t.desired), obj)
				t.seeded = false
				t.firstStep = i
			default:
				rs.ChangedPaths = diffPaths("", t.desired, obj)
				rs.Change = model.Unchanged
				if len(rs.ChangedPaths) > 0 {
					rs.Change = model.Changed
				}
			}
			t.desired = obj
			step.Resources = append(step.Resources, rs)

			r := summary[n]
			if r == nil {
				av, _ := obj["apiVersion"].(string)
				k, _ := obj["kind"].(string)
				r = &model.Resource{Name: n, APIVersion: av, Kind: k, FirstStep: i}
				summary[n] = r
				order = append(order, n)
			}
			r.RemovedStep = 0
			if ready[n] && r.ReadyStep == 0 {
				r.ReadyStep = i
			}

			for path, v := range stringLeaves("", obj["spec"]) {
				ref, ok := values[v]
				if !ok || ref.resource == n {
					continue
				}
				key := ref.resource + "|" + n + "|spec" + path
				if _, seen := edges[key]; !seen {
					edges[key] = model.Edge{From: ref.resource, To: n, FromPath: ref.path, ToPath: "spec" + path, FirstStep: i, Kind: model.EdgeValue}
				}
			}
		}

		for _, e := range referenceEdges(out.Composed, i) {
			key := e.From + "|" + e.To + "|" + e.ToPath
			if _, seen := edges[key]; !seen {
				edges[key] = e
			}
		}

		for _, r := range out.Results {
			step.Results = append(step.Results, model.Result(r))
		}
		if st, ok := out.XR["status"].(map[string]any); ok {
			step.XRStatus = st
			step.XRReady = conditionTrue(st, "Ready")
			xr["status"] = st
		}
		res.Steps = append(res.Steps, step)
		res.Ready = step.XRReady
	}

	if !res.Converged && res.Error == "" {
		res.Error = fmt.Sprintf("did not converge in %d steps (a dependency that never becomes ready, or a loop in the function?)", s.Sim.MaxSteps)
	}

	for _, n := range order {
		res.Resources = append(res.Resources, *summary[n])
	}
	for _, k := range sortedKeys(noSchema) {
		res.Warnings = append(res.Warnings, model.Warning{
			Code:    model.WarnNoSchema,
			Detail:  k,
			Message: "no schema for " + k + ": only status.atProvider.id is faked (add a mock or `crossplane dependency add` its provider)",
		})
	}
	sort.SliceStable(res.Resources, func(a, b int) bool { return res.Resources[a].FirstStep < res.Resources[b].FirstStep })
	res.Edges = []model.Edge{}
	for _, e := range edges {
		res.Edges = append(res.Edges, e)
	}
	sort.Slice(res.Edges, func(a, b int) bool {
		if res.Edges[a].To != res.Edges[b].To {
			return res.Edges[a].To < res.Edges[b].To
		}
		return res.Edges[a].From < res.Edges[b].From
	})
	return res
}

// observe monta os recursos compostos observados que a pipeline vê no passo i.
// pending indica que algum recurso ainda vai ficar Ready em um passo futuro.
func (s *Simulator) observe(state map[string]*tracked, mocks []config.Mock, i int, values map[string]valueRef, noSchema map[string]bool) (out []map[string]any, ready map[string]bool, pending bool) {
	ready = map[string]bool{}
	for _, n := range sortedKeys(state) {
		t := state[n]
		obj := deepCopy(t.desired)
		if t.seeded {
			st, _ := obj["status"].(map[string]any)
			ready[n] = conditionTrue(st, "Ready")
			for p, v := range stringLeaves("", st) {
				values[v] = valueRef{resource: n, path: "status" + p}
			}
			out = append(out, obj)
			continue
		}

		av, _ := obj["apiVersion"].(string)
		kind, _ := obj["kind"].(string)
		m := config.Mock{ReadyAfter: 1}
		for _, c := range mocks {
			if c.Match.Matches(av, kind, n) {
				m = c
				if m.ReadyAfter <= 0 {
					m.ReadyAfter = 1
				}
				break
			}
		}

		age := i - t.firstStep
		status := map[string]any{}
		if !m.NeverReady && age < m.ReadyAfter {
			pending = true
		}
		if !m.NeverReady && age >= m.ReadyAfter {
			id := FakeID(kind, n)
			status = s.providerStatus(av, kind, n, id, obj, values, noSchema)
			mock, _ := substitute(m.Status, n, kind, id).(map[string]any)
			status = mergeMaps(status, mock)
			for p, v := range stringLeaves("", mock) {
				if len(v) >= 4 {
					values[v] = valueRef{resource: n, path: "status" + p}
				}
			}
			status["conditions"] = []any{
				condition("Ready", "True", "Available"),
				condition("Synced", "True", "ReconcileSuccess"),
			}
			ready[n] = true
		} else {
			status["conditions"] = []any{
				condition("Ready", "False", "Creating"),
				condition("Synced", "True", "ReconcileSuccess"),
			}
		}
		obj["status"] = status
		out = append(out, obj)
	}
	return out, ready, pending
}

// providerStatus é o status que o provider escreveria num MR pronto, antes dos
// mocks. Registra em values os valores falsos gerados, para inferir arestas.
func (s *Simulator) providerStatus(apiVersion, kind, name, id string, obj map[string]any, values map[string]valueRef, noSchema map[string]bool) map[string]any {
	values[id] = valueRef{resource: name, path: "status.atProvider.id"}
	spec, _ := obj["spec"].(map[string]any)
	at, gen := s.Schemas.AtProvider(apiVersion, kind, spec, func(path string) string {
		if path == "id" {
			return id
		}
		return id + "-" + strings.ToLower(strings.ReplaceAll(path, ".", "-"))
	})
	if at == nil {
		if s.Schemas != nil {
			noSchema[apiVersion+" "+kind] = true
		}
		return map[string]any{"atProvider": map[string]any{"id": id}}
	}
	at["id"] = id
	for _, g := range gen {
		values[g.Value] = valueRef{resource: name, path: "status." + g.Path}
	}
	return map[string]any{"atProvider": at}
}

// referenceEdges infere dependências por nome entre os recursos desejados num
// passo, comuns em composições que não copiam valores de status:
//   - um campo <algo>Ref.name do spec (providerConfigRef, *Ref) igual ao
//     metadata.name de outro recurso composto;
//   - um campo <algo>SecretRef.name igual à secret que outro recurso grava em
//     spec.writeConnectionSecretToRef.name.
func referenceEdges(composed map[string]map[string]any, step int) []model.Edge {
	byName := map[string]string{}   // metadata.name → recurso
	bySecret := map[string]string{} // secret gravada → recurso
	for _, n := range sortedKeys(composed) {
		obj := composed[n]
		if md, ok := obj["metadata"].(map[string]any); ok {
			if name, _ := md["name"].(string); name != "" {
				byName[name] = n
			}
		}
		if spec, ok := obj["spec"].(map[string]any); ok {
			if w, ok := spec["writeConnectionSecretToRef"].(map[string]any); ok {
				if name, _ := w["name"].(string); name != "" {
					bySecret[name] = n
				}
			}
		}
	}
	var out []model.Edge
	for _, n := range sortedKeys(composed) {
		for path, v := range stringLeaves("", composed[n]["spec"]) {
			if !strings.HasSuffix(path, "Ref.name") || strings.HasSuffix(path, ".writeConnectionSecretToRef.name") {
				continue
			}
			toPath := "spec" + path
			if strings.HasSuffix(path, "SecretRef.name") {
				if from, ok := bySecret[v]; ok && from != n {
					out = append(out, model.Edge{From: from, To: n, FromPath: "spec.writeConnectionSecretToRef.name", ToPath: toPath, FirstStep: step, Kind: model.EdgeSecret})
				}
				continue
			}
			if from, ok := byName[v]; ok && from != n {
				out = append(out, model.Edge{From: from, To: n, FromPath: "metadata.name", ToPath: toPath, FirstStep: step, Kind: model.EdgeRef})
			}
		}
	}
	return out
}

func (s *Simulator) loadXR(sc config.Scenario) (map[string]any, error) {
	path := s.Sim.Abs(s.Sim.XR)
	if sc.XR != "" {
		path = s.Sim.Abs(sc.XR)
	}
	objs, err := render.ReadYAMLObjects(path)
	if err != nil {
		return nil, fmt.Errorf("xr: %w", err)
	}
	if len(objs) == 0 {
		return nil, fmt.Errorf("xr: %s is empty", path)
	}
	xr := objs[0]
	if sc.Patch != nil {
		xr = mergeMaps(xr, sc.Patch)
	}
	return xr, nil
}

// FakeID é o id determinístico que o xptrace dá a um recurso mockado.
func FakeID(kind, name string) string {
	sum := sha256.Sum256([]byte(kind + "/" + name))
	return strings.ToLower(kind) + "-" + hex.EncodeToString(sum[:])[:8]
}

func condition(t, status, reason string) map[string]any {
	return map[string]any{"type": t, "status": status, "reason": reason, "lastTransitionTime": "2024-01-01T00:00:00Z"}
}

func conditionTrue(status map[string]any, t string) bool {
	cs, _ := status["conditions"].([]any)
	for _, c := range cs {
		m, _ := c.(map[string]any)
		if m["type"] == t {
			return m["status"] == "True"
		}
	}
	return false
}

// mergeMaps aplica patch sobre uma cópia de base com a semântica de JSON
// merge patch (null remove).
func mergeMaps(base, patch map[string]any) map[string]any {
	out := deepCopy(base)
	for k, pv := range patch {
		if pv == nil {
			delete(out, k)
			continue
		}
		pm, pIsMap := pv.(map[string]any)
		bm, bIsMap := out[k].(map[string]any)
		if pIsMap && bIsMap {
			out[k] = mergeMaps(bm, pm)
			continue
		}
		out[k] = deepCopyValue(pv)
	}
	return out
}

func substitute(v any, name, kind, id string) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, vv := range x {
			out[k] = substitute(vv, name, kind, id)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, vv := range x {
			out[i] = substitute(vv, name, kind, id)
		}
		return out
	case string:
		return strings.NewReplacer("{{name}}", name, "{{kind}}", kind, "{{id}}", id).Replace(x)
	case nil:
		return map[string]any{}
	default:
		return x
	}
}

// stringLeaves retorna todo valor string dentro de v, indexado pelo path.
func stringLeaves(prefix string, v any) map[string]string {
	out := map[string]string{}
	var walk func(p string, v any)
	walk = func(p string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, vv := range x {
				if k == "conditions" {
					continue
				}
				walk(p+"."+k, vv)
			}
		case []any:
			for i, vv := range x {
				walk(fmt.Sprintf("%s[%d]", p, i), vv)
			}
		case string:
			out[p] = x
		}
	}
	walk(prefix, v)
	return out
}

// diffPaths lista os paths cujos valores diferem entre a e b.
func diffPaths(prefix string, a, b any) []string {
	if reflect.DeepEqual(a, b) {
		return nil
	}
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if !aok || !bok {
		if prefix == "" {
			prefix = "."
		}
		return []string{strings.TrimPrefix(prefix, ".")}
	}
	keys := map[string]bool{}
	for k := range am {
		keys[k] = true
	}
	for k := range bm {
		keys[k] = true
	}
	var out []string
	for _, k := range sortedKeys(keys) {
		out = append(out, diffPaths(prefix+"."+k, am[k], bm[k])...)
	}
	return out
}

func withoutStatus(o map[string]any) map[string]any {
	c := deepCopy(o)
	delete(c, "status")
	return c
}

func hashOf(vs ...any) string {
	h := sha256.New()
	for _, v := range vs {
		b, _ := json.Marshal(v) // encoding/json ordena as chaves dos maps
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func deepCopy(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return deepCopyValue(m).(map[string]any)
}

func deepCopyValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, vv := range x {
			out[k] = deepCopyValue(vv)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, vv := range x {
			out[i] = deepCopyValue(vv)
		}
		return out
	default:
		return x
	}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// CompositionInfo extrai o que o relatório mostra sobre uma Composition.
func CompositionInfo(path string) (name, compositeKind string, pipeline []model.PipelineStep, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", nil, err
	}
	c := struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec struct {
			CompositeTypeRef struct {
				APIVersion string `json:"apiVersion"`
				Kind       string `json:"kind"`
			} `json:"compositeTypeRef"`
			Pipeline []struct {
				Step        string `json:"step"`
				FunctionRef struct {
					Name string `json:"name"`
				} `json:"functionRef"`
			} `json:"pipeline"`
		} `json:"spec"`
	}{}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return "", "", nil, fmt.Errorf("cannot parse composition %s: %w", path, err)
	}
	for _, p := range c.Spec.Pipeline {
		pipeline = append(pipeline, model.PipelineStep{Step: p.Step, Function: p.FunctionRef.Name})
	}
	return c.Metadata.Name, c.Spec.CompositeTypeRef.Kind, pipeline, nil
}
