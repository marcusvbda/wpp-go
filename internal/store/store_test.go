package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"wpp-go/internal/domain"
)

const (
	tenantA = "loja-a"
	tenantB = "loja-b"
)

var ctx = context.Background()

func openStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func newStore(t *testing.T) *Store {
	t.Helper()
	return openStore(t, filepath.Join(t.TempDir(), "app.db"))
}

func must[T any](t *testing.T) func(T, error) T {
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func incoming(tenant, chat, id string) domain.IncomingMessage {
	return domain.IncomingMessage{
		TenantID: tenant, ID: id, Channel: domain.ChannelWhatsApp, ChatID: chat,
		From: "5511999990000", Name: "Ana", Text: "olá " + id,
	}
}

// receive grava uma mensagem nova e devolve a conversa.
func receive(t *testing.T, s *Store, tenant, chat, id string) domain.Conversation {
	t.Helper()
	c, saved, err := s.SaveIncoming(ctx, incoming(tenant, chat, id))
	if err != nil || !saved {
		t.Fatalf("SaveIncoming(%s): saved=%v err=%v", id, saved, err)
	}
	return c
}

func reply(t *testing.T, s *Store, c domain.Conversation, author domain.Author, status domain.MessageStatus, externalID string, keepUnread bool) domain.Message {
	t.Helper()
	return must[domain.Message](t)(s.SaveOutgoing(ctx, domain.Message{
		TenantID: c.TenantID, ConversationID: c.ID, Author: author,
		Text: "resposta", ExternalID: externalID, Status: status,
	}, keepUnread))
}

func get(t *testing.T, s *Store, c domain.Conversation) domain.Conversation {
	t.Helper()
	return must[domain.Conversation](t)(s.GetConversation(ctx, c.TenantID, c.ID))
}

func TestOpenCreatesPrivateFolder(t *testing.T) {
	// Caracteres com significado em URI não podem mudar o arquivo aberto.
	dir := filepath.Join(t.TempDir(), "dados do #1 ?%20")
	path := filepath.Join(dir, "app.db")
	openStore(t, path)

	info := must[os.FileInfo](t)(os.Stat(dir))
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("permissão da pasta = %o, esperado 700", perm)
	}
	must[os.FileInfo](t)(os.Stat(path))
}

func TestOpenSettings(t *testing.T) {
	s := newStore(t)
	for pragma, want := range map[string]string{
		"foreign_keys": "1", "busy_timeout": "5000", "journal_mode": "wal", "user_version": "2",
	} {
		var got string
		check(t, s.db.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got))
		if got != want {
			t.Errorf("PRAGMA %s = %q, esperado %q", pragma, got, want)
		}
	}
}

func TestOpenRefusesNewerDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	s := openStore(t, path)
	_, err := s.db.ExecContext(ctx, "PRAGMA user_version = 99")
	check(t, err)
	check(t, s.Close())

	if s, err := Open(ctx, path); err == nil {
		s.Close()
		t.Fatal("Open aceitou um banco de versão mais nova")
	}
}

func TestReopenKeepsData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	s := openStore(t, path)
	c := receive(t, s, tenantA, "chat", "m1")
	reply(t, s, c, domain.AuthorBot, domain.MessageSent, "s1", false)
	run := must[domain.Run](t)(s.SaveRun(ctx, sampleRun(tenantA, c.ID)))
	_, _, err := s.CreateHandoff(ctx, domain.Handoff{TenantID: tenantA, ConversationID: c.ID, Reason: "pediu"})
	check(t, err)
	before := must[ConversationDetail](t)(s.ConversationDetail(ctx, tenantA, c.ID))
	check(t, s.Close())

	s = openStore(t, path)
	after := must[ConversationDetail](t)(s.ConversationDetail(ctx, tenantA, c.ID))
	if !reflect.DeepEqual(before, after) {
		t.Errorf("dados mudaram ao reabrir:\n antes  %+v\n depois %+v", before, after)
	}
	if len(after.Messages) != 2 || len(after.Runs) != 1 || after.Runs[0].ID != run.ID || len(after.Handoffs) != 1 {
		t.Errorf("detalhe incompleto: %+v", after)
	}
	if _, saved, err := s.SaveIncoming(ctx, incoming(tenantA, "chat", "m1")); err != nil || saved {
		t.Errorf("duplicada depois de reabrir: saved=%v err=%v", saved, err)
	}
}

