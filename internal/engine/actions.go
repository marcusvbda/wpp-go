package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"wpp-go/internal/domain"
	"wpp-go/internal/notify"
)

// Explicações de um destino bloqueado.
const (
	blockedAllowlist = "destino fora da allowlist de teste"
	blockedOwnNumber = "o destino é o próprio número conectado"
)

// execute executa as ações na ordem pedida e anota em cada uma o que aconteceu.
// A falha de uma não impede as outras.
func (e *Engine) execute(ctx context.Context, msg domain.IncomingMessage, decision *domain.Decision) {
	for i := range decision.Actions {
		action := &decision.Actions[i]
		status, err := e.executeOne(ctx, msg, decision.ConversationID, *action)
		action.Status, action.Error = status, ""
		if err == nil {
			continue
		}
		action.Error = err.Error()
		if status == domain.ActionBlocked {
			e.log.Warn("ação bloqueada", "tipo", action.Type, "conversa", decision.ConversationID,
				"destino", domain.MaskPhone(action.To), "erro", err)
			continue
		}
		e.log.Error("falha ao executar a ação", "tipo", action.Type, "conversa", decision.ConversationID,
			"erro", err)
	}
}

func (e *Engine) executeOne(ctx context.Context, msg domain.IncomingMessage, conversationID int64,
	action domain.Action) (domain.ActionStatus, error) {
	simulated := msg.Channel == domain.ChannelSimulator
	switch action.Type {
	case domain.ActionSendMessage:
		if err := e.destination(action.To); err != nil {
			return domain.ActionBlocked, err
		}
		if simulated {
			return domain.ActionSimulated, nil
		}
		if err := e.sendMessage(ctx, action); err != nil {
			return domain.ActionFailed, err
		}
		return domain.ActionDone, nil

	case domain.ActionEvent:
		if simulated {
			return domain.ActionSimulated, nil
		}
		err := e.notify(action.Name, notify.AgentEventData(action.Data, msg.From, conversationID))
		switch {
		case errors.Is(err, domain.ErrNotifierDisabled):
			return domain.ActionNotConfigured, nil
		case err != nil:
			return domain.ActionFailed, err
		}
		return domain.ActionQueued, nil

	case domain.ActionLead:
		if simulated {
			return domain.ActionSimulated, nil
		}
		if err := e.saveLead(ctx, msg, conversationID, action); err != nil {
			return domain.ActionFailed, err
		}
		return domain.ActionDone, nil

	default:
		return domain.ActionFailed, fmt.Errorf("tipo de ação desconhecido: %q", action.Type)
	}
}

// destination diz por que um número não pode receber, ou nil se pode.
func (e *Engine) destination(phone string) error {
	if len(e.allowlist) > 0 && !slices.ContainsFunc(e.allowlist, func(a string) bool {
		return domain.SamePhone(a, phone)
	}) {
		return errors.New(blockedAllowlist)
	}
	if domain.SamePhone(phone, e.session.Status().Phone) {
		return errors.New(blockedOwnNumber)
	}
	return nil
}

// sendMessage escreve a outro número e grava na conversa dele.
func (e *Engine) sendMessage(ctx context.Context, action domain.Action) error {
	chatID, err := e.sender.ResolvePhone(ctx, action.To)
	if err != nil {
		return fmt.Errorf("procurar o número de destino: %w", err)
	}
	// A conversa vem antes do envio, para não sair mensagem sem onde registrar.
	store, cancel := detached(ctx)
	defer cancel()
	conversation, err := e.store.EnsureConversation(store, e.tenant.ID, domain.ChannelWhatsApp, chatID, action.To)
	if err != nil {
		return err
	}

	externalID, err := e.send(ctx, chatID, action.Text, nil)
	status := domain.MessageSent
	if err != nil {
		status = domain.MessageFailed
		err = fmt.Errorf("enviar a mensagem: %w", err)
	}
	// Não responde a nada que o destino escreveu: as não lidas ficam.
	e.saveOutgoing(ctx, conversation.ID, action.Text, externalID, status, true)
	return err
}

// saveLead grava o interesse e avisa o sistema externo. O aviso que não sai não
// desfaz o registro.
func (e *Engine) saveLead(ctx context.Context, msg domain.IncomingMessage, conversationID int64, action domain.Action) error {
	ctx, cancel := detached(ctx)
	defer cancel()
	lead, err := e.store.SaveLead(ctx, domain.Lead{
		TenantID:       e.tenant.ID,
		ConversationID: conversationID,
		Kind:           action.Name,
		Name:           action.Text,
		Phone:          msg.From,
		Data:           action.Data,
	})
	if err != nil {
		return err
	}
	// O erro já foi registrado no log.
	_ = e.notify(domain.EventLeadCreated, map[string]any{
		"lead_id":         lead.ID,
		"conversation_id": lead.ConversationID,
		"kind":            lead.Kind,
		"name":            lead.Name,
		"phone":           lead.Phone,
		"data":            lead.Data,
	})
	return nil
}

// notify põe um evento na fila do webhook, sem esperar a entrega.
func (e *Engine) notify(eventType string, data map[string]any) error {
	err := e.notifier.Notify(domain.Event{Type: eventType, TenantID: e.tenant.ID, Data: data})
	if err != nil && !errors.Is(err, domain.ErrNotifierDisabled) {
		e.log.Warn("evento não entrou na fila do webhook", "tipo", eventType, "erro", err)
	}
	return err
}
