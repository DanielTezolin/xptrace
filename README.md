# xptrace

Mostra **o que uma Composition cria**, reconcile por reconcile e em condições
diferentes, para um **Crossplane Project** (`crossplane-project.yaml`).

- **Timeline**: em que reconcile cada MR aparece, muda, fica Ready ou é
  removido, e quais recursos a function ainda está segurando.
- **Graph**: MRs organizados pelo passo em que surgem, com as dependências de
  dados (qual campo de status de um MR alimenta o spec de outro) inferidas
  automaticamente.
- **Scenario matrix**: quais MRs existem em cada condição (dev, prod, HA,
  banco ligado…) e em que passo.
- **Events**: os results/eventos da pipeline em cada passo.
- **`check`**: snapshot (golden) para o CI acusar MR novo, sumido, que mudou de
  passo ou de spec.

É uma ferramenta externa: não altera nem importa o crossplane CLI, só o executa
(`crossplane composition render`).

## Requisitos

- Linux ou macOS (amd64/arm64)
- `crossplane` CLI v2.5.x no PATH
- Go (para compilar as functions embutidas)
- Docker (engine e functions rodam em containers por padrão)

## Instalação

```bash
go install github.com/DanielTezolin/xptrace/cmd/xptrace@latest
# ou, a partir do clone: go build -o bin/xptrace ./cmd/xptrace
```

## Uso

```bash

cd meu-projeto                      # onde está o crossplane-project.yaml
xptrace simulate                      # lê xptrace.yaml, gera xptrace-out/report.html
xptrace simulate -n prod --open       # só um cenário, e abre o relatório
xptrace serve                         # viewer ao vivo em http://127.0.0.1:7777:
                                    # salvou um .go ou yaml → recompila e re-simula
xptrace check --update                # grava xptrace.golden.json
xptrace check                         # CI: falha se o que é composto mudou
```

Teste com o projeto de exemplo, que tem duas compositions:

```bash
cd testdata/demo-platform
crossplane dependency update-cache   # 1ª vez: gera schemas/ dos providers (~5 min)
../../bin/xptrace simulate --open                          # AppStack: VPC, subnets, EC2, RDS, alarmes
../../bin/xptrace simulate -s xptrace-postgres.yaml \
    -o xptrace-out-postgres --open                         # RDS Postgres + usuário via provider-sql
```

Cada arquivo de simulação tem o próprio golden: `xptrace.yaml` →
`xptrace.golden.json`, `xptrace-postgres.yaml` → `xptrace-postgres.golden.json`.

O viewer guarda o estado na URL (`report.html#view=graph&scenario=prod&res=vpc`),
então dá para compartilhar um link apontando para uma visão específica.

## Cenários (`scenarios`)

Um **cenário** é um conjunto de entradas com que a Composition é simulada:

- o spec do XR, como patch sobre o XR base ou um XR inteiro diferente;
- opcionalmente: o contexto da pipeline, recursos required/extra, MRs que já
  existem e como os providers falsos se comportam (ex.: um que nunca fica Ready).

Cada cenário é simulado separadamente, do zero até convergir, e o relatório
compara todos lado a lado. Crie um cenário para cada condição que importa:
`dev`, `prod`, `ha`, `database-enabled`, `provider-stuck`…

## `xptrace.yaml`

```yaml
composition: apis/appstacks/composition.yaml
xr: examples/appstack/appstack.yaml        # XR base de todos os cenários
xrd: apis/appstacks/definition.yaml         # opcional: aplica defaults do XRD
crossplaneVersion: v2.4.0                   # versão do engine de render
maxSteps: 10                                # reconciles simulados por cenário

statusFromSchemas: true                     # status dos MRs a partir de schemas/json (padrão)

mocks:                                      # o que o schema não diz: tempo, falhas, formatos
  - match: {kind: Instance, apiVersion: rds.aws.m.upbound.io/v1beta1}
    readyAfter: 2                           # reconciles até ficar Ready (padrão 1)
    status:                                 # mesclado sobre o status gerado
      atProvider:
        address: "{{name}}.rds.amazonaws.com"   # placeholders: {{name}} {{kind}} {{id}}

scenarios:
  - name: prod
    description: prod + HA + banco
    patch:                                  # JSON merge patch sobre o XR base
      spec: {environment: prod, highAvailability: true}
    context:                                # contexto da pipeline (ex.: environment)
      apiextensions.crossplane.io/environment: {tier: gold}
    requiredResources: [fixtures/prod/]     # extra/required resources
    observedResources: [fixtures/legacy/]   # MRs que já existem antes do 1º reconcile
    mocks:                                  # têm prioridade sobre os globais
      - match: {resourceName: db-subnet-group}
        neverReady: true                    # simula provider travado
  - name: dev
    xr: examples/appstack/dev.yaml          # ou um XR inteiro diferente

functionNames: {}   # override do nome da functionRef por diretório (raramente necessário)
```

