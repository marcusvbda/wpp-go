package store

import (
	"context"
	"database/sql"
	"fmt"

	"wpp-go/internal/domain"
)

const handoffColumns = `id, tenant_id, conversation_id, reason_code, reason, summary,
	created_at, resolved_at`

func scanHandoff(row scanner) (domain.Handoff, error) {
	var h domain.Handoff
	var createdAt, resolvedAt dbTime
	err := row.Scan(&h.ID, &h.TenantID, &h.ConversationID, &h.ReasonCode, &h.Reason, &h.Summary,
		&createdAt, &resolvedAt)
	h.CreatedAt = createdAt.Time
	if !resolvedAt.IsZero() {
		h.ResolvedAt = &resolvedAt.Time
	}
	return h, err
}

// CreateHandoff passa a conversa do bot para um humano e registra o motivo, numa
// só transação. Só age se o estado for bot: se outro já tinha assumido (ou o bot
// está pausado), devolve created falso e não grava nada. Entre chamadas
// simultâneas, só uma recebe created verdadeiro. As não lidas não mudam.
func (s *Store) CreateHandoff(ctx context.Context, handoff domain.Handoff) (domain.Handoff, bool, error) {
	handoff.CreatedAt = s.timestamp(handoff.CreatedAt)
	handoff.ResolvedAt = nil
	var created bool

	err := s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx,
			`UPDATE conversations SET state = ?, updated_at = ?, human_since = ?
			WHERE tenant_id = ? AND id = ? AND state = ?`,
			domain.StateHuman, formatTime(handoff.CreatedAt), formatTime(handoff.CreatedAt),
			handoff.TenantID, handoff.ConversationID, domain.StateBot)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			// Distingue "já assumida" de "conversa que não existe".
			_, err := getConversation(ctx, tx, handoff.TenantID, handoff.ConversationID)
			return err
		}

		result, err = tx.ExecContext(ctx,
			`INSERT INTO handoffs (tenant_id, conversation_id, reason_code, reason, summary, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`,
			handoff.TenantID, handoff.ConversationID, handoff.ReasonCode, handoff.Reason,
			handoff.Summary, formatTime(handoff.CreatedAt))
		if err != nil {
			return err
		}
		handoff.ID, err = result.LastInsertId()
		created = true
		return err
	})
	if err != nil {
		return domain.Handoff{}, false, fmt.Errorf("criar o handoff da conversa %d: %w", handoff.ConversationID, err)
	}
	if !created {
		return domain.Handoff{}, false, nil
	}
	return handoff, true, nil
}
