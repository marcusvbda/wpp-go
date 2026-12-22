package domain

import "time"

// DeliveryStatus é a situação de envio da resposta de uma rodada.
type DeliveryStatus string

const (
	DeliverySent       DeliveryStatus = "sent"
	DeliveryFailed     DeliveryStatus = "failed"
	DeliverySuppressed DeliveryStatus = "suppressed" // a conversa saiu do bot antes do envio
	DeliverySimulated  DeliveryStatus = "simulated"
	DeliveryNone       DeliveryStatus = "none" // não havia o que enviar
)

// Run é uma rodada persistida: a mensagem recebida, a decisão e a entrega.
// O texto recebido não é repetido aqui; ele fica em Message.
type Run struct {
	ID       int64   `json:"id"`
	TenantID string  `json:"tenant_id"`
	Channel  Channel `json:"channel"`
	From     string  `json:"from"`
	// MessageID é o ID externo da mensagem que originou a rodada.
	MessageID string `json:"message_id"`
	Decision
	Delivery  DeliveryStatus `json:"delivery"`
	CreatedAt time.Time      `json:"created_at"`
}

// Handoff é a passagem de uma conversa do bot para um humano.
type Handoff struct {
	ID             int64      `json:"id"`
	TenantID       string     `json:"tenant_id"`
	ConversationID int64      `json:"conversation_id"`
	ReasonCode     ReasonCode `json:"reason_code"`
	Reason         string     `json:"reason"`
	Summary        string     `json:"summary"`
	CreatedAt      time.Time  `json:"created_at"`
	ResolvedAt     *time.Time `json:"resolved_at"` // nil enquanto aberto
}

// Lead é um interesse registrado para retorno de um humano.
type Lead struct {
	ID             int64          `json:"id"`
	TenantID       string         `json:"tenant_id"`
	ConversationID int64          `json:"conversation_id"`
	Kind           string         `json:"kind"` // tipo de interesse
	Name           string         `json:"name"` // nome da pessoa
	Phone          string         `json:"phone"`
	Data           map[string]any `json:"data"`
	CreatedAt      time.Time      `json:"created_at"`
}
