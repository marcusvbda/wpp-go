package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"wpp-go/internal/domain"
)

// As mensagens são ordenadas pelo ID, ou seja, pela ordem em que o serviço as
// registrou. A data de uma mensagem recebida é a do canal, que só tem segundos e
// poderia colocá-la antes de uma resposta registrada antes dela.

const messageColumns = `id, tenant_id, conversation_id, direction, author, text,
	media_type, external_id, status, created_at`

func scanMessage(row scanner) (domain.Message, error) {
	var m domain.Message
	var createdAt dbTime
	err := row.Scan(&m.ID, &m.TenantID, &m.ConversationID, &m.Direction, &m.Author, &m.Text,
		&m.MediaType, &m.ExternalID, &m.Status, &createdAt)
	m.CreatedAt = createdAt.Time
	return m, err
}

// insertMessage grava a mensagem. O resultado falso indica que o ID externo já
// existe na conversa, e então nada foi gravado.
func insertMessage(ctx context.Context, tx *sql.Tx, m *domain.Message) (bool, error) {
	result, err := tx.ExecContext(ctx,
		`INSERT INTO messages (tenant_id, conversation_id, direction, author, text,
			media_type, external_id, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT DO NOTHING`,
		m.TenantID, m.ConversationID, m.Direction, m.Author, m.Text,
		m.MediaType, m.ExternalID, m.Status, formatTime(m.CreatedAt))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	m.ID, err = result.LastInsertId()
	return true, err
}

// SaveIncoming registra uma mensagem recebida, criando ou atualizando a conversa
// dela. O booleano é falso se a mensagem já tinha sido registrada, e então nada
// muda; a conversa devolvida é a atual.
func (s *Store) SaveIncoming(ctx context.Context, msg domain.IncomingMessage) (domain.Conversation, bool, error) {
	if msg.TenantID == "" || msg.Channel == "" || msg.ChatID == "" || msg.ID == "" {
		return domain.Conversation{}, false, errors.New("mensagem recebida sem tenant, canal, chat ou ID")
	}
	var conversation domain.Conversation
	var saved bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		now := s.timestamp(time.Time{})
		id, err := ensureConversation(ctx, tx, msg.TenantID, msg.Channel, msg.ChatID, msg.From, now)
		if err != nil {
			return err
		}
		message := domain.Message{
			TenantID:       msg.TenantID,
			ConversationID: id,
			Direction:      domain.DirectionIn,
			Author:         domain.AuthorCustomer,
			Text:           msg.Text,
			MediaType:      msg.MediaType,
			ExternalID:     msg.ID,
			Status:         domain.MessageReceived,
			CreatedAt:      s.timestamp(msg.Timestamp),
		}
		if saved, err = insertMessage(ctx, tx, &message); err != nil {
			return err
		}
		if saved {
			_, err = tx.ExecContext(ctx,
				`UPDATE conversations SET
					phone = coalesce(nullif(?, ''), phone),
					name = coalesce(nullif(?, ''), name),
					unread = unread + 1,
					last_message_at = max(last_message_at, ?),
					updated_at = ?
				WHERE tenant_id = ? AND id = ?`,
				msg.From, msg.Name, formatTime(message.CreatedAt), formatTime(now), msg.TenantID, id)
			if err != nil {
				return err
			}
		}
		conversation, err = getConversation(ctx, tx, msg.TenantID, id)
		return err
	})
	if err != nil {
		return domain.Conversation{}, false, fmt.Errorf("gravar a mensagem recebida: %w", err)
	}
	return conversation, saved, nil
}

// SaveOutgoing registra uma mensagem do bot ou de um humano e devolve-a com o
// ID. A resposta zera as não lidas, a menos que keepUnread seja verdadeiro (a
// mensagem automática de handoff, para o humano ver que há pendência) ou que o
// envio tenha falhado.
func (s *Store) SaveOutgoing(ctx context.Context, msg domain.Message, keepUnread bool) (domain.Message, error) {
	if msg.Author != domain.AuthorBot && msg.Author != domain.AuthorHuman {
		return domain.Message{}, fmt.Errorf("autor inválido para mensagem enviada: %q", msg.Author)
	}
	switch msg.Status {
	case domain.MessageSent, domain.MessageFailed, domain.MessageSimulated:
	default:
		return domain.Message{}, fmt.Errorf("status inválido para mensagem enviada: %q", msg.Status)
	}
	msg.Direction = domain.DirectionOut
	msg.CreatedAt = s.timestamp(msg.CreatedAt)
	keepUnread = keepUnread || msg.Status == domain.MessageFailed

	err := s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx,
			`UPDATE conversations SET
				unread = CASE WHEN ? THEN unread ELSE 0 END,
				last_message_at = max(last_message_at, ?),
				updated_at = ?,
				human_since = CASE WHEN ? THEN ? ELSE human_since END
			WHERE tenant_id = ? AND id = ?`,
			keepUnread, formatTime(msg.CreatedAt), formatTime(s.timestamp(time.Time{})),
			msg.Author == domain.AuthorHuman, formatTime(s.timestamp(time.Time{})),
			msg.TenantID, msg.ConversationID)
		if err != nil {
			return err
		}
		if err := requireRow(result); err != nil {
			return err
		}
		saved, err := insertMessage(ctx, tx, &msg)
		if err == nil && !saved {
			err = fmt.Errorf("o ID externo %q já existe na conversa", msg.ExternalID)
		}
		return err
	})
	if err != nil {
		return domain.Message{}, fmt.Errorf("gravar a mensagem enviada: %w", err)
	}
	return msg, nil
}

// RecentMessages devolve as últimas limit mensagens da conversa, em ordem
// cronológica. Com limit zero ou menor, não devolve nenhuma.
func (s *Store) RecentMessages(ctx context.Context, tenantID string, conversationID int64, limit int) ([]domain.Message, error) {
	messages, err := collect(ctx, s.db, scanMessage,
		`SELECT `+messageColumns+` FROM (
			SELECT `+messageColumns+` FROM messages
			WHERE tenant_id = ? AND conversation_id = ?
			ORDER BY id DESC LIMIT ?)
		ORDER BY id`,
		tenantID, conversationID, max(limit, 0))
	if err != nil {
		return nil, fmt.Errorf("ler o histórico da conversa %d: %w", conversationID, err)
	}
	return messages, nil
}
