package whatsapp

import (
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"wpp-go/internal/domain"
)

// lidResolver devolve o JID de telefone de um JID @lid, se for conhecido.
type lidResolver func(lid types.JID) (types.JID, bool)

// translate converte um evento da biblioteca na mensagem normalizada. O que não
// é mensagem de uma pessoa é descartado, com o motivo em discarded. TenantID
// fica vazio: o transporte não sabe de quem é o atendimento.
func translate(evt *events.Message, resolve lidResolver) (msg domain.IncomingMessage, discarded string) {
	// Uma mensagem pedida de novo ao celular vem no formato do histórico, mas
	// é nova.
	if evt.SourceWebMsg != nil && evt.UnavailableRequestID == "" {
		return msg, "histórico sincronizado"
	}
	if evt.IsEdit || evt.Info.Edit != types.EditAttributeEmpty {
		return msg, "edição ou exclusão"
	}
	content := unwrap(evt.Message)
	switch {
	case content.GetReactionMessage() != nil || content.GetEncReactionMessage() != nil:
		return msg, "reação"
	case content.GetEditedMessage() != nil || content.GetSecretEncryptedMessage() != nil:
		return msg, "edição"
	case content.GetProtocolMessage() != nil:
		return msg, "mensagem de protocolo"
	}
	text, media := body(content)
	if text == "" && media == domain.MediaNone {
		return msg, "sem conteúdo suportado"
	}

	info := evt.Info
	msg = domain.IncomingMessage{
		ID:          info.ID,
		Channel:     domain.ChannelWhatsApp,
		ChatID:      info.Chat.ToNonAD().String(),
		From:        phoneOf(resolve, info.Sender, info.SenderAlt),
		Name:        info.PushName,
		Text:        text,
		MediaType:   media,
		Timestamp:   info.Timestamp,
		IsFromMe:    info.IsFromMe,
		IsGroup:     info.Chat.Server == types.GroupServer,
		IsBroadcast: info.Chat.Server == types.BroadcastServer || info.Chat.Server == types.NewsletterServer,
	}
	if !msg.IsGroup && !msg.IsBroadcast {
		// Numa conversa direta o ChatID é o da outra pessoa, que numa mensagem
		// própria é o destinatário.
		peer := msg.From
		if info.IsFromMe {
			peer = phoneOf(resolve, info.Chat, info.RecipientAlt)
		}
		if peer != "" {
			msg.ChatID = phoneChatID(peer)
		}
	}
	return msg, ""
}

// phoneOf devolve o telefone de um endereço, que pode ser um @lid: o próprio
// endereço, o alternativo ou o que a sessão conhece. Vazio se nada resolver.
func phoneOf(resolve lidResolver, jid, alt types.JID) string {
	for _, candidate := range []types.JID{jid, alt} {
		if candidate.Server == types.DefaultUserServer {
			return candidate.User
		}
	}
	if jid.Server == types.HiddenUserServer && resolve != nil {
		if pn, ok := resolve(jid.ToNonAD()); ok && pn.Server == types.DefaultUserServer {
			return pn.User
		}
	}
	return ""
}

// phoneChatID é o ChatID canônico de um telefone.
func phoneChatID(phone string) string {
	return types.NewJID(phone, types.DefaultUserServer).String()
}

// unwrap tira os envelopes de mensagem temporária, de visualização única, de
// documento com legenda e de mensagem enviada por outro aparelho próprio.
func unwrap(msg *waE2E.Message) *waE2E.Message {
	for {
		var inner *waE2E.Message
		for _, next := range []*waE2E.Message{
			msg.GetDeviceSentMessage().GetMessage(),
			msg.GetEphemeralMessage().GetMessage(),
			msg.GetViewOnceMessage().GetMessage(),
			msg.GetViewOnceMessageV2().GetMessage(),
			msg.GetViewOnceMessageV2Extension().GetMessage(),
			msg.GetDocumentWithCaptionMessage().GetMessage(),
		} {
			if next != nil {
				inner = next
				break
			}
		}
		if inner == nil {
			return msg
		}
		msg = inner
	}
}

// body extrai o texto, ou a legenda, e o tipo do anexo. A mídia não é baixada.
func body(msg *waE2E.Message) (string, domain.MediaType) {
	switch {
	case msg.GetConversation() != "":
		return msg.GetConversation(), domain.MediaNone
	case msg.GetExtendedTextMessage() != nil:
		return msg.GetExtendedTextMessage().GetText(), domain.MediaNone
	case msg.GetImageMessage() != nil:
		return msg.GetImageMessage().GetCaption(), domain.MediaImage
	case msg.GetVideoMessage() != nil:
		return msg.GetVideoMessage().GetCaption(), domain.MediaVideo
	case msg.GetPtvMessage() != nil: // recado em vídeo
		return msg.GetPtvMessage().GetCaption(), domain.MediaVideo
	case msg.GetAudioMessage() != nil:
		return "", domain.MediaAudio
	case msg.GetDocumentMessage() != nil:
		return msg.GetDocumentMessage().GetCaption(), domain.MediaDocument
	case msg.GetStickerMessage() != nil:
		return "", domain.MediaSticker
	case msg.GetContactMessage() != nil || msg.GetContactsArrayMessage() != nil:
		return "", domain.MediaContact
	case msg.GetLocationMessage() != nil || msg.GetLiveLocationMessage() != nil:
		return "", domain.MediaLocation
	default:
		return "", domain.MediaNone
	}
}
