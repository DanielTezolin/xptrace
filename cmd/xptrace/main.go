// Command xptrace simula o que uma Composition do Crossplane cria, reconcile a
// reconcile e em condições diferentes, e mostra isso visualmente.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alecthomas/kong"

	"github.com/DanielTezolin/xptrace/internal/config"
	"github.com/DanielTezolin/xptrace/internal/golden"
	"github.com/DanielTezolin/xptrace/internal/model"
	"github.com/DanielTezolin/xptrace/internal/netcfg"
	"github.com/DanielTezolin/xptrace/internal/project"
	"github.com/DanielTezolin/xptrace/internal/render"
	"github.com/DanielTezolin/xptrace/internal/report"
	"github.com/DanielTezolin/xptrace/internal/runtime"
	"github.com/DanielTezolin/xptrace/internal/schema"
	"github.com/DanielTezolin/xptrace/internal/sim"
)

var version = "dev"

type common struct {
	File              string   `short:"s" help:"Simulation file." default:"xptrace.yaml" type:"path"`
	Scenario          []string `short:"n" help:"Only run these scenarios (repeatable)."`
	CrossplaneCLI     string   `help:"crossplane CLI used to render." default:"crossplane" env:"XPTRACE_CROSSPLANE_CLI"`
	CrossplaneVersion string   `help:"Crossplane engine version (overrides the simulation file)."`
	CrossplaneBinary  string   `help:"Local Crossplane engine binary: run engine and functions as local processes instead of Docker (faster)." type:"path" env:"XPTRACE_CROSSPLANE_BINARY"`
	Config            string   `help:"xptrace config file: rewrites, proxy, CA, env (default: <user config dir>/xptrace/config.yaml)." type:"path" env:"XPTRACE_CONFIG"`
	CacheDir          string   `help:"Cache for engine binaries and builds." env:"XPTRACE_CACHE_DIR"`
	KeepContainers    bool     `help:"Leave dependency function containers running."`
	Verbose           bool     `short:"v" help:"Print progress."`
}

type cli struct {
	Simulate simulateCmd      `cmd:"" default:"withargs" help:"Simulate every scenario and write model.json + report.html."`
	Serve    serveCmd         `cmd:"" help:"Serve the viewer and re-simulate when the project or the simulation changes."`
	Check    checkCmd         `cmd:"" help:"Compare the simulation with a golden snapshot (for CI)."`
	Version  kong.VersionFlag `help:"Print version."`
}

type simulateCmd struct {
	common
	Out  string `short:"o" help:"Output directory." default:"xptrace-out" type:"path"`
	Open bool   `help:"Open report.html when done."`
}

type serveCmd struct {
	common
	Addr string `help:"Address to listen on." default:"127.0.0.1:7777"`
}

type checkCmd struct {
	common
	Golden string `short:"g" help:"Golden snapshot (default: <simulation file>.golden.json, e.g. xptrace.golden.json)." type:"path"`
	Update bool   `short:"u" help:"Write the snapshot instead of comparing."`
}

func main() {
	c := &cli{}
	k := kong.Parse(c,
		kong.Name("xptrace"),
		kong.Description("Visualize what a Crossplane Composition composes, step by step and across scenarios."),
		kong.Vars{"version": version},
		kong.UsageOnError(),
	)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	k.BindTo(ctx, (*context.Context)(nil))
	k.FatalIfErrorf(k.Run(ctx))
}

// session é tudo o que é preciso para simular um projeto.
type session struct {
	sim       *config.Simulation
	proj      *project.Project
	rt        *runtime.Runtime
	simulator *sim.Simulator
	opts      common
	logf      func(string, ...any)
}

func (c common) logger() func(string, ...any) {
	return func(format string, args ...any) {
		if c.Verbose {
			fmt.Fprintf(os.Stderr, "· "+format+"\n", args...)
		}
	}
}

// openFile abre um arquivo no programa padrão do sistema.
func openFile(path string) {
	cmd := "xdg-open"
	if goruntime.GOOS == "darwin" {
		cmd = "open"
	}
	_ = exec.Command(cmd, path).Start()
}

func info(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }

