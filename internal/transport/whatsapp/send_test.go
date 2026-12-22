package whatsapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"wpp-go/internal/domain"
)

// messaging é a parte de fakeClient que troca mensagens; calls registra, em
// ordem, o que o transporte fez.
type messaging struct {
	callsMu     sync.Mutex
	calls       []string
	presenceErr error
	sendErr     error
	markErr     error
	queryErr    error
	lids        map[types.JID]types.JID
	onWhatsApp  []types.IsOnWhatsAppResponse
	queried     []string
}

func (m *messaging) record(format string, args ...any) {
	m.callsMu.Lock()
	defer m.callsMu.Unlock()
	m.calls = append(m.calls, fmt.Sprintf(format, args...))
}

func (m *messaging) SendPresence(_ context.Context, state types.Presence) error {
	m.record("presença %s", state)
	return m.presenceErr
}

func (m *messaging) SendChatPresence(_ context.Context, _ types.JID, state types.ChatPresence, _ types.ChatPresenceMedia) error {
	m.record("chat %s", state)
	return m.presenceErr
}

func (m *messaging) SendMessage(_ context.Context, to types.JID, msg *waE2E.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	m.record("envio %s %s", to, msg.GetConversation())
	return whatsmeow.SendResponse{ID: "SAIU"}, m.sendErr
}

func (m *messaging) MarkRead(_ context.Context, ids []types.MessageID, _ time.Time, chat, sender types.JID, _ ...types.ReceiptType) error {
	m.record("lida %v %s %s", ids, chat, sender)
	return m.markErr
}

func (m *messaging) IsOnWhatsApp(_ context.Context, phones []string) ([]types.IsOnWhatsAppResponse, error) {
	m.queried = phones
	return m.onWhatsApp, m.queryErr
}

func (m *messaging) PNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	return m.lids[lid], nil
}

// connectedHarness devolve um transporte conectado cujas esperas só são
// registradas.
func connectedHarness(t *testing.T) *harness {
	h := newHarness(t, pairedClient(), Options{})
	h.transport.sleep = func(ctx context.Context, d time.Duration) error {
		h.client.record("espera %s", d)
		return ctx.Err()
	}
	h.start()
	h.wait()
	h.emit(&events.Connected{})
	return h
}

func (h *harness) wantCalls(want ...string) {
	h.t.Helper()
	if !slices.Equal(h.client.calls, want) {
		h.t.Fatalf("chamadas =\n%q\nquero\n%q", h.client.calls, want)
	}
}

const chatID = customerPhone + "@s.whatsapp.net"

func sendOptions(h *harness, beforeSend error) domain.SendOptions {
	return domain.SendOptions{
		Delay:  2 * time.Second,
		Typing: time.Second,
		BeforeSend: func(context.Context) error {
			h.client.record("BeforeSend")
			return beforeSend
		},
	}
}

func TestSendTextOrder(t *testing.T) {
	h := connectedHarness(t)
	id, err := h.transport.SendText(context.Background(), chatID, "olá", sendOptions(h, nil))
	if err != nil || id != "SAIU" {
		t.Fatalf("id = %q, erro = %v", id, err)
	}
	h.wantCalls("espera 2s", "presença available", "chat composing", "espera 1s", "BeforeSend",
		"envio "+chatID+" olá", "chat paused", "presença unavailable")
}

func TestSendTextRefused(t *testing.T) {
	h := connectedHarness(t)
	refused := errors.New("conversa assumida")
	_, err := h.transport.SendText(context.Background(), chatID, "olá", sendOptions(h, refused))
	if !errors.Is(err, refused) {
		t.Fatalf("erro = %v", err)
	}
	h.wantCalls("espera 2s", "presença available", "chat composing", "espera 1s", "BeforeSend",
		"chat paused", "presença unavailable")
}

func TestSendTextCancelledWhileTyping(t *testing.T) {
	h := connectedHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	h.transport.sleep = func(ctx context.Context, d time.Duration) error {
		if d == time.Second {
			cancel()
		}
		return ctx.Err()
	}
	_, err := h.transport.SendText(ctx, chatID, "olá", sendOptions(h, nil))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("erro = %v", err)
	}
	h.wantCalls("presença available", "chat composing", "chat paused", "presença unavailable")
}

func TestSendTextFailures(t *testing.T) {
	h := connectedHarness(t)
	h.client.presenceErr = errors.New("sem presença")
	if _, err := h.transport.SendText(context.Background(), chatID, "olá", domain.SendOptions{}); err != nil {
		t.Fatalf("falha de presença não pode impedir o envio: %v", err)
	}

	h.client.calls = nil
	h.client.sendErr = whatsmeow.ErrNotConnected
	_, err := h.transport.SendText(context.Background(), chatID, "olá", domain.SendOptions{})
	if !errors.Is(err, ErrNotConnected) {
		t.Fatalf("erro = %v", err)
	}
	sends := 0
	for _, call := range h.client.calls {
		if call == "envio "+chatID+" olá" {
			sends++
		}
	}
	if sends != 1 {
		t.Fatalf("envios = %d: não pode reenviar", sends)
	}

	for _, other := range []string{"120363000000000000@g.us", "status@broadcast", "sim:5511", ""} {
		if _, err := h.transport.SendText(context.Background(), other, "olá", domain.SendOptions{}); err == nil {
			t.Fatalf("aceitou o chatID %q", other)
		}
	}
}

