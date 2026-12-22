package whatsapp

import (
	"context"
	"fmt"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"

	"wpp-go/internal/domain"
)

const (
	// pairRestarts é quantas vezes o pareamento recomeça depois de expirar.
	pairRestarts = 5
	// O servidor só aceita nomes no formato "Navegador (Sistema)".
	pairClientName = "Chrome (Linux)"
)

type pairOutcome int

const (
	pairDone    pairOutcome = iota // pareado
	pairExpired                    // vale recomeçar
	pairFailed                     // não adianta recomeçar
)

// pair pareia a sessão, recomeçando quando os códigos expiram. Roda em segundo
// plano até parear, desistir ou ctx acabar.
func (t *Transport) pair(ctx context.Context, client waClient) {
	for restart := 0; ; restart++ {
		outcome := t.pairOnce(ctx, client)
		if ctx.Err() != nil || outcome == pairDone {
			return
		}
		if outcome == pairFailed || restart == pairRestarts {
			break
		}
		t.log.Warn("pareamento expirou; recomeçando", "tentativa", restart+1, "de", pairRestarts)
		client.Disconnect()
		// A espera cresce para não gastar as tentativas com a rede fora e dá
		// tempo de a biblioteca terminar de fechar a conexão anterior.
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(restart+1) * t.pairRetryDelay):
		}
	}
	client.Disconnect()
	t.session.awaitingPairing("pareamento não concluído")
	t.log.Error("pareamento não concluído; reinicie o serviço para tentar de novo")
}

// pairOnce faz uma tentativa: conecta e acompanha o canal até ele fechar.
func (t *Transport) pairOnce(ctx context.Context, client waClient) pairOutcome {
	// O canal precisa ser pedido antes de conectar.
	items, err := client.GetQRChannel(ctx)
	if err != nil {
		t.log.Error("falha ao iniciar o pareamento", "erro", maskError(err))
		return pairFailed
	}
	if err := client.ConnectContext(ctx); err != nil {
		t.log.Error("falha ao conectar para parear", "erro", maskError(err))
		return pairFailed
	}

	phone := domain.NormalizePhone(t.opts.PairPhone)
	codeRequested := false
	outcome := pairFailed
	for {
		var item whatsmeow.QRChannelItem
		var open bool
		select {
		case <-ctx.Done():
			return pairFailed
		case item, open = <-items:
		}
		if !open {
			return outcome
		}
		// Só o último item antes do fechamento decide o resultado.
		outcome = pairFailed

		switch item.Event {
		case whatsmeow.QRChannelEventCode:
			switch {
			case phone == "":
				fmt.Fprintln(t.opts.Terminal, "\nLeia o QR no WhatsApp: Aparelhos conectados > Conectar aparelho")
				qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, t.opts.Terminal)
			case !codeRequested:
				// O primeiro item mostra que a conexão já aceita o pedido.
				codeRequested = true
				code, err := client.PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, pairClientName)
				if err != nil {
					t.log.Error("falha ao pedir o código de pareamento", "erro", maskError(err))
					return pairFailed
				}
				fmt.Fprintf(t.opts.Terminal, "\nCódigo de pareamento: %s\n"+
					"No WhatsApp: Aparelhos conectados > Conectar aparelho > Conectar com número de telefone\n", code)
			}
		case whatsmeow.QRChannelSuccess.Event:
			outcome = pairDone
		case whatsmeow.QRChannelTimeout.Event:
			outcome = pairExpired
		case whatsmeow.QRChannelScannedWithoutMultidevice.Event:
			t.log.Warn("o celular não tem vários aparelhos ativado; ative e leia o QR de novo")
		case whatsmeow.QRChannelEventPasskeyRequest, whatsmeow.QRChannelEventPasskeyResponse:
			t.log.Warn("o WhatsApp pediu passkey, que este serviço não responde", "evento", item.Event)
		default:
			t.log.Error("evento de pareamento", "evento", item.Event, "erro", maskError(item.Error))
		}
	}
}
