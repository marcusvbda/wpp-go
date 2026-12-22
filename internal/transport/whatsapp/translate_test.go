package whatsapp

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"wpp-go/internal/domain"
)

const (
	customerPhone = "5511988887777"
	ownPhone      = "5511999990000"
)

var (
	customerPN  = types.NewJID(customerPhone, types.DefaultUserServer)
	customerLID = types.NewJID("123456789012345", types.HiddenUserServer)
	ownPN       = types.NewJID(ownPhone, types.DefaultUserServer)
	groupJID    = types.NewJID("120363000000000000", types.GroupServer)
)

// knownLID resolve só o @lid do cliente de teste.
func knownLID(lid types.JID) (types.JID, bool) {
	if lid == customerLID {
		return customerPN, true
	}
	return types.JID{}, false
}

func textMessage(text string) *waE2E.Message {
	return &waE2E.Message{Conversation: proto.String(text)}
}

func incoming(content *waE2E.Message, change ...func(*events.Message)) *events.Message {
	evt := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: customerPN, Sender: customerPN},
			ID:            "ABC",
			PushName:      "Maria",
			Timestamp:     time.Unix(1_700_000_000, 0),
		},
		Message: content,
	}
	for _, f := range change {
		f(evt)
	}
	return evt
}

func from(chat, sender, alt types.JID) func(*events.Message) {
	return func(evt *events.Message) {
		evt.Info.Chat, evt.Info.Sender, evt.Info.SenderAlt = chat, sender, alt
	}
}

func TestTranslate(t *testing.T) {
	wrapped := func(m *waE2E.Message) *waE2E.FutureProofMessage { return &waE2E.FutureProofMessage{Message: m} }
	direct := domain.IncomingMessage{
		ID: "ABC", Channel: domain.ChannelWhatsApp, ChatID: customerPhone + "@s.whatsapp.net",
		From: customerPhone, Name: "Maria", Timestamp: time.Unix(1_700_000_000, 0),
	}
	with := func(change func(*domain.IncomingMessage)) domain.IncomingMessage {
		msg := direct
		change(&msg)
		return msg
	}
	text := func(s string) domain.IncomingMessage {
		return with(func(m *domain.IncomingMessage) { m.Text = s })
	}
	media := func(kind domain.MediaType, caption string) domain.IncomingMessage {
		return with(func(m *domain.IncomingMessage) { m.MediaType, m.Text = kind, caption })
	}
	device := customerPN
	device.Device = 3

	cases := map[string]struct {
		evt  *events.Message
		want domain.IncomingMessage
	}{
		"texto": {incoming(textMessage("oi")), text("oi")},
		"texto estendido": {incoming(&waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String("veja o link")}}), text("veja o link")},
		"legenda de imagem": {incoming(&waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			Caption: proto.String("foto")}}), media(domain.MediaImage, "foto")},
		"legenda de vídeo": {incoming(&waE2E.Message{VideoMessage: &waE2E.VideoMessage{
			Caption: proto.String("vídeo")}}), media(domain.MediaVideo, "vídeo")},
		"documento com legenda embrulhado": {incoming(&waE2E.Message{DocumentWithCaptionMessage: wrapped(
			&waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Caption: proto.String("contrato")}})}),
			media(domain.MediaDocument, "contrato")},
		"mensagem temporária": {incoming(&waE2E.Message{EphemeralMessage: wrapped(textMessage("some"))}), text("some")},
		"visualização única": {incoming(&waE2E.Message{ViewOnceMessageV2: wrapped(
			&waE2E.Message{ImageMessage: &waE2E.ImageMessage{}})}), media(domain.MediaImage, "")},
		"áudio sem texto":    {incoming(&waE2E.Message{AudioMessage: &waE2E.AudioMessage{}}), media(domain.MediaAudio, "")},
		"figurinha":          {incoming(&waE2E.Message{StickerMessage: &waE2E.StickerMessage{}}), media(domain.MediaSticker, "")},
		"contato":            {incoming(&waE2E.Message{ContactMessage: &waE2E.ContactMessage{}}), media(domain.MediaContact, "")},
		"localização":        {incoming(&waE2E.Message{LocationMessage: &waE2E.LocationMessage{}}), media(domain.MediaLocation, "")},
		"aparelho vinculado": {incoming(textMessage("oi"), from(customerPN, device, types.JID{})), text("oi")},
		"grupo": {incoming(textMessage("oi"), from(groupJID, customerPN, types.JID{})),
			with(func(m *domain.IncomingMessage) {
				m.Text, m.ChatID, m.IsGroup = "oi", "120363000000000000@g.us", true
			})},
		"status": {incoming(textMessage("oi"), from(types.StatusBroadcastJID, customerPN, types.JID{})),
			with(func(m *domain.IncomingMessage) {
				m.Text, m.ChatID, m.IsBroadcast = "oi", "status@broadcast", true
			})},
		"newsletter": {incoming(textMessage("oi"), from(types.NewJID("111", types.NewsletterServer),
			types.NewJID("111", types.NewsletterServer), types.JID{})),
			with(func(m *domain.IncomingMessage) {
				m.Text, m.ChatID, m.From, m.IsBroadcast = "oi", "111@newsletter", "", true
			})},
		"própria": {incoming(textMessage("respondi"), from(customerLID, ownPN, types.JID{}), func(evt *events.Message) {
			evt.Info.IsFromMe = true
			evt.Info.RecipientAlt = customerPN
		}), with(func(m *domain.IncomingMessage) { m.Text, m.From, m.IsFromMe = "respondi", ownPhone, true })},
		"@lid com telefone alternativo": {incoming(textMessage("oi"), from(customerLID, customerLID, customerPN)), text("oi")},
		"@lid com telefone na sessão":   {incoming(textMessage("oi"), from(customerLID, customerLID, types.JID{})), text("oi")},
		"@lid sem telefone conhecido": {
			incoming(textMessage("oi"), from(types.NewJID("999", types.HiddenUserServer),
				types.NewJID("999", types.HiddenUserServer), types.JID{})),
			with(func(m *domain.IncomingMessage) { m.Text, m.From, m.ChatID = "oi", "", "999@lid" })},
		"pedida de novo ao celular": {incoming(textMessage("oi"), func(evt *events.Message) {
			evt.SourceWebMsg, evt.UnavailableRequestID = &waWeb.WebMessageInfo{}, "REQ"
		}), text("oi")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, discarded := translate(tc.evt, knownLID)
			if discarded != "" {
				t.Fatalf("descartada: %s", discarded)
			}
			if got != tc.want {
				t.Fatalf("mensagem =\n%+v\nquero\n%+v", got, tc.want)
			}
		})
	}
}

