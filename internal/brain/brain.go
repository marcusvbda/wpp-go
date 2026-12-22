// Package brain decide o que fazer com uma mensagem recebida.
//
// Aqui só há filtros técnicos: quem enviou, se a mensagem já foi vista e quem
// está atendendo a conversa. Todo o resto vai para o agente, que segue as
// orientações escritas pelo cliente. O pacote não conhece o canal nem o assunto
// de nenhum cliente.
package brain

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"wpp-go/internal/config"
	"wpp-go/internal/domain"
)

// Store é o que o cérebro precisa da persistência.
type Store interface {
	// SaveIncoming grava a mensagem e devolve a conversa dela. O booleano é
	// falso se a mensagem já tinha sido gravada.
	SaveIncoming(ctx context.Context, msg domain.IncomingMessage) (domain.Conversation, bool, error)
	ConversationState(ctx context.Context, tenantID string, conversationID int64) (domain.ConversationState, error)
	// TouchHuman reinicia o prazo de uma conversa que está com a equipe.
	TouchHuman(ctx context.Context, tenantID string, channel domain.Channel, chatID string) error
	// ReturnIfIdle devolve ao bot a conversa parada com a equipe há idle ou mais.
	ReturnIfIdle(ctx context.Context, tenantID string, conversationID int64, idle time.Duration) (bool, error)
	// RecentMessages devolve as últimas limit mensagens, em ordem cronológica.
	RecentMessages(ctx context.Context, tenantID string, conversationID int64, limit int) ([]domain.Message, error)
}

// Agent decide a resposta de uma mensagem que passou pelos filtros.
type Agent interface {
	// Decide recebe a mensagem, a conversa e o histórico anterior a ela, em
	// ordem cronológica: a própria mensagem não está no histórico. Falhas viram
	// uma decisão, montada com FailureHandoff. Um handoff sem Summary recebe o
	// resumo montado pelo cérebro.
	Decide(ctx context.Context, msg domain.IncomingMessage, conversation domain.Conversation, history []domain.Message) domain.Decision
}

// Options são as dependências do cérebro.
type Options struct {
	Tenant *config.Tenant
	Store  Store
	// Agent nil significa modo sem agente: o que passar pelos filtros vai para
	// um humano. Não atribua um ponteiro nil: a interface deixaria de ser nil.
	Agent Agent
	// Allowlist são os únicos números atendidos; vazia não restringe.
	Allowlist []string
	// Now é opcional; o padrão é time.Now.
	Now func() time.Time
}

// Brain implementa domain.Decider. É seguro para uso concorrente se Store e
// Agent forem.
type Brain struct {
	tenant    *config.Tenant
	store     Store
	agent     Agent
	allowlist []string
	now       func() time.Time
}

var _ domain.Decider = (*Brain)(nil)