func start(ctx context.Context, c common) (*session, error) {
	// Antes de qualquer conexão ou processo filho: o net/http lê o proxy do
	// ambiente uma única vez e os filhos herdam o ambiente.
	nc, err := netcfg.Load(c.Config)
	if err != nil {
		return nil, err
	}
	if err := nc.Apply(); err != nil {
		return nil, err
	}
	if nc.Path != "" {
		info("config %s", nc.Path)
	}
	if _, err := exec.LookPath(c.CrossplaneCLI); err != nil {
		return nil, fmt.Errorf("crossplane CLI %q not found in PATH", c.CrossplaneCLI)
	}
	s, err := config.Load(c.File)
	if err != nil {
		return nil, err
	}
	if c.CrossplaneVersion != "" {
		s.CrossplaneVersion = c.CrossplaneVersion
	}
	pf, err := project.Find(s.Dir)
	if err != nil {
		return nil, err
	}
	proj, err := project.Load(pf)
	if err != nil {
		return nil, err
	}
	logf := c.logger()
	info("project %s (%s)", proj.Metadata.Name, proj.Root)

	cacheDir := c.CacheDir
	if cacheDir == "" {
		cacheDir = runtime.DefaultCacheDir()
	}
	rt, err := runtime.Start(ctx, proj, runtime.Options{
		CrossplaneVersion: s.CrossplaneVersion,
		EngineBinary:      c.CrossplaneBinary,
		CacheDir:          cacheDir,
		LogDir:            filepath.Join(cacheDir, "logs", proj.Metadata.Name),
		KeepContainers:    c.KeepContainers,
		NameOverrides:     s.FunctionNames,
		Net:               nc,
		Log:               func(f string, a ...any) { info("· "+f, a...) },
	})
	if err != nil {
		return nil, err
	}
	ss := &session{sim: s, proj: proj, rt: rt, opts: c, logf: logf}
	if err := ss.validate(); err != nil {
		rt.Stop()
		return nil, err
	}
	workDir := filepath.Join(cacheDir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		rt.Stop()
		return nil, err
	}
	ss.simulator = &sim.Simulator{
		Sim:           s,
		Renderer:      &render.Renderer{CLI: c.CrossplaneCLI, Engine: rt.Engine, Image: rt.EngineImage(), Network: rt.Network(), WorkDir: workDir},
		FunctionsFile: rt.FunctionsFile,
		Log:           logf,
	}
	return ss, nil
}

// validate falha cedo, com uma mensagem útil, quando a Composition referencia
// uma function que o projeto não fornece.
func (ss *session) validate() error {
	_, _, pipeline, err := sim.CompositionInfo(ss.sim.Abs(ss.sim.Composition))
	if err != nil {
		return err
	}
	have := map[string]bool{}
	var names []string
	for _, f := range ss.rt.Functions {
		have[f.Name] = true
		names = append(names, f.Name)
	}
	for _, p := range pipeline {
		if !have[p.Function] {
			return fmt.Errorf("pipeline step %q uses function %q, which is not in the project (available: %s). "+
				"If it is an embedded function under another name, map it with functionNames in %s",
				p.Step, p.Function, strings.Join(names, ", "), filepath.Base(ss.sim.Path))
		}
	}
	return nil
}

func (ss *session) reload() error {
	s, err := config.Load(ss.sim.Path)
	if err != nil {
		return err
	}
	if ss.opts.CrossplaneVersion != "" {
		s.CrossplaneVersion = ss.opts.CrossplaneVersion
	}
	ss.sim = s
	ss.simulator.Sim = s
	return ss.validate()
}

func (ss *session) run(ctx context.Context) (*model.Report, error) {
	started := time.Now()
	compName, kind, pipeline, err := sim.CompositionInfo(ss.sim.Abs(ss.sim.Composition))
	if err != nil {
		return nil, err
	}
	rep := &model.Report{
		Tool:              "xptrace " + version,
		GeneratedAt:       time.Now().UTC().Format(time.RFC3339),
		Project:           ss.proj.Metadata.Name,
		ProjectRoot:       ss.proj.Root,
		Composition:       compName,
		CompositeKind:     kind,
		CrossplaneVersion: ss.sim.CrossplaneVersion,
		Pipeline:          pipeline,
	}
	for _, f := range ss.rt.Functions {
		rep.Functions = append(rep.Functions, model.Function(f))
	}
	if err := ss.openSchemas(rep); err != nil {
		return nil, err
	}
	only := map[string]bool{}
	for _, n := range ss.opts.Scenario {
		only[n] = true
	}
	for _, sc := range ss.sim.Scenarios {
		if len(only) > 0 && !only[sc.Name] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res := ss.simulator.Run(ctx, sc)
		rep.Scenarios = append(rep.Scenarios, res)
	}
	if len(rep.Scenarios) == 0 {
		return nil, fmt.Errorf("no scenario selected")
	}
	rep.DurationMs = time.Since(started).Milliseconds()
	return rep, nil
}

