package engine

import (
	"context"
	"errors"
	"slices"
	"strings"

	"wpp-go/internal/domain"
	"wpp-go/internal/notify"
)

// errSuppressed interrompe o envio de uma conversa que saiu do bot.
var errSuppressed = errors.New("a conversa saiu do bot antes do envio")

// Explicações gravadas na decisão ou na ação.
const (
	failureReason  = "falha técnica"
	failureSummary = "Falha técnica ao processar a mensagem. Veja o histórico da conversa."
	handoffFailed  = "não foi possível registrar o handoff"
)

// process leva uma mensagem pela rodada inteira: decidir, marcar como lida,
// aplicar a decisão e gravar. No canal do simulador nada sai do serviço. O erro
// só vem quando não há rodada a relatar, e já vai para o log.
func (e *Engine) process(ctx context.Context, msg domain.IncomingMessage) (domain.Decision, domain.DeliveryStatus, error) {
	decision, err := e.decider.Handle(ctx, msg)
	if err != nil {
		e.log.Error("falha ao decidir", "id", msg.ID, "conversa", decision.ConversationID,
			"telefone", domain.MaskPhone(msg.From), "erro", err)
		// Sem conversa conhecida não há o que passar a um humano.
		if decision.ConversationID == 0 {
			return domain.Decision{}, "", err
		}
		decision = domain.Decision{
			Kind:           domain.DecisionHandoff,
			Source:         domain.SourceSystem,
			ReasonCode:     domain.ReasonInternalError,
			Reason:         failureReason,
			Reply:          e.tenant.Messages.Handoff,
			ConversationID: decision.ConversationID,
			Summary:        failureSummary,
			Latency:        decision.Latency,
		}
	}

	if msg.IsFromMe || msg.IsGroup || msg.IsBroadcast {
		e.log.Debug("mensagem ignorada", "id", msg.ID, "motivo", decision.ReasonCode)
		return decision, domain.DeliveryNone, nil
	}

	simulated := msg.Channel == domain.ChannelSimulator
	if !simulated && attendedByBot(decision) {
		if err := e.sender.MarkRead(ctx, msg.ChatID, []string{msg.ID}); err != nil {
			e.log.Warn("falha ao marcar como lida", "id", msg.ID, "erro", err)
		}
	}

	decision.Actions = slices.Clone(decision.Actions)
	var delivery domain.DeliveryStatus
	switch decision.Kind {
	case domain.DecisionHandoff:
		delivery = e.handoff(ctx, msg, &decision)
	case domain.DecisionReply:
		e.actions(ctx, msg, &decision)
		delivery = e.reply(ctx, msg, decision)
	default:
		e.actions(ctx, msg, &decision)
		delivery = domain.DeliveryNone
	}

	e.saveRun(ctx, msg, decision, delivery)
	return decision, delivery, nil
}

// attendedByBot diz se a mensagem foi vista pelo bot e continua com ele. Num
// handoff ela fica não lida, para a pessoa que assumir ver a pendência.
func attendedByBot(d domain.Decision) bool {
	switch d.Kind {
	case domain.DecisionReply:
		return true
	case domain.DecisionIgnore:
		return d.Source != domain.SourceFilter && d.ReasonCode != domain.ReasonTakenOverAsync
	default:
		return false
	}
}

// actions executa as ações de uma decisão que não é handoff, desde que a
// conversa ainda seja do bot.
func (e *Engine) actions(ctx context.Context, msg domain.IncomingMessage, decision *domain.Decision) {
	if len(decision.Actions) == 0 {
		return
	}
	err := errSuppressed // sem conversa não há como conferir
	if decision.ConversationID != 0 {
		check, cancel := detached(ctx)
		defer cancel()
		err = e.stillBot(decision.ConversationID)(check)
	}
	switch {
	case err == nil:
		e.execute(ctx, msg, decision)
	case errors.Is(err, errSuppressed):
		setActions(decision.Actions, domain.ActionSuppressed, "")
	default:
		e.log.Error("ações não executadas", "conversa", decision.ConversationID, "erro", err)
		setActions(decision.Actions, domain.ActionFailed, err.Error())
	}
}

func setActions(actions []domain.Action, status domain.ActionStatus, message string) {
	for i := range actions {
		actions[i].Status, actions[i].Error = status, message
	}
}

// stillBot devolve a conferência de que a conversa ainda é do bot.
func (e *Engine) stillBot(conversationID int64) func(context.Context) error {
	return func(ctx context.Context) error {
		state, err := e.store.ConversationState(ctx, e.tenant.ID, conversationID)
		if err != nil {
			return err
		}
		if state != domain.StateBot {
			return errSuppressed
		}
		return nil
	}
}

