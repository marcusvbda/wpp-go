# Entrega do WPP Go

Rodada de aceite de **22/12/2026**, num Mac arm64 (Go 1.27.5, Docker 29.8.2).
O manual completo está no [README](../README.md); aqui está o que foi entregue,
o que foi executado e o que ainda depende de você.

## Resumo

- O serviço compila, sobe e passa em tudo o que dá para testar sem WhatsApp
  pareado e sem chave de modelo.
- **Nada foi testado com um modelo de verdade nem com mensagens reais de
  WhatsApp.** O agente foi exercitado só com um modelo falso, que segue um
  roteiro fixo.
- Os dados do Divercity são inventados (`TROCAR:`).

### O que mudou em relação ao pedido original

O plano do fluxo trocou regras no código por orientações em texto
(`brain.md`). Isso muda dois pontos do seu critério de pronto:

| Pedido original | Como ficou |
| --- | --- |
| Sem chave, "quanto custa no sábado?" responde o preço do mock | Sem chave, **toda** mensagem vai para handoff. O preço do mock aparece quando há um modelo, que consulta a fonte |
| Preço inventado ou promessa são barrados pelo código | Não há trava de conteúdo: depende do `brain.md` e do modelo |

Também viraram texto do `brain.md`: palavras-chave, palavras de risco, templates,
horário do bot e mídia sem texto. No código ficaram os filtros técnicos, os
limites (5 ferramentas, tempo, tamanho, ritmo) e a segurança (allowlist; o
número de destino precisa estar escrito no `brain.md` com `+`, e o nome do
evento, entre crases).

## Estrutura criada

```
cmd/server/                    montagem do serviço e testes de ponta a ponta
internal/transport/whatsapp/   whatsmeow: pareamento, sessão, receber e enviar
internal/brain/                filtros técnicos e agente
internal/brain/prompt/         leitura do brain.md e montagem do prompt
internal/tools/                fontes de dados e ações do agente
internal/engine/               fila por conversa, ritmo, envio e handoff
internal/api/                  API HTTP autenticada e simulador
internal/store/                SQLite (sem CGO), com tenant_id
internal/llm/                  cliente compatível com a API da OpenAI
internal/notify/               webhook assinado com HMAC
internal/config/ domain/ textnorm/
configs/divercity.yaml         + divercity/brain.md e conhecimento.md
configs/example-cliente.yaml   + example-cliente/ (outro cliente inventado)
Makefile  Dockerfile  docker-compose.yml  .env.example  README.md
```

## Como rodar

Precisa de Go 1.27, `make`, `curl` e `openssl`.

```sh
make test    # go vet e go test
make run     # cria o .env (com API_TOKEN) se faltar, compila e sobe em 127.0.0.1:8080
make docker  # imagem wpp-go:latest
```

Antes do primeiro teste, defina no `.env` (números fictícios, só para o
simulador; o último é o número de equipe de exemplo do `brain.md`):

```sh
TEST_ALLOWLIST=5500911110001,5500911110002,5500911110003,5500911110004,5500000000000
```