// openSchemas reabre schemas/json a cada execução (o `serve` pode ver o CLI
// regenerá-lo) e avisa quando providers declarados não têm schema.
func (ss *session) openSchemas(rep *model.Report) error {
	ss.simulator.Schemas = nil
	if ss.sim.StatusFromSchemas != nil && !*ss.sim.StatusFromSchemas {
		return nil
	}
	idx, err := schema.Open(filepath.Join(ss.proj.SchemasPath(), "json"))
	if err != nil {
		return err
	}
	ss.simulator.Schemas = idx
	if provs := ss.proj.DependencyProviders(); idx == nil && len(provs) > 0 {
		dir := filepath.Join(ss.proj.SchemasPath(), "json")
		rep.Warnings = append(rep.Warnings, model.Warning{
			Code:    model.WarnNoSchemasDir,
			Detail:  dir,
			Message: fmt.Sprintf("the project declares %d provider(s) but %s has no schemas: run `crossplane dependency update-cache`", len(provs), dir),
		})
	}
	return nil
}

// goldenPath é o snapshot padrão de um arquivo de simulação: o mesmo nome com
// .golden.json (xptrace.yaml → xptrace.golden.json), para que cada simulação
// do projeto tenha o seu.
func goldenPath(simFile string) string {
	base := strings.TrimSuffix(strings.TrimSuffix(simFile, ".yaml"), ".yml")
	return base + ".golden.json"
}

func printSummary(rep *model.Report) {
	w := 8
	for _, s := range rep.Scenarios {
		w = max(w, len(s.Name))
	}
	info("\n%-*s  %6s  %4s  %s", w, "SCENARIO", "STEPS", "MRS", "RESULT")
	for _, s := range rep.Scenarios {
		n := 0
		for _, r := range s.Resources {
			if r.RemovedStep == 0 {
				n++
			}
		}
		status := "converged, XR ready"
		switch {
		case !s.Converged:
			status = "did not converge"
		case !s.Ready:
			status = "converged, but XR never becomes ready"
		}
		if s.Error != "" {
			status = "ERROR: " + s.Error
		} else if len(s.Warnings) > 0 || len(rep.Warnings) > 0 {
			status += " (see warnings)"
		}
		info("%-*s  %6d  %4d  %s", w, s.Name, len(s.Steps), n, status)
	}
	info("(%d ms)", rep.DurationMs)
	seen := map[string]bool{}
	for _, wn := range rep.Warnings {
		seen[wn.Message] = true
		info("warning: %s", wn.Message)
	}
	for _, s := range rep.Scenarios {
		for _, wn := range s.Warnings {
			if !seen[wn.Message] {
				seen[wn.Message] = true
				info("warning: %s", wn.Message)
			}
		}
	}
}

func hasErrors(rep *model.Report) bool {
	for _, s := range rep.Scenarios {
		if s.Error != "" {
			return true
		}
	}
	return false
}

// ---- simulate ----

func (c *simulateCmd) Run(ctx context.Context) error {
	ss, err := start(ctx, c.common)
	if err != nil {
		return err
	}
	defer ss.rt.Stop()
	rep, err := ss.run(ctx)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.Out, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(c.Out, "model.json"), b, 0o644); err != nil {
		return err
	}
	html, err := report.HTML(rep)
	if err != nil {
		return err
	}
	page := filepath.Join(c.Out, "report.html")
	if err := os.WriteFile(page, html, 0o644); err != nil {
		return err
	}
	printSummary(rep)
	info("\nreport: %s", page)
	if c.Open {
		openFile(page)
	}
	if hasErrors(rep) {
		return errors.New("some scenarios failed")
	}
	return nil
}

// ---- check ----

func (c *checkCmd) Run(ctx context.Context) error {
	ss, err := start(ctx, c.common)
	if err != nil {
		return err
	}
	defer ss.rt.Stop()
	path := c.Golden
	if path == "" {
		path = goldenPath(ss.sim.Path)
	}
	rep, err := ss.run(ctx)
	if err != nil {
		return err
	}
	got := golden.FromReport(rep)
	if c.Update {
		if err := got.Write(path); err != nil {
			return err
		}
		info("snapshot updated: %s", path)
		return nil
	}
	want, err := golden.Load(path)
	if err != nil {
		return fmt.Errorf("cannot read golden %s (run with --update to create it): %w", path, err)
	}
	if len(c.Scenario) > 0 {
		filtered := &golden.File{Scenarios: map[string]golden.Scenario{}}
		for _, n := range c.Scenario {
			if s, ok := want.Scenarios[n]; ok {
				filtered.Scenarios[n] = s
			}
		}
		want = filtered
	}
	diffs := golden.Diff(want, got)
	if len(diffs) == 0 {
		info("ok: %d scenario(s) match %s", len(got.Scenarios), filepath.Base(path))
		return nil
	}
	info("%d difference(s) from %s:", len(diffs), path)
	for _, d := range diffs {
		info("  - %s", d)
	}
	return errors.New("the simulation changed (run with --update if intended)")
}

