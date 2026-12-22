// Command server é o serviço de atendimento: liga a configuração, o banco, o
// cérebro, o transporte do WhatsApp, o motor e a API num processo só.
//
// Toda a configuração vem de variáveis de ambiente (veja .env.example). Com
// -healthcheck, só consulta o /healthz do serviço local e sai com 0 ou 1.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
	_ "time/tzdata" // fusos horários, para a imagem mínima

	"wpp-go/internal/api"
	"wpp-go/internal/brain"
	"wpp-go/internal/brain/prompt"
	"wpp-go/internal/config"
	"wpp-go/internal/domain"
	"wpp-go/internal/engine"
	"wpp-go/internal/llm"
	"wpp-go/internal/notify"
	"wpp-go/internal/store"
	"wpp-go/internal/tools"
	"wpp-go/internal/transport/whatsapp"
)

const (
	databaseFile = "wpp-go.db"

	// shutdownTimeout é o prazo total do encerramento.
	shutdownTimeout = 20 * time.Second
	// httpDrainTimeout é quanto as requisições em andamento têm antes de o motor
	// começar a encerrar, que é quem termina as que esperam o agente.
	httpDrainTimeout = 3 * time.Second
	// closingReserve é a parte do prazo que o motor não pode usar: sobra para o
	// WhatsApp, o webhook e o banco.
	closingReserve = 5 * time.Second

	healthcheckTimeout = 3 * time.Second
)

func main() {
	healthcheck := flag.Bool("healthcheck", false, "consulta o /healthz local e sai com 0 ou 1")
	flag.Parse()

	if *healthcheck {
		if err := checkHealth(os.Getenv("HTTP_ADDR")); err != nil {
			fmt.Fprintln(os.Stderr, "healthcheck:", err)
			os.Exit(1)
		}
		return
	}

	slog.SetDefault(newLogger(slog.LevelInfo))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// Depois do primeiro sinal, um segundo encerra na hora.
	context.AfterFunc(ctx, stop)

	if err := run(ctx); err != nil {
		slog.Error("o serviço parou por um erro", "erro", err)
		os.Exit(1)
	}
}

// run sobe o serviço e o mantém no ar até ctx acabar.
func run(ctx context.Context) error {
	env, err := config.LoadEnv()
	if err != nil {
		return err
	}
	log := newLogger(env.LogLevel)
	// Também para os pacotes que usam o logger padrão.
	slog.SetDefault(log)

	s, err := newService(ctx, env, log)
	if err != nil {
		return err
	}
	defer s.shutdown()
	return s.serve(ctx)
}

