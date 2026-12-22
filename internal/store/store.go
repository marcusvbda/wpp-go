// Package store guarda em SQLite tudo o que o serviço registra: conversas,
// mensagens, rodadas, handoffs, leads e o estado da sessão do canal.
//
// Todo método recebe o tenant (direto ou dentro do registro) e só enxerga os
// dados dele. A sessão do WhatsApp fica em outro arquivo e não passa por aqui.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // driver "sqlite", sem CGO
)

var (
	// ErrNotFound indica que o registro não existe para o tenant.
	ErrNotFound = errors.New("registro não encontrado")
	// ErrInvalidCursor indica um cursor de paginação que o store não gerou.
	ErrInvalidCursor = errors.New("cursor de paginação inválido")
)

// Store é o acesso ao banco. É seguro para uso concorrente.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Open abre o banco em path, criando a pasta e o esquema se preciso.
func Open(ctx context.Context, path string) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolver o caminho do banco: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, fmt.Errorf("criar a pasta do banco: %w", err)
	}

	// A forma URI escapa "?", "#" e "%", que um caminho pode ter.
	dsn := url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(abs),
		RawQuery: url.Values{
			"_pragma": {"foreign_keys(1)", "busy_timeout(5000)", "journal_mode(WAL)"},
			// Toda transação já começa como escrita: assim quem concorre espera
			// o busy_timeout em vez de falhar ao promover uma leitura.
			"_txlock": {"immediate"},
		}.Encode(),
	}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("abrir o banco: %w", err)
	}
	s := &Store{db: db, now: time.Now}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("preparar o banco: %w", err)
	}
	return s, nil
}

// Close fecha o banco.
func (s *Store) Close() error {
	return s.db.Close()
}

// querier é o que *sql.DB e *sql.Tx têm em comum.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// write executa fn numa transação de escrita, desfeita se fn devolver erro.
func (s *Store) write(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.transaction(ctx, nil, fn)
}

// read executa fn numa transação de leitura, que enxerga um só momento do banco
// e não bloqueia quem escreve.
func (s *Store) read(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.transaction(ctx, &sql.TxOptions{ReadOnly: true}, fn)
}

func (s *Store) transaction(ctx context.Context, opts *sql.TxOptions, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback() // sem efeito depois do Commit

	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// collect lê todas as linhas com scan. Sem linhas, devolve uma lista vazia, e
// não nula, para a API responder "[]".
func collect[T any](ctx context.Context, q querier, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := []T{}
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// scanner é o que *sql.Row e *sql.Rows têm em comum.
type scanner interface {
	Scan(dest ...any) error
}

// timeLayout tem largura fixa, para a ordem do texto ser a ordem das datas.
const timeLayout = "2006-01-02T15:04:05.000Z"

// formatTime grava a data em UTC com milissegundos; a data zero vira vazio.
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(timeLayout)
}

// timestamp devolve t, ou a hora atual se t for zero, já na precisão gravada,
// para o que o chamador recebe ser igual ao que será lido depois.
func (s *Store) timestamp(t time.Time) time.Time {
	if t.IsZero() {
		t = s.now()
	}
	return t.UTC().Truncate(time.Millisecond)
}

// dbTime lê uma data gravada por formatTime.
type dbTime struct{ time.Time }

// Scan implementa sql.Scanner.
func (t *dbTime) Scan(value any) error {
	text, ok := value.(string)
	if !ok {
		return fmt.Errorf("data gravada com tipo inesperado %T", value)
	}
	if text == "" {
		t.Time = time.Time{}
		return nil
	}
	parsed, err := time.Parse(timeLayout, text)
	t.Time = parsed
	return err
}

// nullID grava o ID zero ("nenhum") como nulo.
func nullID(id int64) sql.NullInt64 {
	return sql.NullInt64{Int64: id, Valid: id != 0}
}

// encodeData grava um objeto livre como JSON; sem objeto, grava vazio.
func encodeData(data map[string]any) (string, error) {
	if data == nil {
		return "", nil
	}
	raw, err := json.Marshal(data)
	return string(raw), err
}

// decodeData lê um objeto gravado por encodeData.
func decodeData(text string) (map[string]any, error) {
	if text == "" {
		return nil, nil
	}
	var data map[string]any
	err := json.Unmarshal([]byte(text), &data)
	return data, err
}