// ---- serve ----

func (c *serveCmd) Run(ctx context.Context) error {
	ss, err := start(ctx, c.common)
	if err != nil {
		return err
	}
	defer ss.rt.Stop()

	var (
		mu      sync.RWMutex
		current []byte
		ver     = 0
	)
	publish := func(rep *model.Report, runErr error) {
		if runErr != nil {
			info("error: %v", runErr)
			rep = &model.Report{Tool: "xptrace " + version, GeneratedAt: time.Now().UTC().Format(time.RFC3339), Project: ss.proj.Metadata.Name,
				Scenarios: []model.Scenario{{Name: "error", Error: runErr.Error()}}}
		} else {
			printSummary(rep)
		}
		b, _ := json.Marshal(rep)
		mu.Lock()
		current, ver = b, ver+1
		mu.Unlock()
	}
	publish(ss.run(ctx))

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(report.LiveHTML())
	})
	mux.HandleFunc("/model.json", func(w http.ResponseWriter, r *http.Request) {
		mu.RLock()
		defer mu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(current)
	})
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		mu.RLock()
		defer mu.RUnlock()
		fmt.Fprint(w, ver)
	})
	ln, err := net.Listen("tcp", c.Addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	info("\nviewer at http://%s  (watching for changes; Ctrl+C to quit)", ln.Addr())

	fnDirs := ss.rt.EmbeddedDirs()
	last := ss.fingerprints(fnDirs)
	ticker := time.NewTicker(700 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		now := ss.fingerprints(fnDirs)
		if now["*"] == last["*"] {
			continue
		}
		var runErr error
		for dir := range fnDirs {
			if now[dir] != last[dir] {
				info("function %s changed: rebuilding…", dir)
				if err := ss.rt.Restart(ctx, dir); err != nil {
					runErr = err
				}
			}
		}
		if runErr == nil && now["sim"] != last["sim"] {
			info("simulation changed: reloading…")
			runErr = ss.reload()
		}
		last = now
		if runErr != nil {
			publish(nil, runErr)
			continue
		}
		info("re-simulating…")
		publish(ss.run(ctx))
	}
}

// fingerprints calcula o hash dos arquivos de que a simulação depende. A chave "*" cobre todos.
func (ss *session) fingerprints(fnDirs map[string]string) map[string]string {
	out := map[string]string{}
	all := sha256.New()
	add := func(key string, paths ...string) {
		h := sha256.New()
		for _, p := range paths {
			hashTree(h, p)
		}
		sum := hex.EncodeToString(h.Sum(nil))
		out[key] = sum
		all.Write([]byte(key + sum))
	}
	simPaths := []string{ss.sim.Path, ss.sim.Abs(ss.sim.Composition), ss.sim.Abs(ss.sim.XR), ss.proj.APIsPath()}
	if ss.sim.XRD != "" {
		simPaths = append(simPaths, ss.sim.Abs(ss.sim.XRD))
	}
	for _, sc := range ss.sim.Scenarios {
		simPaths = append(simPaths, ss.sim.Abs(sc.XR))
		for _, p := range append(append([]string{}, sc.RequiredResources...), sc.ObservedResources...) {
			simPaths = append(simPaths, ss.sim.Abs(p))
		}
	}
	add("sim", simPaths...)
	dirs := make([]string, 0, len(fnDirs))
	for d := range fnDirs {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	for _, d := range dirs {
		add(d, fnDirs[d])
	}
	out["*"] = hex.EncodeToString(all.Sum(nil))
	return out
}

func hashTree(h io.Writer, root string) {
	if root == "" {
		return
	}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		ext := filepath.Ext(p)
		if ext != ".go" && ext != ".mod" && ext != ".sum" && ext != ".yaml" && ext != ".yml" && ext != ".json" {
			return nil
		}
		if st, err := d.Info(); err == nil {
			fmt.Fprintf(h, "%s|%d|%d\n", p, st.Size(), st.ModTime().UnixNano())
		}
		return nil
	})
}
