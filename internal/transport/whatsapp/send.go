package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"wpp-go/internal/domain"
)

// presenceTimeout limita o encerramento do "digitando", que roda mesmo depois
// de um cancelamento.
const presenceTimeout = 5 * time.Second

var (
	// ErrNotConnected indica que não há conexão com o WhatsApp agora. Nada é
	// reenviado sozinho.
	ErrNotConnected = domain.ErrNotConnected
	// ErrNotOnWhatsApp indica que o número não tem WhatsApp.
	ErrNotOnWhatsApp = errors.New("whatsapp: número sem WhatsApp")
)

var _ domain.Sender = (*Transport)(nil)

// messenger é o que o transporte usa da biblioteca para trocar mensagens.
type messenger interface {
	SendPresence(ctx context.Context, state types.Presence) error
	SendChatPresence(ctx context.Context, jid types.JID, state types.ChatPresence, media types.ChatPresenceMedia) error
	SendMessage(ctx context.Context, to types.JID, message *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	MarkRead(ctx context.Context, ids []types.MessageID, timestamp time.Time, chat, sender types.JID, receiptType ...types.ReceiptType) error
	IsOnWhatsApp(ctx context.Context, phones []string) ([]types.IsOnWhatsAppResponse, error)
	// PNForLID devolve um JID vazio se o telefone não for conhecido.
	PNForLID(ctx context.Context, lid types.JID) (types.JID, error)
}

func (c meowClient) PNForLID(ctx context.Context, lid types.JID) (types.JID, error) {
	return c.Store.LIDs.GetPNForLID(ctx, lid)
}

// connectedClient devolve o cliente se houver conexão. A leitura do estado vem
// antes da do cliente: só há conexão depois que Start o gravou.
func (t *Transport) connectedClient() (waClient, error) {
	if t.session.snapshot().State != domain.SessionConnected {
		return nil, ErrNotConnected
	}
	return t.currentClient(), nil
}

// userJID aceita só o endereço de uma pessoa: o transporte não escreve em grupo
// nem em lista de transmissão.
func userJID(chatID string) (types.JID, error) {
	jid, err := types.ParseJID(chatID)
	if err != nil || jid.User == "" ||
		(jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer) {
		return types.JID{}, errors.New("whatsapp: chatID não é o de uma pessoa")
	}
	return jid.ToNonAD(), nil
}

// SendText espera opts.Delay, mostra "digitando" por opts.Typing, chama
// opts.BeforeSend e envia. A conta só fica disponível durante o envio, para não
// silenciar as notificações do celular.
func (t *Transport) SendText(ctx context.Context, chatID, text string, opts domain.SendOptions) (string, error) {
	to, err := userJID(chatID)
	if err != nil {
		return "", err
	}
	if _, err := t.connectedClient(); err != nil {
		return "", err
	}
	if err := t.sleep(ctx, opts.Delay); err != nil {
		return "", err
	}
	// A conexão pode ter caído durante a espera.
	client, err := t.connectedClient()
	if err != nil {
		return "", err
	}

	stopTyping := t.startTyping(ctx, client, to)
	defer stopTyping()

	if err := t.sleep(ctx, opts.Typing); err != nil {
		return "", err
	}
	if opts.BeforeSend != nil {
		if err := opts.BeforeSend(ctx); err != nil {
			return "", err
		}
	}
	resp, err := client.SendMessage(ctx, to, &waE2E.Message{Conversation: proto.String(text)})
	if errors.Is(err, whatsmeow.ErrNotConnected) {
		return "", maskError(fmt.Errorf("%w: %w", ErrNotConnected, err))
	}
	if err != nil {
		return "", maskError(fmt.Errorf("whatsapp: enviar mensagem: %w", err))
	}
	t.log.Debug("mensagem enviada", "id", resp.ID, "telefone", domain.MaskPhone(to.User),
		"texto", truncate(text, logTextLimit))
	return resp.ID, nil
}

// Typing mostra "digitando" na conversa até a função devolvida ser chamada. Sem
// conexão ou com um chatID inválido, não faz nada.
func (t *Transport) Typing(ctx context.Context, chatID string) (stop func()) {
	to, err := userJID(chatID)
	if err != nil {
		return func() {}
	}
	client, err := t.connectedClient()
	if err != nil {
		return func() {}
	}
	return t.startTyping(ctx, client, to)
}

// startTyping fica disponível e começa o "digitando"; a função devolvida
// desfaz. Com envios simultâneos, só o último volta para indisponível, para não
// apagar o "digitando" dos outros.
func (t *Transport) startTyping(ctx context.Context, client waClient, to types.JID) (stop func()) {
	t.presence.Lock()
	t.typing++
	t.logPresence(client.SendPresence(ctx, types.PresenceAvailable))
	t.presence.Unlock()
	t.logPresence(client.SendChatPresence(ctx, to, types.ChatPresenceComposing, types.ChatPresenceMediaText))

	return func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), presenceTimeout)
		defer cancel()
		t.logPresence(client.SendChatPresence(ctx, to, types.ChatPresencePaused, types.ChatPresenceMediaText))
		t.presence.Lock()
		defer t.presence.Unlock()
		if t.typing--; t.typing == 0 {
			t.logPresence(client.SendPresence(ctx, types.PresenceUnavailable))
		}
	}
}

