package engine

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"wpp-go/internal/config"
	"wpp-go/internal/domain"
	"wpp-go/internal/notify"
	"wpp-go/internal/store"
)

const (
	tenantID    = "loja"
	person      = "5511999990001"
	other       = "5511999990002"
	team        = "5511888880000"
	ownPhone    = "5511777770000"
	handoffText = "vou chamar uma pessoa"
)

var ctx = context.Background()

// clock é um relógio parado, que só anda quando alguém "espera".
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return nil
}

type sent struct {
	chatID, text string
	opts         domain.SendOptions
	at           time.Time
}

type fakeSender struct {
	clock *clock
	// waiting é chamado no lugar da espera, antes de BeforeSend.
	waiting    func(ctx context.Context, chatID string) error
	sendErr    error
	resolveErr error

	mu       sync.Mutex
	sent     []sent
	read     []string
	attempts int
	resolved int
}

func (s *fakeSender) SendText(ctx context.Context, chatID, text string, opts domain.SendOptions) (string, error) {
	if s.waiting != nil {
		if err := s.waiting(ctx, chatID); err != nil {
			return "", err
		}
	}
	if opts.BeforeSend != nil {
		if err := opts.BeforeSend(ctx); err != nil {
			return "", err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts++
	if s.sendErr != nil {
		return "", s.sendErr
	}
	s.sent = append(s.sent, sent{chatID, text, opts, s.clock.Now()})
	return "out-" + strconv.Itoa(len(s.sent)), nil
}

func (s *fakeSender) MarkRead(_ context.Context, _ string, ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.read = append(s.read, ids...)
	return nil
}

func (s *fakeSender) ResolvePhone(_ context.Context, phone string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resolved++
	return chatOf(phone), s.resolveErr
}

func (s *fakeSender) texts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	texts := []string{}
	for _, m := range s.sent {
		texts = append(texts, m.chatID+" "+m.text)
	}
	return texts
}

type fakeSession struct{ state domain.SessionState }

func (s *fakeSession) Status() domain.SessionStatus {
	return domain.SessionStatus{State: s.state, Phone: ownPhone}
}

type fakeNotifier struct {
	err    error
	mu     sync.Mutex
	events []domain.Event
}

func (n *fakeNotifier) Notify(e domain.Event) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.events = append(n.events, e)
	return n.err
}

func (n *fakeNotifier) types() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	types := []string{}
	for _, e := range n.events {
		types = append(types, e.Type)
	}
	return types
}

// fakeDecider faz o essencial dos filtros (allowlist, repetição e estado) sobre o
// store e delega o resto a decide. Sem decide, responde "eco: <texto>".
type fakeDecider struct {
	store     *store.Store
	allowlist []string
	decide    func(domain.IncomingMessage) domain.Decision
	err       error // devolvido depois de gravar a mensagem
}

func (d *fakeDecider) Handle(ctx context.Context, msg domain.IncomingMessage) (domain.Decision, error) {
	ignore := func(code domain.ReasonCode, id int64) domain.Decision {
		return domain.Decision{Kind: domain.DecisionIgnore, Source: domain.SourceFilter, ReasonCode: code, ConversationID: id}
	}
	switch {
	case msg.IsFromMe:
		return ignore(domain.ReasonOwnMessage, 0), nil
	case msg.IsGroup:
		return ignore(domain.ReasonGroup, 0), nil
	case len(d.allowlist) > 0 && !slices.Contains(d.allowlist, msg.From):
		return ignore(domain.ReasonNotAllowed, 0), nil
	}
	conversation, saved, err := d.store.SaveIncoming(ctx, msg)
	if err != nil {
		return domain.Decision{}, err
	}
	if !saved {
		return ignore(domain.ReasonDuplicate, conversation.ID), nil
	}
	if d.err != nil {
		return domain.Decision{ConversationID: conversation.ID}, d.err
	}
	if conversation.State != domain.StateBot {
		return ignore(domain.ReasonHumanActive, conversation.ID), nil
	}
	decision := replyWith("eco: " + msg.Text)
	if d.decide != nil {
		decision = d.decide(msg)
	}
	decision.ConversationID = conversation.ID
	return decision, nil
}