## Como funciona

```
                         rede Docker xptrace-<sessão>
crossplane-project.yaml ─► functions/<fn> (Go) ─► go build (linux, estático) + container --insecure
                       └─► dependencies (xpkg Function) ─► container Docker reaproveitado
                                   │
                   functions.yaml efêmero (Development runtime p/ as embutidas)
                                   │
 para cada cenário:  XR + patch ─► crossplane composition render --crossplane-docker-network <rede>
                        ▲                       │
                        └── observed = desejado do passo anterior + status mockado
                     até o ponto fixo (entradas do próximo render iguais às do último)
                                   │
                      model.json + report.html (autocontido)
```

- **Sem `project build` a cada render.** O render em modo project builda as
  imagens das functions a cada chamada (~1 min). O xptrace compila cada function
  Go uma vez, deixa rodando e aponta o render para ela via runtime
  `Development`.
- **Engine em Docker (padrão).** O render do CLI 2.5 delega a pipeline ao
  binário do Crossplane (`crossplane internal render`), o mesmo código do
  controller, e por padrão o roda num container da imagem
  `xpkg.crossplane.io/crossplane/crossplane:<versão>`. Como esse engine só
  alcança o que estiver na mesma rede Docker, cada sessão do xptrace cria uma
  rede `xptrace-<sessão>` e coloca nela:
  - as functions embutidas, compiladas como binário Linux estático para o
    daemon Docker (no macOS, a VM) e rodando num container que usa a própria
    imagem do engine como base, sem imagem extra;
  - as functions de dependência;
  - o engine de cada render (`--crossplane-docker-network`).

  No fim (inclusive no Ctrl+C do `serve`), tudo o que estiver ligado à rede é
  removido, junto com a rede. Se o xptrace morrer no meio, a próxima execução
  limpa as sobras. Cada render custa ~0,65 s.
- **Engine local (opcional, ~7x mais rápido).** Com `engine.source: release`, o
  binário nativo da versão pedida é baixado de
  `releases.crossplane.io/stable/<versão>/bin/<os>_<arch>/crossplane`, com o
  `.sha256` conferido. Com `engine.source: image`, ele é extraído da imagem
  (só Linux: a imagem não tem binário para macOS). Com `--crossplane-binary`,
  vale um binário que você já tenha. Nesses modos, engine e functions rodam
  como processos locais em `127.0.0.1` e cada render custa ~90 ms. O binário
  fica no cache do usuário (`~/.cache/xptrace` no Linux,
  `~/Library/Caches/xptrace` no macOS).
- **Nome das functions.** Segue a mesma regra do CLI:
  `ToDNSLabel(<repository sem registry>_<diretório>)`, por exemplo
  `my-org-demo-platformcompose-appstack`. As versões das dependências vêm do
  `schemas/.lock.json` do CLI ou, se não houver, dos tags do registry.
- **Status dos providers.** Quando um MR fica Ready (depois de `readyAfter`
  passos, padrão 1), ele ganha `Ready`/`Synced=True` e um `status.atProvider`
  montado a partir do schema do CRD em `schemas/json`, que o crossplane CLI gera
  para os providers declarados no projeto (`crossplane dependency add`). A regra
  imita um provider upjet:
  - campo que existe também em `spec.forProvider` (`region`, `cidrBlock`…) é
    espelho do spec e recebe o mesmo valor;
  - campo que só existe no status (`arn`, `address`, `ownerId`…) é saída
    computada e recebe um valor falso único (`vpc-1a2b3c4d-arn`);
  - `id` é sempre `<kind>-<hash>`.

  Assim uma function com `if` em `status.atProvider.arn` destrava sem mock.
  Kinds sem schema recebem só `id`, e o xptrace avisa (`warning: no schema
  for …`), porque sem isso a simulação pode "convergir" sem criar recursos que
  dependem de outros campos. `statusFromSchemas: false` desliga o recurso.
- **Mocks.** Ficam para o que o schema não diz: tempo (`readyAfter`), falha
  (`neverReady`) e valores com formato específico (`status`), mesclados por cima
  do status gerado.
