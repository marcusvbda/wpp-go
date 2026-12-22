package store

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"wpp-go/internal/domain"
)

func sampleRun(tenant string, conversationID int64) domain.Run {
	cost := 0.00042
	return domain.Run{
		TenantID: tenant, Channel: domain.ChannelWhatsApp, From: "5511999990000", MessageID: "m1",
		Delivery: domain.DeliverySent,
		Decision: domain.Decision{
			Kind: domain.DecisionReply, Source: domain.SourceAgent, ReasonCode: domain.ReasonAgentReply,
			Reason: "respondeu", Reply: "pronto", BlockedReply: "texto retido", ConversationID: conversationID,
			Summary: "resumo", Mock: true,
			ToolCalls: []domain.ToolCall{
				{Name: "fonte_b", Args: `{"a":1}`, Text: "dados", OK: true, Mock: true, Latency: 3 * time.Millisecond},
				{Name: "fonte_a", Args: `{inválido`, Error: "argumentos inválidos"},
			},
			Actions: []domain.Action{
				{Type: domain.ActionSendMessage, To: "5511888880000", Text: "aviso", Status: domain.ActionDone},
				{Type: domain.ActionEvent, Name: "pedido.novo", Status: domain.ActionFailed, Error: "fila cheia",
					Data: map[string]any{"quantidade": 3.0, "itens": []any{"a", "b"}}},
				{Type: domain.ActionLead, Name: "retorno", Text: "Ana", Data: map[string]any{}, Status: domain.ActionQueued},
			},
			Usage: domain.Usage{
				Model: "modelo", InputTokens: 100, CachedInputTokens: 40, OutputTokens: 20, CostUSD: &cost,
			},
			Latency: 1500 * time.Millisecond,
		},
	}
}

func listRuns(t *testing.T, s *Store, tenant string, filter RunFilter) ([]domain.Run, string) {
	t.Helper()
	runs, next, err := s.ListRuns(ctx, tenant, filter)
	check(t, err)
	return runs, next
}

func TestRunWithToolCallsAndActions(t *testing.T) {
	s := newStore(t)
	c := receive(t, s, tenantA, "chat", "m1")
	saved := must[domain.Run](t)(s.SaveRun(ctx, sampleRun(tenantA, c.ID)))
	if saved.ID == 0 || saved.CreatedAt.IsZero() {
		t.Fatalf("rodada devolvida: %+v", saved)
	}

	runs, next := listRuns(t, s, tenantA, RunFilter{})
	if len(runs) != 1 || next != "" || !reflect.DeepEqual(runs[0], saved) {
		t.Errorf("lida:     %+v\ngravada:  %+v", runs, saved)
	}
	detail := must[ConversationDetail](t)(s.ConversationDetail(ctx, tenantA, c.ID))
	if len(detail.Runs) != 1 || !reflect.DeepEqual(detail.Runs[0], saved) {
		t.Errorf("rodadas do detalhe: %+v", detail.Runs)
	}
}

func TestRunWithoutConversation(t *testing.T) {
	s := newStore(t)
	blocked := domain.Run{
		TenantID: tenantA, Channel: domain.ChannelWhatsApp, From: "5511777770000", Delivery: domain.DeliveryNone,
		Decision: domain.Decision{
			Kind: domain.DecisionIgnore, Source: domain.SourceFilter, ReasonCode: domain.ReasonNotAllowed,
		},
	}
	saved := must[domain.Run](t)(s.SaveRun(ctx, blocked))

	zero := 0.0
	free := blocked
	free.Usage.CostUSD = &zero
	must[domain.Run](t)(s.SaveRun(ctx, free))

	runs, _ := listRuns(t, s, tenantA, RunFilter{})
	got := runs[1]
	if got.ID != saved.ID || got.ConversationID != 0 || got.Usage.CostUSD != nil {
		t.Errorf("rodada sem conversa: %+v", got)
	}
	if runs[0].Usage.CostUSD == nil || *runs[0].Usage.CostUSD != 0 {
		t.Error("custo zero virou desconhecido")
	}
	if got.ToolCalls == nil || got.Actions == nil {
		t.Error("listas vazias vieram nulas")
	}
	conversations, _, err := s.ListConversations(ctx, tenantA, Page{})
	check(t, err)
	if conversations == nil || len(conversations) != 0 {
		t.Errorf("a rodada criou conversa: %+v", conversations)
	}
}

