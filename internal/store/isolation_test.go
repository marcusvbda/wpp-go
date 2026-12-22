package store

import (
	"errors"
	"sync"
	"testing"
	"time"

	"wpp-go/internal/domain"
)

func TestTenantIsolation(t *testing.T) {
	s := newStore(t)
	a := receive(t, s, tenantA, "chat", "m1")
	b := receive(t, s, tenantB, "chat", "m1") // mesmo chat e mesmo ID, sem ser duplicada
	if a.ID == b.ID {
		t.Fatal("tenants dividiram a conversa")
	}
	must[domain.Run](t)(s.SaveRun(ctx, sampleRun(tenantA, a.ID)))

	for name, err := range map[string]error{
		"GetConversation":    second(s.GetConversation(ctx, tenantB, a.ID)),
		"ConversationDetail": second(s.ConversationDetail(ctx, tenantB, a.ID)),
		"ConversationState":  second(s.ConversationState(ctx, tenantB, a.ID)),
		"SetState":           s.SetState(ctx, tenantB, a.ID, domain.StateHuman),
		"SaveOutgoing": second(s.SaveOutgoing(ctx, domain.Message{
			TenantID: tenantB, ConversationID: a.ID, Author: domain.AuthorHuman, Status: domain.MessageSent,
		}, false)),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s no dado de outro tenant: %v", name, err)
		}
	}
	if _, created, err := s.CreateHandoff(ctx, domain.Handoff{TenantID: tenantB, ConversationID: a.ID}); created || !errors.Is(err, ErrNotFound) {
		t.Errorf("CreateHandoff no dado de outro tenant: created=%v err=%v", created, err)
	}
	// O próprio banco recusa registros que apontem para outro tenant.
	if _, err := s.SaveRun(ctx, sampleRun(tenantB, a.ID)); err == nil {
		t.Error("SaveRun apontando para conversa de outro tenant foi aceito")
	}
	if _, err := s.SaveLead(ctx, domain.Lead{TenantID: tenantB, ConversationID: a.ID}); err == nil {
		t.Error("SaveLead apontando para conversa de outro tenant foi aceito")
	}

	if messages := must[[]domain.Message](t)(s.RecentMessages(ctx, tenantB, a.ID, 10)); len(messages) != 0 {
		t.Errorf("histórico de outro tenant: %+v", messages)
	}
	conversations, _, err := s.ListConversations(ctx, tenantB, Page{})
	check(t, err)
	if len(conversations) != 1 || conversations[0].ID != b.ID {
		t.Errorf("conversas do tenant B: %+v", conversations)
	}
	if runs, _ := listRuns(t, s, tenantB, RunFilter{}); len(runs) != 0 {
		t.Errorf("rodadas do tenant B: %+v", runs)
	}
	if got := get(t, s, a); got.State != domain.StateBot || got.Unread != 1 {
		t.Errorf("o tenant B alterou a conversa de A: %+v", got)
	}
}

func second[T any](_ T, err error) error { return err }

func TestLead(t *testing.T) {
	s := newStore(t)
	c := receive(t, s, tenantA, "chat", "m1")
	lead := must[domain.Lead](t)(s.SaveLead(ctx, domain.Lead{
		TenantID: tenantA, ConversationID: c.ID, Kind: "retorno", Name: "Ana", Phone: "5511999990000",
		Data: map[string]any{"quando": "sábado"},
	}))
	if lead.ID == 0 || lead.CreatedAt.IsZero() {
		t.Fatalf("lead devolvido: %+v", lead)
	}
	var tenant, kind, name, phone, data, createdAt string
	check(t, s.db.QueryRowContext(ctx,
		`SELECT tenant_id, kind, name, phone, data, created_at FROM leads WHERE id = ? AND conversation_id = ?`,
		lead.ID, c.ID).Scan(&tenant, &kind, &name, &phone, &data, &createdAt))
	if tenant != tenantA || kind != "retorno" || name != "Ana" || phone != "5511999990000" ||
		data != `{"quando":"sábado"}` || createdAt != formatTime(lead.CreatedAt) {
		t.Errorf("lead gravado: %s %s %s %s %s %s", tenant, kind, name, phone, data, createdAt)
	}
}

func TestSession(t *testing.T) {
	s := newStore(t)
	if _, err := s.LastSession(ctx, tenantA); !errors.Is(err, ErrNotFound) {
		t.Fatalf("sem estado gravado: %v", err)
	}
	since := time.Date(2026, 12, 22, 12, 0, 0, 5_000_000, time.UTC)
	check(t, s.SaveSession(ctx, domain.SessionStatus{TenantID: tenantA, State: domain.SessionConnecting}))
	want := domain.SessionStatus{TenantID: tenantA, State: domain.SessionConnected, Phone: "5511999990000", Since: since}
	check(t, s.SaveSession(ctx, want))
	if got := must[domain.SessionStatus](t)(s.LastSession(ctx, tenantA)); got != want {
		t.Errorf("sessão = %+v, esperado %+v", got, want)
	}
	if _, err := s.LastSession(ctx, tenantB); !errors.Is(err, ErrNotFound) {
		t.Errorf("sessão de outro tenant: %v", err)
	}
}

func TestConcurrentHandoff(t *testing.T) {
	s := newStore(t)
	for round := range 5 {
		c := receive(t, s, tenantA, "chat", string(rune('a'+round)))
		check(t, s.SetState(ctx, tenantA, c.ID, domain.StateBot))

		const workers = 20
		var wg sync.WaitGroup
		var mu sync.Mutex
		winners := 0
		start := make(chan struct{})
		for range workers {
			wg.Go(func() {
				<-start
				_, created, err := s.CreateHandoff(ctx, domain.Handoff{TenantID: tenantA, ConversationID: c.ID})
				if err != nil {
					t.Errorf("CreateHandoff: %v", err)
				}
				// Leituras e outras escritas disputando o banco ao mesmo tempo.
				if _, err := s.ConversationDetail(ctx, tenantA, c.ID); err != nil {
					t.Errorf("ConversationDetail: %v", err)
				}
				if _, err := s.SaveRun(ctx, sampleRun(tenantA, c.ID)); err != nil {
					t.Errorf("SaveRun: %v", err)
				}
				if created {
					mu.Lock()
					winners++
					mu.Unlock()
				}
			})
		}
		close(start)
		wg.Wait()

		if winners != 1 {
			t.Fatalf("rodada %d: %d chamadas com created=true, esperado 1", round, winners)
		}
	}
	detail := must[ConversationDetail](t)(s.ConversationDetail(ctx, tenantA, 1))
	if len(detail.Handoffs) != 5 {
		t.Errorf("handoffs gravados = %d, esperado 5", len(detail.Handoffs))
	}
}
