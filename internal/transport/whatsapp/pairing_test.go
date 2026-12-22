package whatsapp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"wpp-go/internal/domain"
)

var (
	codeItem    = whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: "codigo-de-teste"}
	expired     = []whatsmeow.QRChannelItem{codeItem, whatsmeow.QRChannelTimeout}
	paired      = []whatsmeow.QRChannelItem{codeItem, whatsmeow.QRChannelSuccess}
	passkeyItem = whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventPasskeyRequest}
)

func TestPairingByQR(t *testing.T) {
	client := &fakeClient{attempts: [][]whatsmeow.QRChannelItem{
		expired,
		{passkeyItem, codeItem, whatsmeow.QRChannelSuccess},
	}}
	h := newHarness(t, client, Options{})
	h.start()
	h.wantState(domain.SessionAwaitingPairing)
	h.wait()

	if client.qrCalls != 2 || client.connects != 2 || len(client.pairPhone) != 0 {
		t.Fatalf("qrCalls = %d, connects = %d, pairPhone = %v", client.qrCalls, client.connects, client.pairPhone)
	}
	if !strings.Contains(h.terminal.String(), "█") {
		t.Fatal("o QR não foi desenhado")
	}

	h.emit(&events.PairSuccess{ID: types.NewJID("5511999990000", types.DefaultUserServer)})
	h.wantState(domain.SessionConnecting)
	h.emit(&events.Connected{})
	h.wantState(domain.SessionConnected)
}

func TestPairingGivesUpAfterFiveRestarts(t *testing.T) {
	client := &fakeClient{}
	for range 10 {
		client.attempts = append(client.attempts, expired)
	}
	h := newHarness(t, client, Options{})
	h.start()
	h.wait()

	if client.qrCalls != 6 {
		t.Fatalf("tentativas = %d, quero 1 e mais 5", client.qrCalls)
	}
	h.wantState(domain.SessionAwaitingPairing)
	// Sem pareamento, a queda da conexão não é desconexão nem gera alerta.
	h.emit(&events.Disconnected{})
	h.wantState(domain.SessionAwaitingPairing)
	if len(h.timers) != 0 {
		t.Fatal("armou alerta sem pareamento")
	}
}

func TestPairingDoesNotRestartOnError(t *testing.T) {
	client := &fakeClient{attempts: [][]whatsmeow.QRChannelItem{
		{codeItem, {Event: whatsmeow.QRChannelEventError, Error: errors.New("recusado")}},
		paired,
	}}
	h := newHarness(t, client, Options{})
	h.start()
	h.wait()
	if client.qrCalls != 1 {
		t.Fatalf("tentativas = %d", client.qrCalls)
	}
	h.wantState(domain.SessionAwaitingPairing)
}

func TestPairingByPhoneCode(t *testing.T) {
	client := &fakeClient{attempts: [][]whatsmeow.QRChannelItem{
		{codeItem, codeItem, whatsmeow.QRChannelSuccess},
	}}
	h := newHarness(t, client, Options{PairPhone: "+55 (11) 99999-0000"})
	h.start()
	h.wait()

	if len(client.pairPhone) != 1 || client.pairPhone[0] != "5511999990000 Chrome (Linux)" {
		t.Fatalf("pairPhone = %q", client.pairPhone)
	}
	out := h.terminal.String()
	if !strings.Contains(out, "ABCD-EFGH") || strings.Contains(out, "█") {
		t.Fatalf("terminal = %q", out)
	}
}

func TestPairingByPhoneCodeFailure(t *testing.T) {
	client := &fakeClient{
		attempts: [][]whatsmeow.QRChannelItem{{codeItem}, paired},
		pairErr:  errors.New("limite"),
	}
	h := newHarness(t, client, Options{PairPhone: "5511999990000"})
	h.start()
	h.wait()
	if client.qrCalls != 1 || client.disconnects == 0 {
		t.Fatalf("tentativas = %d, disconnects = %d", client.qrCalls, client.disconnects)
	}
	h.wantState(domain.SessionAwaitingPairing)
}

func TestStopWhileWaitingForPairing(t *testing.T) {
	client := &fakeClient{} // o canal fica aberto
	h := newHarness(t, client, Options{})
	started := make(chan struct{})
	go func() {
		defer close(started)
		if err := h.transport.Start(context.Background()); err != nil {
			t.Error(err)
		}
		h.transport.Stop()
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("Start ou Stop ficou preso no pareamento")
	}
	if h.db.closed != 1 {
		t.Fatal("o banco não foi fechado")
	}
}
