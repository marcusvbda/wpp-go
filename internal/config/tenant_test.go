package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const validYAML = `
id: loja
nome: Loja
fuso_horario: America/Sao_Paulo
cerebro: brain.md
max_caracteres_resposta: 500
historico_max_mensagens: 10
mensagens:
  handoff: "Um momento."
  aviso_mock: "(exemplo)"
ritmo:
  atraso_min: 1s
  atraso_max: 2s
  digitacao_por_caractere: 10ms
  digitacao_max: 3s
  max_mensagens_por_minuto: 5
fontes:
  - nome: dados
    descricao: "Dados."
    tipo: mock
    resposta: {a: 1}
`

// writeTenant cria um tenant numa pasta temporária, com brain.md e base.md ao
// lado do YAML, e devolve o caminho do YAML.
func writeTenant(t *testing.T, yaml string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"tenant.yaml": yaml,
		"brain.md":    "Atenda bem.",
		"base.md":     "## Título\nTexto.",
		"vazio.md":    " \n\t\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "tenant.yaml")
}

func TestLoadTenant(t *testing.T) {
	path := writeTenant(t, validYAML+`  - nome: busca
    descricao: "Busca."
    tipo: arquivo
    arquivo: base.md
    parametros:
      - {nome: consulta, descricao: "Palavras.", obrigatorio: true}
  - nome: remota
    descricao: "Remota."
    tipo: http
    url: https://exemplo.invalid/itens/{item}?v=1
    cabecalho_auth: Authorization
    token_env: LOJA_TOKEN
    parametros:
      - {nome: item, descricao: "Item.", obrigatorio: true, opcoes: [a, b]}
`)
	tenant, err := LoadTenant(path)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	if tenant.BrainPath != filepath.Join(dir, "brain.md") {
		t.Errorf("BrainPath = %s", tenant.BrainPath)
	}
	if got := tenant.Sources[1].File; got != filepath.Join(dir, "base.md") {
		t.Errorf("File = %s", got)
	}
	if tenant.Location == nil || tenant.Location.String() != "America/Sao_Paulo" {
		t.Errorf("Location = %v", tenant.Location)
	}
	if tenant.Pace.TypingPerChar != 10*time.Millisecond || tenant.Pace.MaxPerMinute != 5 {
		t.Errorf("ritmo = %+v", tenant.Pace)
	}
	if got := tenant.Sources[2].Timeout; got != DefaultSourceTimeout {
		t.Errorf("timeout padrão = %v", got)
	}
}