func replyWith(text string, actions ...domain.Action) domain.Decision {
	return domain.Decision{
		Kind: domain.DecisionReply, Source: domain.SourceAgent, ReasonCode: domain.ReasonAgentReply,
		Reply: text, Actions: actions,
	}
}

func handoffDecision(actions ...domain.Action) domain.Decision {
	return domain.Decision{
		Kind: domain.DecisionHandoff, Source: domain.SourceAgent, ReasonCode: domain.ReasonAgentHandoff,
		Reason: "pediu uma pessoa", Summary: "resumo do caso", Reply: handoffText, Actions: actions,
	}
}

func sendAction(to, text string) domain.Action {
	return domain.Action{Type: domain.ActionSendMessage, To: to, Text: text, Status: domain.ActionPending}
}

func eventAction(name string) domain.Action {
	return domain.Action{Type: domain.ActionEvent, Name: name, Data: map[string]any{"a": "b"}, Status: domain.ActionPending}
}

func leadAction() domain.Action {
	return domain.Action{Type: domain.ActionLead, Name: "visita", Text: "Ana", Status: domain.ActionPending}
}

type harness struct {
	t        *testing.T
	engine   *Engine
	store    *store.Store
	path     string
	clock    *clock
	sender   *fakeSender
	session  *fakeSession
	notifier *fakeNotifier
	decider  *fakeDecider
}

// newHarness monta o motor; change ajusta as opções antes.
func newHarness(t *testing.T, change ...func(*Options)) *harness {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app.db")
	st, err := store.Open(ctx, path)
	check(t, err)
	t.Cleanup(func() { st.Close() })

	c := &clock{now: time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)}
	h := &harness{
		t: t, store: st, path: path, clock: c,
		sender:   &fakeSender{clock: c},
		session:  &fakeSession{state: domain.SessionConnected},
		notifier: &fakeNotifier{},
		decider:  &fakeDecider{store: st},
	}
	opts := Options{
		Tenant: &config.Tenant{
			ID:       tenantID,
			Handoff:  config.TenantHandoff{Contact: "plantão"},
			Messages: config.Messages{Handoff: handoffText},
			Pace: config.Pace{
				MinDelay: 2 * time.Second, MaxDelay: 6 * time.Second,
				TypingPerChar: 100 * time.Millisecond, MaxTyping: 3 * time.Second,
				MaxPerMinute: 10,
			},
		},
		Store: st, Decider: h.decider, Sender: h.sender, Session: h.session, Notifier: h.notifier,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    c.Now, Sleep: c.Sleep,
	}
	for _, f := range change {
		f(&opts)
	}
	h.decider.allowlist = opts.Allowlist
	h.engine, err = New(opts)
	check(t, err)
	t.Cleanup(h.drain)
	return h
}

// drain espera as filas terminarem; depois dela o motor não aceita mais nada.
func (h *harness) drain() {
	h.t.Helper()
	deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := h.engine.Shutdown(deadline); err != nil {
		h.t.Errorf("Shutdown: %v", err)
	}
}

// runs devolve as rodadas, da mais antiga para a mais recente.
func (h *harness) runs() []domain.Run {
	h.t.Helper()
	runs, _, err := h.store.ListRuns(ctx, tenantID, store.RunFilter{})
	check(h.t, err)
	slices.Reverse(runs)
	return runs
}

// conversation devolve o detalhe da conversa de um chat.
func (h *harness) conversation(chatID string) store.ConversationDetail {
	h.t.Helper()
	list, _, err := h.store.ListConversations(ctx, tenantID, store.Page{})
	check(h.t, err)
	for _, c := range list {
		if c.ChatID == chatID {
			detail, err := h.store.ConversationDetail(ctx, tenantID, c.ID)
			check(h.t, err)
			return detail
		}
	}
	h.t.Fatalf("conversa %s não existe", chatID)
	return store.ConversationDetail{}
}

func (h *harness) count(table string) int {
	h.t.Helper()
	db, err := sql.Open("sqlite", h.path)
	check(h.t, err)
	defer db.Close()
	var n int
	check(h.t, db.QueryRow("SELECT count(*) FROM "+table).Scan(&n))
	return n
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func equal[T comparable](t *testing.T, got []T, want ...T) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("veio %v, esperado %v", got, want)
	}
}