func newLogger(level slog.Level) *slog.Logger {
	// A saída padrão fica para o QR e o código de pareamento.
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

// service são as peças que precisam ser iniciadas ou encerradas.
type service struct {
	log      *slog.Logger
	store    *store.Store
	notifier notify.Notifier
	// transport é nil com o WhatsApp desligado.
	transport *whatsapp.Transport
	engine    *engine.Engine
	server    *http.Server
	listener  net.Listener
}

// newService monta o serviço e reserva a porta, sem atender nem conectar. Em
// caso de erro, fecha o que já tinha aberto.
func newService(ctx context.Context, env config.Env, log *slog.Logger) (_ *service, err error) {
	s := &service{log: log}
	defer func() {
		if err != nil {
			s.shutdown()
		}
	}()

	tenant, err := config.LoadTenant(env.TenantConfig)
	if err != nil {
		return nil, err
	}
	announce(log, env, tenant)

	if s.store, err = store.Open(ctx, filepath.Join(env.DataDir, databaseFile)); err != nil {
		return nil, err
	}
	s.notifier, err = notify.New(notify.Options{
		URL:    env.NotifyWebhookURL,
		Secret: env.NotifyWebhookSecret,
		Logger: log,
	})
	if err != nil {
		return nil, err
	}

	// Carregados mesmo sem agente, para um erro aparecer já na subida.
	orientations, err := prompt.New(tenant.BrainPath)
	if err != nil {
		return nil, err
	}
	registry, err := tools.NewDefaultRegistry(tenant)
	if err != nil {
		return nil, fmt.Errorf("montar as ferramentas: %w", err)
	}
	// O transporte é criado depois do agente; só é usado com o serviço no ar.
	thinking := func(ctx context.Context, chatID string) func() {
		if s.transport == nil {
			return func() {}
		}
		return s.transport.Typing(ctx, chatID)
	}
	agent, err := newAgent(env, tenant, registry, orientations, thinking)
	if err != nil {
		return nil, err
	}
	decider, err := brain.New(brain.Options{
		Tenant:    tenant,
		Store:     s.store,
		Agent:     agent,
		Allowlist: env.TestAllowlist,
	})
	if err != nil {
		return nil, err
	}

	// O transporte entrega ao motor e o motor envia pelo transporte. Os
	// callbacks só são chamados depois de Start, quando eng já está preenchido.
	var (
		eng     *engine.Engine
		sender  domain.Sender          // nil: o motor recusa os envios como não conectado
		session domain.SessionProvider = whatsapp.Disabled{}
	)
	if env.WhatsAppEnabled {
		s.transport = whatsapp.New(whatsapp.Options{
			DataDir:              env.DataDir,
			PairPhone:            env.WAPairPhone,
			DisconnectAlertAfter: env.WADisconnectAlertAfter,
			Logger:               log,
		},
			func(msg domain.IncomingMessage) { eng.Submit(msg) },
			func(event domain.SessionEvent) { eng.HandleSession(event) })
		sender, session = s.transport, s.transport
	}

	eng, err = engine.New(engine.Options{
		Tenant:    tenant,
		Store:     s.store,
		Decider:   decider,
		Sender:    sender,
		Session:   session,
		Notifier:  s.notifier,
		Allowlist: env.TestAllowlist,
		Logger:    log,
	})
	if err != nil {
		return nil, err
	}
	s.engine = eng

	server, err := api.New(api.Options{
		Token:        env.APIToken,
		Tenant:       tenant,
		Store:        s.store,
		Engine:       eng,
		Session:      session,
		AgentEnabled: agent != nil,
		Allowlist:    env.TestAllowlist,
		AgentTimeout: env.AgentTimeout,
		Logger:       log,
	})
	if err != nil {
		return nil, err
	}
	s.server = server.HTTPServer(env.HTTPAddr)
	if s.listener, err = net.Listen("tcp", env.HTTPAddr); err != nil {
		return nil, fmt.Errorf("abrir a porta da API: %w", err)
	}
	return s, nil
}

// newAgent devolve nil, e não um ponteiro nil, quando não há chave do modelo.
func newAgent(env config.Env, tenant *config.Tenant, registry *tools.Registry, orientations *prompt.Loader,
	thinking func(context.Context, string) func()) (brain.Agent, error) {
	if env.LLMAPIKey == "" {
		return nil, nil
	}
	client, err := llm.New(llm.Options{
		BaseURL:   env.LLMBaseURL,
		APIKey:    env.LLMAPIKey,
		Model:     env.LLMModel,
		ExtraBody: env.LLMExtraBody,
		Prices: llm.Prices{
			InputPer1M:       env.LLMPriceInputPer1M,
			CachedInputPer1M: env.LLMPriceCachedInputPer1M,
			OutputPer1M:      env.LLMPriceOutputPer1M,
		},
	})
	if err != nil {
		return nil, err
	}
	agent, err := brain.NewAgent(brain.AgentOptions{
		Thinking: thinking,
		Tenant:   tenant,
		LLM:      client,
		Registry: registry,
		Prompt:   orientations,
		Timeout:  env.AgentTimeout,
	})
	if err != nil {
		return nil, err
	}
	return agent, nil
}

// announce registra o modo em que o serviço está subindo, sem segredos.
func announce(log *slog.Logger, env config.Env, tenant *config.Tenant) {
	mode, model := "sem_agente", ""
	if env.LLMAPIKey != "" {
		mode, model = "com_agente", env.LLMModel
	}
	mocks := []string{}
	for _, source := range tenant.Sources {
		if source.Type == config.SourceMock {
			mocks = append(mocks, source.Name)
		}
	}
	log.Info("iniciando",
		"tenant", tenant.ID,
		"modo", mode,
		"modelo", model,
		"whatsapp", env.WhatsAppEnabled,
		"brain_md", tenant.BrainPath,
		"fontes_em_mock", mocks,
		"allowlist", len(env.TestAllowlist),
		"webhook", env.NotifyWebhookURL != "")

	if env.LLMAPIKey == "" {
		log.Warn("LLM_API_KEY vazia: modo sem agente, toda mensagem irá para handoff")
	}
	if env.WhatsAppEnabled && len(env.TestAllowlist) == 0 {
		log.Warn("*** ATENÇÃO: WhatsApp ligado SEM TEST_ALLOWLIST: o bot responde a QUALQUER PESSOA ***")
	}
}

// serve atende a API e conecta o WhatsApp até ctx acabar ou o servidor falhar.
func (s *service) serve(ctx context.Context) error {
	failed := make(chan error, 1)
	go func() { failed <- s.server.Serve(s.listener) }()
	s.log.Info("API no ar", "endereco", s.listener.Addr().String())

	if s.transport != nil {
		if err := s.transport.Start(ctx); err != nil {
			return err
		}
	}

	select {
	case <-ctx.Done():
		return nil
	case err := <-failed:
		return fmt.Errorf("servidor HTTP: %w", err)
	}
}

// shutdown encerra na ordem: para o HTTP, para de receber e espera o motor,
// desconecta o WhatsApp, esvazia o webhook e fecha o banco. Vale também para um
// serviço montado pela metade.
func (s *service) shutdown() {
	s.log.Info("encerrando")
	deadline := time.Now().Add(shutdownTimeout)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	if s.server != nil {
		// Fecha a porta na hora. O que passar do prazo termina junto com o motor.
		drain, cancel := context.WithTimeout(ctx, httpDrainTimeout)
		_ = s.server.Shutdown(drain)
		cancel()
	}
	if s.engine != nil {
		// Recusa mensagens novas e espera as que estão em andamento.
		drain, cancel := context.WithDeadline(ctx, deadline.Add(-closingReserve))
		if err := s.engine.Shutdown(drain); err != nil {
			s.log.Warn("o motor não terminou a tempo", "erro", err)
		}
		cancel()
	}
	if s.server != nil {
		// Dá às requisições que esperavam o motor tempo de receber a resposta.
		drain, cancel := context.WithTimeout(ctx, time.Second)
		if err := s.server.Shutdown(drain); err != nil {
			s.log.Warn("requisições interrompidas no encerramento", "erro", err)
			_ = s.server.Close()
		}
		cancel()
	}
	if s.transport != nil {
		s.transport.Stop()
	}
	if s.notifier != nil {
		if err := s.notifier.Close(ctx); err != nil {
			s.log.Warn("notificações não enviadas", "erro", err)
		}
	}
	if s.store != nil {
		if err := s.store.Close(); err != nil {
			s.log.Warn("falha ao fechar o banco", "erro", err)
		}
	}
	s.log.Info("encerrado")
}

// checkHealth consulta o /healthz do serviço que escuta em addr (HTTP_ADDR).
func checkHealth(addr string) error {
	url, err := healthURL(addr)
	if err != nil {
		return err
	}
	// Sem proxy: a consulta é sempre local.
	client := &http.Client{Timeout: healthcheckTimeout, Transport: &http.Transport{Proxy: nil}}
	response, err := client.Get(url)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("o serviço respondeu " + response.Status)
	}
	return nil
}

func healthURL(addr string) (string, error) {
	if addr == "" {
		addr = config.DefaultHTTPAddr
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", errors.New("HTTP_ADDR: use host:porta")
	}
	// Quem escuta em todas as interfaces é alcançado pelo endereço local.
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
		if ip != nil && ip.To4() == nil {
			host = "::1"
		}
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz", nil
}
