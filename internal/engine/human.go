package engine

import (
	"context"
	"fmt"
	"strings"

	"wpp-go/internal/domain"
)

// Takeover passa a conversa para um humano. Repetir não é erro.
func (e *Engine) Takeover(ctx context.Context, conversationID int64) error {
	return e.store.SetState(ctx, e.tenant.ID, conversationID, domain.StateHuman)
}

// Pause impede o bot de responder na conversa. Repetir não é erro.
func (e *Engine) Pause(ctx context.Context, conversationID int64) error {
	return e.store.SetState(ctx, e.tenant.ID, conversationID, domain.StatePaused)
}

// Resume devolve a conversa ao bot. Repetir não é erro.
func (e *Engine) Resume(ctx context.Context, conversationID int64) error {
	return e.store.SetState(ctx, e.tenant.ID, conversationID, domain.StateBot)
}

// Reply envia a resposta de um humano a uma conversa já aberta, sem atraso
// artificial, e a assume. Com ErrEmptyText, ErrSimulatorConversation ou
// ErrNotConnected nada muda. Se o envio falhar, a mensagem é gravada como não
// enviada e devolvida junto com o erro; ela não é reenviada sozinha.
func (e *Engine) Reply(ctx context.Context, conversationID int64, text string) (domain.Message, error) {
	done, ok := e.queue.track()
	if !ok {
		return domain.Message{}, ErrClosed
	}
	defer done()

	text = strings.TrimSpace(text)
	if text == "" {
		return domain.Message{}, ErrEmptyText
	}
	conversation, err := e.store.GetConversation(ctx, e.tenant.ID, conversationID)
	if err != nil {
		return domain.Message{}, err
	}
	if conversation.Channel == domain.ChannelSimulator {
		return domain.Message{}, ErrSimulatorConversation
	}
	if e.session.Status().State != domain.SessionConnected {
		return domain.Message{}, ErrNotConnected
	}
	// Antes do envio, para o bot não responder no meio.
	if err := e.Takeover(ctx, conversationID); err != nil {
		return domain.Message{}, err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(e.ctx, cancel)
	defer stop()

	externalID, sendErr := e.sender.SendText(ctx, conversation.ChatID, text, domain.SendOptions{})
	message := domain.Message{
		TenantID:       e.tenant.ID,
		ConversationID: conversationID,
		Author:         domain.AuthorHuman,
		Text:           text,
		ExternalID:     externalID,
		Status:         domain.MessageSent,
	}
	if sendErr != nil {
		message.Status = domain.MessageFailed
		sendErr = fmt.Errorf("enviar a resposta: %w", sendErr)
	}

	store, cancelStore := detached(ctx)
	defer cancelStore()
	saved, err := e.store.SaveOutgoing(store, message, false)
	if err != nil {
		e.log.Error("falha ao gravar a resposta humana", "conversa", conversationID, "erro", err)
		if sendErr == nil {
			// A mensagem saiu: um erro aqui faria quem chamou enviar de novo.
			return message, nil
		}
		return message, sendErr
	}
	return saved, sendErr
}

// HandleSession grava o estado da sessão e avisa o sistema externo quando a
// desconexão é definitiva ou prolongada.
func (e *Engine) HandleSession(event domain.SessionEvent) {
	status := event.SessionStatus
	status.TenantID = e.tenant.ID

	ctx, cancel := detached(context.Background())
	defer cancel()
	if err := e.store.SaveSession(ctx, status); err != nil {
		e.log.Error("falha ao gravar o estado da sessão", "estado", status.State, "erro", err)
	}
	if !event.Permanent && !event.Prolonged {
		return
	}
	// O erro já foi registrado no log.
	_ = e.notify(domain.EventSessionDisconnected, map[string]any{
		"state":     status.State,
		"phone":     status.Phone,
		"since":     status.Since,
		"reason":    event.Reason,
		"permanent": event.Permanent,
		"prolonged": event.Prolonged,
	})
}