func chatOf(phone string) string { return phone + "@s.whatsapp.net" }

func message(phone, id, text string) domain.IncomingMessage {
	return domain.IncomingMessage{
		ID: id, Channel: domain.ChannelWhatsApp, ChatID: chatOf(phone), From: phone, Text: text,
	}
}

func statuses(actions []domain.Action) []domain.ActionStatus {
	list := []domain.ActionStatus{}
	for _, a := range actions {
		list = append(list, a.Status)
	}
	return list
}

func TestOrderPerConversationAndParallelBetweenThem(t *testing.T) {
	h := newHarness(t)
	release, otherSent := make(chan struct{}), make(chan struct{})
	var first sync.Once
	h.sender.waiting = func(_ context.Context, chatID string) error {
		if chatID == chatOf(person) {
			first.Do(func() { <-release })
		} else {
			close(otherSent)
		}
		return nil
	}

	for _, id := range []string{"1", "2", "3"} {
		h.engine.Submit(message(person, id, id)) // não bloqueia
	}
	h.engine.Submit(message(other, "4", "4"))
	select {
	case <-otherSent:
	case <-time.After(5 * time.Second):
		t.Fatal("uma conversa parada segurou a outra")
	}
	close(release)
	h.drain()

	var texts []string
	for _, text := range h.sender.texts() {
		if strings.HasPrefix(text, chatOf(person)) {
			texts = append(texts, strings.TrimPrefix(text, chatOf(person)+" "))
		}
	}
	equal(t, texts, "eco: 1", "eco: 2", "eco: 3")
}

func TestReplyPaceAndPersistence(t *testing.T) {
	for _, random := range []func(int64) int64{
		func(int64) int64 { return 0 },
		func(n int64) int64 { return n - 1 },
		nil, // o sorteio de verdade
	} {
		h := newHarness(t, func(o *Options) { o.Random = random })
		h.engine.Submit(message(person, "1", "oi"))
		h.engine.Submit(message(person, "2", strings.Repeat("á", 100)))
		h.drain()

		for _, m := range h.sender.sent {
			if m.opts.Delay < 2*time.Second || m.opts.Delay > 6*time.Second || m.opts.BeforeSend == nil {
				t.Fatalf("atraso %v fora dos limites ou sem conferência", m.opts.Delay)
			}
		}
		// 7 caracteres a 100ms; o segundo bate no teto.
		equal(t, []time.Duration{h.sender.sent[0].opts.Typing, h.sender.sent[1].opts.Typing},
			700*time.Millisecond, 3*time.Second)
		equal(t, h.sender.read, "1", "2")

		detail := h.conversation(chatOf(person))
		if detail.Conversation.Unread != 0 || len(detail.Messages) != 4 {
			t.Fatalf("conversa inesperada: %+v", detail)
		}
		out := detail.Messages[1]
		if out.Author != domain.AuthorBot || out.Status != domain.MessageSent || out.ExternalID != "out-1" {
			t.Fatalf("mensagem enviada inesperada: %+v", out)
		}
		if runs := h.runs(); runs[0].Delivery != domain.DeliverySent || runs[0].MessageID != "1" || runs[0].TenantID != tenantID {
			t.Fatalf("rodada inesperada: %+v", runs[0])
		}
	}
}

func TestPerMinuteLimitWaitsInsteadOfDropping(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Tenant.Pace.MaxPerMinute = 2 })
	start := h.clock.Now()
	for i := range 5 {
		h.engine.Submit(message(person, strconv.Itoa(i), "oi"))
	}
	h.drain()

	var offsets []time.Duration
	for _, m := range h.sender.sent {
		offsets = append(offsets, m.at.Sub(start))
	}
	equal(t, offsets, 0, 0, time.Minute, time.Minute, 2*time.Minute)
}

