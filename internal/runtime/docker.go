package runtime

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/DanielTezolin/xptrace/internal/project"
)

// Modo docker: o crossplane CLI roda o engine em container, e o engine só
// alcança o que estiver na mesma rede Docker. Então cada sessão do xptrace cria
// uma rede própria e coloca nela as functions embutidas (binário Linux estático
// rodando em container), as functions de dependência e o engine
// (--crossplane-docker-network). No fim, tudo o que estiver ligado à rede é
// removido, junto com a rede.

// fnPort é a porta em que as functions ouvem dentro dos containers.
const fnPort = "9443"

// Network é a rede Docker da sessão ("" fora do modo docker).
func (r *Runtime) Network() string {
	if r.Engine != "" {
		return ""
	}
	return project.ToDNSLabel("xptrace-" + r.session)
}

// setupNetwork recria a rede da sessão, limpando o que sobrou de uma execução
// interrompida.
func (r *Runtime) setupNetwork(ctx context.Context) error {
	r.removeNetwork()
	n := r.Network()
	out, err := exec.CommandContext(ctx, "docker", "network", "create", "--label", "xptrace.session="+r.session, n).CombinedOutput()
	if err != nil {
		return fmt.Errorf("cannot create docker network %s: %w: %s", n, err, strings.TrimSpace(string(out)))
	}
	r.opts.Log("docker network %s", n)
	return nil
}

// removeNetwork remove todo container ligado à rede da sessão (functions,
// dependências e engines que um render interrompido deixou) e a rede.
func (r *Runtime) removeNetwork() {
	n := r.Network()
	out, _ := exec.Command("docker", "ps", "-aq", "--filter", "network="+n).Output()
	if ids := strings.Fields(string(out)); len(ids) > 0 {
		_ = exec.Command("docker", append([]string{"rm", "-f"}, ids...)...).Run()
	}
	_ = exec.Command("docker", "network", "rm", n).Run()
}

// dockerPlatform é o os/arch do daemon Docker, para compilar as functions.
// No macOS o daemon roda numa VM Linux com a arquitetura da máquina.
func dockerPlatform(ctx context.Context) (goos, goarch string, err error) {
	out, err := exec.CommandContext(ctx, "docker", "version", "-f", "{{.Server.Os}}/{{.Server.Arch}}").Output()
	if err != nil {
		return "", "", fmt.Errorf("cannot reach the docker daemon: %w", err)
	}
	goos, goarch, ok := strings.Cut(strings.TrimSpace(string(out)), "/")
	if !ok {
		return "", "", fmt.Errorf("unexpected docker version output %q", out)
	}
	return goos, goarch, nil
}

// runGoContainer roda o binário de uma function num container da rede da
// sessão. A imagem do engine (distroless) serve de base para o binário
// estático: já é baixada para o render, então não há uma imagem a mais para
// espelhar em redes corporativas. A porta é publicada só em 127.0.0.1, para o
// xptrace saber quando a function está pronta.
func (r *Runtime) runGoContainer(ctx context.Context, fn project.EmbeddedFunction, bin string) (*goFunction, error) {
	name := project.ToDNSLabel("xptrace-" + r.session + "-fn-" + fn.Dir)
	_ = exec.Command("docker", "rm", "-f", name).Run()
	create := exec.CommandContext(ctx, "docker", "create",
		"--name", name,
		"--network", r.Network(),
		"--label", "xptrace.session="+r.session,
		"-p", "127.0.0.1::"+fnPort,
		"--entrypoint", "/function",
		r.EngineImage(),
		"--insecure", "--debug", "--address=:"+fnPort)
	if out, err := create.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("cannot create container for function %s: %w: %s", fn.Dir, err, strings.TrimSpace(string(out)))
	}
	gf := &goFunction{fn: fn, addr: name + ":" + fnPort, container: name, done: make(chan struct{})}
	fail := func(err error) (*goFunction, error) { gf.stop(); return nil, err }
	if out, err := exec.CommandContext(ctx, "docker", "cp", bin, name+":/function").CombinedOutput(); err != nil {
		return fail(fmt.Errorf("cannot copy function %s into its container: %w: %s", fn.Dir, err, strings.TrimSpace(string(out))))
	}
	if out, err := exec.CommandContext(ctx, "docker", "start", name).CombinedOutput(); err != nil {
		return fail(fmt.Errorf("cannot start function %s: %w: %s", fn.Dir, err, strings.TrimSpace(string(out))))
	}
	r.followLogs(gf)

	out, err := exec.CommandContext(ctx, "docker", "port", name, fnPort).Output()
	if err != nil {
		return fail(fmt.Errorf("function %s: cannot find its published port: %w", fn.Dir, err))
	}
	hostAddr := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])

	deadline := time.Now().Add(30 * time.Second)
	for {
		if running, _ := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", name).Output(); strings.TrimSpace(string(running)) == "false" {
			logs, _ := exec.Command("docker", "logs", "--tail", "20", name).CombinedOutput()
			return fail(fmt.Errorf("function %s exited on startup (it must accept --insecure and --address):\n%s", fn.Dir, logs))
		}
		if c, err := net.DialTimeout("tcp", hostAddr, 200*time.Millisecond); err == nil {
			_ = c.Close()
			r.opts.Log("function %s listening on %s (container %s)", fn.Dir, gf.addr, name)
			return gf, nil
		}
		if time.Now().After(deadline) {
			return fail(fmt.Errorf("function %s did not listen within 30s", fn.Dir))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// followLogs copia os logs do container para o arquivo de log da function.
func (r *Runtime) followLogs(gf *goFunction) {
	f := r.logFile(gf.fn)
	if f == nil {
		return
	}
	gf.log = f
	cmd := exec.Command("docker", "logs", "-f", gf.container)
	cmd.Stdout, cmd.Stderr = f, f
	if cmd.Start() == nil {
		gf.logCmd = cmd
	}
}

// logFile abre o arquivo de log de uma function, ou nil sem LogDir.
func (r *Runtime) logFile(fn project.EmbeddedFunction) *os.File {
	if r.opts.LogDir == "" {
		return nil
	}
	if err := os.MkdirAll(r.opts.LogDir, 0o755); err != nil {
		return nil
	}
	f, err := os.Create(r.opts.LogDir + string(os.PathSeparator) + fn.Dir + ".log")
	if err != nil {
		return nil
	}
	return f
}
