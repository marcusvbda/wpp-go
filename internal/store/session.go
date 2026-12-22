package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"wpp-go/internal/domain"
)

// SaveSession guarda o último estado da sessão do canal, um por tenant.
func (s *Store) SaveSession(ctx context.Context, status domain.SessionStatus) error {
	if status.TenantID == "" {
		return errors.New("estado de sessão sem tenant")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO session_state (tenant_id, state, phone, since) VALUES (?, ?, ?, ?)
		ON CONFLICT (tenant_id) DO UPDATE SET
			state = excluded.state, phone = excluded.phone, since = excluded.since`,
		status.TenantID, status.State, status.Phone, formatTime(status.Since))
	if err != nil {
		return fmt.Errorf("gravar o estado da sessão: %w", err)
	}
	return nil
}

// LastSession devolve o último estado gravado da sessão.
func (s *Store) LastSession(ctx context.Context, tenantID string) (domain.SessionStatus, error) {
	status := domain.SessionStatus{TenantID: tenantID}
	var since dbTime
	err := s.db.QueryRowContext(ctx,
		`SELECT state, phone, since FROM session_state WHERE tenant_id = ?`, tenantID,
	).Scan(&status.State, &status.Phone, &since)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	if err != nil {
		return domain.SessionStatus{}, fmt.Errorf("ler o estado da sessão: %w", err)
	}
	status.Since = since.Time
	return status, nil
}
