// Package project lê um Crossplane Project (crossplane-project.yaml) do mesmo
// jeito que o crossplane CLI, sem depender do código interno dele.
package project

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// FileName é o arquivo de metadados do Crossplane Project.
const FileName = "crossplane-project.yaml"

// Project é o subconjunto do Project dev.crossplane.io/v1alpha1 que o xptrace usa.
type Project struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Repository   string       `json:"repository"`
		Dependencies []Dependency `json:"dependencies,omitempty"`
		Functions    []Function   `json:"functions,omitempty"`
		Paths        *Paths       `json:"paths,omitempty"`
	} `json:"spec"`

	// Root é o diretório que contém o crossplane-project.yaml.
	Root string `json:"-"`
}

// Dependency de um projeto. Só dependências xpkg importam para o render.
type Dependency struct {
	Type string `json:"type"`
	Xpkg *struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Package    string `json:"package"`
		Version    string `json:"version"`
	} `json:"xpkg,omitempty"`
}

// Function declarada explicitamente no projeto.
type Function struct {
	Source    string `json:"source"`
	Directory *struct {
		Name string `json:"name"`
	} `json:"directory,omitempty"`
	Tarball *struct {
		Name string `json:"name"`
	} `json:"tarball,omitempty"`
}

// Paths do projeto, todos relativos à raiz.
type Paths struct {
	APIs      string `json:"apis,omitempty"`
	Functions string `json:"functions,omitempty"`
	Examples  string `json:"examples,omitempty"`
	Schemas   string `json:"schemas,omitempty"`
}

// EmbeddedFunction é uma function cujo código fica no próprio projeto.
type EmbeddedFunction struct {
	// Dir é o nome do diretório dentro do path de functions.
	Dir string
	// Path é o caminho absoluto do código da function.
	Path string
	// Language é a linguagem detectada ("go" ou "unknown").
	Language string
	// Name é o nome que a functionRef da Composition usa para ela.
	Name string
	// Package é a imagem que o crossplane CLI buildaria para ela.
	Package string
}

// DependencyFunction é uma function baixada de um registry.
type DependencyFunction struct {
	Name       string
	Package    string
	Constraint string
}

// Find sobe a partir de dir até encontrar o crossplane-project.yaml.
func Find(dir string) (string, error) {
	d, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		p := filepath.Join(d, FileName)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", fmt.Errorf("no %s found in %s or any parent directory", FileName, dir)
		}
		d = parent
	}
}

// Load faz o parse de um crossplane-project.yaml.
func Load(path string) (*Project, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	p := &Project{}
	if err := yaml.Unmarshal(b, p); err != nil {
		return nil, fmt.Errorf("cannot parse %s: %w", path, err)
	}
	if p.Kind != "Project" || !strings.HasPrefix(p.APIVersion, "dev.crossplane.io/") {
		return nil, fmt.Errorf("%s is not a dev.crossplane.io Project (got %s %s)", path, p.APIVersion, p.Kind)
	}
	if p.Spec.Repository == "" {
		return nil, fmt.Errorf("%s: spec.repository is required", path)
	}
	p.Root = filepath.Dir(path)
	return p, nil
}

func (p *Project) path(get func(*Paths) string, def string) string {
	v := ""
	if p.Spec.Paths != nil {
		v = get(p.Spec.Paths)
	}
	if v == "" {
		v = def
	}
	return filepath.Join(p.Root, v)
}

// FunctionsPath é o caminho absoluto do diretório de functions do projeto.
func (p *Project) FunctionsPath() string {
	return p.path(func(x *Paths) string { return x.Functions }, "functions")
}

// APIsPath é o caminho absoluto do diretório de apis do projeto.
func (p *Project) APIsPath() string {
	return p.path(func(x *Paths) string { return x.APIs }, "apis")
}

// SchemasPath é o caminho absoluto do diretório de schemas do projeto.
func (p *Project) SchemasPath() string {
	return p.path(func(x *Paths) string { return x.Schemas }, "schemas")
}

