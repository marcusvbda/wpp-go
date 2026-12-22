package whatsapp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
	_ "modernc.org/sqlite" // driver "sqlite", sem CGO
)

const sessionFile = "whatsapp.db"

// meowClient adapta *whatsmeow.Client à interface waClient.
type meowClient struct{ *whatsmeow.Client }

func (c meowClient) OwnID() *types.JID { return c.Store.ID }

// openClient abre a sessão persistida e cria o cliente, sem conectar.
func (t *Transport) openClient(ctx context.Context) (waClient, io.Closer, error) {
	log := newLibraryLogger(t.opts.Logger)
	container, err := openSession(ctx, t.opts.DataDir, log.Sub("sessao"))
	if err != nil {
		return nil, nil, err
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		container.Close()
		return nil, nil, fmt.Errorf("ler a sessão: %w", err)
	}
	client := whatsmeow.NewClient(device, log)
	client.EnableAutoReconnect = true
	client.InitialAutoReconnect = true
	return meowClient{client}, container, nil
}

// openSession abre (ou cria) o banco da sessão em dataDir. Ele guarda as chaves
// do aparelho pareado, por isso só o dono pode ler.
func openSession(ctx context.Context, dataDir string, log waLog.Logger) (*sqlstore.Container, error) {
	path, err := filepath.Abs(filepath.Join(dataDir, sessionFile))
	if err != nil {
		return nil, fmt.Errorf("resolver o caminho da sessão: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("criar a pasta da sessão: %w", err)
	}
	if err := restrictFile(path); err != nil {
		return nil, fmt.Errorf("restringir o acesso à sessão: %w", err)
	}

	// A forma URI escapa "?", "#" e "%", que um caminho pode ter.
	dsn := url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(path),
		RawQuery: url.Values{
			"_pragma": {"foreign_keys(1)", "busy_timeout(5000)", "journal_mode(WAL)"},
			"_txlock": {"immediate"},
		}.Encode(),
	}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("abrir o banco da sessão: %w", err)
	}
	container := sqlstore.NewWithDB(db, "sqlite", log)
	if err := container.Upgrade(ctx); err != nil {
		container.Close()
		return nil, fmt.Errorf("preparar o banco da sessão: %w", err)
	}
	return container, nil
}

// restrictFile cria o arquivo, se preciso, e o deixa só para o dono. O SQLite
// repete essa permissão nos arquivos -wal e -shm.
func restrictFile(path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	switch {
	case err == nil:
		return file.Close()
	case errors.Is(err, fs.ErrExist):
		return os.Chmod(path, 0o600)
	default:
		return err
	}
}
