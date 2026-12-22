package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wpp-go/internal/domain"
)

const testSecret = "segredo-de-teste"

type request struct {
	method, contentType, signature string
	body                           []byte
}

// receiver é um webhook falso. status recebe o número da tentativa, a partir de 1.
type receiver struct {
	*httptest.Server
	mu       sync.Mutex
	requests []request
}

func newReceiver(t *testing.T, status func(n int) int) *receiver {
	t.Helper()
	r := &receiver{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Error(err)
		}
		r.mu.Lock()
		r.requests = append(r.requests, request{req.Method, req.Header.Get("Content-Type"), req.Header.Get(SignatureHeader), body})
		n := len(r.requests)
		r.mu.Unlock()
		w.WriteHeader(status(n))
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *receiver) received() []request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]request(nil), r.requests...)
}

func always(status int) func(int) int { return func(int) int { return status } }

// slowReceiver só responde depois de release, ou quando o teste termina.
func slowReceiver(t *testing.T) (url string, started <-chan struct{}, release func(), count *atomic.Int32) {
	t.Helper()
	begun := make(chan struct{}, 100)
	gate := make(chan struct{})
	release = sync.OnceFunc(func() { close(gate) })
	count = new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		count.Add(1)
		begun <- struct{}{}
		<-gate
	}))
	t.Cleanup(server.Close)
	t.Cleanup(release) // roda antes de server.Close
	return server.URL, begun, release, count
}

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newNotifier(t *testing.T, opts Options) (Notifier, *logBuffer) {
	t.Helper()
	logs := &logBuffer{}
	if opts.Secret == "" {
		opts.Secret = testSecret
	}
	if opts.RetryDelay == 0 {
		opts.RetryDelay = time.Millisecond
	}
	opts.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	n, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_ = n.Close(ctx)
	})
	return n, logs
}

func closeNotifier(t *testing.T, n Notifier) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := n.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func wait(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("o receptor não foi chamado")
	}
}

