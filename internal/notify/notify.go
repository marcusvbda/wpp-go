// Package notify envia os eventos do serviço a um sistema externo por POST JSON
// assinado com HMAC. O envio acontece em segundo plano: quem atende o cliente
// nunca espera pelo receptor.
//
// A fila fica só em memória: o que não for entregue até o fim do processo se
// perde.
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"wpp-go/internal/domain"
)

// SignatureHeader leva "sha256=" e o HMAC-SHA256 do corpo, em hexadecimal.
const SignatureHeader = "X-Signature"

const (
	defaultQueueSize  = 100
	defaultRetryDelay = time.Second
	attemptTimeout    = 5 * time.Second
	maxAttempts       = 3
	maxDrainBytes     = 64 << 10
)

// ErrClosed indica que o evento chegou depois do encerramento.
var ErrClosed = errors.New("notificador encerrado")

// Notifier é um domain.Notifier que precisa ser encerrado.
type Notifier interface {
	domain.Notifier
	// Close para de aceitar eventos e tenta enviar os da fila até o prazo do
	// contexto. Se o prazo acabar, desiste do que falta e devolve o erro dele.
	Close(ctx context.Context) error
}

// Options configura o notificador.
type Options struct {
	// URL vazia desliga as notificações. Não vai para os logs.
	URL string
	// Secret assina o corpo; obrigatório com URL.
	Secret string
	// Logger é opcional; o padrão é slog.Default().
	Logger *slog.Logger
	// QueueSize é quantos eventos podem esperar o envio; o padrão é 100.
	QueueSize int
	// RetryDelay é a espera antes da segunda tentativa, que dobra na seguinte;
	// o padrão é 1 segundo.
	RetryDelay time.Duration
}

// New cria o notificador. Sem URL, devolve um que não envia nada.
func New(opts Options) (Notifier, error) {
	if opts.URL == "" {
		return disabled{}, nil
	}
	// A URL não entra no erro porque pode conter token.
	u, err := url.Parse(opts.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("notify: URL inválida (use http:// ou https://)")
	}
	if opts.Secret == "" {
		return nil, errors.New("notify: segredo não informado")
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.QueueSize <= 0 {
		opts.QueueSize = defaultQueueSize
	}
	if opts.RetryDelay <= 0 {
		opts.RetryDelay = defaultRetryDelay
	}

	ctx, cancel := context.WithCancel(context.Background())
	w := &webhook{
		url:        opts.URL,
		secret:     []byte(opts.Secret),
		log:        opts.Logger,
		retryDelay: opts.RetryDelay,
		client: &http.Client{
			Timeout: attemptTimeout,
			// Seguir um redirecionamento trocaria o POST por um GET, ou levaria o
			// evento a outro endereço.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		queue:  make(chan delivery, opts.QueueSize),
		done:   make(chan struct{}),
		ctx:    ctx,
		cancel: cancel,
	}
	go w.run()
	return w, nil
}

// disabled é o notificador sem destino.
type disabled struct{}

func (disabled) Notify(domain.Event) error { return domain.ErrNotifierDisabled }

func (disabled) Close(context.Context) error { return nil }

// delivery é um evento já serializado, à espera do envio.
type delivery struct {
	id, eventType string
	body          []byte
}

type webhook struct {
	url        string
	secret     []byte
	log        *slog.Logger
	client     *http.Client
	retryDelay time.Duration

	mu     sync.Mutex // protege closed e o fechamento de queue
	closed bool
	queue  chan delivery
	done   chan struct{} // fechado quando o trabalhador termina

	// ctx é cancelado quando o prazo de Close acaba.
	ctx    context.Context
	cancel context.CancelFunc
}

// Notify serializa o evento na hora, para que mudanças posteriores em Data não o
// alcancem, e o põe na fila sem bloquear.
func (w *webhook) Notify(event domain.Event) error {
	if event.ID == "" {
		event.ID = newID()
	}
	if event.CreatedAt.IsZero() {
		event.CreatedAt = time.Now()
	}
	event.CreatedAt = event.CreatedAt.UTC()
	if event.Data == nil {
		event.Data = map[string]any{}
	}
	body, err := json.Marshal(event)
	if err != nil {
		w.log.Error("notificação descartada: evento não vira JSON", "event_id", event.ID, "type", event.Type)
		return fmt.Errorf("notify: serializar o evento: %w", err)
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		w.log.Error("notificação descartada: notificador encerrado", "event_id", event.ID, "type", event.Type)
		return ErrClosed
	}
	select {
	case w.queue <- delivery{id: event.ID, eventType: event.Type, body: body}:
		return nil
	default:
		w.log.Error("notificação descartada: fila cheia", "event_id", event.ID, "type", event.Type)
		return domain.ErrQueueFull
	}
}

func (w *webhook) Close(ctx context.Context) error {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.queue)
	}
	w.mu.Unlock()

	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
	}
	// Os dois casos podem estar prontos: fila já vazia não é erro.
	select {
	case <-w.done:
		return nil
	default:
	}
	w.cancel()
	<-w.done
	return fmt.Errorf("notify: encerramento antes de esvaziar a fila: %w", ctx.Err())
}

// run é o único trabalhador: envia um evento por vez, na ordem de chegada.
func (w *webhook) run() {
	defer close(w.done)
	defer w.cancel()
	dropped := 0
	for d := range w.queue {
		if w.ctx.Err() != nil || !w.deliver(d) {
			dropped++
		}
	}
	if dropped > 0 {
		w.log.Error("notificações descartadas no encerramento", "count", dropped)
	}
}

// deliver envia um evento, com novas tentativas. Devolve false só se o
// encerramento interrompeu o envio.
func (w *webhook) deliver(d delivery) bool {
	wait := w.retryDelay
	for attempt := 1; ; attempt++ {
		status, err := w.post(d.body)
		if err == nil && status >= 200 && status < 300 {
			w.log.Debug("notificação entregue", "event_id", d.id, "type", d.eventType, "attempt", attempt)
			return true
		}
		if w.ctx.Err() != nil {
			return false
		}

		attrs := []any{"event_id", d.id, "type", d.eventType, "attempt", attempt}
		if err != nil {
			attrs = append(attrs, "error", err)
		} else {
			attrs = append(attrs, "status", status)
		}
		retryable := err != nil || status == http.StatusTooManyRequests || status >= 500
		if !retryable || attempt == maxAttempts {
			w.log.Error("notificação não entregue", attrs...)
			return true
		}
		w.log.Warn("falha ao notificar, nova tentativa", attrs...)

		select {
		case <-w.ctx.Done():
			return false
		case <-time.After(wait):
		}
		wait *= 2
	}
}

// post faz uma tentativa. O erro nunca contém a URL.
func (w *webhook) post(body []byte) (int, error) {
	req, err := http.NewRequestWithContext(w.ctx, http.MethodPost, w.url, bytes.NewReader(body))
	if err != nil {
		return 0, errors.New("não foi possível criar a requisição")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SignatureHeader, sign(w.secret, body))

	res, err := w.client.Do(req)
	if err != nil {
		// url.Error repete a URL, que pode conter token.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return 0, err
	}
	defer res.Body.Close()
	// Ler o corpo permite reaproveitar a conexão.
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxDrainBytes))
	return res.StatusCode, nil
}

func sign(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func newID() string {
	var b [16]byte
	rand.Read(b[:]) // nunca devolve erro
	return hex.EncodeToString(b[:])
}
