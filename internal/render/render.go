// Package render roda um reconcile via `crossplane composition render`.
// O crossplane CLI é o único contrato: o xptrace nunca importa o código dele.
package render

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// AnnotationResourceName é a annotation que dá nome a um recurso composto.
const AnnotationResourceName = "crossplane.io/composition-resource-name"

// Input de uma chamada de render.
type Input struct {
	XR                map[string]any
	Composition       string
	FunctionsFile     string
	XRD               string
	Observed          []map[string]any
	ObservedFiles     []string
	RequiredResources []string
	Context           map[string]any
	Timeout           string
}

// Output de uma chamada de render.
type Output struct {
	XR       map[string]any
	Composed map[string]map[string]any // indexado pelo nome do recurso na composition
	Results  []Result
}

// Result é um result de function como impresso pelo render -r.
type Result struct {
	Severity string
	Reason   string
	Message  string
	Step     string
}

// Renderer executa renders com um crossplane CLI. O engine roda a partir de um
// binário local (Engine) ou, se Engine for "", em Docker (Image, na rede
// Network).
type Renderer struct {
	CLI     string // crossplane CLI (v2.5.x), padrão "crossplane"
	Engine  string // binário local do engine do Crossplane
	Image   string // imagem do engine quando roda em Docker
	Network string // rede Docker onde o engine alcança as functions
	// WorkDir guarda os arquivos temporários de cada chamada.
	WorkDir string
}

var stepPrefix = regexp.MustCompile(`^Pipeline step "([^"]+)": `)

// Render roda um único reconcile.
func (r *Renderer) Render(ctx context.Context, in Input) (*Output, error) {
	dir, err := os.MkdirTemp(r.WorkDir, "step-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	xrPath := filepath.Join(dir, "xr.yaml")
	if err := writeYAML(xrPath, in.XR); err != nil {
		return nil, err
	}

	cli := r.CLI
	if cli == "" {
		cli = "crossplane"
	}
	args := []string{"composition", "render", xrPath, in.Composition, in.FunctionsFile,
		"--include-function-results",
	}
	if r.Engine != "" {
		args = append(args, "--crossplane-binary", r.Engine)
	} else {
		if r.Image != "" {
			args = append(args, "--crossplane-image", r.Image)
		}
		if r.Network != "" {
			args = append(args, "--crossplane-docker-network", r.Network)
		}
	}
	if in.Timeout != "" {
		args = append(args, "--timeout", in.Timeout)
	}
	if in.XRD != "" {
		args = append(args, "--xrd", in.XRD)
	}

	if len(in.Observed) > 0 || len(in.ObservedFiles) > 0 {
		obsDir := filepath.Join(dir, "observed")
		if err := os.MkdirAll(obsDir, 0o755); err != nil {
			return nil, err
		}
		for i, o := range in.Observed {
			if err := writeYAML(filepath.Join(obsDir, fmt.Sprintf("%03d.yaml", i)), o); err != nil {
				return nil, err
			}
		}
		for i, f := range in.ObservedFiles {
			if err := copyYAMLs(f, obsDir, fmt.Sprintf("seed-%03d", i)); err != nil {
				return nil, err
			}
		}
		args = append(args, "--observed-resources", obsDir)
	}
	for _, rr := range in.RequiredResources {
		args = append(args, "--required-resources", rr)
	}
	if len(in.Context) > 0 {
		keys := make([]string, 0, len(in.Context))
		for k := range in.Context {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var pairs []string
		for i, k := range keys {
			p := filepath.Join(dir, fmt.Sprintf("context-%d.json", i))
			b, err := json.Marshal(in.Context[k])
			if err != nil {
				return nil, err
			}
			if err := os.WriteFile(p, b, 0o644); err != nil {
				return nil, err
			}
			pairs = append(pairs, k+"="+p)
		}
		args = append(args, "--context-files", strings.Join(pairs, ";"))
	}

	cmd := exec.CommandContext(ctx, cli, args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		msg = strings.TrimPrefix(msg, "crossplane: error: ")
		return nil, fmt.Errorf("%s", firstNonEmpty(msg, err.Error()))
	}
	return parse(stdout.Bytes())
}

func parse(b []byte) (*Output, error) {
	out := &Output{Composed: map[string]map[string]any{}}
	for _, doc := range splitYAML(b) {
		obj := map[string]any{}
		if err := yaml.Unmarshal(doc, &obj); err != nil {
			return nil, fmt.Errorf("cannot parse render output: %w", err)
		}
		if len(obj) == 0 {
			continue
		}
		apiVersion, _ := obj["apiVersion"].(string)
		kind, _ := obj["kind"].(string)
		switch {
		case strings.HasPrefix(apiVersion, "render.crossplane.io/") && kind == "Result":
			res := Result{}
			res.Severity, _ = obj["severity"].(string)
			res.Reason, _ = obj["reason"].(string)
			res.Message, _ = obj["message"].(string)
			if m := stepPrefix.FindStringSubmatch(res.Message); m != nil {
				res.Step = m[1]
				res.Message = strings.TrimPrefix(res.Message, m[0])
			}
			out.Results = append(out.Results, res)
		case strings.HasPrefix(apiVersion, "render.crossplane.io/"):
			// Contexto e outros metadados do render: ignorados por enquanto.
		default:
			if n := resourceName(obj); n != "" {
				out.Composed[n] = obj
			} else if out.XR == nil {
				out.XR = obj
			}
		}
	}
	if out.XR == nil {
		return nil, fmt.Errorf("render output has no composite resource")
	}
	return out, nil
}

func resourceName(obj map[string]any) string {
	md, _ := obj["metadata"].(map[string]any)
	ann, _ := md["annotations"].(map[string]any)
	n, _ := ann[AnnotationResourceName].(string)
	return n
}

// ResourceName retorna o nome do recurso na composition de um objeto.
func ResourceName(obj map[string]any) string { return resourceName(obj) }

func splitYAML(b []byte) [][]byte {
	var docs [][]byte
	var cur bytes.Buffer
	for _, line := range bytes.SplitAfter(b, []byte("\n")) {
		if bytes.Equal(bytes.TrimRight(line, "\r\n"), []byte("---")) {
			docs = append(docs, append([]byte(nil), cur.Bytes()...))
			cur.Reset()
			continue
		}
		cur.Write(line)
	}
	return append(docs, cur.Bytes())
}

// ReadYAMLObjects lê todos os objetos de um arquivo ou diretório YAML.
func ReadYAMLObjects(path string) ([]map[string]any, error) {
	var files []string
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if !e.IsDir() && (strings.HasSuffix(e.Name(), ".yaml") || strings.HasSuffix(e.Name(), ".yml")) {
				files = append(files, filepath.Join(path, e.Name()))
			}
		}
	} else {
		files = []string{path}
	}
	var out []map[string]any
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		for _, doc := range splitYAML(b) {
			obj := map[string]any{}
			if err := yaml.Unmarshal(doc, &obj); err != nil {
				return nil, fmt.Errorf("%s: %w", f, err)
			}
			if len(obj) > 0 {
				out = append(out, obj)
			}
		}
	}
	return out, nil
}

func copyYAMLs(src, dstDir, prefix string) error {
	objs, err := ReadYAMLObjects(src)
	if err != nil {
		return err
	}
	for i, o := range objs {
		if err := writeYAML(filepath.Join(dstDir, fmt.Sprintf("%s-%03d.yaml", prefix, i)), o); err != nil {
			return err
		}
	}
	return nil
}

func writeYAML(path string, obj any) error {
	b, err := yaml.Marshal(obj)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}
