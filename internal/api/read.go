package api

import (
	"net/http"
	"strconv"
	"time"

	"wpp-go/internal/domain"
	"wpp-go/internal/store"
)

type healthBody struct {
	Status   string         `json:"status"`
	WhatsApp healthWhatsApp `json:"whatsapp"`
}

type healthWhatsApp struct {
	State     domain.SessionState `json:"state"`
	Connected bool                `json:"connected"`
}

type statusBody struct {
	Session sessionBody `json:"session"`
	Tenant  tenantBody  `json:"tenant"`
	// AgentEnabled falso é o modo sem agente.
	AgentEnabled   bool          `json:"agent_enabled"`
	Allowlist      allowlistBody `json:"allowlist"`
	HasMockSources bool          `json:"has_mock_sources"`
}

type sessionBody struct {
	State     domain.SessionState `json:"state"`
	Connected bool                `json:"connected"`
	Phone     string              `json:"phone"`
	// Since é nulo quando não se sabe desde quando.
	Since *time.Time `json:"since"`
}

type tenantBody struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type allowlistBody struct {
	Active bool `json:"active"`
	Count  int  `json:"count"`
}

type conversationsBody struct {
	Conversations []domain.Conversation `json:"conversations"`
	// NextCursor é vazio na última página.
	NextCursor string `json:"next_cursor"`
}

type runsBody struct {
	Runs       []domain.Run `json:"runs"`
	NextCursor string       `json:"next_cursor"`
}

func (s *Server) sessionStatus() domain.SessionStatus {
	if s.session == nil {
		return domain.SessionStatus{State: domain.SessionDisabled}
	}
	return s.session.Status()
}

// health responde 200 mesmo com o WhatsApp fora, para o contêiner não ser
// reiniciado à toa. Não tem autenticação, por isso não leva o número.
func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	state := s.sessionStatus().State
	s.respond(w, http.StatusOK, healthBody{
		Status:   "ok",
		WhatsApp: healthWhatsApp{State: state, Connected: state == domain.SessionConnected},
	})
}

func (s *Server) status(w http.ResponseWriter, _ *http.Request) {
	status := s.sessionStatus()
	session := sessionBody{
		State:     status.State,
		Connected: status.State == domain.SessionConnected,
		Phone:     status.Phone,
	}
	if !status.Since.IsZero() {
		since := status.Since.UTC()
		session.Since = &since
	}
	s.respond(w, http.StatusOK, statusBody{
		Session:        session,
		Tenant:         tenantBody{ID: s.tenant.ID, Name: s.tenant.Name},
		AgentEnabled:   s.agentEnabled,
		Allowlist:      allowlistBody{Active: s.allowlist > 0, Count: s.allowlist},
		HasMockSources: s.mockSources,
	})
}

func (s *Server) listConversations(w http.ResponseWriter, r *http.Request) {
	page, ok := s.page(w, r)
	if !ok {
		return
	}
	conversations, next, err := s.store.ListConversations(r.Context(), s.tenant.ID, page)
	if err != nil {
		s.failWith(w, err)
		return
	}
	s.respond(w, http.StatusOK, conversationsBody{conversations, next})
}

func (s *Server) conversationDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := s.conversationID(w, r)
	if !ok {
		return
	}
	detail, err := s.store.ConversationDetail(r.Context(), s.tenant.ID, id)
	if err != nil {
		s.failWith(w, err)
		return
	}
	s.respond(w, http.StatusOK, detail)
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	page, ok := s.page(w, r)
	if !ok {
		return
	}
	source := domain.DecisionSource(r.URL.Query().Get("source"))
	switch source {
	case "", domain.SourceFilter, domain.SourceAgent, domain.SourceSystem:
	default:
		s.fail(w, http.StatusBadRequest, "invalid_source", "source aceita filter, agent ou system")
		return
	}
	runs, next, err := s.store.ListRuns(r.Context(), s.tenant.ID, store.RunFilter{Page: page, Source: source})
	if err != nil {
		s.failWith(w, err)
		return
	}
	s.respond(w, http.StatusOK, runsBody{runs, next})
}

// page lê limit e cursor. Sem limit, ou acima do teto, o store decide o tamanho.
func (s *Server) page(w http.ResponseWriter, r *http.Request) (store.Page, bool) {
	query := r.URL.Query()
	page := store.Page{Cursor: query.Get("cursor")}
	if raw := query.Get("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit <= 0 {
			s.fail(w, http.StatusBadRequest, "invalid_limit", "limit precisa ser um inteiro positivo")
			return store.Page{}, false
		}
		page.Limit = limit
	}
	return page, true
}

// conversationID lê o {id} da rota. Um valor que não é ID não existe.
func (s *Server) conversationID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		s.failWith(w, store.ErrNotFound)
		return 0, false
	}
	return id, true
}
