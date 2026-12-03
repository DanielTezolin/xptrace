// Package golden tira um snapshot do que cada cenário compõe para o CI pegar
// mudanças não intencionais: um recurso que aparece, some, muda de passo de
// reconcile ou muda o spec final.
package golden

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"

	"github.com/DanielTezolin/xptrace/internal/model"
)

// File é o snapshot golden.
type File struct {
	Scenarios map[string]Scenario `json:"scenarios"`
}

// Scenario é o snapshot de um cenário.
type Scenario struct {
	Converged bool                `json:"converged"`
	Ready     bool                `json:"ready"`
	Steps     int                 `json:"steps"`
	Error     string              `json:"error,omitempty"`
	Resources map[string]Resource `json:"resources"`
}

// Resource é o snapshot de um recurso.
type Resource struct {
	APIVersion  string `json:"apiVersion"`
	Kind        string `json:"kind"`
	FirstStep   int    `json:"firstStep"`
	RemovedStep int    `json:"removedStep,omitempty"`
	Spec        any    `json:"spec,omitempty"`
}

// FromReport monta um snapshot a partir de um relatório.
func FromReport(r *model.Report) *File {
	f := &File{Scenarios: map[string]Scenario{}}
	for _, sc := range r.Scenarios {
		gs := Scenario{Converged: sc.Converged, Ready: sc.Ready, Steps: len(sc.Steps), Error: sc.Error, Resources: map[string]Resource{}}
		final := map[string]any{}
		for _, st := range sc.Steps {
			for _, rs := range st.Resources {
				if rs.Change == model.Removed {
					delete(final, rs.Name)
					continue
				}
				final[rs.Name] = rs.Manifest["spec"]
			}
		}
		for _, res := range sc.Resources {
			gs.Resources[res.Name] = Resource{
				APIVersion: res.APIVersion, Kind: res.Kind,
				FirstStep: res.FirstStep, RemovedStep: res.RemovedStep,
				Spec: final[res.Name],
			}
		}
		f.Scenarios[sc.Name] = gs
	}
	return f
}

// Load lê um snapshot.
func Load(path string) (*File, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f := &File{}
	return f, json.Unmarshal(b, f)
}

// Write grava um snapshot.
func (f *File) Write(path string) error {
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// Diff explica, de forma legível, como got difere de want.
func Diff(want, got *File) []string {
	var out []string
	for _, name := range keys(want.Scenarios, got.Scenarios) {
		w, wok := want.Scenarios[name]
		g, gok := got.Scenarios[name]
		switch {
		case !gok:
			out = append(out, fmt.Sprintf("[%s] scenario removed", name))
			continue
		case !wok:
			out = append(out, fmt.Sprintf("[%s] new scenario (run with --update)", name))
			continue
		}
		if w.Converged != g.Converged {
			out = append(out, fmt.Sprintf("[%s] converged: %v → %v", name, w.Converged, g.Converged))
		}
		if w.Ready != g.Ready {
			out = append(out, fmt.Sprintf("[%s] XR ready: %v → %v", name, w.Ready, g.Ready))
		}
		if w.Steps != g.Steps {
			out = append(out, fmt.Sprintf("[%s] steps to converge: %d → %d", name, w.Steps, g.Steps))
		}
		if w.Error != g.Error {
			out = append(out, fmt.Sprintf("[%s] error: %q → %q", name, w.Error, g.Error))
		}
		for _, rn := range keys(w.Resources, g.Resources) {
			wr, wok := w.Resources[rn]
			gr, gok := g.Resources[rn]
			switch {
			case !gok:
				out = append(out, fmt.Sprintf("[%s] MR %s (%s) is no longer composed", name, rn, wr.Kind))
			case !wok:
				out = append(out, fmt.Sprintf("[%s] new MR: %s (%s) at step %d", name, rn, gr.Kind, gr.FirstStep))
			default:
				if wr.Kind != gr.Kind || wr.APIVersion != gr.APIVersion {
					out = append(out, fmt.Sprintf("[%s] %s changed type: %s/%s → %s/%s", name, rn, wr.APIVersion, wr.Kind, gr.APIVersion, gr.Kind))
				}
				if wr.FirstStep != gr.FirstStep {
					out = append(out, fmt.Sprintf("[%s] %s now appears at step %d (was %d)", name, rn, gr.FirstStep, wr.FirstStep))
				}
				if wr.RemovedStep != gr.RemovedStep {
					out = append(out, fmt.Sprintf("[%s] %s removedStep: %d → %d", name, rn, wr.RemovedStep, gr.RemovedStep))
				}
				if !reflect.DeepEqual(normalize(wr.Spec), normalize(gr.Spec)) {
					out = append(out, fmt.Sprintf("[%s] final spec of %s changed", name, rn))
				}
			}
		}
	}
	return out
}

// normalize passa o valor por JSON e de volta para que números sejam iguais
// independentemente da origem.
func normalize(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func keys[V any](a, b map[string]V) []string {
	seen := map[string]bool{}
	for k := range a {
		seen[k] = true
	}
	for k := range b {
		seen[k] = true
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