// reply responde à pessoa, se a conversa continuar no bot até a hora do envio.
func (e *Engine) reply(ctx context.Context, msg domain.IncomingMessage, decision domain.Decision) domain.DeliveryStatus {
	if strings.TrimSpace(decision.Reply) == "" || decision.ConversationID == 0 {
		return domain.DeliveryNone
	}
	return e.answer(ctx, msg, decision, e.stillBot(decision.ConversationID), false)
}

// answer envia (ou simula) o texto da decisão à pessoa e o grava na conversa.
func (e *Engine) answer(ctx context.Context, msg domain.IncomingMessage, decision domain.Decision,
	before func(context.Context) error, keepUnread bool) domain.DeliveryStatus {
	var externalID string
	var err error
	status, delivery := domain.MessageSent, domain.DeliverySent
	switch {
	case msg.Channel != domain.ChannelSimulator:
		externalID, err = e.send(ctx, msg.ChatID, decision.Reply, before)
	case before != nil:
		err = before(ctx)
	}
	if msg.Channel == domain.ChannelSimulator {
		status, delivery = domain.MessageSimulated, domain.DeliverySimulated
	}

	if errors.Is(err, errSuppressed) {
		return domain.DeliverySuppressed
	}
	if err != nil {
		e.log.Error("falha ao enviar a resposta", "conversa", decision.ConversationID,
			"telefone", domain.MaskPhone(msg.From), "erro", err)
		status, delivery = domain.MessageFailed, domain.DeliveryFailed
	}
	e.saveOutgoing(ctx, decision.ConversationID, decision.Reply, externalID, status, keepUnread)
	return delivery
}

// handoff passa a conversa para um humano. Só quem de fato a passou executa as
// ações, envia a mensagem e notifica, para nada sair em dobro.
func (e *Engine) handoff(ctx context.Context, msg domain.IncomingMessage, decision *domain.Decision) domain.DeliveryStatus {
	if strings.TrimSpace(decision.Reply) == "" {
		decision.Reply = e.tenant.Messages.Handoff
	}
	store, cancel := detached(ctx)
	defer cancel()
	handoff, created, err := e.store.CreateHandoff(store, domain.Handoff{
		TenantID:       e.tenant.ID,
		ConversationID: decision.ConversationID,
		ReasonCode:     decision.ReasonCode,
		Reason:         decision.Reason,
		Summary:        decision.Summary,
	})
	if err != nil {
		e.log.Error(handoffFailed, "conversa", decision.ConversationID, "erro", err)
		setActions(decision.Actions, domain.ActionFailed, handoffFailed)
		return domain.DeliveryFailed
	}
	if !created {
		setActions(decision.Actions, domain.ActionSuppressed, "")
		return domain.DeliverySuppressed
	}

	e.execute(ctx, msg, decision)
	// Sem conferência: a conversa já está em human, e a mensagem sai assim mesmo.
	delivery := e.answer(ctx, msg, *decision, nil, true)
	if msg.Channel != domain.ChannelSimulator {
		e.notify(domain.EventHandoffCreated, notify.HandoffData(e.tenant.Handoff.Contact, handoff, msg.From))
	}
	return delivery
}

// saveOutgoing grava uma mensagem do bot. A falha fica no log: a mensagem já
// saiu (ou não), e repetir o envio a duplicaria.
func (e *Engine) saveOutgoing(ctx context.Context, conversationID int64, text, externalID string,
	status domain.MessageStatus, keepUnread bool) {
	ctx, cancel := detached(ctx)
	defer cancel()
	_, err := e.store.SaveOutgoing(ctx, domain.Message{
		TenantID:       e.tenant.ID,
		ConversationID: conversationID,
		Author:         domain.AuthorBot,
		Text:           text,
		ExternalID:     externalID,
		Status:         status,
	}, keepUnread)
	if err != nil {
		e.log.Error("falha ao gravar a mensagem enviada", "conversa", conversationID, "erro", err)
	}
}

func (e *Engine) saveRun(ctx context.Context, msg domain.IncomingMessage, decision domain.Decision, delivery domain.DeliveryStatus) {
	ctx, cancel := detached(ctx)
	defer cancel()
	_, err := e.store.SaveRun(ctx, domain.Run{
		TenantID:  e.tenant.ID,
		Channel:   msg.Channel,
		From:      msg.From,
		MessageID: msg.ID,
		Decision:  decision,
		Delivery:  delivery,
	})
	if err != nil {
		e.log.Error("falha ao gravar a rodada", "id", msg.ID, "conversa", decision.ConversationID, "erro", err)
		return
	}
	e.log.Info("rodada concluída", "conversa", decision.ConversationID, "telefone", domain.MaskPhone(msg.From),
		"decisao", decision.Kind, "motivo", decision.ReasonCode, "entrega", delivery)
}