func TestSaveIncoming(t *testing.T) {
	s := newStore(t)
	sentAt := time.Date(2026, 12, 22, 10, 30, 0, 123456789, time.FixedZone("BRT", -3*3600))
	msg := incoming(tenantA, "chat", "m1")
	msg.Timestamp, msg.MediaType = sentAt, domain.MediaImage

	c, saved, err := s.SaveIncoming(ctx, msg)
	check(t, err)
	if !saved || c.ID == 0 || c.State != domain.StateBot || c.Unread != 1 ||
		c.Phone != msg.From || c.Name != "Ana" || c.Channel != domain.ChannelWhatsApp {
		t.Fatalf("conversa inesperada: saved=%v %+v", saved, c)
	}
	want := sentAt.UTC().Truncate(time.Millisecond)
	if c.LastMessage == nil || !c.LastMessage.CreatedAt.Equal(want) || !c.LastMessageAt.Equal(want) {
		t.Fatalf("data da mensagem = %+v, esperado %v", c.LastMessage, want)
	}
	if m := *c.LastMessage; m.Direction != domain.DirectionIn || m.Author != domain.AuthorCustomer ||
		m.Status != domain.MessageReceived || m.MediaType != domain.MediaImage || m.ExternalID != "m1" {
		t.Errorf("mensagem inesperada: %+v", m)
	}

	// Nome e telefone ausentes não apagam os já conhecidos.
	msg = incoming(tenantA, "chat", "m2")
	msg.Name, msg.From = "", ""
	c, _, err = s.SaveIncoming(ctx, msg)
	check(t, err)
	if c.Name != "Ana" || c.Phone == "" || c.Unread != 2 || c.LastMessage.ExternalID != "m2" {
		t.Errorf("conversa depois da segunda mensagem: %+v", c)
	}

	// O mesmo ID em outra conversa ou canal não é duplicado.
	other := receive(t, s, tenantA, "outro-chat", "m1")
	msg = incoming(tenantA, "chat", "m1")
	msg.Channel = domain.ChannelSimulator
	sim, saved, err := s.SaveIncoming(ctx, msg)
	check(t, err)
	if !saved || other.ID == c.ID || sim.ID == c.ID {
		t.Errorf("conversas deveriam ser distintas: %d %d %d", c.ID, other.ID, sim.ID)
	}

	msg.ID = ""
	if _, _, err := s.SaveIncoming(ctx, msg); err == nil {
		t.Error("mensagem sem ID foi aceita")
	}
}

func TestDuplicateChangesNothing(t *testing.T) {
	s := newStore(t)
	receive(t, s, tenantA, "chat", "m1")
	c := receive(t, s, tenantA, "chat", "m2")
	before := must[ConversationDetail](t)(s.ConversationDetail(ctx, tenantA, c.ID))

	msg := incoming(tenantA, "chat", "m1")
	msg.Name, msg.From, msg.Text = "Outro nome", "5511888880000", "outro texto"
	msg.Timestamp = time.Now().Add(time.Hour)
	got, saved, err := s.SaveIncoming(ctx, msg)
	check(t, err)
	if saved || got.ID != c.ID {
		t.Fatalf("duplicada: saved=%v conversa=%d", saved, got.ID)
	}
	after := must[ConversationDetail](t)(s.ConversationDetail(ctx, tenantA, c.ID))
	if !reflect.DeepEqual(before, after) {
		t.Errorf("a duplicada mudou dados:\n antes  %+v\n depois %+v", before, after)
	}
}

