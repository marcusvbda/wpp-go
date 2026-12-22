package whatsapp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"wpp-go/internal/domain"
)

// fakeClient faz o papel da biblioteca: os testes disparam os eventos.
type fakeClient struct {
	mu          sync.Mutex
	id          *types.JID
	handler     whatsmeow.EventHandler
	connects    int
	disconnects int
	connectErr  error
	// attempts traz o que cada canal de pareamento entrega antes de fechar;
	// esgotada a lista, o canal fica aberto.
	attempts  [][]whatsmeow.QRChannelItem
	qrCalls   int
	pairPhone []string
	pairErr   error
	messaging // troca de mensagens, em send_test.go
}

func (f *fakeClient) AddEventHandler(handler whatsmeow.EventHandler) uint32 {
	f.handler = handler
	return 1
}

func (f *fakeClient) OwnID() *types.JID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.id
}

func (f *fakeClient) GetQRChannel(context.Context) (<-chan whatsmeow.QRChannelItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan whatsmeow.QRChannelItem, 8)
	if f.qrCalls < len(f.attempts) {
		for _, item := range f.attempts[f.qrCalls] {
			ch <- item
		}
		close(ch)
	}
	f.qrCalls++
	return ch, nil
}

func (f *fakeClient) ConnectContext(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connects++
	return f.connectErr
}

func (f *fakeClient) Disconnect() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disconnects++
}

func (f *fakeClient) PairPhone(_ context.Context, phone string, _ bool, _ whatsmeow.PairClientType, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pairPhone = append(f.pairPhone, phone+" "+name)
	return "ABCD-EFGH", f.pairErr
}

type fakeTimer struct {
	fire    func()
	after   time.Duration
	stopped bool
}

type closer struct{ closed int }

func (c *closer) Close() error { c.closed++; return nil }

type harness struct {
	t         *testing.T
	transport *Transport
	client    *fakeClient
	db        *closer
	terminal  *bytes.Buffer

	mu     sync.Mutex
	events []domain.SessionEvent
	timers []*fakeTimer
}

func newHarness(t *testing.T, client *fakeClient, opts Options) *harness {
	h := &harness{t: t, client: client, db: &closer{}, terminal: &bytes.Buffer{}}
	opts.Logger = slog.New(slog.DiscardHandler)
	opts.Terminal = h.terminal
	h.transport = New(opts, nil, func(event domain.SessionEvent) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.events = append(h.events, event)
	})
	h.transport.open = func(context.Context) (waClient, io.Closer, error) { return client, h.db, nil }
	h.transport.pairRetryDelay = time.Millisecond
	h.transport.session.afterFunc = func(d time.Duration, f func()) func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		timer := &fakeTimer{fire: f, after: d}
		h.timers = append(h.timers, timer)
		return func() bool { timer.stopped = true; return true }
	}
	t.Cleanup(h.transport.Stop)
	return h
}

func (h *harness) start() {
	h.t.Helper()
	if err := h.transport.Start(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

// wait espera o que roda em segundo plano terminar.
func (h *harness) wait() { h.transport.done.Wait() }

func (h *harness) emit(event any) { h.client.handler(event) }

func (h *harness) timer() *fakeTimer {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.timers) == 0 {
		h.t.Fatal("nenhum temporizador armado")
	}
	return h.timers[len(h.timers)-1]
}

func (h *harness) alerts() (n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, event := range h.events {
		if event.Prolonged {
			n++
		}
	}
	return n
}

func (h *harness) last() domain.SessionEvent {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.events) == 0 {
		h.t.Fatal("nenhum evento")
	}
	return h.events[len(h.events)-1]
}

func (h *harness) wantState(state domain.SessionState) {
	h.t.Helper()
	if got := h.transport.Status().State; got != state {
		h.t.Fatalf("estado = %q, quero %q", got, state)
	}
}

func pairedClient() *fakeClient {
	id := types.NewJID("5511999990000", types.DefaultUserServer)
	return &fakeClient{id: &id}
}

func TestConnected(t *testing.T) {
	h := newHarness(t, pairedClient(), Options{})
	h.start()
	h.wait()
	h.wantState(domain.SessionConnecting)
	if h.client.connects != 1 || h.client.qrCalls != 0 {
		t.Fatalf("connects = %d, qrCalls = %d", h.client.connects, h.client.qrCalls)
	}

	h.emit(&events.Connected{})

	status := h.transport.Status()
	if status.State != domain.SessionConnected || status.Phone != "5511999990000" || status.Since.IsZero() {
		t.Fatalf("status = %+v", status)
	}
	if !h.timer().stopped {
		t.Fatal("o alerta continuou armado depois de conectar")
	}
	if event := h.last(); event.State != domain.SessionConnected || event.Permanent || event.Prolonged {
		t.Fatalf("evento = %+v", event)
	}
}

