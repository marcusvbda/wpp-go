package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"wpp-go/internal/config"
	"wpp-go/internal/domain"
)

func registryFor(t *testing.T, sources ...config.Source) *Registry {
	t.Helper()
	tools, err := SourceTools(sources)
	if err != nil {
		t.Fatal(err)
	}
	return newRegistry(t, tools...)
}

func execute(r *Registry, name, args string) (Result, domain.ToolCall) {
	return r.Execute(context.Background(), Call{}, name, args)
}

func server(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	return s
}

func serve(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
}

func httpTestSource(url string, params ...config.Param) config.Source {
	return config.Source{Name: "remota", Type: config.SourceHTTP, URL: url, Timeout: 5 * time.Second, Params: params}
}

// Uma fonte com nome e assunto inventados funciona só com o YAML.
func TestInventedSourceFromYAML(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"brain.md": "Atenda.",
		"tenant.yaml": `
id: aquario
nome: Aquário
fuso_horario: America/Sao_Paulo
cerebro: brain.md
max_caracteres_resposta: 500
historico_max_mensagens: 10
mensagens: {handoff: "Um momento.", aviso_mock: "(exemplo)"}
ritmo: {max_mensagens_por_minuto: 5}
fontes:
  - nome: cardapio_das_lontras
    descricao: "O que as lontras comem em cada turno."
    tipo: mock
    parametros:
      - {nome: turno, descricao: "Turno.", obrigatorio: true, opcoes: [manha, tarde]}
      - {nome: lontra, descricao: "Nome da lontra."}
    resposta: {prato: "peixe & camarão"}
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tenant, err := config.LoadTenant(filepath.Join(dir, "tenant.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	r := registryFor(t, tenant.Sources...)
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "cardapio_das_lontras") {
		t.Errorf("sem aviso de mock na inicialização: %s", logs.String())
	}

	tool := r.Tools()[0]
	got, err := json.Marshal(tool.Parameters)
	want := `{"type":"object","properties":{"lontra":{"type":"string","description":"Nome da lontra."},` +
		`"turno":{"type":"string","description":"Turno.","enum":["manha","tarde"]}},"required":["turno"],"additionalProperties":false}`
	if err != nil || string(got) != want {
		t.Errorf("schema = %s (%v)", got, err)
	}
	if tool.Description != "O que as lontras comem em cada turno." {
		t.Errorf("descrição = %q", tool.Description)
	}

	res, record := execute(r, "cardapio_das_lontras", `{"turno":"tarde"}`)
	if !res.OK || !res.Mock || !record.Mock || res.Text != `{"prato":"peixe & camarão"}` {
		t.Errorf("res = %+v", res)
	}
	for _, args := range []string{`{"turno":"noite"}`, `{}`} {
		if res, _ := execute(r, "cardapio_das_lontras", args); res.OK || res.Mock {
			t.Errorf("%s: res = %+v", args, res)
		}
	}
}

func TestExampleTenants(t *testing.T) {
	calls := map[string]map[string]string{
		"divercity.yaml": {
			"consultar_precos":   `{}`,
			"consultar_horarios": `{}`,
			"consultar_info":     `{"consulta":"endereco"}`,
		},
		"example-cliente.yaml": {
			"tabela_de_servicos":   ``,
			"situacao_do_conserto": `{"ordem":"42"}`,
			"manual_da_oficina":    `{"consulta":"garantia"}`,
		},
	}
	expect := map[string]string{
		"consultar_precos":     "50.00",
		"consultar_horarios":   `"opening":10`,
		"consultar_info":       "Rua Fictícia de Exemplo",
		"tabela_de_servicos":   "Revisão básica",
		"situacao_do_conserto": "aguardando peça",
		"manual_da_oficina":    "30 dias",
	}
	for file, tenantCalls := range calls {
		t.Run(file, func(t *testing.T) {
			tenant, err := config.LoadTenant(filepath.Join("..", "..", "configs", file))
			if err != nil {
				t.Fatal(err)
			}
			// As fontes HTTP respondem de um servidor local, sem rede nem token real.
			api := server(t, serve(`{"data":[{"weekendPrice":"50.00","opening":10}]}`))
			for i, s := range tenant.Sources {
				if s.Type == config.SourceHTTP {
					t.Setenv(s.TokenEnv, "Bearer teste")
					tenant.Sources[i].URL = api.URL
				}
			}
			r := registryFor(t, tenant.Sources...)
			if len(r.Tools()) != len(tenantCalls) {
				t.Fatalf("%d ferramentas", len(r.Tools()))
			}
			for name, args := range tenantCalls {
				res, _ := execute(r, name, args)
				isMock := !slices.ContainsFunc(tenant.Sources, func(s config.Source) bool {
					return s.Name == name && s.Type != config.SourceMock
				})
				if !res.OK || res.Mock != isMock || !strings.Contains(res.Text, expect[name]) {
					t.Errorf("%s: res = %+v", name, res)
				}
				if strings.Contains(res.Text, "TROCAR") {
					t.Errorf("%s entregou nota de edição: %s", name, res.Text)
				}
			}
		})
	}
}

func TestHTTPSourceEscapesParams(t *testing.T) {
	var path, query string
	s := server(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			t.Errorf("método %s", req.Method)
		}
		path, query = req.URL.EscapedPath(), req.URL.Query().Get("busca")
		if req.URL.Query().Get("v") != "1" || req.URL.Query().Has("admin") || req.URL.Query().Has("vazio") {
			t.Errorf("query = %s", req.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"ok": true}`))
	})
	params := []config.Param{{Name: "item", Required: true}, {Name: "busca"}, {Name: "vazio"}}
	// Caminho fixo com acento não pode desfazer o escape do parâmetro.
	r := registryFor(t, httpTestSource(s.URL+"/preços/{item}?v=1", params...))

	res, _ := execute(r, "remota", `{"item":"a/b ?#{busca}","busca":"x&admin=1 é%","vazio":""}`)
	if !res.OK || res.Mock || res.Text != `{"ok":true}` {
		t.Fatalf("res = %+v", res)
	}
	if want := "/pre%C3%A7os/a%2Fb%20%3F%23%7Bbusca%7D"; path != want {
		t.Errorf("caminho = %s, quero %s", path, want)
	}
	if query != "x&admin=1 é%" {
		t.Errorf("busca = %q", query)
	}
	for _, item := range []string{"..", ".", "a/../b"} {
		path = ""
		if res, _ := execute(r, "remota", `{"item":"`+item+`"}`); res.OK || path != "" {
			t.Errorf("item %q chegou ao servidor: %q", item, path)
		}
	}
}

