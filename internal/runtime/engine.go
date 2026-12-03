package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"

	"github.com/DanielTezolin/xptrace/internal/netcfg"
)

// ReleaseURL é de onde o binário nativo do engine é baixado, antes dos
// rewrites: <base>/<versão>/bin/<os>_<arch>/crossplane (+ .sha256).
func ReleaseURL(version, goos, goarch string) string {
	return fmt.Sprintf("%s/%s/bin/%s_%s/crossplane", netcfg.DefaultReleaseURL, version, goos, goarch)
}

// engineSource é de onde vem o engine: --crossplane-binary vence; senão,
// engine.source da config (padrão docker).
func (r *Runtime) engineSource() string {
	if r.opts.EngineBinary != "" {
		return "binary"
	}
	if r.opts.Net != nil && r.opts.Net.Engine.Source != "" {
		return r.opts.Net.Engine.Source
	}
	return netcfg.EngineDocker
}

// EngineImage é a imagem do engine (já reescrita), usada em modo docker.
func (r *Runtime) EngineImage() string {
	return r.opts.Net.Rewrite(netcfg.DefaultImage + ":" + r.opts.CrossplaneVersion)
}

// ensureEngine retorna o binário local do Crossplane, ou "" em modo docker (o
// crossplane CLI roda o engine em container). Nos modos release e image o
// binário é obtido na primeira vez: baixado de releases.crossplane.io (Linux e
// macOS) ou extraído da imagem oficial (só Linux).
func (r *Runtime) ensureEngine(ctx context.Context) (string, error) {
	source := r.engineSource()
	switch source {
	case "binary":
		return r.opts.EngineBinary, nil
	case netcfg.EngineDocker:
		return "", nil
	}
	v := r.opts.CrossplaneVersion
	bin := filepath.Join(r.opts.CacheDir, "bin", fmt.Sprintf("crossplane-%s-%s-%s", v, goruntime.GOOS, goruntime.GOARCH))
	if _, err := os.Stat(bin); err == nil {
		return bin, nil
	}
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return "", err
	}
	var err error
	if source == netcfg.EngineImage {
		if goruntime.GOOS != "linux" {
			return "", fmt.Errorf("engine.source image only works on Linux: the Crossplane image has no %s binary (use release or docker)", goruntime.GOOS)
		}
		err = r.extractEngine(ctx, v, bin)
	} else {
		err = r.downloadEngine(ctx, v, bin)
	}
	if err != nil {
		return "", fmt.Errorf("cannot get the Crossplane %s engine (use --crossplane-binary to point to one): %w", v, err)
	}
	return bin, nil
}

// downloadEngine baixa o binário nativo e confere o sha256 publicado ao lado.
func (r *Runtime) downloadEngine(ctx context.Context, version, dst string) error {
	url := r.opts.Net.Rewrite(ReleaseURL(version, goruntime.GOOS, goruntime.GOARCH))
	rt, err := r.opts.Net.Transport()
	if err != nil {
		return err
	}
	client := &http.Client{Transport: rt}

	sumBody, err := get(ctx, client, url+".sha256")
	if err != nil {
		return err
	}
	want, _, _ := strings.Cut(strings.TrimSpace(string(sumBody)), " ")
	if len(want) != 64 {
		return fmt.Errorf("%s.sha256: unexpected content", url)
	}

	r.opts.Log("downloading Crossplane %s engine from %s (first run only)", version, url)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	rsp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	defer rsp.Body.Close()
	if rsp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: %s", url, rsp.Status)
	}
	tmp := dst + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), rsp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("download %s: %w", url, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		_ = os.Remove(tmp)
		return fmt.Errorf("download %s: sha256 mismatch (got %s, want %s)", url, got, want)
	}
	return os.Rename(tmp, dst)
}

func get(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	rsp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", url, err)
	}
	defer rsp.Body.Close()
	if rsp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: %s", url, rsp.Status)
	}
	return io.ReadAll(io.LimitReader(rsp.Body, 1<<16))
}

// extractEngine copia /bin/crossplane de dentro da imagem oficial.
func (r *Runtime) extractEngine(ctx context.Context, version, dst string) error {
	image := r.EngineImage()
	r.opts.Log("extracting Crossplane %s engine from %s (first run only)", version, image)
	out, err := exec.CommandContext(ctx, "docker", "create", image).CombinedOutput()
	if err != nil {
		return fmt.Errorf("cannot create container from %s: %w: %s", image, err, strings.TrimSpace(string(out)))
	}
	cid := strings.TrimSpace(lastLine(string(out)))
	defer exec.Command("docker", "rm", "-f", cid).Run() //nolint:errcheck // limpeza best effort
	tmp := dst + ".tmp"
	if out, err := exec.CommandContext(ctx, "docker", "cp", "-L", cid+":/bin/crossplane", tmp).CombinedOutput(); err != nil {
		return fmt.Errorf("cannot copy crossplane binary out of %s: %w: %s", image, err, strings.TrimSpace(string(out)))
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}
