package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"wpp-go/internal/domain"
)

// RunFilter filtra e pagina a listagem de rodadas.
type RunFilter struct {
	Page
	// Source, se definido, devolve só as decisões dessa origem.
	Source domain.DecisionSource
}

const runColumns = `id, tenant_id, channel, sender, message_id, conversation_id,
	kind, source, reason_code, reason, reply, blocked_reply, summary, mock,
	model, input_tokens, cached_input_tokens, output_tokens, cost_usd,
	latency_ns, delivery, created_at`

func scanRun(row scanner) (domain.Run, error) {
	var r domain.Run
	var conversationID sql.NullInt64
	var cost sql.NullFloat64
	var createdAt dbTime
	err := row.Scan(&r.ID, &r.TenantID, &r.Channel, &r.From, &r.MessageID, &conversationID,
		&r.Kind, &r.Source, &r.ReasonCode, &r.Reason, &r.Reply, &r.BlockedReply, &r.Summary, &r.Mock,
		&r.Usage.Model, &r.Usage.InputTokens, &r.Usage.CachedInputTokens, &r.Usage.OutputTokens, &cost,
		&r.Latency, &r.Delivery, &createdAt)
	r.ConversationID = conversationID.Int64
	if cost.Valid {
		r.Usage.CostUSD = &cost.Float64
	}
	r.CreatedAt = createdAt.Time
	return r, err
}

// SaveRun grava a rodada com as chamadas de ferramenta e as ações, numa só
// transação, e devolve-a com o ID. ConversationID zero é aceito, para registrar
// um número barrado sem criar conversa.
func (s *Store) SaveRun(ctx context.Context, run domain.Run) (domain.Run, error) {
	if run.TenantID == "" {
		return domain.Run{}, errors.New("rodada sem tenant")
	}
	run.CreatedAt = s.timestamp(run.CreatedAt)
	var cost sql.NullFloat64
	if run.Usage.CostUSD != nil {
		cost = sql.NullFloat64{Float64: *run.Usage.CostUSD, Valid: true}
	}

	err := s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx,
			`INSERT INTO runs (tenant_id, channel, sender, message_id, conversation_id,
				kind, source, reason_code, reason, reply, blocked_reply, summary, mock,
				model, input_tokens, cached_input_tokens, output_tokens, cost_usd,
				latency_ns, delivery, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			run.TenantID, run.Channel, run.From, run.MessageID, nullID(run.ConversationID),
			run.Kind, run.Source, run.ReasonCode, run.Reason, run.Reply, run.BlockedReply, run.Summary, run.Mock,
			run.Usage.Model, run.Usage.InputTokens, run.Usage.CachedInputTokens, run.Usage.OutputTokens, cost,
			int64(run.Latency), run.Delivery, formatTime(run.CreatedAt))
		if err != nil {
			return err
		}
		if run.ID, err = result.LastInsertId(); err != nil {
			return err
		}
		for _, call := range run.ToolCalls {
			_, err := tx.ExecContext(ctx,
				`INSERT INTO tool_calls (tenant_id, run_id, name, args, text, ok, mock, error, latency_ns)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				run.TenantID, run.ID, call.Name, call.Args, call.Text, call.OK, call.Mock, call.Error,
				int64(call.Latency))
			if err != nil {
				return err
			}
		}
		for _, action := range run.Actions {
			data, err := encodeData(action.Data)
			if err != nil {
				return fmt.Errorf("dados da ação %s: %w", action.Type, err)
			}
			_, err = tx.ExecContext(ctx,
				`INSERT INTO actions (tenant_id, run_id, type, recipient, text, name, data, status, error)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				run.TenantID, run.ID, action.Type, action.To, action.Text, action.Name, data,
				action.Status, action.Error)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return domain.Run{}, fmt.Errorf("gravar a rodada: %w", err)
	}
	return run, nil
}

// ListRuns lista as rodadas, da mais recente para a mais antiga, e devolve o
// cursor da próxima página, vazio na última.
func (s *Store) ListRuns(ctx context.Context, tenantID string, filter RunFilter) ([]domain.Run, string, error) {
	query := `SELECT ` + runColumns + ` FROM runs WHERE tenant_id = ?`
	args := []any{tenantID}
	if filter.Source != "" {
		query += ` AND source = ?`
		args = append(args, filter.Source)
	}
	if filter.Cursor != "" {
		before, err := strconv.ParseInt(filter.Cursor, 10, 64)
		if err != nil || before <= 0 {
			return nil, "", ErrInvalidCursor
		}
		query += ` AND id < ?`
		args = append(args, before)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	limit := filter.limit()
	args = append(args, limit+1)

	var runs []domain.Run
	var next string
	err := s.read(ctx, func(tx *sql.Tx) error {
		found, err := queryRuns(ctx, tx, tenantID, query, args...)
		if err != nil {
			return err
		}
		runs, next = cut(found, limit, func(r domain.Run) string { return strconv.FormatInt(r.ID, 10) })
		return nil
	})
	if err != nil {
		return nil, "", fmt.Errorf("listar rodadas: %w", err)
	}
	return runs, next, nil
}

// runChild é uma chamada de ferramenta ou ação, com a rodada a que pertence.
type runChild[T any] struct {
	runID int64
	value T
}

func scanToolCall(row scanner) (runChild[domain.ToolCall], error) {
	var c runChild[domain.ToolCall]
	err := row.Scan(&c.runID, &c.value.Name, &c.value.Args, &c.value.Text, &c.value.OK,
		&c.value.Mock, &c.value.Error, &c.value.Latency)
	return c, err
}

func scanAction(row scanner) (runChild[domain.Action], error) {
	var c runChild[domain.Action]
	var data string
	err := row.Scan(&c.runID, &c.value.Type, &c.value.To, &c.value.Text, &c.value.Name, &data,
		&c.value.Status, &c.value.Error)
	if err != nil {
		return c, err
	}
	c.value.Data, err = decodeData(data)
	return c, err
}

// queryRuns executa uma consulta de rodadas e completa cada uma com as chamadas
// de ferramenta e as ações, em listas nunca nulas.
func queryRuns(ctx context.Context, q querier, tenantID, query string, args ...any) ([]domain.Run, error) {
	runs, err := collect(ctx, q, scanRun, query, args...)
	if err != nil {
		return nil, err
	}

	ids := make([]int64, len(runs))
	byID := make(map[int64]*domain.Run, len(runs))
	for i := range runs {
		runs[i].ToolCalls = []domain.ToolCall{}
		runs[i].Actions = []domain.Action{}
		ids[i] = runs[i].ID
		byID[runs[i].ID] = &runs[i]
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}

	calls, err := collect(ctx, q, scanToolCall,
		`SELECT run_id, name, args, text, ok, mock, error, latency_ns FROM tool_calls
		WHERE tenant_id = ? AND run_id IN (SELECT value FROM json_each(?)) ORDER BY id`,
		tenantID, string(list))
	if err != nil {
		return nil, err
	}
	for _, c := range calls {
		byID[c.runID].ToolCalls = append(byID[c.runID].ToolCalls, c.value)
	}

	actions, err := collect(ctx, q, scanAction,
		`SELECT run_id, type, recipient, text, name, data, status, error FROM actions
		WHERE tenant_id = ? AND run_id IN (SELECT value FROM json_each(?)) ORDER BY id`,
		tenantID, string(list))
	if err != nil {
		return nil, err
	}
	for _, c := range actions {
		byID[c.runID].Actions = append(byID[c.runID].Actions, c.value)
	}
	return runs, nil
}
