package whatsapp

import (
	"context"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"wpp-go/internal/domain"
)

const (
	// originLimit é de quantas mensagens recebidas se guarda o endereço
	// original, para MarkRead.
	originLimit   = 2000
	lookupTimeout = 5 * time.Second
	logTextLimit  = 80
)

// receive traduz uma mensagem e a põe na fila de entrega.
func (t *Transport) receive(evt *events.Message) {
	msg, discarded := translate(evt, t.resolveLID)
	if discarded != "" {
		t.log.Debug("evento descartado", "motivo", discarded, "id", evt.Info.ID)
		return
	}
	t.log.Debug("mensagem recebida", "id", msg.ID, "telefone", domain.MaskPhone(msg.From),
		"midia", msg.MediaType, "texto", truncate(msg.Text, logTextLimit))
	if !msg.IsFromMe {
		t.origins.add(msg.ID, origin{chat: evt.Info.Chat.ToNonAD(), sender: evt.Info.Sender.ToNonAD()})
	}
	if t.onMessage != nil {
		t.inbox.push(msg)
	}
}

func (t *Transport) resolveLID(lid types.JID) (types.JID, bool) {
	client := t.currentClient()
	if client == nil {
		return types.JID{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
	defer cancel()
	pn, err := client.PNForLID(ctx, lid)
	if err != nil {
		t.log.Warn("falha ao procurar o telefone de um contato", "erro", maskError(err))
		return types.JID{}, false
	}
	return pn, !pn.IsEmpty()
}

func truncate(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}

// inbox é a fila entre o tratador de eventos da biblioteca, que não pode parar,
// e quem recebe as mensagens. Não descarta: o volume é o de quem escreve.
type inbox struct {
	mu    sync.Mutex
	items []domain.IncomingMessage
	ready chan struct{} // capacidade 1: há o que entregar
}

func newInbox() *inbox {
	return &inbox{ready: make(chan struct{}, 1)}
}

func (q *inbox) push(msg domain.IncomingMessage) {
	q.mu.Lock()
	q.items = append(q.items, msg)
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *inbox) take() []domain.IncomingMessage {
	q.mu.Lock()
	defer q.mu.Unlock()
	items := q.items
	q.items = nil
	return items
}

// run entrega uma mensagem por vez, na ordem de chegada, até ctx acabar. O que
// já estava na fila é entregue antes de sair.
func (q *inbox) run(ctx context.Context, deliver func(domain.IncomingMessage)) {
	for {
		for _, msg := range q.take() {
			deliver(msg)
		}
		select {
		case <-q.ready:
		case <-ctx.Done():
			for _, msg := range q.take() {
				deliver(msg)
			}
			return
		}
	}
}

// origin é o endereço de uma mensagem recebida como a biblioteca o informou,
// que pode ser diferente do ChatID canônico.
type origin struct{ chat, sender types.JID }

// origins guarda as origens das últimas mensagens, por ID; a mais antiga sai
// quando passa do limite.
type origins struct {
	mu    sync.Mutex
	limit int
	byID  map[string]origin
	order []string
}

func newOrigins(limit int) *origins {
	return &origins{limit: limit, byID: make(map[string]origin)}
}

func (o *origins) add(id string, from origin) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, known := o.byID[id]; !known {
		o.order = append(o.order, id)
		if len(o.order) > o.limit {
			delete(o.byID, o.order[0])
			o.order = o.order[1:]
		}
	}
	o.byID[id] = from
}

func (o *origins) get(id string) (origin, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	from, ok := o.byID[id]
	return from, ok
}
