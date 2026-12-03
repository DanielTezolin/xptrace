package project

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFunctionNamesMatchCrossplaneCLI(t *testing.T) {
	// Nomes que o `crossplane composition generate`/`function generate` v2.5.0
	// escreveu na Composition do projeto de teste.
	cases := map[string]string{
		"example.com/my-org/demo-platform_compose-appstack":         "my-org-demo-platformcompose-appstack",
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
	if len(fns) != 1 || fns[0].Language != "go" || fns[0].Name != "my-org-demo-platformcompose-appstack" {
		t.Fatalf("unexpected embedded functions: %+v", fns)
	}
	deps := p.DependencyFunctions()
	if len(deps) != 1 || deps[0].Name != "crossplane-contrib-function-auto-ready" {
		t.Fatalf("unexpected dependencies: %+v", deps)
	}
	if provs := p.DependencyProviders(); len(provs) != 3 {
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
