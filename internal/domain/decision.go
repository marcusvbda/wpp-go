package domain

import "time"

// DecisionKind é o que fazer com a mensagem recebida.
type DecisionKind string

const (
	DecisionReply   DecisionKind = "reply"
	DecisionHandoff DecisionKind = "handoff"
	DecisionIgnore  DecisionKind = "ignore"
)

// DecisionSource é quem tomou a decisão.
type DecisionSource string

const (
	SourceFilter DecisionSource = "filter" // filtro técnico em código
	SourceAgent  DecisionSource = "agent"
	SourceSystem DecisionSource = "system" // falha, limite ou agente desativado
)

// ReasonCode é o motivo estável de uma decisão, próprio para filtros e relatórios.
type ReasonCode string

// Motivos dos filtros técnicos (Source = filter), todos com Kind = ignore.
const (
	ReasonOwnMessage  ReasonCode = "mensagem_propria"
	ReasonGroup       ReasonCode = "grupo"
	ReasonBroadcast   ReasonCode = "transmissao" // broadcast, status e canais
	ReasonEmpty       ReasonCode = "mensagem_vazia"
	ReasonNotAllowed  ReasonCode = "fora_da_allowlist"
	ReasonDuplicate   ReasonCode = "duplicada"
	ReasonHumanActive ReasonCode = "em_atendimento_humano"
	ReasonPaused      ReasonCode = "bot_pausado"
)

// Motivos das decisões do agente (Source = agent).
const (
	ReasonAgentReply     ReasonCode = "resposta_do_agente"   // reply
	ReasonAgentHandoff   ReasonCode = "agente_chamou_humano" // handoff
	ReasonAgentNoReply   ReasonCode = "agente_sem_resposta"  // ignore
	ReasonReplyTooLong   ReasonCode = "resposta_longa"       // handoff
	ReasonTakenOverAsync ReasonCode = "assumida_durante_processamento"
)

// Motivos de handoff por falha ou limite (Source = system).
const (
	ReasonAgentDisabled ReasonCode = "agente_desativado"
	ReasonToolLimit     ReasonCode = "limite_de_ferramentas"
	ReasonTimeout       ReasonCode = "tempo_esgotado"
	ReasonLLMError      ReasonCode = "erro_llm"
	ReasonEmptyResponse ReasonCode = "resposta_vazia"
	ReasonInternalError ReasonCode = "falha_tecnica"
)

// ActionType é o tipo de efeito pedido pelo cérebro além da resposta.
type ActionType string

const (
	// ActionSendMessage escreve para outro número: usa To e Text.
	ActionSendMessage ActionType = "send_message"
	// ActionEvent dispara um evento no webhook: usa Name e Data.
	ActionEvent ActionType = "event"
	// ActionLead registra um interesse: Name é o tipo de interesse, Text é o
	// nome da pessoa e Data traz os detalhes.
	ActionLead ActionType = "lead"
)

// ActionStatus é a situação de uma ação.
type ActionStatus string

const (
	ActionPending       ActionStatus = "pending"        // pedida, ainda não executada
	ActionDone          ActionStatus = "done"           // executada
	ActionQueued        ActionStatus = "queued"         // evento na fila do webhook
	ActionFailed        ActionStatus = "failed"         // falhou; ver Error
	ActionBlocked       ActionStatus = "blocked"        // destino não permitido
	ActionSuppressed    ActionStatus = "suppressed"     // descartada: a conversa saiu do bot
	ActionSimulated     ActionStatus = "simulated"      // simulador: não executada
	ActionNotConfigured ActionStatus = "not_configured" // sem webhook configurado
)

// Action é um efeito pedido pelo cérebro e executado por quem aplica a decisão.
type Action struct {
	Type   ActionType     `json:"type"`
	To     string         `json:"to,omitempty"` // telefone de destino, só dígitos
	Text   string         `json:"text,omitempty"`
	Name   string         `json:"name,omitempty"`
	Data   map[string]any `json:"data,omitempty"`
	Status ActionStatus   `json:"status"`
	Error  string         `json:"error,omitempty"`
}

// ToolCall é o registro de uma chamada de ferramenta.
type ToolCall struct {
	Name string `json:"name"`
	// Args são os argumentos como o modelo os enviou (JSON, talvez inválido).
	Args    string        `json:"args"`
	Text    string        `json:"text"` // conteúdo devolvido pela ferramenta
	OK      bool          `json:"ok"`
	Mock    bool          `json:"mock"`
	Error   string        `json:"error,omitempty"`
	Latency time.Duration `json:"latency_ns"`
}

// Usage é o consumo do modelo em uma rodada.
type Usage struct {
	Model string `json:"model"`
	// InputTokens é o total de entrada, incluindo os lidos do cache.
	InputTokens int `json:"input_tokens"`
	// CachedInputTokens é a parcela de InputTokens lida do cache.
	CachedInputTokens int `json:"cached_input_tokens"`
	OutputTokens      int `json:"output_tokens"`
	// CostUSD é nil quando o custo é desconhecido, o que é diferente de zero.
	CostUSD *float64 `json:"cost_usd"`
}

// Decision é o resultado do cérebro para uma mensagem recebida.
type Decision struct {
	Kind       DecisionKind   `json:"kind"`
	Source     DecisionSource `json:"source"`
	ReasonCode ReasonCode     `json:"reason_code"`
	Reason     string         `json:"reason"` // explicação legível
	// Reply é o texto a enviar à pessoa (em reply e em handoff).
	Reply string `json:"reply"`
	// BlockedReply é o texto retido pela validação, que não é enviado.
	BlockedReply string `json:"blocked_reply,omitempty"`
	// ConversationID é zero quando nenhuma conversa foi criada ou encontrada.
	ConversationID int64  `json:"conversation_id"`
	Summary        string `json:"summary,omitempty"` // resumo para o handoff
	// Mock indica que a rodada usou dados de exemplo.
	Mock      bool          `json:"mock"`
	ToolCalls []ToolCall    `json:"tool_calls"`
	Actions   []Action      `json:"actions"`
	Usage     Usage         `json:"usage"`
	Latency   time.Duration `json:"latency_ns"`
}
