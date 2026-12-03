package schema

import (
	"reflect"
	"testing"
)

func TestFileName(t *testing.T) {
	got := FileName("ec2.aws.m.upbound.io/v1beta1", "VPC")
	if want := "io-upbound-m-aws-ec2-v1beta1-VPC.schema.json"; got != want {
		t.Fatalf("FileName = %q, want %q", got, want)
	}
	if FileName("v1", "ConfigMap") != "" {
		t.Fatal("apiVersion sem grupo deveria dar \"\"")
	}
}

func TestAtProvider(t *testing.T) {
	idx, err := Open("testdata")
	if err != nil || idx == nil {
		t.Fatalf("Open: %v %v", idx, err)
	}
	spec := map[string]any{"forProvider": map[string]any{
		"region":             "us-east-1",
		"cidrBlock":          "10.0.0.0/16",
		"enableDnsHostnames": true,
		"tags":               map[string]any{"team": "x"},
	}}
	got, gen := idx.AtProvider("ec2.aws.m.upbound.io/v1beta1", "VPC", spec, func(p string) string { return "fake-" + p })

	want := map[string]any{
		// espelhos do spec: copiados quando definidos, omitidos quando não
		"region":             "us-east-1",
		"cidrBlock":          "10.0.0.0/16",
		"enableDnsHostnames": true,
		"tags":               map[string]any{"team": "x"},
		// saídas computadas (só existem no status): strings falsas
		"arn":      "fake-arn",
		"id":       "fake-id",
		"ownerId":  "fake-ownerId",
		"endpoint": map[string]any{"address": "fake-endpoint.address"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("AtProvider =\n%v\nwant\n%v", got, want)
	}
	var paths []string
	for _, g := range gen {
		paths = append(paths, g.Path)
	}
	wantPaths := []string{"atProvider.arn", "atProvider.endpoint.address", "atProvider.id", "atProvider.ownerId"}
	if !reflect.DeepEqual(paths, wantPaths) {
		t.Fatalf("generated = %v, want %v", paths, wantPaths)
	}
}

func TestMissing(t *testing.T) {
	idx, _ := Open("testdata")
	if idx.Has("ec2.aws.m.upbound.io/v1beta1", "Subnet") {
		t.Fatal("Subnet não tem schema no testdata")
	}
	if at, _ := idx.AtProvider("ec2.aws.m.upbound.io/v1beta1", "Subnet", nil, nil); at != nil {
		t.Fatal("sem schema deveria retornar nil")
	}
	var nilIdx *Index
	if at, _ := nilIdx.AtProvider("a/v1", "B", nil, nil); at != nil || nilIdx.Has("a/v1", "B") {
		t.Fatal("Index nil deveria ser seguro")
	}
	if idx, err := Open("nao-existe"); idx != nil || err != nil {
		t.Fatal("diretório inexistente deveria dar nil, nil")
	}
}