func TestDropAndReturn(t *testing.T) {
	h := newHarness(t, pairedClient(), Options{})
	h.start()
	h.emit(&events.Connected{})

	h.emit(&events.Disconnected{})
	h.wantState(domain.SessionDisconnected)
	if event := h.last(); event.Permanent || event.Reason == "" {
		t.Fatalf("evento = %+v", event)
	}
	timer := h.timer()

	h.emit(&events.Connected{})
	h.wantState(domain.SessionConnected)
	if !timer.stopped {
		t.Fatal("o alerta continuou armado depois de reconectar")
	}
	// Disparo que já estava a caminho quando o temporizador foi parado.
	timer.fire()
	if h.alerts() != 0 {
		t.Fatal("alertou depois de reconectar")
	}
	h.wait()
	if h.client.connects != 1 {
		t.Fatalf("connects = %d: quem reconecta é a biblioteca", h.client.connects)
	}
}

func TestSingleAlertPerLongDisconnection(t *testing.T) {
	h := newHarness(t, pairedClient(), Options{DisconnectAlertAfter: time.Minute})
	h.start()
	h.emit(&events.Connected{})
	before := len(h.timers)

	h.emit(&events.Disconnected{})
	since := h.transport.Status().Since
	h.emit(&events.Disconnected{}) // tentativa de reconexão que falhou
	if len(h.timers) != before+1 || h.timer().after != time.Minute {
		t.Fatalf("temporizadores = %d, prazo = %v", len(h.timers)-before, h.timer().after)
	}
	if !h.transport.Status().Since.Equal(since) {
		t.Fatal("Since avançou sem mudar de estado")
	}

	h.timer().fire()
	if event := h.last(); !event.Prolonged || event.Permanent || event.State != domain.SessionDisconnected {
		t.Fatalf("evento = %+v", event)
	}
	h.emit(&events.Disconnected{})
	if h.alerts() != 1 || len(h.timers) != before+1 {
		t.Fatalf("alertas = %d, temporizadores = %d", h.alerts(), len(h.timers)-before)
	}

	// Ao reconectar o alerta é rearmado.
	h.emit(&events.Connected{})
	h.emit(&events.Disconnected{})
	h.timer().fire()
	if h.alerts() != 2 {
		t.Fatalf("alertas = %d, quero 2", h.alerts())
	}
}

func TestAlertWhenNeverConnects(t *testing.T) {
	h := newHarness(t, pairedClient(), Options{})
	h.start()
	if h.timer().after != 5*time.Minute {
		t.Fatalf("prazo padrão = %v", h.timer().after)
	}
	h.timer().fire()
	if h.alerts() != 1 {
		t.Fatalf("alertas = %d", h.alerts())
	}
}

func TestPermanentDisconnect(t *testing.T) {
	cases := []struct {
		name  string
		event any
		state domain.SessionState
	}{
		{"logout", &events.LoggedOut{Reason: events.ConnectFailureLoggedOut}, domain.SessionLoggedOut},
		{"sessão substituída", &events.StreamReplaced{}, domain.SessionDisconnected},
		{"banimento temporário", &events.TemporaryBan{Code: events.TempBanBlockedByUsers}, domain.SessionDisconnected},
		{"cliente desatualizado", &events.ClientOutdated{}, domain.SessionDisconnected},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, pairedClient(), Options{})
			h.start()
			h.emit(&events.Connected{})
			h.emit(&events.Disconnected{})
			timer := h.timer()

			h.emit(c.event)

			h.wantState(c.state)
			event := h.last()
			if !event.Permanent || event.State != c.state || event.Reason == "" {
				t.Fatalf("evento = %+v", event)
			}
			total := len(h.events)
			h.emit(&events.Disconnected{})
			timer.fire()
			h.wantState(c.state)
			h.wait()
			h.transport.Stop()
			if !timer.stopped || len(h.events) != total || h.client.connects != 1 {
				t.Fatalf("parado = %v, eventos a mais = %d, connects = %d",
					timer.stopped, len(h.events)-total, h.client.connects)
			}
		})
	}
}

func TestConnectErrorIsPermanent(t *testing.T) {
	client := pairedClient()
	client.connectErr = errors.New("recusado")
	h := newHarness(t, client, Options{})
	h.start()
	h.wait()
	h.wantState(domain.SessionDisconnected)
	if !h.last().Permanent {
		t.Fatalf("evento = %+v", h.last())
	}
}

func TestStop(t *testing.T) {
	h := newHarness(t, pairedClient(), Options{})
	h.start()
	h.emit(&events.Connected{})

	h.transport.Stop()
	h.transport.Stop()

	h.wantState(domain.SessionDisconnected)
	if h.db.closed != 1 || h.client.disconnects == 0 {
		t.Fatalf("banco fechado %d vezes, disconnects = %d", h.db.closed, h.client.disconnects)
	}
	total := len(h.events)
	h.emit(&events.Connected{})
	h.wantState(domain.SessionDisconnected)
	if len(h.events) != total {
		t.Fatal("emitiu evento depois de Stop")
	}
	if err := h.transport.Start(context.Background()); err == nil {
		t.Fatal("Start depois de Stop deveria falhar")
	}
}

func TestDisabled(t *testing.T) {
	var provider domain.SessionProvider = Disabled{}
	if got := provider.Status().State; got != domain.SessionDisabled {
		t.Fatalf("estado = %q", got)
	}
}