func TestLoadTenantErrors(t *testing.T) {
	replace := func(old, new string) string {
		if !strings.Contains(validYAML, old) {
			t.Fatalf("o YAML base não tem %q", old)
		}
		return strings.Replace(validYAML, old, new, 1)
	}
	source := func(body string) string { return validYAML + body }

	cases := []struct {
		name, yaml, want string
	}{
		{"arquivo vazio", "", "arquivo vazio"},
		{"chave desconhecida", validYAML + "nomee: x\n", "nomee"},
		{"chave desconhecida aninhada", replace("atraso_min: 1s", "atraso_minimo: 1s"), "atraso_minimo"},
		{"chave desconhecida na fonte", source("    urll: x\n"), "urll"},
		{"dois documentos", validYAML + "---\nid: outro\n", "um único documento"},
		{"id", replace("id: loja", "id: Minha Loja"), "id:"},
		{"sem nome", replace("nome: Loja\n", "\n"), "nome: obrigatório"},
		{"fuso ausente", replace("fuso_horario: America/Sao_Paulo", ""), "fuso_horario"},
		{"fuso errado", replace("America/Sao_Paulo", "America/Nada"), "fuso desconhecido"},
		{"sem cerebro", replace("cerebro: brain.md", ""), "cerebro: obrigatório"},
		{"brain ausente", replace("cerebro: brain.md", "cerebro: nao-existe.md"), "cerebro: não foi possível ler"},
		{"brain vazio", replace("cerebro: brain.md", "cerebro: vazio.md"), "está vazio"},
		{"tamanho da resposta", replace("max_caracteres_resposta: 500", ""), "max_caracteres_resposta"},
		{"histórico", replace("historico_max_mensagens: 10", "historico_max_mensagens: -1"), "historico_max_mensagens"},
		{"sem texto de handoff", replace(`handoff: "Um momento."`, ""), "mensagens.handoff"},
		{"sem aviso de mock", replace(`aviso_mock: "(exemplo)"`, ""), "mensagens.aviso_mock"},
		{"atraso invertido", replace("atraso_max: 2s", "atraso_max: 500ms"), "atraso_max"},
		{"duração negativa", replace("digitacao_max: 3s", "digitacao_max: -3s"), "negativas"},
		{"duração sem unidade", replace("digitacao_max: 3s", "digitacao_max: 3"), "Duration"},
		{"limite por minuto", replace("max_mensagens_por_minuto: 5", ""), "max_mensagens_por_minuto"},
		{"tipo inválido", replace("tipo: mock", "tipo: ftp"), "fonte dados.tipo"},
		{"nome de fonte", replace("nome: dados", "nome: Dados-1"), "fontes[0].nome"},
		{"nome repetido", source("  - {nome: dados, descricao: d, tipo: mock, resposta: 1}\n"), "nome repetido"},
		{"sem descrição", replace(`descricao: "Dados."`, ""), "descricao"},
		{"mock sem resposta", replace("resposta: {a: 1}", ""), "resposta: obrigatória"},
		{"resposta não finita", replace("resposta: {a: 1}", "resposta: .nan"), "JSON"},
		{"http sem url", replace("tipo: mock", "tipo: http"), "url: obrigatório"},
		{"url inválida", source("    url: ftp://x\n"), "http ou https"},
		{"url com senha", source("    url: https://u:" + secretMarker + "@exemplo.invalid\n"), "usuário ou senha"},
		{"marcador no host", source("    url: https://{h}.invalid/\n"), "url"},
		{"marcador na query", source("    url: https://exemplo.invalid/?a={a}\n    parametros: [{nome: a, descricao: d, obrigatorio: true}]\n"), "só são aceitos no caminho"},
		{"marcador sem parâmetro", source("    url: https://exemplo.invalid/{a}\n"), "marcador"},
		{"marcador opcional", source("    url: https://exemplo.invalid/{a}\n    parametros: [{nome: a, descricao: d}]\n"), "marcador"},
		{"token sem cabeçalho", source("    token_env: LOJA_TOKEN\n"), "juntos"},
		{"token no lugar do nome", source("    cabecalho_auth: Authorization\n    token_env: " + secretMarker + "\n"), "token_env"},
		{"cabeçalho com valor", source("    cabecalho_auth: \"Bearer " + secretMarker + "\"\n    token_env: LOJA_TOKEN\n"), "cabecalho_auth"},
		{"parâmetro repetido", source("    parametros: [{nome: a, descricao: d}, {nome: a, descricao: d}]\n"), "parâmetro repetido"},
		{"parâmetro sem descrição", source("    parametros: [{nome: a}]\n"), "descricao"},
		{"opção repetida", source("    parametros: [{nome: a, descricao: d, opcoes: [x, x]}]\n"), "opcoes"},
		{"arquivo sem consulta", replace("tipo: mock", "tipo: arquivo\n    arquivo: base.md"), "consulta"},
		{"arquivo ausente", replace("tipo: mock", "tipo: arquivo\n    arquivo: nada.md\n    parametros: [{nome: consulta, descricao: d}]"), "arquivo: não foi possível ler"},
		{"arquivo não informado", replace("tipo: mock", "tipo: arquivo\n    parametros: [{nome: consulta, descricao: d}]"), "arquivo: obrigatório"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := LoadTenant(writeTenant(t, c.yaml))
			if err == nil {
				t.Fatal("esperava erro")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("erro sem %q: %v", c.want, err)
			}
			if strings.Contains(err.Error(), secretMarker) {
				t.Errorf("erro mostra um valor: %v", err)
			}
		})
	}
}

func TestLoadTenantMissingFile(t *testing.T) {
	if _, err := LoadTenant(filepath.Join(t.TempDir(), "nada.yaml")); err == nil {
		t.Fatal("esperava erro")
	}
}

func TestExampleTenants(t *testing.T) {
	cases := []struct {
		path    string
		id      string
		sources map[string]SourceType
	}{
		{"../../configs/divercity.yaml", "divercity", map[string]SourceType{
			"consultar_precos":   SourceHTTP,
			"consultar_horarios": SourceHTTP,
			"consultar_info":     SourceFile,
		}},
		{"../../configs/example-cliente.yaml", "pedal-livre", map[string]SourceType{
			"tabela_de_servicos":   SourceMock,
			"situacao_do_conserto": SourceMock,
			"manual_da_oficina":    SourceFile,
		}},
	}
	for _, c := range cases {
		t.Run(c.id, func(t *testing.T) {
			tenant, err := LoadTenant(c.path)
			if err != nil {
				t.Fatal(err)
			}
			if tenant.ID != c.id {
				t.Errorf("id = %s", tenant.ID)
			}
			if len(tenant.Sources) != len(c.sources) {
				t.Errorf("fontes = %d, quero %d", len(tenant.Sources), len(c.sources))
			}
			for _, s := range tenant.Sources {
				if s.Type != c.sources[s.Name] {
					t.Errorf("fonte %s do tipo %q", s.Name, s.Type)
				}
				if s.Type == SourceMock {
					data, err := json.Marshal(s.Response)
					if err != nil || !strings.Contains(string(data), "MOCK") {
						t.Errorf("fonte %s: mock precisa se identificar: %s %v", s.Name, data, err)
					}
				}
			}
		})
	}
}

// Trocar uma fonte mock com "url" para a API real exige mudar só o "tipo".
func TestExampleMockSourcesCanSwitchToHTTP(t *testing.T) {
	for _, path := range []string{"../../configs/divercity.yaml", "../../configs/example-cliente.yaml"} {
		tenant, err := LoadTenant(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range tenant.Sources {
			if s.URL == "" {
				continue
			}
			s.Type = SourceHTTP
			var p problems
			s.validate(&p, s.Name, filepath.Dir(path))
			if len(p) > 0 {
				t.Errorf("%s não vira http: %v", s.Name, p)
			}
		}
	}
}