func TestHTTPSourcePath(t *testing.T) {
	s := server(t, serve(`{"dados":{"itens":[{"nome":"um","n":12345678901234567890}]},"nulo":null}`))
	for path, want := range map[string]string{
		"dados.itens.0":      `{"nome":"um","n":12345678901234567890}`,
		"dados.itens.0.nome": `"um"`,
		"dados.outro":        "",
		"dados.itens.1":      "",
		"dados.itens.nome":   "",
		"nulo":               "",
	} {
		source := httpTestSource(s.URL)
		source.Path = path
		res, record := execute(registryFor(t, source), "remota", `{}`)
		if want == "" {
			if res.OK || !strings.Contains(res.Text, notConfirmed) || record.Error == "" {
				t.Errorf("%s: res = %+v", path, res)
			}
		} else if !res.OK || res.Text != want {
			t.Errorf("%s: res = %+v", path, res)
		}
	}
}

func TestHTTPSourceFailures(t *testing.T) {
	release := make(chan struct{})
	for name, handler := range map[string]http.HandlerFunc{
		"erro 500":       func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "segredo interno", 500) },
		"tempo esgotado": func(http.ResponseWriter, *http.Request) { <-release },
		"corpo grande":   serve(strings.Repeat("a", maxBodyBytes+1)),
		"corpo vazio":    serve(""),
	} {
		t.Run(name, func(t *testing.T) {
			source := httpTestSource(server(t, handler).URL+"?chave=segredo", config.Param{Name: "q"})
			if name == "tempo esgotado" {
				source.Timeout = 50 * time.Millisecond
				t.Cleanup(func() { release <- struct{}{} })
			}
			// Mesmo com resposta de exemplo no YAML, a falha não vira mock.
			source.Response = map[string]any{"valor": "de exemplo"}
			res, record := execute(registryFor(t, source), "remota", `{"q":"dado pessoal"}`)
			if res.OK || res.Mock || !strings.HasPrefix(res.Text, notConfirmed) {
				t.Fatalf("res = %+v", res)
			}
			if record.Error == "" || strings.Contains(record.Error+res.Text, "segredo") || strings.Contains(record.Error, "pessoal") {
				t.Fatalf("erro = %q", record.Error)
			}
		})
	}
}

