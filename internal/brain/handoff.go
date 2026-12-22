package brain

import (
	"cmp"
	"strings"

	"wpp-go/internal/domain"
)

var failureReasons = map[domain.ReasonCode]string{
	domain.ReasonAgentDisabled: "agente desativado: não há chave do modelo",
	domain.ReasonToolLimit:     "o agente atingiu o limite de ferramentas",
	domain.ReasonTimeout:       "o agente passou do tempo limite",
	domain.ReasonLLMError:      "falha ao consultar o modelo",
	domain.ReasonEmptyResponse: "o modelo não devolveu resposta",
	domain.ReasonInternalError: "falha técnica",
}

// FailureHandoff é a passagem para um humano por falha ou limite. message é o
// texto enviado à pessoa (mensagens.handoff do tenant). Quem chama pode
// completar a decisão com o que já apurou, como ferramentas, ações e consumo.
func FailureHandoff(code domain.ReasonCode, message string) domain.Decision {
	return domain.Decision{
		Kind:       domain.DecisionHandoff,
		Source:     domain.SourceSystem,
		ReasonCode: code,
		Reason:     cmp.Or(failureReasons[code], string(code)),
		Reply:      message,
	}
}

const (
	summaryMessages = 6
	summaryChars    = 200 // por mensagem
)

var authorLabels = map[domain.Author]string{
	domain.AuthorCustomer: "cliente",
	domain.AuthorBot:      "bot",
	domain.AuthorHuman:    "atendente",
}

// summarize monta o resumo de um handoff com o motivo e as últimas mensagens.
func summarize(d domain.Decision, messages []domain.Message) string {
	var b strings.Builder
	b.WriteString("Motivo: " + cmp.Or(d.Reason, string(d.ReasonCode)))
	if len(messages) > 0 {
		b.WriteString("\nÚltimas mensagens:")
	}
	for _, m := range messages[max(len(messages)-summaryMessages, 0):] {
		// Uma linha por mensagem.
		text := truncate(strings.Join(strings.Fields(m.Text), " "), summaryChars)
		if m.MediaType != domain.MediaNone {
			text = strings.TrimSpace("[" + string(m.MediaType) + "] " + text)
		}
		b.WriteString("\n- " + authorLabels[m.Author])
		if m.Status == domain.MessageFailed {
			b.WriteString(" (não enviada)")
		}
		b.WriteString(": " + text)
	}
	return b.String()
}

// truncate corta o texto em limit caracteres, marcando o corte.
func truncate(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit]) + "…"
}
