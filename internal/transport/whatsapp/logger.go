package whatsapp

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"

	waLog "go.mau.fi/whatsmeow/util/log"

	"wpp-go/internal/domain"
)

// libraryLogger leva os logs da biblioteca para o slog. O nível mínimo é info,
// qualquer que seja o do serviço: o debug dela mostra o conteúdo das mensagens.
type libraryLogger struct {
	log    *slog.Logger
	module string
}

var _ waLog.Logger = libraryLogger{}

func newLibraryLogger(log *slog.Logger) libraryLogger {
	return libraryLogger{log: log, module: "whatsmeow"}
}

func (l libraryLogger) Errorf(msg string, args ...any) { l.write(slog.LevelError, msg, args) }
func (l libraryLogger) Warnf(msg string, args ...any)  { l.write(slog.LevelWarn, msg, args) }
func (l libraryLogger) Infof(msg string, args ...any)  { l.write(slog.LevelInfo, msg, args) }
func (l libraryLogger) Debugf(string, ...any)          {}

func (l libraryLogger) Sub(module string) waLog.Logger {
	return libraryLogger{log: l.log, module: l.module + "/" + module}
}

func (l libraryLogger) write(level slog.Level, msg string, args []any) {
	ctx := context.Background()
	if l.log.Enabled(ctx, level) {
		l.log.Log(ctx, level, maskPhones(fmt.Sprintf(msg, args...)), "componente", l.module)
	}
}

// Onde a biblioteca escreve um telefone. O grupo 1 é o número; o resto fica.
var (
	// JID, com ou sem agente e aparelho, e grupo antigo (telefone-criação).
	jidPattern = regexp.MustCompile(`(\d+)((?:[-._:]\d+)*@(?:s\.whatsapp\.net|c\.us|lid|g\.us|hosted|msgr|interop))`)
	// Endereço Signal (número_agente:aparelho), citado nos erros de sessão.
	signalPattern = regexp.MustCompile(`\b(\d{8,})((?:_\d+)?:\d+)\b`)
)

// maskPhones mascara os telefones de um texto escrito pela biblioteca.
func maskPhones(text string) string {
	for _, pattern := range []*regexp.Regexp{jidPattern, signalPattern} {
		text = pattern.ReplaceAllStringFunc(text, func(found string) string {
			parts := pattern.FindStringSubmatch(found)
			return domain.MaskPhone(parts[1]) + parts[2]
		})
	}
	return text
}

// maskedError é um erro da biblioteca com os telefones mascarados no texto, para
// ir a um log aqui ou em quem chamou o transporte. errors.Is e As continuam
// valendo.
type maskedError struct{ err error }

func (e maskedError) Error() string { return maskPhones(e.err.Error()) }
func (e maskedError) Unwrap() error { return e.err }

// maskError devolve nil se err for nil.
func maskError(err error) error {
	if err == nil {
		return nil
	}
	return maskedError{err}
}
