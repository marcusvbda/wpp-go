package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
)

// Cada migração se chama NNNN_nome.sql, numerada em sequência a partir de 1, e
// nunca muda depois de publicada: mudança de esquema é um arquivo novo.
//
//go:embed migrations/*.sql
var migrations embed.FS

// migrate aplica, em ordem, as migrações que o banco ainda não tem. A versão
// aplicada fica em PRAGMA user_version.
func (s *Store) migrate(ctx context.Context) error {
	// Glob devolve os nomes em ordem.
	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}

	var current int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return err
	}
	if current > len(files) {
		return fmt.Errorf("o banco está na versão %d, mais nova que a deste binário (%d)", current, len(files))
	}

	for i, file := range files {
		if err := s.applyMigration(ctx, i+1, file); err != nil {
			return fmt.Errorf("migração %s: %w", file, err)
		}
	}
	return nil
}

func (s *Store) applyMigration(ctx context.Context, version int, file string) error {
	script, err := migrations.ReadFile(file)
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		// Lida de novo dentro da transação: outro processo pode ter migrado.
		var current int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
			return err
		}
		if current >= version {
			return nil
		}
		if _, err := tx.ExecContext(ctx, string(script)); err != nil {
			return err
		}
		// PRAGMA não aceita parâmetro; a versão é um inteiro do próprio código.
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version))
		return err
	})
}