- **Arestas.** São três tipos, todos inferidos sem instrumentar a function:
  - **valor**: como os valores falsos de status são únicos, quando um deles
    aparece no spec de outro MR
    (`vpc.status.atProvider.arn → subnet-a.spec.forProvider.tags…`);
  - **nome**: um campo `…Ref.name` do spec igual ao `metadata.name` de outro
    recurso composto (`sql-config.metadata.name →
    app-user.spec.providerConfigRef.name`);
  - **secret**: um campo `…SecretRef.name` igual à secret que outro recurso grava
    em `spec.writeConnectionSecretToRef.name` (o RDS grava, o ProviderConfig do
    provider-sql lê).
- **Held (segurado).** Na timeline, um recurso aparece como segurado quando a
  function emite um result que começa com `"<recurso> waiting …"`. Sem esse
  result o recurso simplesmente não aparece até ser criado.

## Redes corporativas

Mirrors, proxy e CA ficam num arquivo do **usuário**, não do projeto, porque são
da máquina ou da organização: `--config`, `$XPTRACE_CONFIG` ou
`<diretório de config do usuário>/xptrace/config.yaml` (`~/.config/xptrace/` no
Linux, `~/Library/Application Support/xptrace/` no macOS).

```yaml
# Troca de prefixo em todo endereço externo que o xptrace usa; vale a primeira
# regra que casar.
rewrites:
  - from: https://releases.crossplane.io/            # download do engine
    to: https://artifactory.corp/crossplane-releases/
  - from: xpkg.crossplane.io/                        # imagens: engine e functions de dependência
    to: artifactory.corp/xpkg-remote/

proxy:                       # exportado como HTTP(S)_PROXY/NO_PROXY (também p/ go build, crossplane, docker CLI)
  https: http://proxy.corp:3128
  noProxy: localhost,127.0.0.1,.corp

caFile: corp-ca.pem          # CAs extras (PEM) nas conexões do próprio xptrace; relativo a este arquivo

env:                         # exportadas para o xptrace e os processos filhos
  GOPROXY: https://artifactory.corp/go-remote
  GONOSUMDB: corp.example/*

engine:
  source: docker             # docker (padrão) | release | image
```

O que cada coisa cobre:

| Acesso externo | Quem faz | Configuração |
|---|---|---|
| Imagem do engine, que também é a base dos containers das functions embutidas (modo `docker`) | **daemon Docker** | `rewrites` define *de onde*; proxy, CA e credenciais são do daemon |
| Download do engine (`releases.crossplane.io`, modo `release`) | xptrace | `rewrites`, `proxy`, `caFile` |
| Listagem de tags das dependências (sem `.lock.json`) | xptrace | `rewrites`, `proxy`, `caFile`; credenciais do `docker login` |
| Pull das imagens de functions de dependência e do engine (modo `image`) | **daemon Docker** | `rewrites` define *de onde*; proxy, CA e credenciais são do daemon (Docker Desktop → Settings → Proxies, ou `daemon.json`) e do `docker login` |
| Módulos Go das functions embutidas | `go build` | `env` (`GOPROXY`, `GONOSUMDB`, `GOFLAGS`…) e `proxy` |
| CA corporativa para os processos filhos | `go`, `crossplane` | Linux: `env: {SSL_CERT_FILE: …}`. macOS: instale a CA no Keychain (o Go usa o do sistema). |

Valores do arquivo têm prioridade sobre o ambiente. Sem arquivo, valem as
variáveis padrão (`HTTPS_PROXY` etc.). Quem já tem o engine pode apontar direto:
`--crossplane-binary` ou `$XPTRACE_CROSSPLANE_BINARY`.

## Limitações do MVP

- Só functions embutidas em **Go**. Python, KCL e go-templating ainda não são
  suportadas.
- O status gerado do schema só inventa **strings** computadas. Números,
  booleanos, listas e maps que só existem no status ficam vazios (use um mock).
- Os valores falsos não têm o formato real (um `arn` não começa com `arn:aws:`).
  Se a function valida o formato, use um mock.
- Um `if` em um campo que a function **não copia** para o spec destrava
  normalmente, mas não vira aresta no grafo.
- `--required-schemas` e `--function-credentials` ainda não são repassados.
- Os ids falsos só viram arestas quando a function copia o valor literal. Refs
  nativas (`*Ref`/`*Selector`) não são inferidas.
