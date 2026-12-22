// Package domain reúne os tipos e contratos compartilhados entre as camadas do
// serviço. Só depende da biblioteca padrão e não conhece o assunto de nenhum
// cliente.
//
// Todo tipo persistido tem TenantID. Os identificadores numéricos (ID) são
// gerados pelo banco; zero significa "ainda não gravado" ou "nenhum".
package domain

import "time"

// Channel indica por onde a mensagem chegou.
type Channel string

const (
	ChannelWhatsApp  Channel = "whatsapp"
	ChannelSimulator Channel = "simulator"
)

// MediaType indica o tipo de anexo de uma mensagem. Vazio significa só texto.
type MediaType string

const (
	MediaNone     MediaType = ""
	MediaImage    MediaType = "image"
	MediaAudio    MediaType = "audio"
	MediaVideo    MediaType = "video"
	MediaDocument MediaType = "document"
	MediaSticker  MediaType = "sticker"
	MediaContact  MediaType = "contact"
	MediaLocation MediaType = "location"
)

// IncomingMessage é o evento normalizado de mensagem recebida.
type IncomingMessage struct {
	TenantID string  `json:"tenant_id"`
	ID       string  `json:"id"` // ID externo da mensagem, usado para deduplicar
	Channel  Channel `json:"channel"`
	// ChatID é a chave opaca e estável da conversa no canal.
	ChatID string `json:"chat_id"`
	// From é o telefone de quem enviou, só com dígitos; vazio se desconhecido.
	From        string    `json:"from"`
	Name        string    `json:"name"`
	Text        string    `json:"text"`
	MediaType   MediaType `json:"media_type"`
	Timestamp   time.Time `json:"timestamp"`
	IsFromMe    bool      `json:"is_from_me"`
	IsGroup     bool      `json:"is_group"`
	IsBroadcast bool      `json:"is_broadcast"`
}

// Direction é o sentido de uma mensagem gravada.
type Direction string

const (
	DirectionIn  Direction = "in"
	DirectionOut Direction = "out"
)

// Author é quem escreveu uma mensagem gravada.
type Author string

const (
	AuthorCustomer Author = "customer"
	AuthorBot      Author = "bot"
	AuthorHuman    Author = "human"
)

// MessageStatus é a situação de envio de uma mensagem gravada.
type MessageStatus string

const (
	MessageReceived  MessageStatus = "received" // mensagem de entrada
	MessageSent      MessageStatus = "sent"
	MessageFailed    MessageStatus = "failed"
	MessageSimulated MessageStatus = "simulated" // saída do simulador, não enviada
)

// Message é uma mensagem do histórico de uma conversa.
type Message struct {
	ID             int64         `json:"id"`
	TenantID       string        `json:"tenant_id"`
	ConversationID int64         `json:"conversation_id"`
	Direction      Direction     `json:"direction"`
	Author         Author        `json:"author"`
	Text           string        `json:"text"`
	MediaType      MediaType     `json:"media_type"`
	ExternalID     string        `json:"external_id"`
	Status         MessageStatus `json:"status"`
	CreatedAt      time.Time     `json:"created_at"`
}
