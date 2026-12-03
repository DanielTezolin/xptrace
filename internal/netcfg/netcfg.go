// Package netcfg é a configuração de rede do xptrace, pensada para redes
// corporativas: reescrita de todo endereço externo (registries, downloads),
// proxy HTTP(S), CA própria e variáveis de ambiente para os processos filhos
// (go build, crossplane CLI, docker).
//
// Ela vem de um arquivo do usuário, não do projeto, porque mirrors e proxies
// são da máquina/organização: $XPTRACE_CONFIG ou
// <diretório de config do usuário>/xptrace/config.yaml.
package netcfg

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"sigs.k8s.io/yaml"
)

// Endereços padrão que podem ser reescritos.
const (
	DefaultReleaseURL = "https://releases.crossplane.io/stable"
	DefaultImage      = "xpkg.crossplane.io/crossplane/crossplane"
)

// Fontes do engine do Crossplane.
const (
	// EngineDocker roda o engine em Docker, como o crossplane CLI faz por
	// padrão. As functions embutidas também rodam em container, numa rede
	// Docker da sessão. É o padrão.
	EngineDocker = "docker"
	// EngineRelease baixa o binário nativo de releases.crossplane.io e roda
	// engine e functions como processos locais (bem mais rápido).
	EngineRelease = "release"
	// EngineImage extrai o binário da imagem oficial e roda como processo
	// local. Só Linux: a imagem não tem binários para macOS.
	EngineImage = "image"
)

// Config é o arquivo de configuração do usuário.
type Config struct {
	// Rewrites troca prefixos de qualquer endereço externo que o xptrace usa:
	// URLs de download e referências de imagem/pacote. Vale a primeira regra
	// cujo From é prefixo do endereço.
	Rewrites []Rewrite `json:"rewrites,omitempty"`
	// Proxy é exportado como HTTP_PROXY/HTTPS_PROXY/NO_PROXY, valendo para o
	// xptrace e para os processos filhos.
	Proxy Proxy `json:"proxy,omitempty"`
	// CAFile é um bundle PEM com CAs extras (ex.: a CA do proxy que inspeciona
	// TLS), confiadas além das do sistema nas conexões do próprio xptrace.
	CAFile string `json:"caFile,omitempty"`
	// Env são variáveis exportadas para o xptrace e os processos filhos, por
	// exemplo GOPROXY, GONOSUMDB ou SSL_CERT_FILE.
	Env map[string]string `json:"env,omitempty"`
	// Engine define de onde vem o binário do Crossplane.
	Engine Engine `json:"engine,omitempty"`

	// Path é o arquivo lido ("" se nenhum).
	Path string `json:"-"`
}

// Rewrite troca o prefixo From por To.
type Rewrite struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Proxy HTTP(S).
type Proxy struct {
	HTTP    string `json:"http,omitempty"`
	HTTPS   string `json:"https,omitempty"`
	NoProxy string `json:"noProxy,omitempty"`
}

// Engine configura a obtenção do binário do Crossplane.
type Engine struct {
	// Source é docker (padrão), release ou image.
	Source string `json:"source,omitempty"`
}

// DefaultPath é $XPTRACE_CONFIG ou <UserConfigDir>/xptrace/config.yaml.
func DefaultPath() string {
	if p := os.Getenv("XPTRACE_CONFIG"); p != "" {
		return p
	}
	d, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(d, "xptrace", "config.yaml")
}

// Load lê a configuração. Se path for "", usa DefaultPath e um arquivo
// inexistente vira configuração vazia; um path explícito precisa existir.
func Load(path string) (*Config, error) {
	explicit := path != ""
	if !explicit {
		path = DefaultPath()
	}
	c := &Config{}
	if path == "" {
		return c.withDefaults()
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) && !explicit {
		return c.withDefaults()
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read xptrace config: %w", err)
	}
	if err := yaml.UnmarshalStrict(b, c); err != nil {
		return nil, fmt.Errorf("cannot parse xptrace config %s: %w", path, err)
	}
	c.Path = path
	return c.withDefaults()
}

func (c *Config) withDefaults() (*Config, error) {
	switch c.Engine.Source {
	case "":
		c.Engine.Source = EngineDocker
	case EngineDocker, EngineRelease, EngineImage:
	default:
		return nil, fmt.Errorf("engine.source must be docker, release or image (got %q)", c.Engine.Source)
	}
	for i, r := range c.Rewrites {
		if r.From == "" {
			return nil, fmt.Errorf("rewrites[%d]: from is required", i)
		}
	}
	if c.CAFile != "" && c.Path != "" && !filepath.IsAbs(c.CAFile) {
		c.CAFile = filepath.Join(filepath.Dir(c.Path), c.CAFile)
	}
	return c, nil
}

// Rewrite aplica a primeira regra cujo From é prefixo de s.
func (c *Config) Rewrite(s string) string {
	if c == nil {
		return s
	}
	for _, r := range c.Rewrites {
		if strings.HasPrefix(s, r.From) {
			return r.To + strings.TrimPrefix(s, r.From)
		}
	}
	return s
}

// Apply exporta proxy e env para o processo, antes de qualquer conexão: o
// net/http lê o proxy do ambiente uma única vez, e os processos filhos herdam
// o ambiente. Valores do arquivo têm prioridade sobre o ambiente.
func (c *Config) Apply() error {
	if c == nil {
		return nil
	}
	set := func(k, v string) error {
		if v == "" {
			return nil
		}
		// Ferramentas diferentes leem maiúsculas ou minúsculas: exporta as duas.
		if err := os.Setenv(strings.ToUpper(k), v); err != nil {
			return err
		}
		return os.Setenv(strings.ToLower(k), v)
	}
	for k, v := range map[string]string{"HTTP_PROXY": c.Proxy.HTTP, "HTTPS_PROXY": c.Proxy.HTTPS, "NO_PROXY": c.Proxy.NoProxy} {
		if err := set(k, v); err != nil {
			return err
		}
	}
	for k, v := range c.Env {
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	return nil
}

// Transport é o transporte HTTP das conexões do próprio xptrace: proxy do
// ambiente e CAs do sistema mais CAFile.
func (c *Config) Transport() (http.RoundTripper, error) {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = http.ProxyFromEnvironment
	if c == nil || c.CAFile == "" {
		return t, nil
	}
	pem, err := os.ReadFile(c.CAFile)
	if err != nil {
		return nil, fmt.Errorf("caFile: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("caFile %s: no PEM certificate found", c.CAFile)
	}
	t.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return t, nil
}
