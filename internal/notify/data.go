package notify

import "wpp-go/internal/domain"

// HandoffData monta o campo data de handoff.created. contact é o responsável
// configurado no tenant (handoff.contato) e pode ser vazio.
func HandoffData(contact string, handoff domain.Handoff, phone string) map[string]any {
	return map[string]any{
		"contact":         contact,
		"reason_code":     handoff.ReasonCode,
		"reason":          handoff.Reason,
		"summary":         handoff.Summary,
		"phone":           phone,
		"conversation_id": handoff.ConversationID,
	}
}

// AgentEventData monta o campo data de um evento pedido pelo cérebro. O que o
// agente enviou vai em "payload", separado, para não sobrescrever o telefone nem
// o ID da conversa.
func AgentEventData(payload map[string]any, phone string, conversationID int64) map[string]any {
	if payload == nil {
		payload = map[string]any{}
	}
	return map[string]any{
		"payload":         payload,
		"phone":           phone,
		"conversation_id": conversationID,
	}
}
