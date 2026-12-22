package store

import (
	"context"
	"errors"
	"fmt"

	"wpp-go/internal/domain"
)

// SaveLead registra um interesse para retorno humano e devolve-o com o ID.
func (s *Store) SaveLead(ctx context.Context, lead domain.Lead) (domain.Lead, error) {
	if lead.TenantID == "" {
		return domain.Lead{}, errors.New("lead sem tenant")
	}
	lead.CreatedAt = s.timestamp(lead.CreatedAt)
	data, err := encodeData(lead.Data)
	if err != nil {
		return domain.Lead{}, fmt.Errorf("dados do lead: %w", err)
	}
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO leads (tenant_id, conversation_id, kind, name, phone, data, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		lead.TenantID, nullID(lead.ConversationID), lead.Kind, lead.Name, lead.Phone, data,
		formatTime(lead.CreatedAt))
	if err != nil {
		return domain.Lead{}, fmt.Errorf("gravar o lead: %w", err)
	}
	if lead.ID, err = result.LastInsertId(); err != nil {
		return domain.Lead{}, fmt.Errorf("gravar o lead: %w", err)
	}
	return lead, nil
}
