package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Tenant é a configuração técnica de um cliente. As chaves do YAML são em
// português.
type Tenant struct {
	ID       string `yaml:"id"`
	Name     string `yaml:"nome"`
	Timezone string `yaml:"fuso_horario"`
	// Location é o fuso de Timezone, já carregado.
	Location *time.Location `yaml:"-"`
	// BrainPath é o texto livre com as orientações de atendimento.
	BrainPath string        `yaml:"cerebro"`
	Handoff   TenantHandoff `yaml:"handoff"`
	// MaxReplyChars é o tamanho máximo, em caracteres, de um texto enviado.
	MaxReplyChars int `yaml:"max_caracteres_resposta"`
	// HistoryLimit é quantas mensagens recentes o agente recebe.
	HistoryLimit int      `yaml:"historico_max_mensagens"`
	Messages     Messages `yaml:"mensagens"`
	Pace         Pace     `yaml:"ritmo"`
	Sources      []Source `yaml:"fontes"`
}

// TenantHandoff diz para quem vai uma conversa passada a um humano.
type TenantHandoff struct {
	// Contact é opcional e segue no webhook.
	Contact string `yaml:"contato"`
	// ReturnAfter é o tempo sem resposta da equipe até a conversa voltar ao
	// bot, na próxima mensagem da pessoa. Zero: só volta por /resume.
	ReturnAfter time.Duration `yaml:"voltar_ao_bot_apos"`
}

// Messages são os textos fixos, que precisam existir mesmo sem o modelo.
type Messages struct {
	// Handoff é enviada quando o agente falha ou não informa outra.
	Handoff string `yaml:"handoff"`
	// MockNotice acompanha a resposta que usou dados de exemplo.
	MockNotice string `yaml:"aviso_mock"`
}

// Pace é o ritmo humano dos envios.
type Pace struct {
	MinDelay      time.Duration `yaml:"atraso_min"`
	MaxDelay      time.Duration `yaml:"atraso_max"`
	TypingPerChar time.Duration `yaml:"digitacao_por_caractere"`
	MaxTyping     time.Duration `yaml:"digitacao_max"`
	MaxPerMinute  int           `yaml:"max_mensagens_por_minuto"`
}

// SourceType é de onde vêm os dados de uma fonte.
type SourceType string

const (
	SourceHTTP SourceType = "http"
	SourceMock SourceType = "mock"
	SourceFile SourceType = "arquivo"
)

// QueryParam é o parâmetro obrigatório de uma fonte do tipo arquivo, com o que
// procurar nele.
const QueryParam = "consulta"

// DefaultSourceTimeout vale para a fonte http sem "timeout".
const DefaultSourceTimeout = 10 * time.Second

// Source é uma consulta de dados que o agente pode fazer. Os campos de outro
// tipo podem ficar preenchidos, para trocar de um tipo para outro mudando só
// "tipo".
type Source struct {
	Name        string     `yaml:"nome"`
	Description string     `yaml:"descricao"` // lida pelo modelo
	Type        SourceType `yaml:"tipo"`
	Params      []Param    `yaml:"parametros"`

	// URL é o endereço da fonte http. Marcadores {nome} no caminho recebem o
	// parâmetro de mesmo nome.
	URL string `yaml:"url"`
	// Path é o caminho com pontos até o trecho útil do JSON devolvido.
	Path    string        `yaml:"caminho"`
	Timeout time.Duration `yaml:"timeout"`
	// AuthHeader é o nome do cabeçalho HTTP que leva o token. O valor enviado é
	// o conteúdo da variável TokenEnv, sem acréscimo.
	AuthHeader string `yaml:"cabecalho_auth"`
	// TokenEnv é o nome da variável de ambiente com o token, nunca o token.
	TokenEnv string `yaml:"token_env"`

	// Response é o conteúdo devolvido pela fonte mock. Sempre pode virar JSON.
	Response any `yaml:"resposta"`

	// File é o markdown da fonte arquivo. Os comentários HTML dele são notas
	// para quem edita e não são dados para o modelo.
	File string `yaml:"arquivo"`
}