func TestUnread(t *testing.T) {
	s := newStore(t)
	receive(t, s, tenantA, "chat", "m1")
	c := receive(t, s, tenantA, "chat", "m2")
	unread := func(step string, want int) {
		t.Helper()
		if got := get(t, s, c).Unread; got != want {
			t.Errorf("%s: não lidas = %d, esperado %d", step, got, want)
		}
	}
	unread("duas recebidas", 2)

	reply(t, s, c, domain.AuthorBot, domain.MessageFailed, "", false)
	reply(t, s, c, domain.AuthorBot, domain.MessageFailed, "", false) // dois sem ID externo
	unread("envio do bot falhou", 2)
	reply(t, s, c, domain.AuthorBot, domain.MessageSent, "s1", true)
	unread("mensagem automática de handoff", 2)
	reply(t, s, c, domain.AuthorBot, domain.MessageSent, "s2", false)
	unread("bot respondeu", 0)

	receive(t, s, tenantA, "chat", "m3")
	reply(t, s, c, domain.AuthorHuman, domain.MessageSent, "s3", false)
	unread("humano respondeu", 0)

	receive(t, s, tenantA, "chat", "m4")
	check(t, s.SetState(ctx, tenantA, c.ID, domain.StatePaused))
	unread("pausar", 1)
	_, _, err := s.CreateHandoff(ctx, domain.Handoff{TenantID: tenantA, ConversationID: c.ID})
	check(t, err)
	check(t, s.SetState(ctx, tenantA, c.ID, domain.StateBot))
	_, created, err := s.CreateHandoff(ctx, domain.Handoff{TenantID: tenantA, ConversationID: c.ID})
	check(t, err)
	if !created {
		t.Fatal("handoff não criado")
	}
	unread("handoff", 1)
	check(t, s.SetState(ctx, tenantA, c.ID, domain.StateHuman))
	unread("humano assumiu uma conversa já em human", 0)
}

func TestSaveOutgoingRejects(t *testing.T) {
	s := newStore(t)
	c := receive(t, s, tenantA, "chat", "m1")
	valid := domain.Message{
		TenantID: tenantA, ConversationID: c.ID, Author: domain.AuthorBot,
		Status: domain.MessageSent, ExternalID: "s1",
	}
	saved := must[domain.Message](t)(s.SaveOutgoing(ctx, valid, false))
	if saved.ID == 0 || saved.Direction != domain.DirectionOut || saved.CreatedAt.IsZero() {
		t.Errorf("mensagem devolvida: %+v", saved)
	}
	if last := get(t, s, c).LastMessage; !reflect.DeepEqual(*last, saved) {
		t.Errorf("lida %+v, devolvida %+v", *last, saved)
	}

	receive(t, s, tenantA, "chat", "m2")
	for name, change := range map[string]func(*domain.Message){
		"ID externo repetido":  func(*domain.Message) {},
		"autor cliente":        func(m *domain.Message) { m.Author, m.ExternalID = domain.AuthorCustomer, "x" },
		"status de entrada":    func(m *domain.Message) { m.Status, m.ExternalID = domain.MessageReceived, "x" },
		"conversa inexistente": func(m *domain.Message) { m.ConversationID, m.ExternalID = 999, "x" },
	} {
		msg := valid
		change(&msg)
		if _, err := s.SaveOutgoing(ctx, msg, false); err == nil {
			t.Errorf("%s: aceito", name)
		}
	}
	// A recusa desfaz a transação inteira, inclusive a contagem.
	if got := get(t, s, c).Unread; got != 1 {
		t.Errorf("não lidas = %d, esperado 1", got)
	}
}

func TestRecentMessages(t *testing.T) {
	s := newStore(t)
	c := receive(t, s, tenantA, "chat", "m1")
	reply(t, s, c, domain.AuthorBot, domain.MessageSent, "s1", false)
	// Data do canal anterior à da resposta: vale a ordem de registro.
	old := incoming(tenantA, "chat", "m2")
	old.Timestamp = time.Now().Add(-time.Hour)
	_, _, err := s.SaveIncoming(ctx, old)
	check(t, err)

	for limit, want := range map[int][]string{
		10: {"m1", "s1", "m2"}, 2: {"s1", "m2"}, 0: {}, -1: {},
	} {
		messages := must[[]domain.Message](t)(s.RecentMessages(ctx, tenantA, c.ID, limit))
		got := []string{}
		for _, m := range messages {
			got = append(got, m.ExternalID)
		}
		if messages == nil || !reflect.DeepEqual(got, want) {
			t.Errorf("limit %d: %v, esperado %v", limit, got, want)
		}
	}
}

