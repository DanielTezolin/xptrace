// Package runtime prepara tudo o que o crossplane composition render precisa
// para rodar rápido em loop: um binário nativo do engine do Crossplane, as
// functions Go do projeto como processos locais de longa duração, as functions
// de dependência em containers Docker reaproveitados e um functions.yaml gerado
// que amarra tudo.
package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"sigs.k8s.io/yaml"

	"github.com/DanielTezolin/xptrace/internal/netcfg"
	"github.com/DanielTezolin/xptrace/internal/project"
)

// Logger é o logger mínimo para onde o runtime reporta o progresso.
type Logger func(format string, args ...any)

// FunctionInfo descreve uma function disponível para a pipeline.
type FunctionInfo struct {
	Name    string `json:"name"`
	Origin  string `json:"origin"` // embedded | dependency
	Package string `json:"package"`
	Source  string `json:"source,omitempty"`
}

// Options configuram um Runtime.
type Options struct {
	CrossplaneVersion string
	// EngineBinary sobrescreve o binário local do engine do Crossplane.
	EngineBinary string
	// CacheDir guarda os binários do engine e as functions compiladas.
	CacheDir string
	// LogDir recebe os logs das functions.
	LogDir string
	// KeepContainers deixa os containers de dependência rodando no Stop.
	KeepContainers bool
	// NameOverrides mapeia o nome do diretório de uma function para o nome da functionRef.
	NameOverrides map[string]string
	// Net reescreve endereços externos e define proxy/CA. Pode ser nil.
	Net *netcfg.Config
	Log Logger
}

// Runtime é dono dos processos e containers usados durante o render.
type Runtime struct {
	opts    Options
	proj    *project.Project
	session string

	Engine        string
	FunctionsFile string
	Functions     []FunctionInfo

	mu         sync.Mutex
	procs      map[string]*goFunction
	containers []string
	// os/arch do daemon Docker, para compilar as functions no modo docker.
	goos, goarch string
}

// goFunction é uma function embutida em execução: processo local (modos de
// binário) ou container na rede da sessão (modo docker).
type goFunction struct {
	fn        project.EmbeddedFunction
	addr      string // alvo gRPC que vai no functions.yaml
	cmd       *exec.Cmd
	container string
	logCmd    *exec.Cmd
	log       *os.File
	done      chan struct{}
}

// DefaultCacheDir é onde o xptrace guarda binários do engine e builds.
func DefaultCacheDir() string {
	if d, err := os.UserCacheDir(); err == nil {
		return filepath.Join(d, "xptrace")
	}
	return filepath.Join(os.TempDir(), "xptrace")
}

// Start prepara o engine e sobe todas as functions do projeto.
func Start(ctx context.Context, proj *project.Project, opts Options) (*Runtime, error) {
	if opts.CacheDir == "" {
		opts.CacheDir = DefaultCacheDir()
	}
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	sum := sha256.Sum256([]byte(proj.Root))
	r := &Runtime{
		opts:    opts,
		proj:    proj,
		session: hex.EncodeToString(sum[:])[:8],
		procs:   map[string]*goFunction{},
	}

	engine, err := r.ensureEngine(ctx)
	if err != nil {
		return nil, err
	}
	r.Engine = engine
	if r.Network() != "" {
		if r.goos, r.goarch, err = dockerPlatform(ctx); err != nil {
			return nil, err
		}
		if err := r.setupNetwork(ctx); err != nil {
			return nil, err
		}
	}

	if err := r.startFunctions(ctx); err != nil {
		r.Stop()
		return nil, err
	}
	return r, nil
}

