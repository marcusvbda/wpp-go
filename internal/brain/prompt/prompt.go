// Package prompt lê o brain.md de um cliente e monta o prompt de sistema.
//
// O arquivo é texto livre, escrito por quem não programa: não há modelo de
// texto nem marcadores, e nenhum conteúdo dele causa erro de formato.
package prompt

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

// maxFileSize é o tamanho máximo do brain.md, em bytes.
const maxFileSize = 64 << 10

// Loader mantém a versão atual de um brain.md. É seguro para uso concorrente.
type Loader struct {
	path string

	mu      sync.Mutex
	current *Version
	// modTime e size são do arquivo de onde current foi lida.
	modTime time.Time
	size    int64
}

// New carrega o arquivo. Falha se ele não existir, não tiver texto ou passar do
// tamanho máximo.
func New(path string) (*Loader, error) {
	l := &Loader{path: path}
	if err := l.load(); err != nil {
		return nil, fmt.Errorf("brain.md %s: %w", path, err)
	}
	return l, nil
}

// Current devolve a versão atual, relendo o arquivo se a data ou o tamanho
// mudou. Se a releitura falhar, continua valendo a última versão válida. A
// versão devolvida não muda: use a mesma durante toda a rodada.
func (l *Loader) Current() *Version {
	l.mu.Lock()
	defer l.mu.Unlock()

	info, err := os.Stat(l.path)
	if err == nil && info.ModTime().Equal(l.modTime) && info.Size() == l.size {
		return l.current
	}
	if err == nil {
		err = l.load()
	}
	if err != nil {
		slog.Error("brain.md não foi relido; continua a última versão válida", "caminho", l.path, "erro", err)
	}
	return l.current
}

// load troca a versão atual pelo conteúdo do arquivo. Com erro, nada muda.
func (l *Loader) load() error {
	f, err := os.Open(l.path)
	if err != nil {
		return err
	}
	defer f.Close()

	// A data e o tamanho são tirados antes da leitura: uma escrita durante a
	// leitura muda um deles e o arquivo é relido na próxima vez.
	info, err := f.Stat()
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return err
	}
	if len(data) > maxFileSize {
		return fmt.Errorf("o arquivo passa de %d KB", maxFileSize>>10)
	}

	text, unclosed := stripComments(strings.TrimPrefix(string(data), "\ufeff"))
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("o arquivo está vazio")
	}
	if unclosed {
		slog.Warn("brain.md tem um comentário \"<!--\" sem \"-->\"; o texto depois dele foi ignorado", "caminho", l.path)
	}

	l.current = newVersion(text)
	l.modTime, l.size = info.ModTime(), info.Size()
	return nil
}

// stripComments remove os comentários HTML. Um comentário sem fechamento vai
// até o fim, como num navegador, para uma nota nunca autorizar um número ou um
// evento; unclosed avisa que isso aconteceu.
func stripComments(s string) (text string, unclosed bool) {
	var b strings.Builder
	for {
		before, rest, found := strings.Cut(s, "<!--")
		b.WriteString(before)
		if !found {
			return b.String(), false
		}
		if _, s, found = strings.Cut(rest, "-->"); !found {
			return b.String(), true
		}
	}
}