// verified confere a assinatura como o receptor faria e decodifica o corpo.
func verified(t *testing.T, req request) map[string]any {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write(req.body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(req.signature), []byte(want)) {
		t.Errorf("assinatura %q, esperada %q", req.signature, want)
	}
	if req.method != http.MethodPost || req.contentType != "application/json" {
		t.Errorf("método %q e tipo %q", req.method, req.contentType)
	}
	var body map[string]any
	if err := json.Unmarshal(req.body, &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestSendsSignedEvent(t *testing.T) {
	r := newReceiver(t, always(http.StatusNoContent))
	n, _ := newNotifier(t, Options{URL: r.URL})

	handoff := domain.Handoff{ConversationID: 7, ReasonCode: domain.ReasonAgentHandoff, Reason: "pediu uma pessoa", Summary: "resumo"}
	data := HandoffData("+55 11 90000-0000", handoff, "5511999999999")
	if err := n.Notify(domain.Event{Type: domain.EventHandoffCreated, TenantID: "loja", Data: data}); err != nil {
		t.Fatal(err)
	}
	// Mudar Data depois de Notify não altera o que será enviado.
	data["summary"] = "outro"
	closeNotifier(t, n)

	got := r.received()
	if len(got) != 1 {
		t.Fatalf("%d requisições", len(got))
	}
	body := verified(t, got[0])
	if id, _ := body["id"].(string); len(id) != 32 {
		t.Errorf("id = %q", id)
	}
	if body["type"] != "handoff.created" || body["tenant_id"] != "loja" {
		t.Errorf("corpo = %v", body)
	}
	created, _ := body["created_at"].(string)
	if at, err := time.Parse(time.RFC3339Nano, created); err != nil || !strings.HasSuffix(created, "Z") || time.Since(at) > time.Minute {
		t.Errorf("created_at = %q (%v)", created, err)
	}
	want := map[string]any{
		"contact": "+55 11 90000-0000", "reason_code": "agente_chamou_humano", "reason": "pediu uma pessoa",
		"summary": "resumo", "phone": "5511999999999", "conversation_id": float64(7),
	}
	sent, _ := body["data"].(map[string]any)
	for key, value := range want {
		if sent[key] != value {
			t.Errorf("data.%s = %v, esperado %v", key, sent[key], value)
		}
	}
}

func TestSendsFreeNameEvent(t *testing.T) {
	r := newReceiver(t, always(http.StatusOK))
	n, _ := newNotifier(t, Options{URL: r.URL})

	at := time.Date(2026, 1, 2, 9, 0, 0, 0, time.FixedZone("BRT", -3*60*60))
	data := AgentEventData(map[string]any{"item": "bolo", "phone": "do agente"}, "5511999999999", 3)
	if err := n.Notify(domain.Event{ID: "meu-id", Type: "pedido.novo", TenantID: "loja", CreatedAt: at, Data: data}); err != nil {
		t.Fatal(err)
	}
	closeNotifier(t, n)

	got := r.received()
	if len(got) != 1 {
		t.Fatalf("%d requisições", len(got))
	}
	body := verified(t, got[0])
	if body["id"] != "meu-id" || body["type"] != "pedido.novo" || body["created_at"] != "2026-01-02T12:00:00Z" {
		t.Errorf("corpo = %v", body)
	}
	sent, _ := body["data"].(map[string]any)
	payload, _ := sent["payload"].(map[string]any)
	if sent["phone"] != "5511999999999" || sent["conversation_id"] != float64(3) || payload["item"] != "bolo" || payload["phone"] != "do agente" {
		t.Errorf("data = %v", sent)
	}
}

func TestRetries(t *testing.T) {
	tests := []struct {
		name     string
		status   func(int) int
		attempts int
	}{
		{"500 e depois sucesso", func(n int) int {
			if n == 1 {
				return http.StatusInternalServerError
			}
			return http.StatusOK
		}, 2},
		{"429 sempre", always(http.StatusTooManyRequests), 3},
		{"503 sempre", always(http.StatusServiceUnavailable), 3},
		{"400 não repete", always(http.StatusBadRequest), 1},
		{"redirecionamento não é seguido", always(http.StatusFound), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newReceiver(t, tt.status)
			n, _ := newNotifier(t, Options{URL: r.URL})
			if err := n.Notify(domain.Event{Type: "x"}); err != nil {
				t.Fatal(err)
			}
			closeNotifier(t, n)

			got := r.received()
			if len(got) != tt.attempts {
				t.Fatalf("%d tentativas, esperadas %d", len(got), tt.attempts)
			}
			for _, req := range got {
				verified(t, req)
				if !bytes.Equal(req.body, got[0].body) {
					t.Error("o corpo mudou entre tentativas")
				}
			}
		})
	}
}

func TestBackoffGrows(t *testing.T) {
	var mu sync.Mutex
	var times []time.Time
	r := newReceiver(t, func(int) int {
		mu.Lock()
		defer mu.Unlock()
		times = append(times, time.Now())
		return http.StatusInternalServerError
	})
	const delay = 20 * time.Millisecond
	n, _ := newNotifier(t, Options{URL: r.URL, RetryDelay: delay})
	_ = n.Notify(domain.Event{Type: "x"})
	closeNotifier(t, n)

	mu.Lock()
	defer mu.Unlock()
	if len(times) != 3 || times[1].Sub(times[0]) < delay || times[2].Sub(times[1]) < 2*delay {
		t.Errorf("tentativas em %v", times)
	}
}

func TestNetworkErrorDoesNotLeakSecrets(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close() // porta sem ninguém
	n, logs := newNotifier(t, Options{URL: server.URL + "/gancho/token-na-url?k=outro-token"})

	if err := n.Notify(domain.Event{Type: "x", Data: map[string]any{"texto": "conteudo-privado"}}); err != nil {
		t.Fatal(err)
	}
	closeNotifier(t, n)

	out := logs.String()
	if !strings.Contains(out, "attempt=3") {
		t.Errorf("faltou a terceira tentativa: %s", out)
	}
	for _, secret := range []string{testSecret, "token-na-url", "outro-token", "conteudo-privado"} {
		if strings.Contains(out, secret) {
			t.Errorf("o log contém %q: %s", secret, out)
		}
	}
}

func TestNotifyDoesNotWaitForSlowReceiver(t *testing.T) {
	url, started, _, _ := slowReceiver(t)
	n, _ := newNotifier(t, Options{URL: url})

	begin := time.Now()
	for range 10 {
		if err := n.Notify(domain.Event{Type: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(begin); took > time.Second {
		t.Errorf("Notify levou %s", took)
	}
	wait(t, started)
}

func TestQueueFull(t *testing.T) {
	url, started, release, count := slowReceiver(t)
	n, logs := newNotifier(t, Options{URL: url, QueueSize: 2})

	if err := n.Notify(domain.Event{Type: "x"}); err != nil {
		t.Fatal(err)
	}
	wait(t, started) // o trabalhador está ocupado e a fila, vazia
	for range 2 {
		if err := n.Notify(domain.Event{Type: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.Notify(domain.Event{Type: "descartado"}); !errors.Is(err, domain.ErrQueueFull) {
		t.Fatalf("erro = %v", err)
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "fila cheia") {
		t.Errorf("log = %s", logs.String())
	}

	release()
	closeNotifier(t, n)
	if got := count.Load(); got != 3 {
		t.Errorf("%d envios, esperados 3", got)
	}
}

func TestCloseDrainsQueue(t *testing.T) {
	r := newReceiver(t, always(http.StatusOK))
	n, _ := newNotifier(t, Options{URL: r.URL})
	for range 20 {
		if err := n.Notify(domain.Event{Type: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	closeNotifier(t, n)
	if got := len(r.received()); got != 20 {
		t.Errorf("%d envios, esperados 20", got)
	}
	if err := n.Notify(domain.Event{Type: "x"}); !errors.Is(err, ErrClosed) {
		t.Errorf("Notify depois de Close: %v", err)
	}
	closeNotifier(t, n) // fechar de novo não faz mal
}

func TestCloseStopsAtDeadline(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T) (Options, <-chan struct{})
	}{
		{"receptor preso", func(t *testing.T) (Options, <-chan struct{}) {
			url, started, _, _ := slowReceiver(t)
			return Options{URL: url}, started
		}},
		{"esperando nova tentativa", func(t *testing.T) (Options, <-chan struct{}) {
			started := make(chan struct{}, 10)
			r := newReceiver(t, func(int) int {
				started <- struct{}{}
				return http.StatusInternalServerError
			})
			return Options{URL: r.URL, RetryDelay: time.Hour}, started
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts, started := tt.setup(t)
			n, logs := newNotifier(t, opts)
			for range 3 {
				if err := n.Notify(domain.Event{Type: "x"}); err != nil {
					t.Fatal(err)
				}
			}
			wait(t, started)

			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			begin := time.Now()
			if err := n.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("erro = %v", err)
			}
			if took := time.Since(begin); took > 2*time.Second {
				t.Errorf("Close levou %s", took)
			}
			if !strings.Contains(logs.String(), "count=3") {
				t.Errorf("log = %s", logs.String())
			}
		})
	}
}

func TestDisabled(t *testing.T) {
	n, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Notify(domain.Event{Type: domain.EventLeadCreated}); !errors.Is(err, domain.ErrNotifierDisabled) {
		t.Errorf("erro = %v", err)
	}
	if err := n.Close(context.Background()); err != nil {
		t.Error(err)
	}
}

func TestNewRejectsBadOptions(t *testing.T) {
	tests := []struct {
		name string
		opts Options
	}{
		{"sem segredo", Options{URL: "https://exemplo.invalid/token-na-url"}},
		{"esquema inválido", Options{URL: "ftp://exemplo.invalid/token-na-url", Secret: testSecret}},
		{"URL quebrada", Options{URL: "http://[token-na-url", Secret: testSecret}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.opts)
			if err == nil {
				t.Fatal("esperava erro")
			}
			if strings.Contains(err.Error(), "token-na-url") {
				t.Errorf("o erro contém a URL: %v", err)
			}
		})
	}
}
