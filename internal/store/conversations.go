package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"wpp-go/internal/domain"
)

// ConversationDetail é uma conversa com todo o histórico, em ordem cronológica.
type ConversationDetail struct {
	Conversation domain.Conversation `json:"conversation"`
	Messages     []domain.Message    `json:"messages"`
	Runs         []domain.Run        `json:"runs"`
	Handoffs     []domain.Handoff    `json:"handoffs"`
}

const conversationColumns = `id, tenant_id, channel, chat_id, phone, name, state,
	unread, last_message_at, created_at, updated_at`

func scanConversation(row scanner) (domain.Conversation, error) {
	var c domain.Conversation
	var lastMessageAt, createdAt, updatedAt dbTime
	err := row.Scan(&c.ID, &c.TenantID, &c.Channel, &c.ChatID, &c.Phone, &c.Name, &c.State,
		&c.Unread, &lastMessageAt, &createdAt, &updatedAt)
	c.LastMessageAt, c.CreatedAt, c.UpdatedAt = lastMessageAt.Time, createdAt.Time, updatedAt.Time
	return c, err
}

func getConversation(ctx context.Context, q querier, tenantID string, id int64) (domain.Conversation, error) {
	c, err := scanConversation(q.QueryRowContext(ctx,
		`SELECT `+conversationColumns+` FROM conversations WHERE tenant_id = ? AND id = ?`,
		tenantID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Conversation{}, ErrNotFound
	}
	if err != nil {
		return domain.Conversation{}, err
	}
	one := []domain.Conversation{c}
	err = attachLastMessages(ctx, q, tenantID, one)
	return one[0], err
}

// attachLastMessages preenche LastMessage das conversas que têm mensagens.
func attachLastMessages(ctx context.Context, q querier, tenantID string, conversations []domain.Conversation) error {
	ids := make([]int64, len(conversations))
	for i, c := range conversations {
		ids[i] = c.ID
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	messages, err := collect(ctx, q, scanMessage,
		`SELECT `+messageColumns+` FROM messages WHERE tenant_id = ? AND id IN (
			SELECT max(id) FROM messages
			WHERE tenant_id = ? AND conversation_id IN (SELECT value FROM json_each(?))
			GROUP BY conversation_id)`,
		tenantID, tenantID, string(list))
	if err != nil {
		return err
	}
	last := make(map[int64]*domain.Message, len(messages))
	for i := range messages {
		last[messages[i].ConversationID] = &messages[i]
	}
	for i := range conversations {
		conversations[i].LastMessage = last[conversations[i].ID]
	}
	return nil
}

// ensureConversation devolve o ID da conversa do chat, criando-a se preciso.
func ensureConversation(ctx context.Context, tx *sql.Tx, tenantID string, channel domain.Channel, chatID, phone string, now time.Time) (int64, error) {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO conversations (tenant_id, channel, chat_id, phone, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (tenant_id, channel, chat_id) DO NOTHING`,
		tenantID, channel, chatID, phone, domain.StateBot, formatTime(now), formatTime(now))
	if err != nil {
		return 0, err
	}
	var id int64
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM conversations WHERE tenant_id = ? AND channel = ? AND chat_id = ?`,
		tenantID, channel, chatID).Scan(&id)
	return id, err
}

// EnsureConversation devolve a conversa de um chat, criando-a vazia e no estado
// bot se ainda não existir. Serve para quando o serviço escreve primeiro a um
// número, para a mensagem aparecer no histórico dele. O telefone só completa uma
// conversa que ainda não o tinha.
func (s *Store) EnsureConversation(ctx context.Context, tenantID string, channel domain.Channel, chatID, phone string) (domain.Conversation, error) {
	if tenantID == "" || channel == "" || chatID == "" {
		return domain.Conversation{}, errors.New("conversa sem tenant, canal ou chat")
	}
	var conversation domain.Conversation
	err := s.write(ctx, func(tx *sql.Tx) error {
		id, err := ensureConversation(ctx, tx, tenantID, channel, chatID, phone, s.timestamp(time.Time{}))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE conversations SET phone = ? WHERE tenant_id = ? AND id = ? AND phone = ''`,
			phone, tenantID, id)
		if err != nil {
			return err
		}
		conversation, err = getConversation(ctx, tx, tenantID, id)
		return err
	})
	if err != nil {
		return domain.Conversation{}, fmt.Errorf("garantir a conversa: %w", err)
	}
	return conversation, nil
}

// GetConversation devolve uma conversa, com a última mensagem.
func (s *Store) GetConversation(ctx context.Context, tenantID string, id int64) (domain.Conversation, error) {
	var conversation domain.Conversation
	err := s.read(ctx, func(tx *sql.Tx) (err error) {
		conversation, err = getConversation(ctx, tx, tenantID, id)
		return err
	})
	if err != nil {
		return domain.Conversation{}, fmt.Errorf("ler a conversa %d: %w", id, err)
	}
	return conversation, nil
}

// ConversationDetail devolve a conversa com mensagens, rodadas e handoffs.
func (s *Store) ConversationDetail(ctx context.Context, tenantID string, id int64) (ConversationDetail, error) {
	var detail ConversationDetail
	err := s.read(ctx, func(tx *sql.Tx) (err error) {
		if detail.Conversation, err = getConversation(ctx, tx, tenantID, id); err != nil {
			return err
		}
		detail.Messages, err = collect(ctx, tx, scanMessage,
			`SELECT `+messageColumns+` FROM messages
			WHERE tenant_id = ? AND conversation_id = ? ORDER BY id`,
			tenantID, id)
		if err != nil {
			return err
		}
		detail.Runs, err = queryRuns(ctx, tx, tenantID,
			`SELECT `+runColumns+` FROM runs
			WHERE tenant_id = ? AND conversation_id = ? ORDER BY id`,
			tenantID, id)
		if err != nil {
			return err
		}
		detail.Handoffs, err = collect(ctx, tx, scanHandoff,
			`SELECT `+handoffColumns+` FROM handoffs
			WHERE tenant_id = ? AND conversation_id = ? ORDER BY id`,
			tenantID, id)
		return err
	})
	if err != nil {
		return ConversationDetail{}, fmt.Errorf("ler o detalhe da conversa %d: %w", id, err)
	}
	return detail, nil
}

// ListConversations lista as conversas, da atividade mais recente para a mais
// antiga, e devolve o cursor da próxima página, vazio na última.
func (s *Store) ListConversations(ctx context.Context, tenantID string, page Page) ([]domain.Conversation, string, error) {
	query := `SELECT ` + conversationColumns + ` FROM conversations WHERE tenant_id = ?`
	args := []any{tenantID}
	if page.Cursor != "" {
		lastMessageAt, id, err := decodeConversationCursor(page.Cursor)
		if err != nil {
			return nil, "", err
		}
		query += ` AND (last_message_at, id) < (?, ?)`
		args = append(args, lastMessageAt, id)
	}
	query += ` ORDER BY last_message_at DESC, id DESC LIMIT ?`
	limit := page.limit()
	args = append(args, limit+1)

	var conversations []domain.Conversation
	var next string
	err := s.read(ctx, func(tx *sql.Tx) error {
		found, err := collect(ctx, tx, scanConversation, query, args...)
		if err != nil {
			return err
		}
		conversations, next = cut(found, limit, encodeConversationCursor)
		return attachLastMessages(ctx, tx, tenantID, conversations)
	})
	if err != nil {
		return nil, "", fmt.Errorf("listar conversas: %w", err)
	}
	return conversations, next, nil
}

func encodeConversationCursor(c domain.Conversation) string {
	key := formatTime(c.LastMessageAt) + "|" + strconv.FormatInt(c.ID, 10)
	return base64.RawURLEncoding.EncodeToString([]byte(key))
}

func decodeConversationCursor(cursor string) (lastMessageAt string, id int64, err error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return "", 0, ErrInvalidCursor
	}
	lastMessageAt, number, found := strings.Cut(string(raw), "|")
	id, err = strconv.ParseInt(number, 10, 64)
	if !found || err != nil {
		return "", 0, ErrInvalidCursor
	}
	return lastMessageAt, id, nil
}

// ConversationState devolve quem está atendendo a conversa.
func (s *Store) ConversationState(ctx context.Context, tenantID string, conversationID int64) (domain.ConversationState, error) {
	var state domain.ConversationState
	err := s.db.QueryRowContext(ctx,
		`SELECT state FROM conversations WHERE tenant_id = ? AND id = ?`,
		tenantID, conversationID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("ler o estado da conversa %d: %w", conversationID, err)
	}
	return state, nil
}

// SetState muda o estado da conversa; repetir o mesmo estado não é erro. Passar
// para human (um humano assumiu) zera as não lidas. Voltar para bot resolve os
// handoffs abertos.
func (s *Store) SetState(ctx context.Context, tenantID string, conversationID int64, state domain.ConversationState) error {
	switch state {
	case domain.StateBot, domain.StateHuman, domain.StatePaused:
	default:
		return fmt.Errorf("estado de conversa desconhecido: %q", state)
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		now := formatTime(s.timestamp(time.Time{}))
		result, err := tx.ExecContext(ctx,
			`UPDATE conversations SET
				updated_at = CASE WHEN state = ? THEN updated_at ELSE ? END,
				unread = CASE WHEN ? THEN 0 ELSE unread END,
				human_since = CASE WHEN ? THEN ? ELSE human_since END,
				state = ?
			WHERE tenant_id = ? AND id = ?`,
			state, now, state == domain.StateHuman, state == domain.StateHuman, now, state, tenantID, conversationID)
		if err != nil {
			return err
		}
		if err := requireRow(result); err != nil {
			return err
		}
		if state != domain.StateBot {
			return nil
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE handoffs SET resolved_at = ?
			WHERE tenant_id = ? AND conversation_id = ? AND resolved_at = ''`,
			now, tenantID, conversationID)
		return err
	})
	if err != nil {
		return fmt.Errorf("mudar o estado da conversa %d: %w", conversationID, err)
	}
	return nil
}

// requireRow devolve ErrNotFound se o comando não alcançou nenhuma linha.
func requireRow(result sql.Result) error {
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		err = ErrNotFound
	}
	return err
}