// Os erros do transporte vão para os logs de quem o chama.
func TestErrorsMaskPhones(t *testing.T) {
	h := connectedHarness(t)
	var out bytes.Buffer
	h.transport.log = slog.New(slog.NewTextHandler(&out, nil))
	cause := errors.New("sessão com " + customerPhone + ":0 (" + chatID + ")")
	h.client.presenceErr, h.client.sendErr, h.client.markErr, h.client.queryErr = cause, cause, cause, cause

	ctx := context.Background()
	_, sendErr := h.transport.SendText(ctx, chatID, "olá", domain.SendOptions{})
	markErr := h.transport.MarkRead(ctx, chatID, []string{"ABC"})
	_, queryErr := h.transport.ResolvePhone(ctx, customerPhone)

	for name, err := range map[string]error{"SendText": sendErr, "MarkRead": markErr, "ResolvePhone": queryErr} {
		if !errors.Is(err, cause) {
			t.Fatalf("%s: erro = %v", name, err)
		}
		if strings.Contains(err.Error(), customerPhone) {
			t.Errorf("%s: número inteiro no erro: %v", name, err)
		}
	}
	if got := out.String(); !strings.Contains(got, "falha ao enviar presença") || strings.Contains(got, customerPhone) {
		t.Errorf("log de presença: %s", got)
	}
}

func TestNotConnected(t *testing.T) {
	h := connectedHarness(t)
	h.emit(&events.Disconnected{})

	_, err := h.transport.SendText(context.Background(), chatID, "olá", sendOptions(h, nil))
	if !errors.Is(err, ErrNotConnected) {
		t.Fatalf("SendText: %v", err)
	}
	if err := h.transport.MarkRead(context.Background(), chatID, []string{"ABC"}); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("MarkRead: %v", err)
	}
	if _, err := h.transport.ResolvePhone(context.Background(), customerPhone); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("ResolvePhone: %v", err)
	}
	h.wantCalls()
}

func TestMarkRead(t *testing.T) {
	h := connectedHarness(t)
	h.emit(incoming(textMessage("oi"), from(customerLID, customerLID, customerPN)))

	if err := h.transport.MarkRead(context.Background(), chatID, []string{"ABC"}); err != nil {
		t.Fatal(err)
	}
	if err := h.transport.MarkRead(context.Background(), chatID, []string{"ANTIGA"}); err != nil {
		t.Fatal(err)
	}
	h.wantCalls(
		"lida [ABC] "+customerLID.String()+" "+customerLID.String(),
		"lida [ANTIGA] "+chatID+" "+chatID,
	)
}

func TestOriginsAreBounded(t *testing.T) {
	o := newOrigins(2)
	for _, id := range []string{"1", "2", "2", "3"} {
		o.add(id, origin{chat: customerPN})
	}
	_, first := o.get("1")
	_, second := o.get("2")
	_, third := o.get("3")
	if first || !second || !third || len(o.byID) != 2 {
		t.Fatalf("1=%v 2=%v 3=%v", first, second, third)
	}
}

func TestSlowReceiverDoesNotBlockEvents(t *testing.T) {
	h := newHarness(t, pairedClient(), Options{})
	release := make(chan struct{})
	got := make(chan string, 2)
	h.transport.onMessage = func(msg domain.IncomingMessage) {
		<-release
		got <- msg.Text
	}
	h.start()

	// Sem a fila, a primeira chamada travaria aqui.
	h.emit(incoming(textMessage("primeira")))
	h.emit(incoming(textMessage("segunda")))
	close(release)

	for _, want := range []string{"primeira", "segunda"} {
		select {
		case text := <-got:
			if text != want {
				t.Fatalf("texto = %q, quero %q", text, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("mensagem não entregue")
		}
	}
}

func TestResolvePhone(t *testing.T) {
	// O número foi pedido com o nono dígito, mas a conta é a antiga, sem ele.
	old := types.NewJID("551188887777", types.DefaultUserServer)
	cases := map[string]struct {
		responses []types.IsOnWhatsAppResponse
		want      string
		err       error
	}{
		"existente": {
			responses: []types.IsOnWhatsAppResponse{{Query: "+" + customerPhone, JID: old, IsIn: true}},
			want:      "551188887777@s.whatsapp.net",
		},
		"endereçado por @lid": {
			responses: []types.IsOnWhatsAppResponse{{JID: customerLID, PhoneNumber: old, IsIn: true}},
			want:      "551188887777@s.whatsapp.net",
		},
		"@lid com telefone na sessão": {
			responses: []types.IsOnWhatsAppResponse{{JID: customerLID, IsIn: true}},
			want:      chatID,
		},
		"inexistente": {
			responses: []types.IsOnWhatsAppResponse{{Query: "+" + customerPhone}},
			err:       ErrNotOnWhatsApp,
		},
		"sem resposta": {err: ErrNotOnWhatsApp},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := connectedHarness(t)
			h.client.lids = map[types.JID]types.JID{customerLID: customerPN}
			h.client.onWhatsApp = tc.responses
			got, err := h.transport.ResolvePhone(context.Background(), "+55 (11) 98888-7777")
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("chatID = %q, erro = %v", got, err)
			}
			want := []string{"+5511988887777", "+551188887777"}
			if !slices.Equal(h.client.queried, want) {
				t.Fatalf("consultados = %q", h.client.queried)
			}
		})
	}
}
