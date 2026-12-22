// Package api é a API HTTP interna do serviço: leitura das conversas e rodadas,
// ações de um atendente humano e o simulador.
//
// Só GET /healthz dispensa o token. O JSON é em snake_case, as datas são RFC
// 3339, listas vazias são [] e todo erro tem a forma
// {"error":{"code":"...","message":"..."}}.
package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"wpp-go/internal/config"
	"wpp-go/internal/domain"
	"wpp-go/internal/engine"
	"wpp-go/internal/store"
)

const (
	defaultAgentTimeout = 45 * time.Second
	// O simulador espera o agente: a rodada pode levar AgentTimeout, mais a
	// folga para a fila e as gravações, e a escrita ainda tem de caber depois.
	simulateMargin = 20 * time.Second
	writeMargin    = 30 * time.Second
)

// Store é o que a API lê da persistência.
type Store interface {
	ListConversations(ctx context.Context, tenantID string, page store.Page) ([]domain.Conversation, string, error)
	GetConversation(ctx context.Context, tenantID string, id int64) (domain.Conversation, error)
	ConversationDetail(ctx context.Context, tenantID string, id int64) (store.ConversationDetail, error)
	ListRuns(ctx context.Context, tenantID string, filter store.RunFilter) ([]domain.Run, string, error)
}

// Engine é o que a API pede ao motor de atendimento.
type Engine interface {
	Takeover(ctx context.Context, conversationID int64) error
	Pause(ctx context.Context, conversationID int64) error
	Resume(ctx context.Context, conversationID int64) error
	Reply(ctx context.Context, conversationID int64, text string) (domain.Message, error)
	Simulate(ctx context.Context, from, text string) (engine.Simulation, error)
}

// Options são as dependências e a configuração da API.
type Options struct {
	// Token é o exigido em "Authorization: Bearer". Obrigatório e secreto.
	Token  string
	Tenant *config.Tenant
	Store  Store
	Engine Engine
	// Session nil significa WhatsApp desligado. Não atribua um ponteiro nil: a
	// interface deixaria de ser nil.
	Session domain.SessionProvider
	// AgentEnabled diz se há modelo configurado.
	AgentEnabled bool
	// Allowlist são os números de teste; a API só informa quantos são.
	Allowlist []string
	// AgentTimeout define os prazos do simulador e da escrita; o padrão é 45s.
	AgentTimeout time.Duration
	// Logger é opcional; o padrão é slog.Default().
	Logger *slog.Logger
}

// Server é a API de um cliente.
type Server struct {
	tokenHash    [sha256.Size]byte
	tenant       *config.Tenant
	store        Store
	engine       Engine
	session      domain.SessionProvider
	agentEnabled bool
	allowlist    int
	mockSources  bool
	agentTimeout time.Duration
	log          *slog.Logger
	mux          *http.ServeMux
}

// New monta a API.
func New(opts Options) (*Server, error) {
	if strings.TrimSpace(opts.Token) == "" {
		return nil, errors.New("API sem token")
	}
	if opts.Tenant == nil || opts.Store == nil || opts.Engine == nil {
		return nil, errors.New("API sem tenant, store ou motor")
	}
	if opts.AgentTimeout <= 0 {
		opts.AgentTimeout = defaultAgentTimeout
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	s := &Server{
		tokenHash:    sha256.Sum256([]byte(opts.Token)),
		tenant:       opts.Tenant,
		store:        opts.Store,
		engine:       opts.Engine,
		session:      opts.Session,
		agentEnabled: opts.AgentEnabled,
		allowlist:    len(opts.Allowlist),
		mockSources: slices.ContainsFunc(opts.Tenant.Sources, func(source config.Source) bool {
			return source.Type == config.SourceMock
		}),
		agentTimeout: opts.AgentTimeout,
		log:          opts.Logger.With("componente", "api"),
		mux:          http.NewServeMux(),
	}

	s.mux.HandleFunc("GET /healthz", s.health)
	s.mux.HandleFunc("GET /api/status", s.status)
	s.mux.HandleFunc("GET /api/conversations", s.listConversations)
	s.mux.HandleFunc("GET /api/conversations/{id}", s.conversationDetail)
	s.mux.HandleFunc("POST /api/conversations/{id}/pause", s.changeState(s.engine.Pause))
	s.mux.HandleFunc("POST /api/conversations/{id}/resume", s.changeState(s.engine.Resume))
	s.mux.HandleFunc("POST /api/conversations/{id}/takeover", s.changeState(s.engine.Takeover))
	s.mux.HandleFunc("POST /api/conversations/{id}/reply", s.reply)
	s.mux.HandleFunc("GET /api/runs", s.listRuns)
	s.mux.HandleFunc("POST /api/simulate", s.simulate)
	// Rota ou método inexistente, para o erro também sair em JSON.
	s.mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		s.fail(w, http.StatusNotFound, "not_found", "rota não encontrada")
	})
	return s, nil
}

// Handler é a API com a autenticação e os middlewares.
func (s *Server) Handler() http.Handler {
	return s.logRequests(s.recoverPanics(s.authenticate(s.mux)))
}

// HTTPServer monta o servidor no endereço addr, com os tempos limite. Quem chama
// é que o inicia e encerra.
func (s *Server) HTTPServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      s.agentTimeout + writeMargin,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
}

// authenticate exige o token em tudo que não seja /healthz, inclusive em rotas
// que não existem.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" && !s.authorized(r) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			s.fail(w, http.StatusUnauthorized, "unauthorized", "token ausente ou inválido")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authorized(r *http.Request) bool {
	scheme, token, found := strings.Cut(r.Header.Get("Authorization"), " ")
	// Comparar os hashes leva o mesmo tempo qualquer que seja o tamanho.
	hash := sha256.Sum256([]byte(token))
	match := subtle.ConstantTimeCompare(hash[:], s.tokenHash[:]) == 1
	return found && strings.EqualFold(scheme, "Bearer") && match
}

// recorder guarda o status enviado.
type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(body []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(body)
}

// Unwrap deixa http.ResponseController alcançar o ResponseWriter original.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// logRequests registra método, rota, status e duração. A rota é o padrão
// registrado, e não o endereço pedido: corpo, token e query ficam de fora.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		_, route := s.mux.Handler(r)
		rec := &recorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)

		level := slog.LevelInfo
		// A sonda do contêiner encheria o log.
		if route == "GET /healthz" {
			level = slog.LevelDebug
		}
		s.log.Log(r.Context(), level, "requisição", "metodo", r.Method, "rota", route,
			"status", rec.status, "duracao", time.Since(start))
	})
}

// recoverPanics transforma um pânico num erro 500 sem detalhes. Precisa estar
// dentro de logRequests, que entrega o recorder.
func (s *Server) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			value := recover()
			if value == nil {
				return
			}
			if value == http.ErrAbortHandler {
				panic(value)
			}
			s.log.Error("pânico ao atender a requisição", "erro", value, "pilha", string(debug.Stack()))
			if rec, ok := w.(*recorder); !ok || rec.status == 0 {
				s.internalError(w)
			}
		}()
		next.ServeHTTP(w, r)
	})
}