func TestEnsureConversation(t *testing.T) {
	s := newStore(t)
	first := must[domain.Conversation](t)(s.EnsureConversation(ctx, tenantA, domain.ChannelWhatsApp, "equipe", ""))
	if first.State != domain.StateBot || first.Unread != 0 || first.LastMessage != nil || !first.LastMessageAt.IsZero() {
		t.Errorf("conversa nova: %+v", first)
	}
	second := must[domain.Conversation](t)(s.EnsureConversation(ctx, tenantA, domain.ChannelWhatsApp, "equipe", "5511888880000"))
	third := must[domain.Conversation](t)(s.EnsureConversation(ctx, tenantA, domain.ChannelWhatsApp, "equipe", "5511777770000"))
	if second.ID != first.ID || third.ID != first.ID || third.Phone != "5511888880000" {
		t.Errorf("conversas: %+v %+v", second, third)
	}
	if got := receive(t, s, tenantA, "equipe", "m1"); got.ID != first.ID {
		t.Errorf("a resposta abriu outra conversa: %d", got.ID)
	}
}

func TestStateAndHandoff(t *testing.T) {
	s := newStore(t)
	c := receive(t, s, tenantA, "chat", "m1")
	handoff := domain.Handoff{
		TenantID: tenantA, ConversationID: c.ID, ReasonCode: domain.ReasonAgentHandoff,
		Reason: "reclamação", Summary: "cliente reclamou",
	}
	state := func() domain.ConversationState {
		t.Helper()
		return must[domain.ConversationState](t)(s.ConversationState(ctx, tenantA, c.ID))
	}
	handoffs := func() []domain.Handoff {
		t.Helper()
		return must[ConversationDetail](t)(s.ConversationDetail(ctx, tenantA, c.ID)).Handoffs
	}

	check(t, s.SetState(ctx, tenantA, c.ID, domain.StatePaused))
	if _, created, err := s.CreateHandoff(ctx, handoff); err != nil || created || state() != domain.StatePaused {
		t.Fatalf("handoff em conversa pausada: created=%v err=%v", created, err)
	}
	check(t, s.SetState(ctx, tenantA, c.ID, domain.StateBot))

	got, created, err := s.CreateHandoff(ctx, handoff)
	check(t, err)
	if !created || got.ID == 0 || state() != domain.StateHuman {
		t.Fatalf("handoff: created=%v %+v", created, got)
	}
	if list := handoffs(); len(list) != 1 || !reflect.DeepEqual(list[0], got) || list[0].ResolvedAt != nil {
		t.Errorf("handoffs gravados: %+v", list)
	}
	if _, created, err := s.CreateHandoff(ctx, handoff); err != nil || created || len(handoffs()) != 1 {
		t.Errorf("segundo handoff: created=%v err=%v", created, err)
	}

	before := get(t, s, c).UpdatedAt
	time.Sleep(2 * time.Millisecond)
	check(t, s.SetState(ctx, tenantA, c.ID, domain.StateHuman))
	check(t, s.SetState(ctx, tenantA, c.ID, domain.StateHuman))
	if !get(t, s, c).UpdatedAt.Equal(before) || handoffs()[0].ResolvedAt != nil {
		t.Error("repetir o estado mudou a conversa ou o handoff")
	}

	check(t, s.SetState(ctx, tenantA, c.ID, domain.StateBot))
	resolved := handoffs()[0].ResolvedAt
	if resolved == nil || state() != domain.StateBot {
		t.Fatal("voltar para bot não resolveu o handoff")
	}
	time.Sleep(2 * time.Millisecond)
	check(t, s.SetState(ctx, tenantA, c.ID, domain.StateBot))
	if !handoffs()[0].ResolvedAt.Equal(*resolved) {
		t.Error("repetir bot mudou a data de resolução")
	}

	if err := s.SetState(ctx, tenantA, c.ID, "dormindo"); err == nil {
		t.Error("estado desconhecido aceito")
	}
	if err := s.SetState(ctx, tenantA, 999, domain.StateBot); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetState de conversa inexistente: %v", err)
	}
	handoff.ConversationID = 999
	if _, _, err := s.CreateHandoff(ctx, handoff); !errors.Is(err, ErrNotFound) {
		t.Errorf("CreateHandoff de conversa inexistente: %v", err)
	}
}
