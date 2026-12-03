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

- `crossplane` CLI v2.5.x no PATH
- Go (para compilar as functions embutidas)
- Docker (para as functions de dependência e, na primeira execução, para
  extrair o engine do Crossplane da imagem oficial)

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

Teste com o projeto de exemplo:

```bash
cd testdata/demo-platform
crossplane dependency update-cache   # 1ª vez: gera schemas/ dos providers (~5 min)
../../bin/xptrace simulate --open
```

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
crossplane-project.yaml ─► functions/<fn> (Go) ─► go build + processo local --insecure
                       └─► dependencies (xpkg Function) ─► container Docker reaproveitado
                                   │
                   functions.yaml efêmero (Development runtime p/ as embutidas)
                                   │
 para cada cenário:  XR + patch ─► crossplane composition render --crossplane-binary <engine local>
                        ▲                       │
                        └── observed = desejado do passo anterior + status mockado
                     até o ponto fixo (entradas do próximo render iguais às do último)
                                   │
                      model.json + report.html (autocontido)
```

- **Sem `project build` a cada render.** O render em modo project builda as
  imagens das functions a cada chamada (~1 min). O xptrace compila cada function
  Go uma vez, roda como processo local e aponta o render para ela via runtime
  `Development`. Cada reconcile simulado custa ~90 ms.
- **Engine local.** Na primeira vez, o binário `crossplane` da versão pedida é
  extraído da imagem `xpkg.crossplane.io/crossplane/crossplane:<versão>` para
  `~/.cache/xptrace/bin`. Isso também evita o problema de rede do engine em Docker
  não alcançar functions no localhost.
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
- **Arestas.** Como os valores falsos são únicos, quando um deles aparece no spec
  de outro MR o xptrace desenha a aresta de dependência
  (`vpc.status.atProvider.arn → subnet-a.spec.forProvider.tags…`), sem
  instrumentar a function.
- **Held (segurado).** Na timeline, um recurso aparece como segurado quando a
  function emite um result que começa com `"<recurso> waiting …"`. Sem esse
  result o recurso simplesmente não aparece até ser criado.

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
