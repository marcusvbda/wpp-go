package brain

import (
	"slices"
	"strings"

	"wpp-go/internal/domain"
)

// filter devolve o motivo para descartar a mensagem sem gravá-la, ou vazio se
// ela deve seguir.
func (b *Brain) filter(msg domain.IncomingMessage) domain.ReasonCode {
	switch {
	case msg.IsFromMe:
		return domain.ReasonOwnMessage
	case msg.IsGroup:
		return domain.ReasonGroup
	case msg.IsBroadcast:
		return domain.ReasonBroadcast
	case strings.TrimSpace(msg.Text) == "" && msg.MediaType == domain.MediaNone:
		return domain.ReasonEmpty
	case !b.allowed(msg.From):
		return domain.ReasonNotAllowed
	}
	return ""
}

// allowed diz se o número pode ser atendido. Com allowlist, um número
// desconhecido (vazio) fica de fora.
func (b *Brain) allowed(phone string) bool {
	return len(b.allowlist) == 0 || slices.ContainsFunc(b.allowlist, func(a string) bool {
		return domain.SamePhone(a, phone)
	})
}

var filterReasons = map[domain.ReasonCode]string{
	domain.ReasonOwnMessage:  "mensagem enviada pelo próprio número",
	domain.ReasonGroup:       "mensagem de grupo",
	domain.ReasonBroadcast:   "transmissão, status ou canal",
	domain.ReasonEmpty:       "mensagem sem texto nem mídia",
	domain.ReasonNotAllowed:  "número fora da allowlist de teste",
	domain.ReasonDuplicate:   "mensagem já processada",
	domain.ReasonHumanActive: "conversa em atendimento humano",
	domain.ReasonPaused:      "bot pausado nesta conversa",
}

// ignore monta a decisão de um filtro técnico.
func ignore(code domain.ReasonCode, conversationID int64) domain.Decision {
	return domain.Decision{
		Kind:           domain.DecisionIgnore,
		Source:         domain.SourceFilter,
		ReasonCode:     code,
		Reason:         filterReasons[code],
		ConversationID: conversationID,
	}
}