// Param é um parâmetro de texto de uma fonte.
type Param struct {
	Name        string   `yaml:"nome"`
	Description string   `yaml:"descricao"`
	Required    bool     `yaml:"obrigatorio"`
	Options     []string `yaml:"opcoes"`
}

var (
	tenantIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	// O nome vira nome de ferramenta, que as APIs limitam a 64 caracteres.
	namePattern        = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	envNamePattern     = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	headerNamePattern  = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	placeholderPattern = regexp.MustCompile(`\{([^{}]*)\}`)
)

// LoadTenant lê e valida o YAML de um cliente. Chaves desconhecidas são erro, e
// caminhos relativos partem da pasta do YAML.
func LoadTenant(path string) (*Tenant, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("configuração do tenant: %w", err)
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var t Tenant
	if err := dec.Decode(&t); errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("configuração do tenant %s: arquivo vazio", path)
	} else if err != nil {
		return nil, fmt.Errorf("configuração do tenant %s: %w", path, err)
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("configuração do tenant %s: use um único documento YAML (sem \"---\" no meio)", path)
	}

	if err := t.validate(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("configuração do tenant %s inválida:\n%w", path, err)
	}
	return &t, nil
}

// problems junta os erros de validação.
type problems []error

func (p *problems) add(format string, args ...any) {
	*p = append(*p, fmt.Errorf(format, args...))
}

func (p *problems) require(key, value string) {
	if strings.TrimSpace(value) == "" {
		p.add("%s: obrigatório", key)
	}
}

// validate confere tudo, resolve os caminhos a partir de dir e preenche os
// padrões.
func (t *Tenant) validate(dir string) error {
	var p problems

	if !tenantIDPattern.MatchString(t.ID) {
		p.add("id: use letras minúsculas, números, \"-\" e \"_\"")
	}
	p.require("nome", t.Name)

	// LoadLocation trata "" como UTC e "Local" como o fuso da máquina.
	if t.Timezone == "" || t.Timezone == "Local" {
		p.add("fuso_horario: obrigatório, como America/Sao_Paulo")
	} else if loc, err := time.LoadLocation(t.Timezone); err != nil {
		p.add("fuso_horario: fuso desconhecido %q", t.Timezone)
	} else {
		t.Location = loc
	}

	p.file("cerebro", dir, &t.BrainPath)

	if t.MaxReplyChars <= 0 {
		p.add("max_caracteres_resposta: precisa ser maior que zero")
	}
	if t.HistoryLimit <= 0 {
		p.add("historico_max_mensagens: precisa ser maior que zero")
	}
	p.require("mensagens.handoff", t.Messages.Handoff)
	p.require("mensagens.aviso_mock", t.Messages.MockNotice)

	if t.Handoff.ReturnAfter < 0 {
		p.add("handoff.voltar_ao_bot_apos: não pode ser negativo")
	}

	pace := t.Pace
	if pace.MinDelay < 0 || pace.MaxDelay < 0 || pace.TypingPerChar < 0 || pace.MaxTyping < 0 {
		p.add("ritmo: as durações não podem ser negativas")
	}
	if pace.MaxDelay < pace.MinDelay {
		p.add("ritmo.atraso_max: não pode ser menor que atraso_min")
	}
	if pace.MaxPerMinute <= 0 {
		p.add("ritmo.max_mensagens_por_minuto: precisa ser maior que zero")
	}

	seen := map[string]bool{}
	for i := range t.Sources {
		s := &t.Sources[i]
		key := fmt.Sprintf("fontes[%d]", i)
		if !namePattern.MatchString(s.Name) {
			p.add("%s.nome: use até 64 letras minúsculas, números e \"_\"", key)
		} else {
			key = "fonte " + s.Name
			if seen[s.Name] {
				p.add("%s: nome repetido", key)
			}
			seen[s.Name] = true
		}
		s.validate(&p, key, dir)
	}

	return errors.Join(p...)
}

