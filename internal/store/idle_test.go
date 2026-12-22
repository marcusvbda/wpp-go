package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"wpp-go/internal/domain"
)

func TestReturnIfIdle(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, filepath.Join(t.TempDir(), "idle.db"))
	msg := domain.IncomingMessage{TenantID: "loja", ID: "1", Channel: domain.ChannelWhatsApp, ChatID: "c", Text: "oi"}
	c, _, err := s.SaveIncoming(ctx, msg)
	if err != nil {
		t.Fatal(err)
	}
	returned := func(idle time.Duration) bool {
		t.Helper()
		ok, err := s.ReturnIfIdle(ctx, "loja", c.ID, idle)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if returned(0) {
		t.Error("conversa do bot não tem o que devolver")
	}
	if _, _, err := s.CreateHandoff(ctx, domain.Handoff{TenantID: "loja", ConversationID: c.ID}); err != nil {
		t.Fatal(err)
	}
	if returned(time.Hour) {
		t.Error("devolveu antes do prazo")
	}
	time.Sleep(20 * time.Millisecond)
	if err := s.TouchHuman(ctx, "loja", msg.Channel, msg.ChatID); err != nil {
		t.Fatal(err)
	}
	if returned(15 * time.Millisecond) {
		t.Error("a resposta da equipe não reiniciou o prazo")
	}
	time.Sleep(20 * time.Millisecond)
	if !returned(15 * time.Millisecond) {
		t.Fatal("não devolveu depois do prazo")
	}
	detail, err := s.ConversationDetail(ctx, "loja", c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Conversation.State != domain.StateBot || len(detail.Handoffs) != 1 || detail.Handoffs[0].ResolvedAt == nil {
		t.Errorf("detalhe = %+v", detail)
	}
}
