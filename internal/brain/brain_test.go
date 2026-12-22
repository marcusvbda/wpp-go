package brain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"wpp-go/internal/config"
	"wpp-go/internal/domain"
)

// fakeStore tem uma única conversa em memória.
type fakeStore struct {
	state    domain.ConversationState
	messages []domain.Message
	saves    int // chamadas a SaveIncoming

	saveErr, stateErr, historyErr error

	idleExpired bool // o prazo da equipe já passou
	touches     int
}

func (s *fakeStore) TouchHuman(context.Context, string, domain.Channel, string) error {
	s.touches++
	return nil
}

func (s *fakeStore) ReturnIfIdle(context.Context, string, int64, time.Duration) (bool, error) {
	if s.idleExpired {
		s.state = domain.StateBot
	}
	return s.idleExpired, nil
}

func (s *fakeStore) SaveIncoming(_ context.Context, msg domain.IncomingMessage) (domain.Conversation, bool, error) {
	s.saves++
	if s.saveErr != nil {
		return domain.Conversation{}, false, s.saveErr
	}
	conversation := domain.Conversation{ID: 7, TenantID: msg.TenantID, State: s.state}
	for _, m := range s.messages {
		if m.ExternalID == msg.ID {
			return conversation, false, nil
		}
	}
	s.messages = append(s.messages, domain.Message{
		Direction: domain.DirectionIn, Author: domain.AuthorCustomer,
		Text: msg.Text, MediaType: msg.MediaType, ExternalID: msg.ID,
	})
	return conversation, true, nil
}

func (s *fakeStore) ConversationState(context.Context, string, int64) (domain.ConversationState, error) {
	return s.state, s.stateErr
}

func (s *fakeStore) RecentMessages(_ context.Context, _ string, _ int64, limit int) ([]domain.Message, error) {
	return s.messages[max(len(s.messages)-limit, 0):], s.historyErr
}

// fakeAgent conta as chamadas e devolve decision.
type fakeAgent struct {
	decision domain.Decision
	during   func() // o que acontece enquanto o agente pensa
	calls    int
	msg      domain.IncomingMessage
	history  []domain.Message
}

func (a *fakeAgent) Decide(_ context.Context, msg domain.IncomingMessage, _ domain.Conversation, history []domain.Message) domain.Decision {
	a.calls++
	a.msg, a.history = msg, history
	if a.during != nil {
		a.during()
	}
	return a.decision
}

const handoffMessage = "Vou chamar uma pessoa."