func (s *Source) validate(p *problems, key, dir string) {
	p.require(key+".descricao", s.Description)

	params := map[string]Param{}
	for i, param := range s.Params {
		pkey := fmt.Sprintf("%s.parametros[%d]", key, i)
		if !namePattern.MatchString(param.Name) {
			p.add("%s.nome: use até 64 letras minúsculas, números e \"_\"", pkey)
		} else if _, dup := params[param.Name]; dup {
			p.add("%s.nome: parâmetro repetido", pkey)
		}
		params[param.Name] = param
		p.require(pkey+".descricao", param.Description)
		options := map[string]bool{}
		for _, o := range param.Options {
			if strings.TrimSpace(o) == "" || options[o] {
				p.add("%s.opcoes: não pode ter item vazio nem repetido", pkey)
				break
			}
			options[o] = true
		}
	}

	switch s.Type {
	case SourceHTTP:
		p.require(key+".url", s.URL)
		if s.Timeout == 0 {
			s.Timeout = DefaultSourceTimeout
		}
	case SourceMock:
		if s.Response == nil {
			p.add("%s.resposta: obrigatória no tipo mock", key)
		}
	case SourceFile:
		p.require(key+".arquivo", s.File)
		if _, ok := params[QueryParam]; !ok {
			p.add("%s.parametros: o tipo arquivo exige o parâmetro %q", key, QueryParam)
		}
	default:
		p.add("%s.tipo: use http, mock ou arquivo", key)
	}

	// Os campos abaixo são conferidos mesmo fora do tipo em uso, para a troca de
	// tipo não revelar um erro antigo. Os valores não entram nas mensagens: um
	// token colado no lugar errado não pode ir para o log.
	if s.URL != "" {
		validateSourceURL(p, key+".url", s.URL, params)
	}
	if s.Timeout < 0 {
		p.add("%s.timeout: não pode ser negativo", key)
	}
	if (s.AuthHeader == "") != (s.TokenEnv == "") {
		p.add("%s: cabecalho_auth e token_env só funcionam juntos", key)
	}
	if s.AuthHeader != "" && !headerNamePattern.MatchString(s.AuthHeader) {
		p.add("%s.cabecalho_auth: use só o nome do cabeçalho, como Authorization", key)
	}
	if s.TokenEnv != "" && !envNamePattern.MatchString(s.TokenEnv) {
		p.add("%s.token_env: use o nome de uma variável de ambiente (MAIÚSCULAS), nunca o token", key)
	}
	if _, err := json.Marshal(s.Response); err != nil {
		p.add("%s.resposta: não pode virar JSON; use chaves de texto e números finitos", key)
	}
	if s.File != "" {
		p.file(key+".arquivo", dir, &s.File)
	}
}

func validateSourceURL(p *problems, key, raw string, params map[string]Param) {
	u, err := url.Parse(raw)
	if err != nil || !validHTTPURL(raw) {
		p.add("%s: use uma URL http ou https", key)
		return
	}
	if u.User != nil {
		p.add("%s: não ponha usuário ou senha na URL; use token_env", key)
	}
	for _, m := range placeholderPattern.FindAllStringSubmatch(u.Path, -1) {
		if !params[m[1]].Required {
			p.add("%s: cada marcador {nome} precisa de um parâmetro obrigatório com o mesmo nome", key)
			break
		}
	}
	rest := u.Host + u.RawQuery + u.Fragment + placeholderPattern.ReplaceAllString(u.Path, "")
	if strings.ContainsAny(rest, "{}") {
		p.add("%s: marcadores {nome} só são aceitos no caminho", key)
	}
}

// file resolve o caminho a partir de dir e exige um arquivo com conteúdo.
func (p *problems) file(key, dir string, path *string) {
	if *path == "" {
		p.add("%s: obrigatório", key)
		return
	}
	if !filepath.IsAbs(*path) {
		*path = filepath.Join(dir, *path)
	}
	data, err := os.ReadFile(*path)
	if err != nil {
		p.add("%s: não foi possível ler o arquivo: %w", key, err)
		return
	}
	if len(bytes.TrimSpace(data)) == 0 {
		p.add("%s: o arquivo %s está vazio", key, *path)
	}
}