// New monta o cérebro de um cliente.
func New(opts Options) (*Brain, error) {
	if opts.Tenant == nil || opts.Store == nil {
		return nil, errors.New("cérebro sem tenant ou store")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Brain{
		tenant:    opts.Tenant,
		store:     opts.Store,
		agent:     opts.Agent,
		allowlist: slices.Clone(opts.Allowlist),
		now:       opts.Now,
	}, nil
}

// Handle aplica os filtros, grava a mensagem, confere o estado da conversa e só
// então consulta o agente.
//
// Em caso de erro a decisão não vale, mas traz o ConversationID quando a
// conversa já é conhecida, para quem chamou poder passá-la a um humano.
func (b *Brain) Handle(ctx context.Context, msg domain.IncomingMessage) (domain.Decision, error) {
	start := b.now()
	decision, err := b.decide(ctx, msg)
	decision.Latency = b.now().Sub(start)
	return decision, err
}

func (b *Brain) decide(ctx context.Context, msg domain.IncomingMessage) (domain.Decision, error) {
	// Estes filtros vêm antes da gravação, para não criar conversa.
	if code := b.filter(msg); code != "" {
		// Resposta da equipe pelo próprio aparelho: o prazo recomeça.
		if code == domain.ReasonOwnMessage && !msg.IsGroup && !msg.IsBroadcast {
			if err := b.store.TouchHuman(ctx, msg.TenantID, msg.Channel, msg.ChatID); err != nil {
				return domain.Decision{}, err
			}
		}
		return ignore(code, 0), nil
	}

	conversation, saved, err := b.store.SaveIncoming(ctx, msg)
	if err != nil {
		return domain.Decision{}, fmt.Errorf("gravar a mensagem: %w", err)
	}
	if !saved {
		return ignore(domain.ReasonDuplicate, conversation.ID), nil
	}
	if after := b.tenant.Handoff.ReturnAfter; after > 0 && conversation.State == domain.StateHuman {
		returned, err := b.store.ReturnIfIdle(ctx, msg.TenantID, conversation.ID, after)
		if err != nil {
			return domain.Decision{ConversationID: conversation.ID}, err
		}
		if returned {
			conversation.State = domain.StateBot
		}
	}
	switch conversation.State {
	case domain.StateBot:
	case domain.StatePaused:
		return ignore(domain.ReasonPaused, conversation.ID), nil
	default: // na dúvida, o bot não responde
		return ignore(domain.ReasonHumanActive, conversation.ID), nil
	}

	failed := domain.Decision{ConversationID: conversation.ID}
	// Uma a mais, porque a mensagem atual já está gravada.
	recent, err := b.store.RecentMessages(ctx, msg.TenantID, conversation.ID, b.tenant.HistoryLimit+1)
	if err != nil {
		return failed, fmt.Errorf("ler o histórico: %w", err)
	}

	var decision domain.Decision
	if b.agent == nil {
		decision = FailureHandoff(domain.ReasonAgentDisabled, b.tenant.Messages.Handoff)
	} else {
		decision = b.agent.Decide(ctx, msg, conversation, previous(recent, msg.ID, b.tenant.HistoryLimit))
	}
	decision.ConversationID = conversation.ID
	if decision.Kind == domain.DecisionHandoff && strings.TrimSpace(decision.Summary) == "" {
		decision.Summary = summarize(decision, recent)
	}

	// Alguém pode ter assumido ou pausado a conversa enquanto o agente pensava.
	if b.agent != nil && (decision.Kind != domain.DecisionIgnore || len(decision.Actions) > 0) {
		state, err := b.store.ConversationState(ctx, msg.TenantID, conversation.ID)
		if err != nil {
			return failed, fmt.Errorf("conferir o estado da conversa: %w", err)
		}
		if state != domain.StateBot {
			decision = withhold(decision)
		}
	}
	return decision, nil
}

// withhold retém a resposta de uma conversa que saiu do bot. As ações seguem na
// decisão, marcadas como descartadas, para ficarem registradas.
func withhold(d domain.Decision) domain.Decision {
	d.Kind = domain.DecisionIgnore
	d.Source = domain.SourceAgent
	d.ReasonCode = domain.ReasonTakenOverAsync
	d.Reason = "a conversa saiu do bot enquanto o agente pensava"
	// Um texto já retido pela validação não é trocado pelo da passagem.
	d.BlockedReply, d.Reply = cmp.Or(d.BlockedReply, d.Reply), ""
	d.Actions = slices.Clone(d.Actions)
	for i := range d.Actions {
		d.Actions[i].Status = domain.ActionSuppressed
	}
	return d
}

// previous tira do histórico a mensagem atual e limita o que sobra.
func previous(recent []domain.Message, currentID string, limit int) []domain.Message {
	history := slices.DeleteFunc(slices.Clone(recent), func(m domain.Message) bool {
		return m.Direction == domain.DirectionIn && m.ExternalID == currentID
	})
	return history[max(len(history)-max(limit, 0), 0):]
}