// EmbeddedFunctions lista as functions que o projeto builda a partir do código,
// seguindo as regras do CLI: spec.functions explícito tem prioridade; senão,
// todo subdiretório do path de functions é uma function.
func (p *Project) EmbeddedFunctions() ([]EmbeddedFunction, error) {
	var dirs []string
	if len(p.Spec.Functions) > 0 {
		for _, f := range p.Spec.Functions {
			switch {
			case f.Source == "Directory" && f.Directory != nil:
				dirs = append(dirs, f.Directory.Name)
			case f.Source == "Tarball":
				return nil, fmt.Errorf("embedded function with source Tarball is not supported yet")
			}
		}
	} else {
		entries, err := os.ReadDir(p.FunctionsPath())
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				dirs = append(dirs, e.Name())
			}
		}
	}
	sort.Strings(dirs)

	out := make([]EmbeddedFunction, 0, len(dirs))
	for _, d := range dirs {
		path := filepath.Join(p.FunctionsPath(), d)
		lang := "unknown"
		if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
			lang = "go"
		}
		pkg := p.Spec.Repository + "_" + d
		out = append(out, EmbeddedFunction{
			Dir:      d,
			Path:     path,
			Language: lang,
			Name:     ToDNSLabel(repositoryPath(pkg)),
			Package:  pkg,
		})
	}
	return out, nil
}

// DependencyProviders lista os pacotes xpkg do projeto do tipo Provider.
func (p *Project) DependencyProviders() []string {
	var out []string
	for _, d := range p.Spec.Dependencies {
		if d.Type == "xpkg" && d.Xpkg != nil && d.Xpkg.Kind == "Provider" {
			out = append(out, d.Xpkg.Package)
		}
	}
	return out
}

// DependencyFunctions lista as dependências xpkg do projeto do tipo Function.
func (p *Project) DependencyFunctions() []DependencyFunction {
	var out []DependencyFunction
	for _, d := range p.Spec.Dependencies {
		if d.Type != "xpkg" || d.Xpkg == nil || d.Xpkg.Kind != "Function" {
			continue
		}
		out = append(out, DependencyFunction{
			Name:       ToDNSLabel(repositoryPath(d.Xpkg.Package)),
			Package:    d.Xpkg.Package,
			Constraint: d.Xpkg.Version,
		})
	}
	return out
}

// LockedVersion retorna a versão em que o crossplane CLI travou uma dependência
// no schemas/.lock.json, se houver.
func (p *Project) LockedVersion(pkg string) string {
	b, err := os.ReadFile(filepath.Join(p.SchemasPath(), ".lock.json"))
	if err != nil {
		return ""
	}
	lock := struct {
		Packages map[string]string `json:"packages"`
	}{}
	if json.Unmarshal(b, &lock) != nil {
		return ""
	}
	prefix := "xpkg://" + pkg + ":"
	for k := range lock.Packages {
		if strings.HasPrefix(k, prefix) {
			return strings.TrimPrefix(k, prefix)
		}
	}
	return ""
}

// repositoryPath remove o host do registry de uma referência de pacote, como
// faz o RepositoryStr do go-containerregistry.
func repositoryPath(ref string) string {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) == 2 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		return parts[1]
	}
	return ref
}

// ToDNSLabel espelha o xpkg.ToDNSLabel do crossplane-runtime, que o CLI usa
// para nomear functions.
func ToDNSLabel(s string) string {
	var cut strings.Builder
	for i := range s {
		b := s[i]
		if ('a' <= b && b <= 'z') || ('0' <= b && b <= '9') {
			cut.WriteByte(b)
		}
		if (b == '.' || b == '/' || b == ':' || b == '-') && (i != 0 && i != 62 && i != len(s)-1) {
			cut.WriteByte('-')
		}
		if i == 62 {
			break
		}
	}
	return strings.Trim(cut.String(), "-")
}
