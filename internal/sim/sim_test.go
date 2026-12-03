package sim

import (
	"reflect"
	"testing"

	"github.com/DanielTezolin/xptrace/internal/model"
)

func TestMergeMaps(t *testing.T) {
	base := map[string]any{"spec": map[string]any{"a": 1, "b": map[string]any{"c": true}, "d": "x"}}
	got := mergeMaps(base, map[string]any{"spec": map[string]any{"b": map[string]any{"e": 2}, "d": nil}})
	want := map[string]any{"spec": map[string]any{"a": 1, "b": map[string]any{"c": true, "e": 2}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if _, ok := base["spec"].(map[string]any)["d"]; !ok {
		t.Fatal("mergeMaps mutated its input")
	}
}

func TestDiffPaths(t *testing.T) {
	a := map[string]any{"spec": map[string]any{"x": 1, "y": []any{"a"}}}
	b := map[string]any{"spec": map[string]any{"x": 2, "y": []any{"a"}, "z": true}}
	got := diffPaths("", a, b)
	want := []string{"spec.x", "spec.z"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestSubstituteAndFakeID(t *testing.T) {
	id := FakeID("Instance", "database")
	if id != FakeID("Instance", "database") || id[:9] != "instance-" {
		t.Fatalf("FakeID not deterministic or badly formed: %s", id)
	}
	got := substitute(map[string]any{"addr": "{{name}}.{{kind}}.{{id}}"}, "db", "Instance", "i-1")
	if got.(map[string]any)["addr"] != "db.Instance.i-1" {
		t.Fatalf("got %v", got)
	}
}

func TestReferenceEdges(t *testing.T) {
	composed := map[string]map[string]any{
		"db": {"metadata": map[string]any{"name": "orders-xyz"}, "spec": map[string]any{
			"forProvider":                map[string]any{"passwordSecretRef": map[string]any{"name": "orders-db-master"}},
			"writeConnectionSecretToRef": map[string]any{"name": "orders-db-conn"},
		}},
		"sql-config": {"metadata": map[string]any{"name": "orders-sql"}, "spec": map[string]any{
			"credentials": map[string]any{"connectionSecretRef": map[string]any{"name": "orders-db-conn"}},
		}},
		"app-user": {"metadata": map[string]any{"name": "orders-app"}, "spec": map[string]any{
			"providerConfigRef":          map[string]any{"name": "orders-sql", "kind": "ProviderConfig"},
			"writeConnectionSecretToRef": map[string]any{"name": "orders-app-user"},
		}},
		// referência a algo que não é composto aqui: sem aresta
		"other": {"spec": map[string]any{"providerConfigRef": map[string]any{"name": "default"}}},
	}
	got := map[string]model.EdgeKind{}
	for _, e := range referenceEdges(composed, 3) {
		got[e.From+"→"+e.To+" "+e.FromPath+"→"+e.ToPath] = e.Kind
		if e.FirstStep != 3 {
			t.Errorf("FirstStep = %d", e.FirstStep)
		}
	}
	want := map[string]model.EdgeKind{
		"db→sql-config spec.writeConnectionSecretToRef.name→spec.credentials.connectionSecretRef.name": model.EdgeSecret,
		"sql-config→app-user metadata.name→spec.providerConfigRef.name":                                model.EdgeRef,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("referenceEdges =\n%v\nwant\n%v", got, want)
	}
}
