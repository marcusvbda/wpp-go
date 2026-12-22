// Package engine é o motor de atendimento: liga a mensagem recebida, a decisão,
// a persistência, o envio com ritmo humano e a notificação, para que o
// transporte e o cérebro não precisem se conhecer.
//
// O motor não sabe do que cada cliente trata: não interpreta o conteúdo de
// mensagens, respostas, eventos nem leads.
package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	mathrand "math/rand/v2"
	"slices"
	"strings"
	"time"

	"wpp-go/internal/config"
	"wpp-go/internal/domain"
)

var (
	// ErrClosed indica que o motor já está encerrando.
	ErrClosed = errors.New("motor encerrado")
	// ErrNotConnected indica que o WhatsApp está desligado ou desconectado.
	ErrNotConnected = domain.ErrNotConnected
	// ErrSimulatorConversation indica uma conversa do simulador, para a qual não
	// há como enviar.
	ErrSimulatorConversation = errors.New("conversa do simulador: não há para onde enviar")
	// ErrEmptyText indica um envio sem texto.
	ErrEmptyText = errors.New("texto vazio")
	// ErrInvalidPhone indica um telefone sem nenhum dígito.
	ErrInvalidPhone = errors.New("telefone inválido")
)

// storeTimeout limita cada gravação, que acontece mesmo depois de um
// cancelamento para o que foi feito não ficar sem registro.
const storeTimeout = 10 * time.Second

// Store é o que o motor precisa da persistência.
type Store interface {
	GetConversation(ctx context.Context, tenantID string, id int64) (domain.Conversation, error)
	ConversationState(ctx context.Context, tenantID string, conversationID int64) (domain.ConversationState, error)
	SetState(ctx context.Context, tenantID string, conversationID int64, state domain.ConversationState) error
	EnsureConversation(ctx context.Context, tenantID string, channel domain.Channel, chatID, phone string) (domain.Conversation, error)
	SaveOutgoing(ctx context.Context, msg domain.Message, keepUnread bool) (domain.Message, error)
	SaveRun(ctx context.Context, run domain.Run) (domain.Run, error)
	SaveLead(ctx context.Context, lead domain.Lead) (domain.Lead, error)
	CreateHandoff(ctx context.Context, handoff domain.Handoff) (domain.Handoff, bool, error)
	SaveSession(ctx context.Context, status domain.SessionStatus) error
}

// Options são as dependências do motor.
type Options struct {
	Tenant  *config.Tenant
	Store   Store
	Decider domain.Decider
	// Sender, Session e Notifier nil significam WhatsApp desligado e webhook não
	// configurado. Não atribua um ponteiro nil: a interface deixaria de ser nil.
	Sender   domain.Sender
	Session  domain.SessionProvider
	Notifier domain.Notifier
	// Allowlist são os únicos números que recebem envios pedidos pelo cérebro;
	// vazia não restringe.
	Allowlist []string
	// Logger é opcional; o padrão é slog.Default().
	Logger *slog.Logger

	// Opcionais, para os testes: o relógio, o sorteio de um número em [0, n) e a
	// espera, que devolve o erro do contexto se ele acabar antes.
	Now    func() time.Time
	Random func(n int64) int64
	Sleep  func(ctx context.Context, d time.Duration) error
}

// Engine é o motor de um cliente. É seguro para uso concorrente.
type Engine struct {
	tenant    *config.Tenant
	store     Store
	decider   domain.Decider
	sender    domain.Sender
	session   domain.SessionProvider
	notifier  domain.Notifier
	allowlist []string
	log       *slog.Logger
	now       func() time.Time
	random    func(int64) int64

	queue   *queue
	limiter *limiter

	// ctx é cancelado quando o prazo de Shutdown acaba.
	ctx    context.Context
	cancel context.CancelFunc
}

