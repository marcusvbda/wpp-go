// Package whatsapp é o transporte do WhatsApp: cuida da sessão, do pareamento,
// da reconexão, do estado da conexão e da troca de mensagens. É o único pacote
// que importa whatsmeow e não sabe nada sobre o atendimento que roda por cima.
package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"wpp-go/internal/domain"
)

const (
	defaultDisconnectAlertAfter = 5 * time.Minute
	defaultPairRetryDelay       = 3 * time.Second
)

// Options configura o transporte.
type Options struct {
	// DataDir é a pasta onde fica o banco da sessão (whatsapp.db).
	DataDir string
	// PairPhone, se preenchido, pareia por código em vez de QR.
	PairPhone string
	// DisconnectAlertAfter é quanto uma desconexão dura antes do alerta.
	// Zero usa 5 minutos.
	DisconnectAlertAfter time.Duration
	// Logger recebe os logs do transporte e da biblioteca. Nil usa o padrão.
	Logger *slog.Logger
	// Terminal é onde o QR e o código de pareamento são desenhados. Nil usa a
	// saída padrão.
	Terminal io.Writer
}

// waClient é o que o transporte usa do cliente do WhatsApp, para os testes
// rodarem sem rede.
type waClient interface {
	messenger
	AddEventHandler(handler whatsmeow.EventHandler) uint32
	// OwnID é o número pareado, ou nil se ainda não houve pareamento.
	OwnID() *types.JID
	GetQRChannel(ctx context.Context) (<-chan whatsmeow.QRChannelItem, error)
	ConnectContext(ctx context.Context) error
	Disconnect()
	PairPhone(ctx context.Context, phone string, showPushNotification bool,
		clientType whatsmeow.PairClientType, clientDisplayName string) (string, error)
}

// Transport mantém a conexão com o WhatsApp.
type Transport struct {
	opts      Options
	log       *slog.Logger
	onMessage func(domain.IncomingMessage)
	session   *sessionTracker
	inbox     *inbox
	origins   *origins

	presence sync.Mutex // protege typing
	typing   int        // envios mostrando "digitando" agora

	// Trocados nos testes.
	open           func(ctx context.Context) (waClient, io.Closer, error)
	pairRetryDelay time.Duration
	sleep          func(context.Context, time.Duration) error

	mu      sync.Mutex // protege os campos abaixo
	started bool
	stopped bool
	client  waClient
	db      io.Closer
	cancel  context.CancelFunc
	done    sync.WaitGroup
}

var _ domain.SessionProvider = (*Transport)(nil)