func TestTakeoverDuringWaitPreventsSend(t *testing.T) {
	h := newHarness(t)
	h.sender.waiting = func(context.Context, string) error {
		return h.engine.Takeover(ctx, 1)
	}
	h.engine.Submit(message(person, "1", "oi"))
	h.drain()

	equal(t, h.sender.texts())
	if got := h.runs()[0].Delivery; got != domain.DeliverySuppressed {
		t.Fatalf("entrega %q", got)
	}
	if detail := h.conversation(chatOf(person)); len(detail.Messages) != 1 {
		t.Fatalf("nada deveria ter sido gravado como enviado: %+v", detail.Messages)
	}
}

func TestRepeatedMessageSendsOnce(t *testing.T) {
	h := newHarness(t)
	h.engine.Submit(message(person, "1", "oi"))
	h.engine.Submit(message(person, "1", "oi"))
	h.drain()

	equal(t, h.sender.texts(), chatOf(person)+" eco: oi")
	runs := h.runs()
	if len(runs) != 2 || runs[1].ReasonCode != domain.ReasonDuplicate || runs[1].Delivery != domain.DeliveryNone {
		t.Fatalf("rodadas: %+v", runs)
	}
	equal(t, h.sender.read, "1")
}

func TestOwnAndGroupMessagesLeaveNoRun(t *testing.T) {
	h := newHarness(t)
	own, group := message(person, "1", "a"), message(person, "2", "b")
	own.IsFromMe, group.IsGroup = true, true
	h.engine.Submit(own)
	h.engine.Submit(group)
	h.drain()

	equal(t, h.sender.texts())
	if runs := h.runs(); len(runs) != 0 {
		t.Fatalf("rodadas: %+v", runs)
	}
}

func TestHandoffSendsOnceChangesStateAndNotifies(t *testing.T) {
	h := newHarness(t)
	h.decider.decide = func(domain.IncomingMessage) domain.Decision { return handoffDecision() }
	h.engine.Submit(message(person, "1", "quero uma pessoa"))
	h.engine.Submit(message(person, "2", "alô"))
	h.drain()

	equal(t, h.sender.texts(), chatOf(person)+" "+handoffText)
	equal(t, h.notifier.types(), domain.EventHandoffCreated)
	data := h.notifier.events[0].Data
	if data["summary"] != "resumo do caso" || data["contact"] != "plantão" || data["phone"] != person {
		t.Fatalf("dados do evento: %v", data)
	}
	detail := h.conversation(chatOf(person))
	if detail.Conversation.State != domain.StateHuman || detail.Conversation.Unread != 2 {
		t.Fatalf("conversa: %+v", detail.Conversation)
	}
	if len(detail.Handoffs) != 1 || detail.Handoffs[0].Summary != "resumo do caso" {
		t.Fatalf("handoffs: %+v", detail.Handoffs)
	}
	equal(t, h.sender.read) // fica não lida para quem assumir
}

func TestHandoffOfTakenConversationDoesNothing(t *testing.T) {
	h := newHarness(t)
	h.decider.decide = func(domain.IncomingMessage) domain.Decision {
		check(t, h.engine.Takeover(ctx, 1))
		return handoffDecision(sendAction(team, "aviso"))
	}
	h.engine.Submit(message(person, "1", "oi"))
	h.drain()

	equal(t, h.sender.texts())
	equal(t, h.notifier.types())
	run := h.runs()[0]
	equal(t, statuses(run.Actions), domain.ActionSuppressed)
	if run.Delivery != domain.DeliverySuppressed {
		t.Fatalf("entrega %q", run.Delivery)
	}
}