func TestTranslateDiscards(t *testing.T) {
	cases := map[string]*events.Message{
		"reação":     incoming(&waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("👍")}}),
		"edição":     incoming(textMessage("corrigido"), func(evt *events.Message) { evt.IsEdit = true }),
		"exclusão":   incoming(&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum()}}),
		"atributo":   incoming(textMessage("x"), func(evt *events.Message) { evt.Info.Edit = types.EditAttributeSenderRevoke }),
		"histórico":  incoming(textMessage("antiga"), func(evt *events.Message) { evt.SourceWebMsg = &waWeb.WebMessageInfo{} }),
		"só a chave": incoming(&waE2E.Message{SenderKeyDistributionMessage: &waE2E.SenderKeyDistributionMessage{}}),
		"vazia":      incoming(nil),
	}
	for name, evt := range cases {
		t.Run(name, func(t *testing.T) {
			if msg, discarded := translate(evt, knownLID); discarded == "" {
				t.Fatalf("não descartou: %+v", msg)
			}
		})
	}
}

func TestSamePersonSameChatID(t *testing.T) {
	byPhone, _ := translate(incoming(textMessage("a")), knownLID)
	byLID, _ := translate(incoming(textMessage("b"), from(customerLID, customerLID, types.JID{})), knownLID)
	byAlt, _ := translate(incoming(textMessage("c"), from(customerLID, customerLID, customerPN)), nil)
	if byPhone.ChatID == "" || byLID.ChatID != byPhone.ChatID || byAlt.ChatID != byPhone.ChatID {
		t.Fatalf("ChatIDs diferentes: %q, %q, %q", byPhone.ChatID, byLID.ChatID, byAlt.ChatID)
	}
}