func (t *Transport) logPresence(err error) {
	if err != nil {
		t.log.Warn("falha ao enviar presença", "erro", maskError(err))
	}
}

// sleep espera d ou o fim de ctx.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// MarkRead marca as mensagens como lidas no endereço por onde chegaram. O que
// não está mais na memória é marcado em chatID.
func (t *Transport) MarkRead(ctx context.Context, chatID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	client, err := t.connectedClient()
	if err != nil {
		return err
	}
	// A biblioteca pede uma chamada por conversa e remetente.
	groups := make(map[origin][]types.MessageID)
	for _, id := range ids {
		from, ok := t.origins.get(id)
		if !ok {
			jid, err := userJID(chatID)
			if err != nil {
				return err
			}
			from = origin{chat: jid, sender: jid}
		}
		groups[from] = append(groups[from], id)
	}
	var errs []error
	for from, group := range groups {
		if err := client.MarkRead(ctx, group, time.Now(), from.chat, from.sender); err != nil {
			errs = append(errs, fmt.Errorf("whatsapp: marcar como lida: %w", err))
		}
	}
	return maskError(errors.Join(errs...))
}

// ResolvePhone pergunta ao WhatsApp o endereço de um número, que precisa ter o
// código do país.
func (t *Transport) ResolvePhone(ctx context.Context, phone string) (string, error) {
	client, err := t.connectedClient()
	if err != nil {
		return "", err
	}
	digits := domain.NormalizePhone(phone)
	if digits == "" {
		return "", ErrNotOnWhatsApp
	}
	var queries []string
	for _, variant := range phoneVariants(digits) {
		queries = append(queries, "+"+variant)
	}
	responses, err := client.IsOnWhatsApp(ctx, queries)
	if err != nil {
		return "", maskError(fmt.Errorf("whatsapp: consultar número: %w", err))
	}
	var found *types.IsOnWhatsAppResponse
	for i, resp := range responses {
		// Vale a resposta sobre o número como foi pedido, se houver.
		if resp.IsIn && (found == nil || strings.TrimPrefix(resp.Query, "+") == digits) {
			found = &responses[i]
		}
	}
	if found == nil {
		return "", ErrNotOnWhatsApp
	}
	if user := phoneOf(t.resolveLID, found.JID, found.PhoneNumber); user != "" {
		return phoneChatID(user), nil
	}
	// O WhatsApp não informou o telefone: fica o que foi consultado.
	if query := domain.NormalizePhone(found.Query); query != "" {
		digits = query
	}
	return phoneChatID(digits), nil
}

// phoneVariants devolve o número e, se for um celular brasileiro, também a
// forma com ou sem o nono dígito, porque o WhatsApp pode ter qualquer uma.
func phoneVariants(digits string) []string {
	variants := []string{digits}
	if !strings.HasPrefix(digits, "55") {
		return variants
	}
	switch {
	case len(digits) == 13 && digits[4] == '9' && digits[5] >= '6':
		variants = append(variants, digits[:4]+digits[5:])
	case len(digits) == 12 && digits[4] >= '6':
		variants = append(variants, digits[:4]+"9"+digits[4:])
	}
	return variants
}