func TestSlowWebhookDoesNotDelayReply(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer server.Close()
	defer close(release)

	notifier, err := notify.New(notify.Options{
		URL: server.URL, Secret: "s", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	check(t, err)
	defer func() {
		expired, cancel := context.WithCancel(ctx)
		cancel()
		_ = notifier.Close(expired)
	}()

	h := newHarness(t, func(o *Options) { o.Notifier = notifier })
	h.decider.decide = func(domain.IncomingMessage) domain.Decision { return handoffDecision(eventAction("pedido")) }
	start := time.Now()
	h.engine.Submit(message(person, "1", "oi"))
	h.drain()

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("a resposta esperou o webhook: %v", elapsed)
	}
	equal(t, h.sender.texts(), chatOf(person)+" "+handoffText)
}

func TestRoundRepliesWritesToAnotherNumberAndFiresEvent(t *testing.T) {
	h := newHarness(t)
	h.decider.decide = func(domain.IncomingMessage) domain.Decision {
		return replyWith("pronto", sendAction(team, "aviso"), eventAction("pedido"), leadAction())
	}
	h.engine.Submit(message(person, "1", "oi"))
	h.drain()

	equal(t, h.sender.texts(), chatOf(team)+" aviso", chatOf(person)+" pronto")
	equal(t, h.notifier.types(), "pedido", domain.EventLeadCreated)
	equal(t, statuses(h.runs()[0].Actions), domain.ActionDone, domain.ActionQueued, domain.ActionDone)
	destination := h.conversation(chatOf(team))
	if destination.Conversation.Phone != team || len(destination.Messages) != 1 || destination.Messages[0].Text != "aviso" {
		t.Fatalf("conversa do destino: %+v", destination)
	}
	if n := h.count("leads"); n != 1 {
		t.Fatalf("leads: %d", n)
	}
}

func TestBlockedDestinations(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Allowlist = []string{person, ownPhone} })
	h.decider.decide = func(domain.IncomingMessage) domain.Decision {
		return replyWith("pronto", sendAction(team, "fora"), sendAction(ownPhone, "eu mesmo"))
	}
	h.engine.Submit(message(person, "1", "oi"))
	h.drain()

	equal(t, h.sender.texts(), chatOf(person)+" pronto")
	equal(t, statuses(h.runs()[0].Actions), domain.ActionBlocked, domain.ActionBlocked)
	if h.sender.resolved != 0 {
		t.Fatal("destino bloqueado não deveria nem ser consultado")
	}
}

func TestFailedActionsDoNotStopTheReply(t *testing.T) {
	h := newHarness(t)
	h.sender.resolveErr = errors.New("número sem WhatsApp")
	h.notifier.err = domain.ErrQueueFull
	h.decider.decide = func(domain.IncomingMessage) domain.Decision {
		return replyWith("pronto", sendAction(team, "aviso"), eventAction("pedido"), leadAction())
	}
	h.engine.Submit(message(person, "1", "oi"))
	h.drain()

	equal(t, h.sender.texts(), chatOf(person)+" pronto")
	actions := h.runs()[0].Actions
	// O lead foi gravado; só o aviso dele não saiu.
	equal(t, statuses(actions), domain.ActionFailed, domain.ActionFailed, domain.ActionDone)
	if actions[0].Error == "" || actions[1].Error == "" {
		t.Fatalf("ações sem o erro: %+v", actions)
	}
}

func TestEventWithoutWebhook(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Notifier = nil })
	h.decider.decide = func(domain.IncomingMessage) domain.Decision { return replyWith("ok", eventAction("pedido")) }
	h.engine.Submit(message(person, "1", "oi"))
	h.drain()

	equal(t, statuses(h.runs()[0].Actions), domain.ActionNotConfigured)
}

func TestActionsSuppressedWhenConversationLeftTheBot(t *testing.T) {
	h := newHarness(t)
	h.decider.decide = func(domain.IncomingMessage) domain.Decision {
		check(t, h.engine.Pause(ctx, 1))
		return domain.Decision{
			Kind: domain.DecisionIgnore, Source: domain.SourceAgent, ReasonCode: domain.ReasonTakenOverAsync,
			Actions: []domain.Action{sendAction(team, "aviso"), eventAction("pedido")},
		}
	}
	h.engine.Submit(message(person, "1", "oi"))
	h.drain()

	equal(t, h.sender.texts())
	equal(t, h.notifier.types())
	equal(t, h.sender.read)
	equal(t, statuses(h.runs()[0].Actions), domain.ActionSuppressed, domain.ActionSuppressed)
}

func TestSendFailureIsRecordedAndNotRetried(t *testing.T) {
	h := newHarness(t)
	h.sender.sendErr = errors.New("sem rede")
	h.engine.Submit(message(person, "1", "oi"))
	h.drain()

	if h.sender.attempts != 1 || h.runs()[0].Delivery != domain.DeliveryFailed {
		t.Fatalf("tentativas %d, rodada %+v", h.sender.attempts, h.runs()[0])
	}
	messages := h.conversation(chatOf(person)).Messages
	if len(messages) != 2 || messages[1].Status != domain.MessageFailed {
		t.Fatalf("mensagens: %+v", messages)
	}
}

