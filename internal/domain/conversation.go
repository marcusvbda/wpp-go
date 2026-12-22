package domain

import "time"

// ConversationState diz quem está atendendo a conversa.
type ConversationState string

const (
	StateBot    ConversationState = "bot"
	StateHuman  ConversationState = "human"
	StatePaused ConversationState = "paused"
)

// Conversation é a conversa com uma pessoa em um canal.
type Conversation struct {
	ID       int64             `json:"id"`
	TenantID string            `json:"tenant_id"`
	Channel  Channel           `json:"channel"`
	ChatID   string            `json:"chat_id"`
	Phone    string            `json:"phone"` // só dígitos; vazio se desconhecido
	Name     string            `json:"name"`
	State    ConversationState `json:"state"`
	Unread   int               `json:"unread"`
	// LastMessage é nil enquanto a conversa não tiver mensagens.
	LastMessage   *Message  `json:"last_message"`
	LastMessageAt time.Time `json:"last_message_at"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}
