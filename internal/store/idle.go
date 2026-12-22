package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"wpp-go/internal/domain"
)

// TouchHuman reinicia o prazo de uma conversa que está com a equipe, quando ela
// responde pelo próprio aparelho. Nos outros estados não muda nada.
func (s *Store) TouchHuman(ctx context.Context, tenantID string, channel domain.Channel, chatID string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE conversations SET human_since = ?
			WHERE tenant_id = ? AND channel = ? AND chat_id = ? AND state = ?`,
			formatTime(s.timestamp(time.Time{})), tenantID, channel, chatID, domain.StateHuman)
		return err
	})
	if err != nil {
		return fmt.Errorf("registrar a resposta da equipe: %w", err)
	}
	return nil
}

// ReturnIfIdle devolve ao bot uma conversa que está com a equipe há pelo menos
// idle sem resposta dela, e resolve os handoffs abertos. Diz se devolveu.
func (s *Store) ReturnIfIdle(ctx context.Context, tenantID string, conversationID int64, idle time.Duration) (bool, error) {
	var returned bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		now := s.timestamp(time.Time{})
		result, err := tx.ExecContext(ctx,
			`UPDATE conversations SET state = ?, updated_at = ?
			WHERE tenant_id = ? AND id = ? AND state = ? AND human_since <= ?`,
			domain.StateBot, formatTime(now), tenantID, conversationID,
			domain.StateHuman, formatTime(now.Add(-idle)))
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		returned = true
		_, err = tx.ExecContext(ctx,
			`UPDATE handoffs SET resolved_at = ?
			WHERE tenant_id = ? AND conversation_id = ? AND resolved_at = ''`,
			formatTime(now), tenantID, conversationID)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("devolver a conversa %d ao bot: %w", conversationID, err)
	}
	return returned, nil
}