func (r *Runtime) startFunctions(ctx context.Context) error {
	embedded, err := r.proj.EmbeddedFunctions()
	if err != nil {
		return err
	}
	var docs [][]byte

	for _, fn := range embedded {
		if n, ok := r.opts.NameOverrides[fn.Dir]; ok {
			fn.Name = n
		}
		if fn.Language != "go" {
			return fmt.Errorf("embedded function %q: only Go functions are supported (no go.mod in %s)", fn.Dir, fn.Path)
		}
		gf, err := r.startGo(ctx, fn, "")
		if err != nil {
			return err
		}
		r.procs[fn.Dir] = gf
		docs = append(docs, functionDoc(fn.Name, fn.Package+":xptrace", map[string]string{
			"render.crossplane.io/runtime":                    "Development",
			"render.crossplane.io/runtime-development-target": gf.addr,
		}))
		rel, _ := filepath.Rel(r.proj.Root, fn.Path)
		r.Functions = append(r.Functions, FunctionInfo{Name: fn.Name, Origin: "embedded", Package: fn.Package, Source: rel})
	}

	for _, dep := range r.proj.DependencyFunctions() {
		ref, err := r.resolve(ctx, dep)
		if err != nil {
			return err
		}
		container := project.ToDNSLabel("xptrace-" + r.session + "-" + dep.Name)
		// Um container que sobrou de um crash pode estar ligado a outra rede;
		// começa do zero para o render conseguir publicar a porta.
		_ = exec.Command("docker", "rm", "-f", container).Run()
		r.containers = append(r.containers, container)
		docs = append(docs, functionDoc(dep.Name, ref, map[string]string{
			"render.crossplane.io/runtime-docker-name":    container,
			"render.crossplane.io/runtime-docker-cleanup": "Orphan",
		}))
		r.Functions = append(r.Functions, FunctionInfo{Name: dep.Name, Origin: "dependency", Package: ref})
	}

	dir := filepath.Join(r.opts.CacheDir, "sessions", r.session)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	r.FunctionsFile = filepath.Join(dir, "functions.yaml")
	return os.WriteFile(r.FunctionsFile, bytes.Join(docs, []byte("---\n")), 0o644)
}

func functionDoc(name, pkg string, annotations map[string]string) []byte {
	b, _ := yaml.Marshal(map[string]any{
		"apiVersion": "pkg.crossplane.io/v1",
		"kind":       "Function",
		"metadata":   map[string]any{"name": name, "annotations": annotations},
		"spec":       map[string]any{"package": pkg},
	})
	return b
}

// resolve transforma a constraint de versão de uma dependência numa referência
// concreta: primeiro o lock file do CLI, depois uma tag exata, depois as tags do
// registry. O lock usa o nome original do pacote; a referência retornada (e a
// listagem de tags) já passam pelos rewrites.
func (r *Runtime) resolve(ctx context.Context, dep project.DependencyFunction) (string, error) {
	pkg := r.opts.Net.Rewrite(dep.Package)
	if v := r.proj.LockedVersion(dep.Package); v != "" {
		return pkg + ":" + v, nil
	}
	if _, err := semver.StrictNewVersion(strings.TrimPrefix(dep.Constraint, "v")); err == nil {
		return pkg + ":" + dep.Constraint, nil
	}
	c, err := semver.NewConstraint(dep.Constraint)
	if err != nil {
		return "", fmt.Errorf("dependency %s: invalid version %q: %w", dep.Package, dep.Constraint, err)
	}
	repo, err := name.NewRepository(pkg)
	if err != nil {
		return "", err
	}
	rt, err := r.opts.Net.Transport()
	if err != nil {
		return "", err
	}
	r.opts.Log("resolving %s %s in the registry", pkg, dep.Constraint)
	tags, err := remote.List(repo, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain), remote.WithTransport(rt))
	if err != nil {
		return "", fmt.Errorf("cannot list tags of %s: %w", pkg, err)
	}
	var best *semver.Version
	bestTag := ""
	for _, t := range tags {
		v, err := semver.NewVersion(t)
		if err != nil || v.Prerelease() != "" || !c.Check(v) {
			continue
		}
		if best == nil || v.GreaterThan(best) {
			best, bestTag = v, t
		}
	}
	if best == nil {
		return "", fmt.Errorf("no tag of %s satisfies %s", pkg, dep.Constraint)
	}
	return pkg + ":" + bestTag, nil
}