func TestDecideErrorBecomesHandoff(t *testing.T) {
	h := newHarness(t)
	h.decider.err = errors.New("banco ocupado")
	h.engine.Submit(message(person, "1", "oi"))
	h.drain()

	equal(t, h.sender.texts(), chatOf(person)+" "+handoffText)
	run := h.runs()[0]
	if run.Kind != domain.DecisionHandoff || run.ReasonCode != domain.ReasonInternalError || run.Source != domain.SourceSystem {
		t.Fatalf("rodada: %+v", run)
	}
	if state := h.conversation(chatOf(person)).Conversation.State; state != domain.StateHuman {
		t.Fatalf("estado %q", state)
	}
}

func TestSimulateDoesNotSendNorNotify(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Allowlist = []string{person} })
	h.decider.decide = func(msg domain.IncomingMessage) domain.Decision {
		actions := []domain.Action{sendAction(person, "a"), sendAction(team, "b"), eventAction("pedido"), leadAction()}
		if msg.Text == "pessoa" {
			return handoffDecision(actions...)
		}
		return replyWith("pronto", actions...)
	}
	want := []domain.ActionStatus{domain.ActionSimulated, domain.ActionBlocked, domain.ActionSimulated, domain.ActionSimulated}

	for _, tt := range []struct {
		text, reply string
		state       domain.ConversationState
	}{
		{"oi", "pronto", domain.StateBot},
		{"pessoa", handoffText, domain.StateHuman},
		{"de novo", "", domain.StateHuman},
	} {
		got, err := h.engine.Simulate(ctx, "+55 (11) 99999-0001", tt.text)
		check(t, err)
		if got.Reply != tt.reply || got.State != tt.state {
			t.Fatalf("%s: %+v", tt.text, got)
		}
		if tt.reply != "" {
			equal(t, statuses(got.Decision.Actions), want...)
		}
	}

	blocked, err := h.engine.Simulate(ctx, other, "oi")
	check(t, err)
	if blocked.Decision.ReasonCode != domain.ReasonNotAllowed || blocked.Decision.ConversationID != 0 || blocked.Reply != "" || blocked.State != "" {
		t.Fatalf("fora da allowlist: %+v", blocked)
	}
	runs := h.runs()
	if len(runs) != 4 || runs[3].ConversationID != 0 || runs[3].From != other {
		t.Fatalf("rodadas: %+v", runs)
	}

	detail := h.conversation("sim:" + person)
	if detail.Conversation.Channel != domain.ChannelSimulator || detail.Messages[1].Status != domain.MessageSimulated {
		t.Fatalf("conversa: %+v", detail)
	}
	if len(h.sender.sent) != 0 || h.sender.attempts != 0 || len(h.sender.read) != 0 || h.sender.resolved != 0 {
		t.Fatal("o simulador usou o Sender")
	}
	equal(t, h.notifier.types())
	if n := h.count("leads"); n != 0 {
		t.Fatalf("leads: %d", n)
	}
	if _, err := h.engine.Simulate(ctx, "abc", "oi"); !errors.Is(err, ErrInvalidPhone) {
		t.Fatalf("erro %v", err)
	}
}

