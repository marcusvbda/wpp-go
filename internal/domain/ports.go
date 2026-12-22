package domain

import (
	"context"
	"errors"
	"time"
)

// SendOptions controla o ritmo e a última conferência de um envio.
type SendOptions struct {
	// Delay é a espera antes de começar a responder.
	Delay time.Duration
	// Typing é por quanto tempo mostrar "digitando".
	Typing time.Duration
	// BeforeSend, se definido, é chamado depois da espera e imediatamente antes
	// do envio. Se devolver erro, nada é enviado.
	BeforeSend func(context.Context) error
}

// Sender envia mensagens pelo canal.
type Sender interface {
	// SendText devolve o ID externo da mensagem enviada.
	SendText(ctx context.Context, chatID, text string, opts SendOptions) (string, error)
	// MarkRead marca como lidas as mensagens recebidas com esses IDs externos.
	MarkRead(ctx context.Context, chatID string, ids []string) error
	// ResolvePhone devolve o ChatID de um telefone, para escrever a outro número.
	ResolvePhone(ctx context.Context, phone string) (chatID string, err error)
}

// SessionProvider informa a situação da sessão do canal.
type SessionProvider interface {
	Status() SessionStatus
}

// Decider decide o que fazer com uma mensagem recebida.
type Decider interface {
	Handle(ctx context.Context, msg IncomingMessage) (Decision, error)
}

// Tipos de evento emitidos pelo próprio serviço. Outros nomes podem ser pedidos
// pelo cérebro conforme as orientações de cada cliente.
const (
	EventHandoffCreated      = "handoff.created"
	EventLeadCreated         = "lead.created"
	EventSessionDisconnected = "session.disconnected"
)

// Event é uma notificação para um sistema externo.
type Event struct {
	// ID e CreatedAt, se vazios, são preenchidos pelo Notifier.
	ID        string         `json:"id"`
	Type      string         `json:"type"`
	TenantID  string         `json:"tenant_id"`
	CreatedAt time.Time      `json:"created_at"`
	Data      map[string]any `json:"data"`
}

var (
	// ErrNotConnected indica que o canal de mensagens está desligado ou
	// desconectado. Quem envia o devolve, para todas as camadas o reconhecerem.
	ErrNotConnected = errors.New("canal de mensagens desligado ou desconectado")
	// ErrNotifierDisabled indica que não há destino de notificação configurado.
	ErrNotifierDisabled = errors.New("notificações desativadas")
	// ErrQueueFull indica que o evento foi descartado porque a fila está cheia.
	ErrQueueFull = errors.New("fila de notificações cheia")
)

// Notifier envia eventos a um sistema externo.
type Notifier interface {
	// Notify não bloqueia: o erro só informa se o evento entrou na fila, não se
	// foi entregue.
	Notify(event Event) error
}
