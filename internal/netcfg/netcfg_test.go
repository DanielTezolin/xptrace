package netcfg

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRewrite(t *testing.T) {
	c := &Config{Rewrites: []Rewrite{
		{From: "xpkg.crossplane.io/crossplane-contrib/", To: "mirror.corp/contrib/"},
		{From: "xpkg.crossplane.io/", To: "mirror.corp/xpkg/"},
		{From: "https://releases.crossplane.io/", To: "https://artifactory.corp/crossplane/"},
	}}
	for in, want := range map[string]string{
		"xpkg.crossplane.io/crossplane-contrib/function-auto-ready:v0.7.5": "mirror.corp/contrib/function-auto-ready:v0.7.5", // primeira regra vence
		"xpkg.crossplane.io/crossplane/crossplane:v2.4.0":                  "mirror.corp/xpkg/crossplane/crossplane:v2.4.0",
		"https://releases.crossplane.io/stable/v2.4.0/bin/x":               "https://artifactory.corp/crossplane/stable/v2.4.0/bin/x",
		"ghcr.io/outra/coisa:v1":                                           "ghcr.io/outra/coisa:v1",
	} {
		if got := c.Rewrite(in); got != want {
			t.Errorf("Rewrite(%q) = %q, want %q", in, got, want)
		}
	}
	var nilCfg *Config
	if nilCfg.Rewrite("a") != "a" {
		t.Error("Config nil deveria devolver a entrada")
	}
}

func TestLoad(t *testing.T) {
	t.Setenv("XPTRACE_CONFIG", filepath.Join(t.TempDir(), "nao-existe.yaml"))
	c, err := Load("")
	if err != nil || c.Path != "" || c.Engine.Source != EngineDocker {
		t.Fatalf("arquivo padrão ausente deveria dar config vazia: %+v %v", c, err)
	}
	if _, err := Load(filepath.Join(t.TempDir(), "nao-existe.yaml")); err == nil {
		t.Fatal("path explícito inexistente deveria falhar")
	}
	p := write(t, "config.yaml", "engine: {source: image}\ncaFile: corp.pem\nrewrites:\n- {from: a/, to: b/}\n")
	c, err = Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Engine.Source != EngineImage || c.CAFile != filepath.Join(filepath.Dir(p), "corp.pem") || c.Rewrite("a/x") != "b/x" {
		t.Fatalf("config lida errado: %+v", c)
	}
	if _, err := Load(write(t, "bad.yaml", "engine: {source: ftp}\n")); err == nil {
		t.Fatal("engine.source inválido deveria falhar")
	}
	if _, err := Load(write(t, "typo.yaml", "rewrite: []\n")); err == nil {
		t.Fatal("campo desconhecido deveria falhar (UnmarshalStrict)")
	}
}

func TestApply(t *testing.T) {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "GOPROXY"} {
		t.Setenv(k, "")
	}
	c := &Config{Proxy: Proxy{HTTPS: "http://proxy.corp:3128", NoProxy: "localhost,127.0.0.1"}, Env: map[string]string{"GOPROXY": "https://go.corp"}}
	if err := c.Apply(); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"HTTPS_PROXY": "http://proxy.corp:3128", "https_proxy": "http://proxy.corp:3128", "NO_PROXY": "localhost,127.0.0.1", "GOPROXY": "https://go.corp"} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

func TestTransportCAFile(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer srv.Close()

	// Sem a CA: o certificado do servidor de teste não é confiável.
	rt, err := (&Config{}).Transport()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&http.Client{Transport: rt}).Get(srv.URL); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("sem CA deveria falhar por certificado, got %v", err)
	}

	// Com a CA em caFile: passa.
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	rt, err = (&Config{CAFile: write(t, "ca.pem", ca)}).Transport()
	if err != nil {
		t.Fatal(err)
	}
	rsp, err := (&http.Client{Transport: rt}).Get(srv.URL)
	if err != nil {
		t.Fatalf("com CA deveria conectar: %v", err)
	}
	rsp.Body.Close()

	if _, err := (&Config{CAFile: write(t, "lixo.pem", "nada")}).Transport(); err == nil {
		t.Fatal("caFile sem PEM deveria falhar")
	}
}
