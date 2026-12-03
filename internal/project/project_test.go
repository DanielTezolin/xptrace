package project

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestFunctionNamesMatchCrossplaneCLI(t *testing.T) {
	// Nomes que o `crossplane composition generate`/`function generate` v2.5.0
	// escreveu na Composition do projeto de teste.
	cases := map[string]string{
		"example.com/my-org/demo-platform_compose-appstack":         "my-org-demo-platformcompose-appstack",
		"example.com/my-org/demo-platform_compose-postgres":         "my-org-demo-platformcompose-postgres",
		"xpkg.crossplane.io/crossplane-contrib/function-auto-ready": "crossplane-contrib-function-auto-ready",
		"localhost:5000/org/fn":                                     "org-fn",
	}
	for in, want := range cases {
		if got := ToDNSLabel(repositoryPath(in)); got != want {
			t.Errorf("%s: got %q, want %q", in, got, want)
		}
	}
}

func TestLoadDemoProject(t *testing.T) {
	p, err := Load("../../testdata/demo-platform/crossplane-project.yaml")
	if err != nil {
		t.Fatal(err)
	}
	fns, err := p.EmbeddedFunctions()
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, fn := range fns {
		if fn.Language != "go" {
			t.Fatalf("function %s: language %q", fn.Dir, fn.Language)
		}
		names[fn.Dir] = fn.Name
	}
	want := map[string]string{
		"compose-appstack": "my-org-demo-platformcompose-appstack",
		"compose-postgres": "my-org-demo-platformcompose-postgres",
	}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("embedded functions = %v, want %v", names, want)
	}
	deps := p.DependencyFunctions()
	if len(deps) != 1 || deps[0].Name != "crossplane-contrib-function-auto-ready" {
		t.Fatalf("unexpected dependencies: %+v", deps)
	}
	if provs := p.DependencyProviders(); len(provs) != 4 {
		t.Fatalf("unexpected providers: %v", provs)
	}
	// schemas/ é gerado (crossplane dependency update-cache) e não vai pro git.
	if _, err := os.Stat(filepath.Join(p.SchemasPath(), ".lock.json")); err != nil {
		t.Skip("schemas/.lock.json ausente: rode crossplane dependency update-cache no projeto de teste")
	}
	if v := p.LockedVersion(deps[0].Package); v == "" {
		t.Fatalf("expected a locked version for %s", deps[0].Package)
	}
}