func newBrain(t *testing.T, store Store, agent Agent, allowlist ...string) *Brain {
	t.Helper()
	b, err := New(Options{
		Tenant: &config.Tenant{
			ID:           "loja",
			HistoryLimit: 3,
			Messages:     config.Messages{Handoff: handoffMessage},
		},
		Store:     store,
		Agent:     agent,
		Allowlist: allowlist,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newStore() *fakeStore { return &fakeStore{state: domain.StateBot} }

func newAgent() *fakeAgent {
	return &fakeAgent{decision: domain.Decision{
		Kind: domain.DecisionReply, Source: domain.SourceAgent,
		ReasonCode: domain.ReasonAgentReply, Reply: "olá",
	}}
}

func message(id, text string) domain.IncomingMessage {
	return domain.IncomingMessage{
		TenantID: "loja", ID: id, Channel: domain.ChannelWhatsApp,
		ChatID: "5511999999999@s.whatsapp.net", From: "5511999999999", Text: text,
	}
}

func handle(t *testing.T, b *Brain, msg domain.IncomingMessage) domain.Decision {
	t.Helper()
	d, err := b.Handle(context.Background(), msg)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func wantIgnored(t *testing.T, d domain.Decision, code domain.ReasonCode) {
	t.Helper()
	if d.Kind != domain.DecisionIgnore || d.Source != domain.SourceFilter || d.ReasonCode != code {
		t.Errorf("decisão = %s/%s/%s, quer ignore/filter/%s", d.Kind, d.Source, d.ReasonCode, code)
	}
	if d.Reason == "" || d.Reply != "" {
		t.Errorf("Reason = %q, Reply = %q", d.Reason, d.Reply)
	}
}

func TestIgnoredWithoutConversation(t *testing.T) {
	tests := []struct {
		name string
		edit func(*domain.IncomingMessage)
		code domain.ReasonCode
	}{
		{"própria", func(m *domain.IncomingMessage) { m.IsFromMe = true }, domain.ReasonOwnMessage},
		{"grupo", func(m *domain.IncomingMessage) { m.IsGroup = true }, domain.ReasonGroup},
		{"status", func(m *domain.IncomingMessage) { m.IsBroadcast = true }, domain.ReasonBroadcast},
		{"vazia", func(m *domain.IncomingMessage) { m.Text = " \n\t" }, domain.ReasonEmpty},
		{"fora da allowlist", func(m *domain.IncomingMessage) { m.From = "5511888888888" }, domain.ReasonNotAllowed},
		{"número desconhecido", func(m *domain.IncomingMessage) { m.From = "" }, domain.ReasonNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, agent := newStore(), newAgent()
			msg := message("m1", "oi")
			tt.edit(&msg)
			d := handle(t, newBrain(t, store, agent, "5511999999999"), msg)
			wantIgnored(t, d, tt.code)
			if store.saves != 0 || agent.calls != 0 || d.ConversationID != 0 {
				t.Errorf("gravações = %d, agente = %d, conversa = %d; quer tudo zero", store.saves, agent.calls, d.ConversationID)
			}
		})
	}
}

func TestAllowlistNinthDigit(t *testing.T) {
	for _, pair := range [][2]string{
		{"5511999999999", "551199999999"},
		{"551199999999", "5511999999999"},
		{"+55 (11) 99999-9999", "5511999999999"},
	} {
		agent := newAgent()
		msg := message("m1", "oi")
		msg.From = pair[1]
		d := handle(t, newBrain(t, newStore(), agent, "5521988887777", pair[0]), msg)
		if d.Kind != domain.DecisionReply || agent.calls != 1 {
			t.Errorf("allowlist %s, de %s: %s, agente = %d", pair[0], pair[1], d.ReasonCode, agent.calls)
		}
	}
}

func TestDuplicate(t *testing.T) {
	agent := newAgent()
	b := newBrain(t, newStore(), agent)
	handle(t, b, message("m1", "oi"))
	d := handle(t, b, message("m1", "oi"))
	wantIgnored(t, d, domain.ReasonDuplicate)
	if agent.calls != 1 || d.ConversationID != 7 {
		t.Errorf("agente = %d, conversa = %d", agent.calls, d.ConversationID)
	}
}

func TestNotBot(t *testing.T) {
	for state, code := range map[domain.ConversationState]domain.ReasonCode{
		domain.StateHuman:  domain.ReasonHumanActive,
		domain.StatePaused: domain.ReasonPaused,
	} {
		for _, agent := range []*fakeAgent{newAgent(), nil} {
			t.Run(fmt.Sprintf("%s, agente=%t", state, agent != nil), func(t *testing.T) {
				store := &fakeStore{state: state}
				var a Agent
				if agent != nil {
					a = agent
				}
				d := handle(t, newBrain(t, store, a), message("m1", "oi"))
				wantIgnored(t, d, code)
				if len(store.messages) != 1 || d.ConversationID != 7 {
					t.Errorf("mensagens gravadas = %d, conversa = %d", len(store.messages), d.ConversationID)
				}
				if agent != nil && agent.calls != 0 {
					t.Errorf("agente chamado %d vezes", agent.calls)
				}
			})
		}
	}
}

func TestReachesAgentOnce(t *testing.T) {
	tests := map[string]func(*domain.IncomingMessage){
		"texto":               func(*domain.IncomingMessage) {},
		"áudio sem texto":     func(m *domain.IncomingMessage) { m.Text, m.MediaType = "", domain.MediaAudio },
		"imagem com legenda":  func(m *domain.IncomingMessage) { m.MediaType = domain.MediaImage },
		"sem número":          func(m *domain.IncomingMessage) { m.From = "" },
		"simulador":           func(m *domain.IncomingMessage) { m.Channel = domain.ChannelSimulator },
		"palavra de urgência": func(m *domain.IncomingMessage) { m.Text = "quanto custa? me machuquei" },
	}
	for name, edit := range tests {
		t.Run(name, func(t *testing.T) {
			agent := newAgent()
			msg := message("m1", "oi")
			edit(&msg)
			d := handle(t, newBrain(t, newStore(), agent), msg)
			if agent.calls != 1 || agent.msg != msg {
				t.Errorf("agente = %d, mensagem = %+v", agent.calls, agent.msg)
			}
			if d.Kind != domain.DecisionReply || d.Reply != "olá" || d.ConversationID != 7 || d.Summary != "" {
				t.Errorf("decisão = %+v", d)
			}
		})
	}
}

func TestHistoryExcludesCurrentMessage(t *testing.T) {
	agent := newAgent()
	b := newBrain(t, newStore(), agent) // limite de 3
	handle(t, b, message("m1", "um"))
	if len(agent.history) != 0 {
		t.Errorf("histórico da primeira mensagem = %+v", agent.history)
	}
	for _, id := range []string{"m2", "m3", "m4", "m5"} {
		handle(t, b, message(id, id))
	}
	var ids []string
	for _, m := range agent.history {
		ids = append(ids, m.ExternalID)
	}
	if got := strings.Join(ids, " "); got != "m2 m3 m4" {
		t.Errorf("histórico = %q, quer %q", got, "m2 m3 m4")
	}
}

func TestWithoutAgent(t *testing.T) {
	store := newStore()
	store.messages = []domain.Message{
		{Author: domain.AuthorCustomer, Text: "bom dia"},
		{Author: domain.AuthorBot, Text: "olá!\ntudo bem?", Status: domain.MessageFailed},
	}
	msg := message("m1", strings.Repeat("á", 500))
	msg.MediaType = domain.MediaImage
	d := handle(t, newBrain(t, store, nil), msg)

	if d.Kind != domain.DecisionHandoff || d.Source != domain.SourceSystem ||
		d.ReasonCode != domain.ReasonAgentDisabled || d.Reply != handoffMessage || d.ConversationID != 7 {
		t.Errorf("decisão = %+v", d)
	}
	want := "Motivo: " + d.Reason + "\nÚltimas mensagens:" +
		"\n- cliente: bom dia" +
		"\n- bot (não enviada): olá! tudo bem?" +
		"\n- cliente: [image] " + strings.Repeat("á", summaryChars) + "…"
	if d.Summary != want || !utf8.ValidString(d.Summary) {
		t.Errorf("resumo =\n%s\nquer\n%s", d.Summary, want)
	}
}

func TestAgentHandoffSummary(t *testing.T) {
	for _, given := range []string{"", "resumo do agente"} {
		agent := &fakeAgent{decision: FailureHandoff(domain.ReasonTimeout, handoffMessage)}
		agent.decision.Summary = given
		d := handle(t, newBrain(t, newStore(), agent), message("m1", "socorro"))
		if given != "" && d.Summary != given {
			t.Errorf("resumo do agente trocado por %q", d.Summary)
		}
		if given == "" && (!strings.Contains(d.Summary, d.Reason) || !strings.Contains(d.Summary, "socorro")) {
			t.Errorf("resumo montado = %q", d.Summary)
		}
	}
}

func TestTakenOverWhileThinking(t *testing.T) {
	for _, state := range []domain.ConversationState{domain.StateHuman, domain.StatePaused} {
		store, agent := newStore(), newAgent()
		agent.decision.Actions = []domain.Action{{Type: domain.ActionEvent, Name: "x", Status: domain.ActionPending}}
		agent.during = func() { store.state = state }
		d := handle(t, newBrain(t, store, agent), message("m1", "oi"))
		if d.Kind != domain.DecisionIgnore || d.ReasonCode != domain.ReasonTakenOverAsync ||
			d.Reply != "" || d.BlockedReply != "olá" || len(d.Actions) != 1 {
			t.Errorf("%s: decisão = %+v", state, d)
		}
	}
}

func TestStoreErrors(t *testing.T) {
	boom := errors.New("banco fora")
	for name, tt := range map[string]struct {
		store *fakeStore
		id    int64
	}{
		"gravar":    {&fakeStore{state: domain.StateBot, saveErr: boom}, 0},
		"histórico": {&fakeStore{state: domain.StateBot, historyErr: boom}, 7},
		"estado":    {&fakeStore{state: domain.StateBot, stateErr: boom}, 7},
	} {
		d, err := newBrain(t, tt.store, newAgent()).Handle(context.Background(), message("m1", "oi"))
		if !errors.Is(err, boom) || d.ConversationID != tt.id || d.Reply != "" {
			t.Errorf("%s: erro = %v, decisão = %+v", name, err, d)
		}
	}
}

func TestLatencyUsesClock(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	agent := newAgent()
	agent.during = func() { now = now.Add(3 * time.Second) }
	b, err := New(Options{Tenant: &config.Tenant{}, Store: newStore(), Agent: agent, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if d := handle(t, b, message("m1", "oi")); d.Latency != 3*time.Second {
		t.Errorf("latência = %s", d.Latency)
	}
}

func TestReturnsToBotAfterIdle(t *testing.T) {
	for name, c := range map[string]struct {
		after   time.Duration
		expired bool
		calls   int
	}{
		"prazo vencido":   {time.Hour, true, 1},
		"dentro do prazo": {time.Hour, false, 0},
		"desligado":       {0, true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeStore{state: domain.StateHuman, idleExpired: c.expired}
			agent := newAgent()
			b := newBrain(t, store, agent)
			b.tenant.Handoff.ReturnAfter = c.after
			if _, err := b.Handle(context.Background(), message("1", "oi")); err != nil {
				t.Fatal(err)
			}
			if agent.calls != c.calls {
				t.Errorf("chamadas ao agente = %d, quero %d", agent.calls, c.calls)
			}
		})
	}
}

func TestOwnMessageRestartsDeadline(t *testing.T) {
	store := newStore()
	msg := message("1", "já vou te atender")
	msg.IsFromMe = true
	if _, err := newBrain(t, store, newAgent()).Handle(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if store.touches != 1 || store.saves != 0 {
		t.Errorf("touches = %d, saves = %d", store.touches, store.saves)
	}
}
