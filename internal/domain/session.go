package domain

import "time"

// SessionState é o estado da conexão do canal de mensagens.
type SessionState string

const (
	SessionDisabled        SessionState = "disabled"
	SessionAwaitingPairing SessionState = "awaiting_pairing"
	SessionConnecting      SessionState = "connecting"
	SessionConnected       SessionState = "connected"
	SessionDisconnected    SessionState = "disconnected"
	SessionLoggedOut       SessionState = "logged_out"
)

// SessionStatus é a situação atual da sessão.
type SessionStatus struct {
	// TenantID é preenchido por quem grava o estado.
	TenantID string       `json:"tenant_id"`
	State    SessionState `json:"state"`
	Phone    string       `json:"phone"` // número conectado, só dígitos
	Since    time.Time    `json:"since"` // desde quando está neste estado
}

// SessionEvent avisa uma mudança na sessão.
type SessionEvent struct {
	SessionStatus
	Reason string `json:"reason,omitempty"`
	// Permanent indica que não haverá reconexão automática.
	Permanent bool `json:"permanent"`
	// Prolonged indica desconexão além do limite de alerta.
	Prolonged bool `json:"prolonged"`
}