Na VPS: `docker compose up -d --build` (passo a passo em
[Subir na VPS](../README.md#subir-na-vps)).

## Exemplos de `curl`

Em outro terminal, na pasta do projeto:

```sh
API_TOKEN=$(sed -n 's/^API_TOKEN=//p' .env)
AUTH="Authorization: Bearer $API_TOKEN"
JSON="Content-Type: application/json"
API=http://127.0.0.1:8080

curl -s $API/healthz
curl -s -H "$AUTH" $API/api/status

# Simulador
curl -s -H "$AUTH" -H "$JSON" $API/api/simulate \
  -d '{"from":"5500911110001","text":"quanto custa no sábado?"}'
curl -s -H "$AUTH" -H "$JSON" $API/api/simulate \
  -d '{"from":"5500911110002","text":"meu filho se machucou aí"}'
curl -s -H "$AUTH" -H "$JSON" $API/api/simulate \
  -d '{"from":"5500911110003","text":"Sou a Maria. Quero fazer uma festa no dia 20 de fevereiro, umas 15 crianças."}'
curl -s -H "$AUTH" -H "$JSON" $API/api/simulate \
  -d '{"from":"5500911110004","text":"pode levar lanche de casa?"}'

# Operação (troque o 1 pelo id da conversa)
curl -s -H "$AUTH" "$API/api/conversations?limit=20"
curl -s -H "$AUTH" $API/api/conversations/1
curl -s -H "$AUTH" "$API/api/runs?limit=10"
curl -s -H "$AUTH" -X POST $API/api/conversations/1/takeover
curl -s -H "$AUTH" -X POST $API/api/conversations/1/pause
curl -s -H "$AUTH" -X POST $API/api/conversations/1/resume
# Só em conversa real, com o WhatsApp conectado (não testado nesta rodada):
curl -s -H "$AUTH" -H "$JSON" $API/api/conversations/1/reply -d '{"text":"Oi, aqui é da equipe."}'
```

Sem `LLM_API_KEY`, os quatro exemplos do simulador devolvem `handoff`
(`agente_desativado`). Um handoff deixa a conversa em `human`: para testar de
novo com o mesmo número, chame `/resume`.

## O que é mock ou precisa de dado real

Ache tudo com `grep -rn "TROCAR:" configs`.

| Onde | O que trocar |
| --- | --- |
| `configs/divercity.yaml` | fuso, contato de handoff, URLs de preços e horários, e as respostas em mock (preços e horários **inventados**) |
| `configs/divercity/brain.md` | descrição da empresa, horário da equipe e número de emergência (`+55 00 00000-0000`) |
| `configs/divercity/conhecimento.md` | endereço, mapa, telefone, site, link de ingresso, regras, o que levar, alimentação e festas |
| `.env` | `LLM_API_KEY`, `TEST_ALLOWLIST`, `WHATSAPP_ENABLED` e, se quiser, o webhook |

Enquanto uma resposta usar dado mock, ela sai com o aviso de "dados de exemplo".
Para ligar a API real: `url` verdadeira e `tipo: http` (veja o
[README](../README.md#trocar-uma-fonte-de-mock-para-http)).

## O que foi executado

### Verificações

| Verificação | Resultado |
| --- | --- |
| `gofmt -l .` | nenhum arquivo |
| `go vet ./...` | sem avisos |
| `go test -race -count=1 ./...` | 13 pacotes OK; 192 testes (395 com subtestes), nenhum falhou nem foi pulado |
| `CGO_ENABLED=0 go build` (`make build`) | OK, binário de ~20 MB |
| `make docker` | OK, imagem de 33,7 MB, compilada com Go 1.27.5 |
| `go mod verify` e `go mod tidy -diff` | módulos conferidos, nada a mudar |
| `govulncheck` (1ª vez) | **falhou:** 4 vulnerabilidades da biblioteca padrão do Go 1.27.4 (GO-2026-7038, 7049, 7051 e 7052) |
| `govulncheck` (após a correção) | nenhuma vulnerabilidade |

**Correção feita:** linha `toolchain go1.27.5` no `go.mod`, para a compilação
local usar a versão corrigida (o mínimo continua `go 1.27.0`). A própria
execução do `govulncheck` é o teste dela; ele não entrou no `go.mod`. Todas as
verificações foram repetidas depois.

A imagem usa `golang:1.27-alpine`. Numa máquina com essa imagem antiga em cache,
use `docker build --pull` para não compilar com a 1.27.4.

### Cenários com o binário real (62 de 62 passaram)

Ambiente limpo, pasta de dados temporária e porta livre.

| Cenário | Resultado |
| --- | --- |
| Divercity, só com `API_TOKEN` | `/healthz` 200; sem token ou com token errado, 401 |
| "quanto custa no sábado?" e "meu filho se machucou aí", sem chave | handoff (`agente_desativado`) com o texto fixo do cliente |
| 2ª mensagem em conversa em `human` | ignorada (`em_atendimento_humano`) |
| `/resume`, `/pause`, `/takeover` | conversa volta ao bot e o handoff é resolvido; pausada é ignorada |
| `/reply` em conversa do simulador | 409 (`simulator_conversation`) |
| Os mesmos, com `example-cliente.yaml` | iguais, com o nome e os textos do outro cliente |
| `TEST_ALLOWLIST` com outro número | ignorado (`fora_da_allowlist`) e registrado em `/api/runs`; o da lista é atendido |
| Sem `API_TOKEN` | o serviço não sobe |
| Modelo falso: preço no sábado | consultou `consultar_precos`, respondeu R$ 50,00 (mock) com o aviso de dados de exemplo |
| Modelo falso: criança machucada | handoff e mensagem `URGENTE` ao número da equipe (`simulated`) |
| Modelo falso: festa | interesse e evento `festa.interesse` (`simulated`) |
| Edição do `brain.md` com o serviço no ar | valeu na mensagem seguinte; os comentários não vão ao modelo |
| `WHATSAPP_ENABLED=true`, sem parear | QR apareceu (não foi escaneado), estado `awaiting_pairing`, API e simulador responderam |
| Encerramento | SIGTERM saiu com código 0; token e chave fora dos logs |

### Uso como descrito

| Item | Resultado |
| --- | --- |
| `make .env` e `make run`, numa cópia do projeto | `.env` criado com permissão 0600 e preservado por `make -B`; serviço subiu e encerrou com Ctrl+C |
| Exemplos de `curl` acima (menos `/reply` real), com modelo falso | responderam como esperado; `/api/runs` mostrou ferramentas, latência e custo estimado |
| Imagem pelo `docker compose` | ficou `healthy`; usuário 65532, disco somente leitura, limite de 256 MB, porta só em `127.0.0.1`; ~7 MB de memória parado; dados mantidos após `restart` |
| `.gitignore` | ignora `.env`, bancos, sessão, `data/` e `bin/`; nenhum segredo ou banco encontrado no projeto |

A cópia, o contêiner, o volume e os processos desses testes foram removidos. A
imagem `wpp-go:latest` e o `bin/wpp-go` ficaram.

## O que não foi testado

| O que | Por quê |
| --- | --- |
| Modelo real seguindo o `brain.md` (inclusive não inventar preço) | não há `LLM_API_KEY` no ambiente nem `.env` no projeto |
| Nome do modelo, preços e `LLM_EXTRA_BODY` do `.env.example` na API do DeepSeek | idem |
| Pareamento (QR ou código), receber e responder mensagem real, "digitando", marcar como lida, `/reply` real | exige um número seu |
| Sessão mantida após reiniciar e reconexão após queda | exige número pareado |
| Número real fora da allowlist sendo ignorado | exige número pareado; no simulador e nos testes automatizados funciona |
| API real de preços e horários | não há URL; o tipo `http` só tem testes com servidor falso |
| Webhook contra o seu receptor | só testes automatizados com receptor falso; o simulador nunca dispara |
| Deploy na VPS e imagem `linux/amd64` | fora desta máquina |

## O que depende de você

1. Ter um chip de teste para o bot. **Nunca pareie nem escreva para o número
   oficial do Divercity Park.**
2. Testar com uma chave real. É o **único** jeito de saber se o modelo segue bem
   o `brain.md`.
3. Trocar os dados marcados com `TROCAR:`.

### Roteiro curto do teste

Você precisa de três números: o do bot, o seu (na allowlist) e outro fora dela.

**Antes: só o modelo.** Ponha a `LLM_API_KEY` no `.env`, mantenha
`WHATSAPP_ENABLED=false`, rode `make run` e repita os quatro exemplos do
simulador. Confira `reply`, `tool_calls` e `actions`. Pergunte também algo que
as fontes não sabem (como o preço de um pacote que não existe) e peça um
desconto: o esperado é handoff, sem número inventado.

**Depois: WhatsApp.**

1. No `brain.md`, troque `+55 00 00000-0000` por um número de teste (pode ser o
   seu, nunca o do bot), com `+55` e DDD.
2. No `.env`: `TEST_ALLOWLIST=55DDSEUNUMERO` (mais o número do passo 1, se for
   outro), `WHATSAPP_ENABLED=true`. Para webhook, `NOTIFY_WEBHOOK_URL` e
   `NOTIFY_WEBHOOK_SECRET`.
3. `make run` e leia o QR em *Aparelhos conectados* no celular do bot.
4. Do **seu número**: "quanto custa no sábado?". Espere resposta depois de alguns
   segundos, com "digitando".
5. Do **número de fora**: "oi". Não deve haver resposta; em `/api/runs` aparece
   `fora_da_allowlist`.
6. Do seu número: "meu filho se machucou aí". Espere a resposta de cuidado, o
   aviso `URGENTE` no número da equipe e a conversa em `human`. Mande outra
   mensagem: o bot não responde.
7. Chame `/reply` e depois `/resume` nessa conversa.
8. Reinicie o serviço: não deve pedir QR de novo.

## Como alterar o `brain.md`

- O do Divercity é [`configs/divercity/brain.md`](../configs/divercity/brain.md):
  texto livre em português.
- Salvou, vale **na próxima mensagem**, sem reiniciar. Teste localmente no
  simulador antes de copiar para o servidor.
- Para o bot escrever a um número, escreva-o no texto com `+55` e DDD, numa linha
  só. Para disparar um evento, escreva o nome exato entre crases (como
  `` `festa.interesse` ``). Todo nome entre crases fica autorizado, mesmo numa
  frase que proíbe; a palavra solta no texto, não.
- Notas suas vão em comentários `<!-- assim -->`, que não são enviados ao modelo.

Exemplos de cada seção no
[README](../README.md#o-brainmd-onde-se-diz-como-atender). Outro cliente é outro
YAML com seu `brain.md`, escolhido por `TENANT_CONFIG`.

## Próximos passos, em ordem

1. Testar no simulador com a chave real e ajustar o `brain.md`.
2. Trocar os `TROCAR:` pelos dados reais e ligar as APIs de preços e horários.
3. Parear o chip de teste e seguir o roteiro acima.
4. Subir na VPS, ainda com allowlist, e configurar o webhook para a equipe ficar
   sabendo dos handoffs (sem ele, é preciso acompanhar a API).
5. Só então planejar o número de produção, considerando o risco de banimento e a
   LGPD (veja [Riscos](../README.md#riscos)).
6. Depois: interface (inbox e relatórios), multi-tenant simultâneo e a API
   oficial da Meta como transporte alternativo.
