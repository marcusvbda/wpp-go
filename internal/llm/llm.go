// Package llm é um cliente HTTP para APIs de chat compatíveis com a da OpenAI,
// com chamada de ferramentas. Não depende de um provedor específico.
package llm

import (
	"context"
	"encoding/json"

	"wpp-go/internal/domain"
)

// Client conversa com o modelo. Quem usa depende desta interface, para poder
// testar com um cliente falso.
type Client interface {
	Chat(ctx context.Context, req Request) (Response, error)
}

// Options configura o cliente HTTP.
type Options struct {
	// BaseURL aceita com ou sem barra final e com ou sem /v1.
	BaseURL string
	// APIKey vazia não envia o cabeçalho Authorization.
	APIKey string
	Model  string
	// ExtraBody é mesclado no corpo da requisição, para parâmetros próprios do
	// provedor. Não substitui model, messages nem tools.
	ExtraBody map[string]any
	Prices    Prices
}

// Prices são os preços em dólar por milhão de tokens. Nil significa não
// configurado. Sem os preços de entrada e de saída o custo fica desconhecido;
// sem o de entrada em cache, os tokens do cache contam como entrada comum.
type Prices struct {
	InputPer1M       *float64
	CachedInputPer1M *float64
	OutputPer1M      *float64
}

// Role é o papel de quem escreveu uma mensagem.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Message é uma mensagem da conversa com o modelo.
type Message struct {
	Role    Role   `json:"role"`
	Content string `json:"content"`
	// ReasoningContent é o raciocínio devolvido por alguns provedores. Quem
	// monta a conversa deve reenviar a mensagem do assistente com ele.
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	// ToolCallID diz, em uma mensagem de papel tool, qual chamada ela responde.
	ToolCallID string `json:"tool_call_id,omitempty"`
}

// ToolCall é um pedido do modelo para executar uma ferramenta.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall é a função pedida pelo modelo.
type FunctionCall struct {
	Name string `json:"name"`
	// Arguments é o JSON como o modelo o escreveu; pode ser inválido.
	Arguments string `json:"arguments"`
}

// Tool descreve uma ferramenta oferecida ao modelo.
type Tool struct {
	Name        string
	Description string
	// Parameters é o JSON Schema dos argumentos; nil é omitido.
	Parameters any
}

// MarshalJSON usa o formato {"type":"function","function":{...}}.
func (t Tool) MarshalJSON() ([]byte, error) {
	type function struct {
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		Parameters  any    `json:"parameters,omitempty"`
	}
	return json.Marshal(struct {
		Type     string   `json:"type"`
		Function function `json:"function"`
	}{"function", function{t.Name, t.Description, t.Parameters}})
}

// Request é um pedido de resposta ao modelo.
type Request struct {
	Messages []Message
	Tools    []Tool
}

// Response é a resposta do modelo.
type Response struct {
	// Message é a mensagem do assistente, pronta para voltar à conversa.
	Message      Message
	FinishReason string
	// Usage é o consumo desta chamada. Sem usage na resposta, os tokens ficam
	// em zero e CostUSD em nil.
	Usage domain.Usage
}