// startGo compila uma function Go e a roda como servidor gRPC inseguro: em
// container na rede da sessão (modo docker) ou como processo local. Com addr
// vazio, o processo local escolhe uma porta livre.
func (r *Runtime) startGo(ctx context.Context, fn project.EmbeddedFunction, addr string) (*goFunction, error) {
	bin := filepath.Join(r.opts.CacheDir, "sessions", r.session, "fn-"+fn.Dir)
	r.opts.Log("building function %s", fn.Dir)
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, ".")
	build.Dir = fn.Path
	if r.Network() != "" {
		// Binário estático para o Linux do daemon Docker (no macOS, a VM).
		build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+r.goos, "GOARCH="+r.goarch)
	}
	if out, err := build.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("cannot build function %s: %w\n%s", fn.Dir, err, out)
	}
	if r.Network() != "" {
		return r.runGoContainer(ctx, fn, bin)
	}

	if addr == "" {
		a, err := freeAddr()
		if err != nil {
			return nil, err
		}
		addr = a
	}
	var logw io.Writer = io.Discard
	logf := r.logFile(fn)
	if logf != nil {
		logw = logf
	}
	cmd := exec.Command(bin, "--insecure", "--debug", "--address="+addr) //nolint:gosec // our own build
	cmd.Dir = fn.Path
	cmd.Stdout, cmd.Stderr = logw, logw
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("cannot start function %s: %w", fn.Dir, err)
	}
	gf := &goFunction{fn: fn, addr: addr, cmd: cmd, log: logf, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(gf.done) }()

	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case <-gf.done:
			return nil, fmt.Errorf("function %s exited on startup (see its log; it must accept --insecure and --address)", fn.Dir)
		default:
		}
		if c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
			_ = c.Close()
			r.opts.Log("function %s listening on %s", fn.Dir, addr)
			return gf, nil
		}
		if time.Now().After(deadline) {
			gf.stop()
			return nil, fmt.Errorf("function %s did not listen on %s within 30s", fn.Dir, addr)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Restart recompila e reinicia uma function embutida no mesmo endereço,
// para que o functions.yaml gerado continue válido.
func (r *Runtime) Restart(ctx context.Context, dir string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	old, ok := r.procs[dir]
	if !ok {
		return fmt.Errorf("unknown function %s", dir)
	}
	old.stop()
	gf, err := r.startGo(ctx, old.fn, old.addr)
	if err != nil {
		return err
	}
	r.procs[dir] = gf
	return nil
}

// EmbeddedDirs retorna o diretório absoluto do código de cada function Go em
// execução, indexado pelo nome do diretório da function.
func (r *Runtime) EmbeddedDirs() map[string]string {
	out := map[string]string{}
	for k, v := range r.procs {
		out[k] = v.fn.Path
	}
	return out
}

func (g *goFunction) stop() {
	if g.container != "" {
		_ = exec.Command("docker", "rm", "-f", g.container).Run()
	}
	if g.logCmd != nil && g.logCmd.Process != nil {
		_ = g.logCmd.Process.Kill()
		_ = g.logCmd.Wait()
	}
	if g.cmd != nil && g.cmd.Process != nil {
		_ = g.cmd.Process.Signal(os.Interrupt)
		select {
		case <-g.done:
		case <-time.After(3 * time.Second):
			_ = g.cmd.Process.Kill()
			<-g.done
		}
	}
	if g.log != nil {
		_ = g.log.Close()
	}
}

// Stop encerra os processos das functions e remove os containers de dependência.
func (r *Runtime) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.procs {
		p.stop()
	}
	if r.opts.KeepContainers {
		return
	}
	for _, c := range r.containers {
		_ = exec.Command("docker", "rm", "-f", c).Run()
	}
	if r.Network() != "" {
		r.removeNetwork()
	}
}

func freeAddr() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer l.Close()
	return l.Addr().String(), nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return s[i+1:]
	}
	return s
}