func TestHumanActions(t *testing.T) {
	h := newHarness(t)
	h.engine.Submit(message(person, "1", "oi"))
	simulated, err := h.engine.Simulate(ctx, other, "oi")
	check(t, err)
	// Espera a fila da conversa real antes de agir sobre ela.
	for len(h.runs()) < 2 {
		time.Sleep(time.Millisecond)
	}
	id := h.conversation(chatOf(person)).Conversation.ID

	state := func() domain.ConversationState { return h.conversation(chatOf(person)).Conversation.State }
	for _, step := range []struct {
		do   func(context.Context, int64) error
		want domain.ConversationState
	}{
		{h.engine.Pause, domain.StatePaused},
		{h.engine.Takeover, domain.StateHuman},
		{h.engine.Resume, domain.StateBot},
	} {
		check(t, step.do(ctx, id))
		check(t, step.do(ctx, id))
		if got := state(); got != step.want {
			t.Fatalf("estado %q, esperado %q", got, step.want)
		}
		if err := step.do(ctx, 999); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("erro %v", err)
		}
	}

	before := len(h.conversation(chatOf(person)).Messages)
	for name, tt := range map[string]struct {
		id      int64
		text    string
		session domain.SessionState
		want    error
	}{
		"simulador":    {simulated.Decision.ConversationID, "olá", domain.SessionConnected, ErrSimulatorConversation},
		"desconectado": {id, "olá", domain.SessionDisconnected, ErrNotConnected},
		"desligado":    {id, "olá", domain.SessionDisabled, ErrNotConnected},
		"vazio":        {id, "  ", domain.SessionConnected, ErrEmptyText},
		"inexistente":  {999, "olá", domain.SessionConnected, store.ErrNotFound},
	} {
		h.session.state = tt.session
		if _, err := h.engine.Reply(ctx, tt.id, tt.text); !errors.Is(err, tt.want) {
			t.Errorf("%s: erro %v", name, err)
		}
	}
	if got := len(h.conversation(chatOf(person)).Messages); got != before || state() != domain.StateBot {
		t.Fatalf("uma resposta recusada mudou a conversa: %d mensagens", got)
	}

	h.session.state = domain.SessionConnected
	sentMessage, err := h.engine.Reply(ctx, id, "aqui é a equipe")
	check(t, err)
	if sentMessage.Author != domain.AuthorHuman || sentMessage.Status != domain.MessageSent || sentMessage.ID == 0 {
		t.Fatalf("mensagem: %+v", sentMessage)
	}
	last := h.sender.sent[len(h.sender.sent)-1]
	if last.opts.Delay != 0 || last.opts.Typing != 0 || state() != domain.StateHuman {
		t.Fatalf("envio humano: %+v", last)
	}

	h.sender.sendErr = errors.New("sem rede")
	failed, err := h.engine.Reply(ctx, id, "outra")
	if err == nil || failed.Status != domain.MessageFailed {
		t.Fatalf("falha de envio: %+v, %v", failed, err)
	}

	h.drain()
	if _, err := h.engine.Reply(ctx, id, "tarde"); !errors.Is(err, ErrClosed) {
		t.Fatalf("erro %v", err)
	}
	if _, err := h.engine.Simulate(ctx, person, "tarde"); !errors.Is(err, ErrClosed) {
		t.Fatalf("erro %v", err)
	}
	h.engine.Submit(message(person, "tarde", "tarde")) // ignorada, sem pânico
}

func TestHandleSession(t *testing.T) {
	h := newHarness(t)
	event := domain.SessionEvent{SessionStatus: domain.SessionStatus{State: domain.SessionDisconnected, Phone: ownPhone, Since: h.clock.Now()}}
	h.engine.HandleSession(event)
	equal(t, h.notifier.types())

	event.Prolonged = true
	h.engine.HandleSession(event)
	event.Prolonged, event.Permanent, event.State = false, true, domain.SessionLoggedOut
	h.engine.HandleSession(event)

	equal(t, h.notifier.types(), domain.EventSessionDisconnected, domain.EventSessionDisconnected)
	saved, err := h.store.LastSession(ctx, tenantID)
	check(t, err)
	if saved.State != domain.SessionLoggedOut || saved.Phone != ownPhone {
		t.Fatalf("sessão: %+v", saved)
	}
}

func TestShutdownCancelsAfterDeadline(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{})
	h.sender.waiting = func(ctx context.Context, _ string) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	h.engine.Submit(message(person, "1", "a"))
	h.engine.Submit(message(person, "2", "b")) // ainda não começou: é descartada
	<-started

	deadline, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := h.engine.Shutdown(deadline); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("erro %v", err)
	}
	runs := h.runs()
	if len(runs) != 1 || runs[0].Delivery != domain.DeliveryFailed {
		t.Fatalf("rodadas: %+v", runs)
	}
}