// New cria o transporte; nada é aberto antes de Start.
//
// onMessage recebe as mensagens que chegam e onSession, cada mudança da sessão,
// uma por vez e na ordem em que aconteceram. Os dois podem ser nil e não podem
// chamar Stop. onMessage roda numa goroutine própria, então demorar só atrasa as
// mensagens seguintes; onSession não deve demorar.
func New(opts Options, onMessage func(domain.IncomingMessage), onSession func(domain.SessionEvent)) *Transport {
	if opts.DisconnectAlertAfter <= 0 {
		opts.DisconnectAlertAfter = defaultDisconnectAlertAfter
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Terminal == nil {
		opts.Terminal = os.Stdout
	}
	t := &Transport{
		opts:           opts,
		log:            opts.Logger.With("componente", "whatsapp"),
		onMessage:      onMessage,
		session:        newSessionTracker(opts.DisconnectAlertAfter, onSession),
		pairRetryDelay: defaultPairRetryDelay,
		sleep:          sleep,
		inbox:          newInbox(),
		origins:        newOrigins(originLimit),
	}
	t.open = t.openClient
	return t
}

// Status informa a situação da sessão.
func (t *Transport) Status() domain.SessionStatus {
	return t.session.snapshot()
}

// Start abre a sessão e conecta em segundo plano: não espera o pareamento. O
// erro só cobre a abertura da sessão. ctx vale para essa abertura; a conexão
// dura até Stop.
func (t *Transport) Start(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.started || t.stopped {
		return errors.New("whatsapp: o transporte só pode ser iniciado uma vez")
	}
	client, db, err := t.open(ctx)
	if err != nil {
		return fmt.Errorf("whatsapp: %w", err)
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	t.started, t.client, t.db, t.cancel = true, client, db, cancel
	client.AddEventHandler(t.handleEvent)

	if t.onMessage != nil {
		t.done.Add(1)
		go func() {
			defer t.done.Done()
			t.inbox.run(runCtx, t.onMessage)
		}()
	}

	id := client.OwnID()
	if id == nil {
		t.session.awaitingPairing("sessão não pareada")
	} else {
		t.session.connecting(id.User)
	}
	t.done.Add(1)
	go func() {
		defer t.done.Done()
		if id == nil {
			t.pair(runCtx, client)
		} else {
			t.connect(runCtx, client)
		}
	}()
	return nil
}

// Stop desconecta e fecha o banco da sessão. Pode ser chamado mais de uma vez.
func (t *Transport) Stop() {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.stopped {
		return
	}
	t.stopped = true
	if !t.started {
		return
	}
	t.session.stop("serviço encerrado")
	t.cancel()
	t.client.Disconnect()
	t.done.Wait()
	// De novo: a conexão em andamento pode ter terminado depois do primeiro.
	t.client.Disconnect()
	if err := t.db.Close(); err != nil {
		t.log.Warn("falha ao fechar o banco da sessão", "erro", err)
	}
}

// connect conecta uma sessão já pareada. Daí em diante quem reconecta é a
// biblioteca.
func (t *Transport) connect(ctx context.Context, client waClient) {
	if err := client.ConnectContext(ctx); err != nil && ctx.Err() == nil {
		// Só chega aqui o erro que a biblioteca não vai tentar de novo.
		t.log.Error("falha ao conectar; reinicie o serviço", "erro", maskError(err))
		t.session.permanent(domain.SessionDisconnected, "falha ao conectar: "+err.Error())
	}
}

// handleEvent é a entrada de todos os eventos da biblioteca.
func (t *Transport) handleEvent(raw any) {
	switch evt := raw.(type) {
	case *events.Connected:
		var phone string
		if client := t.currentClient(); client != nil {
			if id := client.OwnID(); id != nil {
				phone = id.User
			}
		}
		t.log.Info("conectado", "numero", domain.MaskPhone(phone))
		t.session.connected(phone)
	case *events.PairSuccess:
		// A biblioteca ainda vai reconectar com a sessão nova.
		t.log.Info("pareamento concluído", "numero", domain.MaskPhone(evt.ID.User))
		t.session.connecting(evt.ID.User)
	case *events.Disconnected:
		t.log.Warn("desconectado; a biblioteca vai reconectar")
		t.session.disconnected("conexão perdida")
	case *events.PairCodeRefresh:
		t.log.Warn("o celular pediu um código novo; reinicie o serviço para gerar outro")
	case events.PermanentDisconnect:
		t.handlePermanentDisconnect(evt)
	case *events.Message:
		// O histórico sincronizado chega como *events.HistorySync, ignorado.
		t.receive(evt)
	}
}

func (t *Transport) handlePermanentDisconnect(evt events.PermanentDisconnect) {
	reason := evt.PermanentDisconnectDescription()
	state := domain.SessionDisconnected
	if _, loggedOut := evt.(*events.LoggedOut); loggedOut {
		state = domain.SessionLoggedOut
		t.log.Error("sessão encerrada pelo WhatsApp; reinicie o serviço para parear de novo", "motivo", reason)
	} else {
		t.log.Error("desconexão definitiva, sem reconexão automática", "motivo", reason)
	}
	t.session.permanent(state, reason)
}

// currentClient devolve o cliente sem travar t.mu, que Stop segura enquanto
// espera a biblioteca. client só é escrito em Start, antes de registrar
// handleEvent.
func (t *Transport) currentClient() waClient {
	return t.client
}
