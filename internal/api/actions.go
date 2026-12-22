package api

import (
	"context"
	"net/http"
	"strings"

	"wpp-go/internal/domain"
)

type replyRequest struct {
	Text string `json:"text"`
}

type simulateRequest struct {
	From string `json:"from"`
	Text string `json:"text"`
}

type simulateBody struct {
	Decision   domain.DecisionKind   `json:"decision"`
	Source     domain.DecisionSource `json:"source"`
	ReasonCode domain.ReasonCode     `json:"reason_code"`
	Reason     string                `json:"reason"`
	// Reply é o texto que seria enviado à pessoa; vazio se nada seria.
	Reply string `json:"reply"`
	// Actions são os pedidos do cérebro, com o que aconteceria a cada um.
	Actions   []domain.Action   `json:"actions"`
	ToolCalls []domain.ToolCall `json:"tool_calls"`
	Mock      bool              `json:"mock"`
	// ConversationID zero e State vazio indicam que não há conversa.
	ConversationID int64                    `json:"conversation_id"`
	State          domain.ConversationState `json:"state"`
}

// changeState monta a rota de uma mudança de estado, que devolve a conversa.
func (s *Server) changeState(change func(context.Context, int64) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := s.conversationID(w, r)
		if !ok {
			return
		}
		if err := change(r.Context(), id); err != nil {
			s.failWith(w, err)
			return
		}
		s.conversation(w, r, id)
	}
}

// conversation responde com a conversa como ficou depois de uma ação.
func (s *Server) conversation(w http.ResponseWriter, r *http.Request, id int64) {
	// A ação já foi feita: quem desistiu de esperar não muda a resposta.
	conversation, err := s.store.GetConversation(context.WithoutCancel(r.Context()), s.tenant.ID, id)
	if err != nil {
		s.failWith(w, err)
		return
	}
	s.respond(w, http.StatusOK, conversation)
}

func (s *Server) reply(w http.ResponseWriter, r *http.Request) {
	id, ok := s.conversationID(w, r)
	if !ok {
		return
	}
	var request replyRequest
	if !s.decode(w, r, &request) || !s.validText(w, request.Text) {
		return
	}
	message, err := s.engine.Reply(r.Context(), id, request.Text)
	switch {
	case err == nil:
		s.conversation(w, r, id)
	case message.Status == domain.MessageFailed:
		s.log.Warn("resposta humana não enviada", "conversa", id, "erro", err)
		s.fail(w, http.StatusServiceUnavailable, "send_failed",
			"não foi possível enviar; a mensagem ficou registrada como não enviada")
	default:
		s.failWith(w, err)
	}
}

func (s *Server) simulate(w http.ResponseWriter, r *http.Request) {
	var request simulateRequest
	if !s.decode(w, r, &request) {
		return
	}
	if !validPhone(request.From) {
		s.fail(w, http.StatusBadRequest, "invalid_phone",
			"from precisa ser um telefone com código do país, como 5511999999999")
		return
	}
	if !s.validText(w, request.Text) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.agentTimeout+simulateMargin)
	defer cancel()
	simulation, err := s.engine.Simulate(ctx, request.From, request.Text)
	if err != nil {
		s.failWith(w, err)
		return
	}
	decision := simulation.Decision
	body := simulateBody{
		Decision:       decision.Kind,
		Source:         decision.Source,
		ReasonCode:     decision.ReasonCode,
		Reason:         decision.Reason,
		Reply:          simulation.Reply,
		Actions:        decision.Actions,
		ToolCalls:      decision.ToolCalls,
		Mock:           decision.Mock,
		ConversationID: decision.ConversationID,
		State:          simulation.State,
	}
	if body.Actions == nil {
		body.Actions = []domain.Action{}
	}
	if body.ToolCalls == nil {
		body.ToolCalls = []domain.ToolCall{}
	}
	s.respond(w, http.StatusOK, body)
}

// validPhone aceita dígitos e a pontuação usual de telefone, no tamanho de um
// número internacional.
func validPhone(phone string) bool {
	if strings.Trim(phone, "0123456789+-() ") != "" {
		return false
	}
	digits := len(domain.NormalizePhone(phone))
	return digits >= 8 && digits <= 15
}
