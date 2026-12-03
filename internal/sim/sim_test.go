package sim

import (
	"reflect"
	"testing"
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
