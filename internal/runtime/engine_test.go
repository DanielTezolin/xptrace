package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/DanielTezolin/xptrace/internal/netcfg"
)

// mirror simula um Artifactory servindo os binários de releases.crossplane.io.
func mirror(t *testing.T, body, sum string) (*httptest.Server, *[]string) {
	t.Helper()
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		base := "/crossplane-releases/v9.9.9/bin/" + goruntime.GOOS + "_" + goruntime.GOARCH + "/crossplane"
		switch r.URL.Path {
		case base:
			_, _ = w.Write([]byte(body))
		case base + ".sha256":
			_, _ = w.Write([]byte(sum + "  crossplane\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &paths
}

func newRuntime(t *testing.T, srvURL string) *Runtime {
	t.Helper()
	nc := &netcfg.Config{
		Rewrites: []netcfg.Rewrite{{From: netcfg.DefaultReleaseURL + "/", To: srvURL + "/crossplane-releases/"}},
		Engine:   netcfg.Engine{Source: netcfg.EngineRelease},
	}
	return &Runtime{opts: Options{CrossplaneVersion: "v9.9.9", CacheDir: t.TempDir(), Net: nc, Log: t.Logf}}
}

func TestEngineDownloadThroughRewrite(t *testing.T) {
	body := "#!/bin/sh\necho engine\n"
	h := sha256.Sum256([]byte(body))
	srv, paths := mirror(t, body, hex.EncodeToString(h[:]))
	r := newRuntime(t, srv.URL)

	bin, err := r.ensureEngine(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(bin)
	if string(got) != body {
		t.Fatalf("conteúdo baixado errado: %q", got)
	}
	if st, _ := os.Stat(bin); st.Mode()&0o111 == 0 {
		t.Fatal("binário deveria ser executável")
	}
	if !strings.HasSuffix(bin, "crossplane-v9.9.9-"+goruntime.GOOS+"-"+goruntime.GOARCH) {
		t.Fatalf("cache deveria separar por os/arch: %s", bin)
	}
	// Segunda chamada vem do cache, sem rede.
	n := len(*paths)
	if _, err := r.ensureEngine(context.Background()); err != nil || len(*paths) != n {
		t.Fatalf("segunda chamada deveria usar o cache (err=%v, requests %d→%d)", err, n, len(*paths))
	}
}

func TestEngineDownloadChecksumMismatch(t *testing.T) {
	srv, _ := mirror(t, "binário adulterado", strings.Repeat("0", 64))
	r := newRuntime(t, srv.URL)
	_, err := r.ensureEngine(context.Background())
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("deveria recusar checksum errado, got %v", err)
	}
	entries, _ := os.ReadDir(r.opts.CacheDir + "/bin")
	if len(entries) != 0 {
		t.Fatalf("não deveria sobrar nada no cache: %v", entries)
	}
}