func TestContentLimit(t *testing.T) {
	for _, size := range []int{maxContentChars, maxContentChars + 1} {
		s := server(t, serve(strings.Repeat("é", size)))
		res, _ := execute(registryFor(t, httpTestSource(s.URL)), "remota", `{}`)
		if got := utf8.RuneCountInString(res.Text); !res.OK || got != maxContentChars {
			t.Errorf("%d: %d caracteres, ok=%t", size, got, res.OK)
		}
		if cut := strings.Contains(res.Text, "cortado"); cut != (size > maxContentChars) {
			t.Errorf("%d: aviso de corte = %t", size, cut)
		}
	}
}

func TestHTTPSourceToken(t *testing.T) {
	const header, env = "X-Api-Key", "TOOLS_TEST_TOKEN"
	var received []string
	record := func(w http.ResponseWriter, req *http.Request) {
		received = append(received, req.Header.Get(header))
		_, _ = w.Write([]byte("{}"))
	}
	other := server(t, record)
	origin := server(t, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/fora":
			http.Redirect(w, req, other.URL, http.StatusFound)
		case "/dentro":
			http.Redirect(w, req, "/fim", http.StatusFound)
		default:
			record(w, req)
		}
	})

	for path, want := range map[string]string{"/": "abc", "/dentro": "abc", "/fora": ""} {
		t.Setenv(env, "abc")
		source := httpTestSource(origin.URL + path)
		source.AuthHeader, source.TokenEnv = header, env
		received = nil
		res, _ := execute(registryFor(t, source), "remota", `{}`)
		if !res.OK || !slices.Equal(received, []string{want}) {
			t.Errorf("%s: recebeu %q, res = %+v", path, received, res)
		}
	}

	t.Setenv(env, "")
	source := httpTestSource(origin.URL)
	source.AuthHeader, source.TokenEnv = header, env
	received = nil
	if res, _ := execute(registryFor(t, source), "remota", `{}`); res.OK || received != nil {
		t.Errorf("sem token: res = %+v", res)
	}
}

func fileRegistry(t *testing.T, markdown string) *Registry {
	t.Helper()
	path := filepath.Join(t.TempDir(), "base.md")
	if err := os.WriteFile(path, []byte(markdown), 0o600); err != nil {
		t.Fatal(err)
	}
	return registryFor(t, config.Source{
		Name: "base", Type: config.SourceFile, File: path,
		Params: []config.Param{{Name: config.QueryParam, Required: true}},
	})
}

func TestFileSource(t *testing.T) {
	r := fileRegistry(t, `# Guia
<!-- nota: girafa -->

## Aniversários
Festa no salão.

## Regras
Meia obrigatória na festa.

## Salão
O salão de festas fica no térreo.

## Extra
Mais uma festa.
<!-- sem fechamento: girafa`)

	for _, query := range []string{"aniversário", "ANIVERSARIO"} {
		res, _ := execute(r, "base", `{"consulta":"`+query+`"}`)
		if !res.OK || res.Mock || res.Text != "## Aniversários\nFesta no salão." {
			t.Errorf("%s: res = %+v", query, res)
		}
	}

	// "Salão" tem as duas palavras no título ou no texto; os empates seguem a
	// ordem do arquivo, e só vão três trechos.
	want := "## Salão\nO salão de festas fica no térreo.\n\n## Aniversários\nFesta no salão.\n\n## Regras\nMeia obrigatória na festa."
	for range 5 {
		if res, _ := execute(r, "base", `{"consulta":"festa no salao"}`); res.Text != want {
			t.Fatalf("texto = %q", res.Text)
		}
	}

	// Palavras de ligação e o que está em comentário não contam.
	for _, query := range []string{"girafa", "como é que o de uma", "?!"} {
		res, record := execute(r, "base", `{"consulta":"`+query+`"}`)
		if res.OK || !strings.HasPrefix(res.Text, notConfirmed) || record.OK {
			t.Errorf("%s: res = %+v", query, res)
		}
	}
}

func TestFileSourceUnreadable(t *testing.T) {
	r := registryFor(t, config.Source{
		Name: "base", Type: config.SourceFile, File: filepath.Join(t.TempDir(), "sumiu.md"),
		Params: []config.Param{{Name: config.QueryParam, Required: true}},
	})
	res, record := execute(r, "base", `{"consulta":"x"}`)
	if res.OK || !strings.HasPrefix(res.Text, notConfirmed) || record.Error == "" {
		t.Fatalf("res = %+v, record = %+v", res, record)
	}
}
