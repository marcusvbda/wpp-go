// Package tools reúne as ferramentas que o agente pode chamar e o registry que
// as valida e executa.
//
// Nada aqui conhece o assunto de um cliente: cada item de "fontes" do YAML vira
// uma ferramenta pelo mesmo código (SourceTools).
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"wpp-go/internal/domain"
)

// Tipos de parâmetro aceitos por uma ferramenta.
const (
	typeString = "string"
	typeObject = "object"
)

// Schema é o JSON Schema dos parâmetros, no subconjunto que o registry confere:
// um objeto cujas propriedades são textos (com ou sem enum) ou objetos livres.
type Schema struct {
	Type                 string            `json:"type"`
	Description          string            `json:"description,omitempty"`
	Properties           map[string]Schema `json:"properties,omitzero"`
	Required             []string          `json:"required,omitempty"`
	Enum                 []string          `json:"enum,omitempty"`
	AdditionalProperties *bool             `json:"additionalProperties,omitempty"`
}

// ObjectSchema monta o schema dos parâmetros de uma ferramenta.
func ObjectSchema(properties map[string]Schema, required ...string) Schema {
	if properties == nil {
		properties = map[string]Schema{} // vira "properties": {} no JSON
	}
	return Schema{Type: typeObject, Properties: properties, Required: required, AdditionalProperties: new(false)}
}

// Call é o contexto de uma chamada. Vem do serviço, nunca do modelo.
type Call struct {
	TenantID       string
	ConversationID int64
	// Phone é o telefone da pessoa atendida, só dígitos; vazio se desconhecido.
	Phone   string
	Channel domain.Channel
	// Now é o horário atual.
	Now time.Time
	// AllowedPhone e AllowedEvent dizem se as orientações do cliente autorizam
	// escrever a um número e disparar um evento. Nil recusa: sem isso, alguém
	// poderia convencer o modelo a agir contra terceiros.
	AllowedPhone func(string) bool
	AllowedEvent func(string) bool
}

// Result é o que uma ferramenta devolve.
type Result struct {
	// Text é o conteúdo devolvido ao modelo.
	Text string
	OK   bool
	// Mock indica que o conteúdo são dados de exemplo.
	Mock bool
	// Action, se não nil, é um efeito a executar depois da decisão.
	Action *domain.Action
	// End, se não nil, encerra a rodada.
	End *End
}

// End diz como e por que a rodada termina.
type End struct {
	// Kind é domain.DecisionHandoff ou domain.DecisionIgnore.
	Kind   domain.DecisionKind
	Reason string
	// Summary é o resumo para quem assume a conversa.
	Summary string
	// Reply é o texto para a pessoa; vazio deixa a escolha para quem decide.
	Reply string
}

// Func executa uma ferramenta. args é um objeto JSON já conferido contra o
// schema. Com erro, o registry devolve OK=false e descarta Action e End; o Text,
// se preenchido, ainda vai para o modelo.
type Func func(ctx context.Context, call Call, args json.RawMessage) (Result, error)

// Tool é uma ferramenta oferecida ao agente.
type Tool struct {
	Name        string
	Description string
	Parameters  Schema
	Run         Func
}

// Registry guarda as ferramentas de um tenant. Depois de montado não muda, então
// pode ser usado por várias rodadas ao mesmo tempo.
type Registry struct {
	tools  []Tool
	byName map[string]Tool
}

// NewRegistry monta o registry. Nome repetido é erro.
func NewRegistry(tools ...Tool) (*Registry, error) {
	r := &Registry{tools: slices.Clone(tools), byName: make(map[string]Tool, len(tools))}
	for _, t := range tools {
		if t.Name == "" || t.Run == nil {
			return nil, fmt.Errorf("ferramenta %q: nome e função são obrigatórios", t.Name)
		}
		if _, dup := r.byName[t.Name]; dup {
			return nil, fmt.Errorf("ferramenta %q: nome repetido", t.Name)
		}
		if t.Parameters.Type != typeObject {
			return nil, fmt.Errorf("ferramenta %q: os parâmetros precisam ser um objeto", t.Name)
		}
		for name, p := range t.Parameters.Properties {
			if p.Type != typeString && p.Type != typeObject {
				return nil, fmt.Errorf("ferramenta %q: parâmetro %q com tipo não suportado %q", t.Name, name, p.Type)
			}
		}
		r.byName[t.Name] = t
	}
	return r, nil
}

// Tools devolve as ferramentas na ordem em que foram registradas.
func (r *Registry) Tools() []Tool {
	return slices.Clone(r.tools)
}

// Execute confere e executa uma chamada pedida pelo modelo. args é o JSON como o
// modelo o escreveu. Toda falha vira um Result com OK=false, para voltar ao
// modelo, e fica registrada no ToolCall.
func (r *Registry) Execute(ctx context.Context, call Call, name, args string) (Result, domain.ToolCall) {
	start := time.Now()
	res, err := r.run(ctx, call, name, args)
	record := domain.ToolCall{Name: name, Args: args}
	if err != nil {
		res.OK, res.Action, res.End = false, nil, nil
		if res.Text == "" {
			res.Text = err.Error()
		}
		record.Error = err.Error()
	}
	record.Text, record.OK, record.Mock = res.Text, res.OK, res.Mock
	record.Latency = time.Since(start)
	return res, record
}

func (r *Registry) run(ctx context.Context, call Call, name, args string) (res Result, err error) {
	tool, ok := r.byName[name]
	if !ok {
		return Result{}, fmt.Errorf("ferramenta desconhecida: %q", name)
	}
	if strings.TrimSpace(args) == "" {
		args = "{}" // há modelos que não mandam nada quando não há parâmetro
	}
	if err := checkArgs(tool.Parameters, args); err != nil {
		return Result{}, fmt.Errorf("argumentos inválidos: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			res = Result{Text: "falha interna na ferramenta"}
			err = fmt.Errorf("pânico na ferramenta: %v", p)
		}
	}()
	return tool.Run(ctx, call, json.RawMessage(args))
}

func checkArgs(schema Schema, args string) error {
	var values map[string]any
	if err := json.Unmarshal([]byte(args), &values); err != nil || values == nil {
		return errors.New("envie um objeto JSON")
	}
	// Em ordem, para a mensagem de erro não variar entre execuções.
	for _, name := range slices.Sorted(maps.Keys(values)) {
		p, ok := schema.Properties[name]
		if !ok {
			return fmt.Errorf("parâmetro desconhecido %q", name)
		}
		switch p.Type {
		case typeString:
			s, ok := values[name].(string)
			if !ok {
				return fmt.Errorf("o parâmetro %q precisa ser um texto", name)
			}
			if len(p.Enum) > 0 && !slices.Contains(p.Enum, s) {
				return fmt.Errorf("o parâmetro %q aceita só: %s", name, strings.Join(p.Enum, ", "))
			}
		case typeObject:
			if _, ok := values[name].(map[string]any); !ok {
				return fmt.Errorf("o parâmetro %q precisa ser um objeto", name)
			}
		}
	}
	for _, name := range schema.Required {
		v, ok := values[name]
		if s, isText := v.(string); !ok || (isText && strings.TrimSpace(s) == "") {
			return fmt.Errorf("falta o parâmetro obrigatório %q", name)
		}
	}
	return nil
}