// New monta o motor.
func New(opts Options) (*Engine, error) {
	if opts.Tenant == nil || opts.Store == nil || opts.Decider == nil {
		return nil, errors.New("motor sem tenant, store ou decisor")
	}
	if opts.Sender == nil {
		opts.Sender = noSender{}
	}
	if opts.Session == nil {
		opts.Session = noSession{}
	}
	if opts.Notifier == nil {
		opts.Notifier = noNotifier{}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Random == nil {
		opts.Random = mathrand.Int64N
	}
	if opts.Sleep == nil {
		opts.Sleep = sleep
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Engine{
		tenant:    opts.Tenant,
		store:     opts.Store,
		decider:   opts.Decider,
		sender:    opts.Sender,
		session:   opts.Session,
		notifier:  opts.Notifier,
		allowlist: slices.Clone(opts.Allowlist),
		log:       opts.Logger.With("componente", "motor"),
		now:       opts.Now,
		random:    opts.Random,
		queue:     newQueue(),
		limiter:   newLimiter(opts.Tenant.Pace.MaxPerMinute, opts.Now, opts.Sleep),
		ctx:       ctx,
		cancel:    cancel,
	}, nil
}

// Submit põe uma mensagem recebida na fila da conversa dela, sem bloquear.
// Mensagens da mesma conversa são processadas em ordem, uma por vez.
func (e *Engine) Submit(msg domain.IncomingMessage) {
	msg.TenantID = e.tenant.ID
	accepted := e.queue.push(conversationKey(msg), func() {
		if e.ctx.Err() != nil {
			e.log.Warn("mensagem descartada no encerramento", "id", msg.ID)
			return
		}
		// O erro já foi registrado no log.
		_, _, _ = e.process(e.ctx, msg)
	})
	if !accepted {
		e.log.Warn("mensagem recusada: motor encerrado", "id", msg.ID)
	}
}

// Simulation é o resultado de uma mensagem do simulador.
type Simulation struct {
	Decision domain.Decision `json:"decision"`
	// Reply é o texto que seria enviado à pessoa; vazio se nada seria.
	Reply string `json:"reply"`
	// State é o estado da conversa depois da rodada; vazio se não há conversa.
	State domain.ConversationState `json:"state"`
}

// Simulate processa uma mensagem como se tivesse chegado de from, pelo mesmo
// caminho e fila das reais. Grava tudo, mas não espera, não envia, não notifica
// e não grava lead. Se ctx acabar, a rodada continua e o resultado se perde.
func (e *Engine) Simulate(ctx context.Context, from, text string) (Simulation, error) {
	phone := domain.NormalizePhone(from)
	if phone == "" {
		return Simulation{}, ErrInvalidPhone
	}
	msg := domain.IncomingMessage{
		TenantID:  e.tenant.ID,
		ID:        "sim-" + randomID(),
		Channel:   domain.ChannelSimulator,
		ChatID:    "sim:" + phone,
		From:      phone,
		Text:      text,
		Timestamp: e.now(),
	}

	type outcome struct {
		simulation Simulation
		err        error
	}
	done := make(chan outcome, 1)
	accepted := e.queue.push(conversationKey(msg), func() {
		if e.ctx.Err() != nil {
			done <- outcome{err: ErrClosed}
			return
		}
		simulation, err := e.simulate(e.ctx, msg)
		done <- outcome{simulation, err}
	})
	if !accepted {
		return Simulation{}, ErrClosed
	}
	select {
	case result := <-done:
		return result.simulation, result.err
	case <-ctx.Done():
		return Simulation{}, ctx.Err()
	}
}

func (e *Engine) simulate(ctx context.Context, msg domain.IncomingMessage) (Simulation, error) {
	decision, delivery, err := e.process(ctx, msg)
	if err != nil {
		return Simulation{}, err
	}
	simulation := Simulation{Decision: decision}
	if delivery == domain.DeliverySimulated {
		simulation.Reply = decision.Reply
	}
	if decision.ConversationID != 0 {
		ctx, cancel := detached(ctx)
		defer cancel()
		simulation.State, err = e.store.ConversationState(ctx, e.tenant.ID, decision.ConversationID)
		if err != nil {
			return Simulation{}, fmt.Errorf("ler o estado da conversa: %w", err)
		}
	}
	return simulation, nil
}

// Shutdown para de aceitar e espera o que está em andamento, inclusive as filas.
// Se ctx acabar antes, cancela o que falta, espera terminar e devolve o erro
// dele. O que ainda não tinha começado é descartado.
func (e *Engine) Shutdown(ctx context.Context) error {
	idle := e.queue.close()
	select {
	case <-idle:
		e.cancel()
		return nil
	case <-ctx.Done():
	}
	// Os dois casos podem estar prontos: nada pendente não é erro.
	select {
	case <-idle:
		e.cancel()
		return nil
	default:
	}
	e.cancel()
	<-idle
	return fmt.Errorf("motor encerrado antes de terminar o que estava em andamento: %w", ctx.Err())
}

func conversationKey(msg domain.IncomingMessage) string {
	return string(msg.Channel) + "\x00" + strings.TrimSpace(msg.ChatID)
}

// detached é o contexto das gravações: sobrevive ao cancelamento de ctx.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
}

func randomID() string {
	var b [16]byte
	rand.Read(b[:]) // nunca devolve erro
	return hex.EncodeToString(b[:])
}

// noSender é o envio com o WhatsApp desligado.
type noSender struct{}

func (noSender) SendText(context.Context, string, string, domain.SendOptions) (string, error) {
	return "", ErrNotConnected
}

func (noSender) MarkRead(context.Context, string, []string) error { return ErrNotConnected }

func (noSender) ResolvePhone(context.Context, string) (string, error) { return "", ErrNotConnected }

type noSession struct{}

func (noSession) Status() domain.SessionStatus {
	return domain.SessionStatus{State: domain.SessionDisabled}
}

type noNotifier struct{}

func (noNotifier) Notify(domain.Event) error { return domain.ErrNotifierDisabled }