func TestSaveRunIsAtomic(t *testing.T) {
	s := newStore(t)
	run := sampleRun(tenantA, 0)
	run.Actions[1].Data = map[string]any{"não serializa": func() {}}
	if _, err := s.SaveRun(ctx, run); err == nil {
		t.Fatal("dados inválidos aceitos")
	}
	if runs, _ := listRuns(t, s, tenantA, RunFilter{}); len(runs) != 0 {
		t.Errorf("sobrou rodada pela metade: %+v", runs)
	}
}

func TestRunPaginationAndSource(t *testing.T) {
	s := newStore(t)
	var ids []int64 // da mais recente para a mais antiga
	for i := range 205 {
		run := domain.Run{TenantID: tenantA, Decision: domain.Decision{Source: domain.SourceAgent}}
		if i%5 == 0 {
			run.Source = domain.SourceFilter
		}
		ids = append([]int64{must[domain.Run](t)(s.SaveRun(ctx, run)).ID}, ids...)
	}

	for limit, want := range map[int]int{0: 50, -1: 50, 7: 7, 200: 200, 1000: 200} {
		if runs, _ := listRuns(t, s, tenantA, RunFilter{Page: Page{Limit: limit}}); len(runs) != want {
			t.Errorf("limit %d: %d rodadas, esperado %d", limit, len(runs), want)
		}
	}

	var seen []int64
	filter := RunFilter{Page: Page{Limit: 100}}
	for {
		runs, next := listRuns(t, s, tenantA, filter)
		for _, r := range runs {
			seen = append(seen, r.ID)
		}
		if next == "" {
			break
		}
		filter.Cursor = next
	}
	if !reflect.DeepEqual(seen, ids) {
		t.Errorf("paginação devolveu %d rodadas fora de ordem ou repetidas", len(seen))
	}

	// 41 rodadas de filtro: a última página vem cheia e sem cursor.
	runs, next := listRuns(t, s, tenantA, RunFilter{Source: domain.SourceFilter, Page: Page{Limit: 40}})
	if len(runs) != 40 || next == "" {
		t.Fatalf("primeira página do filtro: %d, cursor %q", len(runs), next)
	}
	runs, next = listRuns(t, s, tenantA, RunFilter{Source: domain.SourceFilter, Page: Page{Limit: 1, Cursor: next}})
	if len(runs) != 1 || next != "" || runs[0].Source != domain.SourceFilter {
		t.Errorf("última página do filtro: %+v cursor %q", runs, next)
	}

	for _, cursor := range []string{"abc", "-1", "0"} {
		if _, _, err := s.ListRuns(ctx, tenantA, RunFilter{Page: Page{Cursor: cursor}}); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("cursor %q: %v", cursor, err)
		}
	}
}

func TestConversationPagination(t *testing.T) {
	s := newStore(t)
	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	var want []string
	for i := range 7 {
		msg := incoming(tenantA, fmt.Sprintf("chat-%d", i), "m1")
		// Pares com a mesma data, para o desempate pelo ID ser exercitado.
		msg.Timestamp = base.Add(time.Duration(i/2) * time.Minute)
		_, _, err := s.SaveIncoming(ctx, msg)
		check(t, err)
		want = append([]string{msg.ChatID}, want...)
	}
	// Sem mensagens, fica no fim.
	must[domain.Conversation](t)(s.EnsureConversation(ctx, tenantA, domain.ChannelWhatsApp, "vazia-1", ""))
	must[domain.Conversation](t)(s.EnsureConversation(ctx, tenantA, domain.ChannelWhatsApp, "vazia-2", ""))
	want = append(want, "vazia-2", "vazia-1")

	for _, limit := range []int{1, 2, 3, 0} {
		var got []string
		page := Page{Limit: limit}
		for {
			conversations, next, err := s.ListConversations(ctx, tenantA, page)
			check(t, err)
			for _, c := range conversations {
				got = append(got, c.ChatID)
				if hasMessage := c.LastMessage != nil; hasMessage == c.LastMessageAt.IsZero() ||
					(hasMessage && c.LastMessage.ConversationID != c.ID) {
					t.Errorf("%s: última mensagem errada: %+v", c.ChatID, c.LastMessage)
				}
			}
			if next == "" {
				break
			}
			page.Cursor = next
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("limit %d: %v, esperado %v", limit, got, want)
		}
	}

	for _, cursor := range []string{"%%%", "c2VtLWJhcnJh"} {
		if _, _, err := s.ListConversations(ctx, tenantA, Page{Cursor: cursor}); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("cursor %q: %v", cursor, err)
		}
	}
}
