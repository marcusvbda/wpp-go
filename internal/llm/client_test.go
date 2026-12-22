package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "sk-chave-secreta-de-teste"

const textResponse = `{"model":"modelo-x","choices":[{"message":{"role":"assistant","content":"Olá!"},"finish_reason":"stop"}],
"usage":{"prompt_tokens":1000,"completion_tokens":500,"prompt_tokens_details":{"cached_tokens":400}}}`

func price(v float64) *float64 { return &v }

var testPrices = Prices{InputPer1M: price(2), CachedInputPer1M: price(0.5), OutputPer1M: price(4)}

var userMessages = []Message{{Role: RoleUser, Content: "oi"}}

// newClient cria um cliente apontado para um servidor local com o handler dado.
func newClient(t *testing.T, opts Options, handler http.HandlerFunc) *HTTPClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	opts.BaseURL = server.URL
	if opts.Model == "" {
		opts.Model = "modelo-teste"
	}
	client, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	client.retryDelay = time.Millisecond
	return client
}

// reply responde sempre igual e conta as chamadas.
func reply(calls *atomic.Int32, status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func readBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Errorf("corpo da requisição: %v", err)
	}
	return body
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return string(data)
}

func TestTextResponse(t *testing.T) {
	client := newClient(t, Options{APIKey: testKey, Prices: testPrices}, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("requisição = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+testKey {
			t.Errorf("Authorization = %q", got)
		}
		want := `{"messages":[{"content":"oi","role":"user"}],"model":"modelo-teste"}`
		if got := asJSON(t, readBody(t, r)); got != want {
			t.Errorf("corpo = %s, esperado %s", got, want)
		}
		io.WriteString(w, textResponse)
	})

	res, err := client.Chat(context.Background(), Request{Messages: userMessages})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res.Message.Role != RoleAssistant || res.Message.Content != "Olá!" || res.FinishReason != "stop" {
		t.Errorf("resposta = %+v", res)
	}
	u := res.Usage
	if u.Model != "modelo-x" || u.InputTokens != 1000 || u.CachedInputTokens != 400 || u.OutputTokens != 500 {
		t.Errorf("usage = %+v", u)
	}
	// 600*2 + 400*0,5 + 500*4, por milhão.
	if u.CostUSD == nil || math.Abs(*u.CostUSD-0.0034) > 1e-12 {
		t.Errorf("custo = %v, esperado 0.0034", u.CostUSD)
	}
}

func TestToolCalls(t *testing.T) {
	client := newClient(t, Options{}, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("sem chave, Authorization = %q", got)
		}
		want := `[{"function":{"description":"Busca algo","name":"buscar","parameters":{"type":"object"}},"type":"function"}]`
		if got := asJSON(t, readBody(t, r)["tools"]); got != want {
			t.Errorf("tools = %s, esperado %s", got, want)
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[
			{"id":"a","type":"function","function":{"name":"buscar","arguments":"{\"q\":\"um\"}"}},
			{"id":"b","function":{"name":"buscar","arguments":"{\"q\":\"dois\"}"}}]},"finish_reason":"tool_calls"}]}`)
	})

	res, err := client.Chat(context.Background(), Request{
		Messages: userMessages,
		Tools:    []Tool{{Name: "buscar", Description: "Busca algo", Parameters: map[string]any{"type": "object"}}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	calls := res.Message.ToolCalls
	if len(calls) != 2 || res.FinishReason != "tool_calls" {
		t.Fatalf("resposta = %+v", res)
	}
	want := ToolCall{ID: "b", Type: "function", Function: FunctionCall{Name: "buscar", Arguments: `{"q":"dois"}`}}
	if calls[0].ID != "a" || calls[1] != want {
		t.Errorf("tool_calls = %+v", calls)
	}
}

func TestReasoningContentIsSentBack(t *testing.T) {
	var calls atomic.Int32
	client := newClient(t, Options{}, func(w http.ResponseWriter, r *http.Request) {
		messages, _ := readBody(t, r)["messages"].([]any)
		if calls.Add(1) == 1 {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"","reasoning_content":"pensei",
				"tool_calls":[{"id":"a","type":"function","function":{"name":"buscar","arguments":"{}"}}]}}]}`)
			return
		}
		if len(messages) != 3 {
			t.Errorf("mensagens = %v", messages)
			return
		}
		want := `{"content":"","reasoning_content":"pensei","role":"assistant","tool_calls":[{"function":{"arguments":"{}","name":"buscar"},"id":"a","type":"function"}]}`
		if got := asJSON(t, messages[1]); got != want {
			t.Errorf("assistant = %s, esperado %s", got, want)
		}
		want = `{"content":"42","role":"tool","tool_call_id":"a"}`
		if got := asJSON(t, messages[2]); got != want {
			t.Errorf("tool = %s, esperado %s", got, want)
		}
		io.WriteString(w, textResponse)
	})

	first, err := client.Chat(context.Background(), Request{Messages: userMessages})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	res, err := client.Chat(context.Background(), Request{Messages: []Message{
		userMessages[0], first.Message, {Role: RoleTool, Content: "42", ToolCallID: "a"},
	}})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	// Sem raciocínio na resposta, o campo não é criado.
	if got := asJSON(t, res.Message); strings.Contains(got, "reasoning_content") {
		t.Errorf("mensagem = %s", got)
	}
}

func TestExtraBody(t *testing.T) {
	extra := map[string]any{
		"thinking": map[string]any{"type": "disabled"},
		"model":    "outro",
		"messages": []any{},
		"tools":    []any{"intruso"},
	}
	client := newClient(t, Options{ExtraBody: extra}, func(w http.ResponseWriter, r *http.Request) {
		want := `{"messages":[{"content":"oi","role":"user"}],"model":"modelo-teste","thinking":{"type":"disabled"}}`
		if got := asJSON(t, readBody(t, r)); got != want {
			t.Errorf("corpo = %s, esperado %s", got, want)
		}
		io.WriteString(w, textResponse)
	})

	if _, err := client.Chat(context.Background(), Request{Messages: userMessages}); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if extra["model"] != "outro" {
		t.Error("o mapa de quem chamou foi alterado")
	}
}

func TestEndpoint(t *testing.T) {
	tests := []struct{ base, want string }{
		{"https://api.exemplo.invalid", "https://api.exemplo.invalid/v1/chat/completions"},
		{"https://api.exemplo.invalid/", "https://api.exemplo.invalid/v1/chat/completions"},
		{"https://api.exemplo.invalid/v1", "https://api.exemplo.invalid/v1/chat/completions"},
		{"https://api.exemplo.invalid/v1/", "https://api.exemplo.invalid/v1/chat/completions"},
		{"http://localhost:11434/openai/v1", "http://localhost:11434/openai/v1/chat/completions"},
		{"https://api.exemplo.invalid/v1beta/openai/", "https://api.exemplo.invalid/v1beta/openai/chat/completions"},
	}
	for _, tt := range tests {
		got, err := chatEndpoint(tt.base)
		if err != nil || got != tt.want {
			t.Errorf("chatEndpoint(%q) = %q, %v; esperado %q", tt.base, got, err, tt.want)
		}
	}
	for _, base := range []string{"", "api.exemplo.invalid", "ftp://exemplo.invalid", "https://"} {
		if _, err := New(Options{BaseURL: base, Model: "m"}); err == nil {
			t.Errorf("New(%q) deveria falhar", base)
		}
	}
	if _, err := New(Options{BaseURL: "https://exemplo.invalid"}); err == nil {
		t.Error("New sem modelo deveria falhar")
	}
}

func TestRetry(t *testing.T) {
	failures := map[string]http.HandlerFunc{
		"429": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
		},
		"503": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		},
		"conexão fechada": func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
		},
		"corpo interrompido": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			io.WriteString(w, "{")
		},
	}
	for name, fail := range failures {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			client := newClient(t, Options{}, func(w http.ResponseWriter, r *http.Request) {
				body := readBody(t, r)
				if body["model"] != "modelo-teste" {
					t.Errorf("corpo = %v", body)
				}
				if calls.Add(1) == 1 {
					fail(w, r)
					return
				}
				io.WriteString(w, textResponse)
			})
			res, err := client.Chat(context.Background(), Request{Messages: userMessages})
			if err != nil || res.Message.Content != "Olá!" {
				t.Fatalf("Chat = %+v, %v", res, err)
			}
			if got := calls.Load(); got != 2 {
				t.Errorf("chamadas = %d, esperado 2", got)
			}
		})
	}
}

func TestRetryOnlyOnce(t *testing.T) {
	var calls atomic.Int32
	client := newClient(t, Options{}, reply(&calls, http.StatusBadGateway, "fora do ar"))
	_, err := client.Chat(context.Background(), Request{Messages: userMessages})
	if err == nil || !strings.Contains(err.Error(), "502") || !strings.Contains(err.Error(), "fora do ar") {
		t.Errorf("erro = %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("chamadas = %d, esperado 2", got)
	}
}

func TestNoRetry(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound} {
		var calls atomic.Int32
		client := newClient(t, Options{}, reply(&calls, status, `{"error":{"message":"recusado"}}`))
		_, err := client.Chat(context.Background(), Request{Messages: userMessages})
		if err == nil || !strings.Contains(err.Error(), "recusado") {
			t.Errorf("%d: erro = %v", status, err)
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("%d: chamadas = %d, esperado 1", status, got)
		}
	}
}

func TestLongRetryAfterGivesUp(t *testing.T) {
	var calls atomic.Int32
	client := newClient(t, Options{}, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := client.Chat(context.Background(), Request{Messages: userMessages})
	if err == nil || !strings.Contains(err.Error(), "429") || calls.Load() != 1 {
		t.Errorf("erro = %v, chamadas = %d", err, calls.Load())
	}
}

func TestParseRetryAfter(t *testing.T) {
	for value, want := range map[string]time.Duration{"0": 0, "2": 2 * time.Second, "": -1, "abc": -1, "-3": -1} {
		if got := parseRetryAfter(value); got != want {
			t.Errorf("parseRetryAfter(%q) = %v, esperado %v", value, got, want)
		}
	}
	future := time.Now().Add(time.Minute).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(future); got <= 50*time.Second || got > time.Minute {
		t.Errorf("data futura = %v", got)
	}
}

func TestContextCanceled(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	client := newClient(t, Options{}, func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
		cancel()
		<-release
	})
	// Libera o handler antes de o servidor ser fechado.
	t.Cleanup(func() { close(release) })

	_, err := client.Chat(ctx, Request{Messages: userMessages})
	if !errors.Is(err, context.Canceled) || calls.Load() != 1 {
		t.Errorf("erro = %v, chamadas = %d", err, calls.Load())
	}
}

func TestContextEndsDuringRetryWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	client := newClient(t, Options{}, reply(&calls, http.StatusInternalServerError, ""))
	client.retryDelay = 5 * time.Second
	time.AfterFunc(100*time.Millisecond, cancel)

	start := time.Now()
	_, err := client.Chat(ctx, Request{Messages: userMessages})
	if !errors.Is(err, context.Canceled) || calls.Load() != 1 || time.Since(start) > 2*time.Second {
		t.Errorf("erro = %v, chamadas = %d, em %v", err, calls.Load(), time.Since(start))
	}
}

func TestDeadlineTooShortForRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var calls atomic.Int32
	client := newClient(t, Options{}, reply(&calls, http.StatusInternalServerError, ""))
	client.retryDelay = 5 * time.Second

	_, err := client.Chat(ctx, Request{Messages: userMessages})
	if err == nil || !strings.Contains(err.Error(), "500") || calls.Load() != 1 {
		t.Errorf("erro = %v, chamadas = %d", err, calls.Load())
	}
}

func TestUsage(t *testing.T) {
	const choices = `"choices":[{"message":{"content":"ok"}}]`
	const usage = `,"usage":{"prompt_tokens":100,"completion_tokens":10,"prompt_cache_hit_tokens":60}`
	noCachedPrice := Prices{InputPer1M: price(2), OutputPer1M: price(4)}
	tests := []struct {
		name   string
		prices Prices
		body   string
		input  int
		cached int
		cost   *float64
	}{
		{"sem usage", testPrices, `{` + choices + `}`, 0, 0, nil},
		{"sem preços", Prices{}, `{` + choices + usage + `}`, 100, 60, nil},
		{"só preço de entrada", Prices{InputPer1M: price(2)}, `{` + choices + usage + `}`, 100, 60, nil},
		// 40*2 + 60*0,5 + 10*4, por milhão.
		{"cache no formato do DeepSeek", testPrices, `{` + choices + usage + `}`, 100, 60, price(0.00015)},
		// 100*2 + 10*4, por milhão.
		{"sem preço de cache", noCachedPrice, `{` + choices + usage + `}`, 100, 60, price(0.00024)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			client := newClient(t, Options{Prices: tt.prices}, reply(&calls, http.StatusOK, tt.body))
			res, err := client.Chat(context.Background(), Request{Messages: userMessages})
			if err != nil {
				t.Fatalf("Chat: %v", err)
			}
			u := res.Usage
			if u.Model != "modelo-teste" || u.InputTokens != tt.input || u.CachedInputTokens != tt.cached {
				t.Errorf("usage = %+v", u)
			}
			switch {
			case tt.cost == nil:
				if u.CostUSD != nil {
					t.Errorf("custo = %v, esperado nil", *u.CostUSD)
				}
			case u.CostUSD == nil || math.Abs(*u.CostUSD-*tt.cost) > 1e-12:
				t.Errorf("custo = %v, esperado %v", u.CostUSD, *tt.cost)
			}
			if res.Message.Role != RoleAssistant {
				t.Errorf("papel = %q", res.Message.Role)
			}
		})
	}
}

func TestBadResponses(t *testing.T) {
	tests := []struct{ name, body, want string }{
		{"sem choices", `{"choices":[]}`, "sem choices"},
		{"erro com status 200", `{"error":"saldo esgotado"}`, "saldo esgotado"},
		{"não é JSON", "<html>", "resposta inválida"},
		{"grande demais", `{"choices":[{"message":{"content":"` + strings.Repeat("a", maxResponseBytes) + `"}}]}`, "maior que"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			client := newClient(t, Options{}, reply(&calls, http.StatusOK, tt.body))
			_, err := client.Chat(context.Background(), Request{Messages: userMessages})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("erro = %v, esperado conter %q", err, tt.want)
			}
			if calls.Load() != 1 {
				t.Errorf("chamadas = %d, esperado 1", calls.Load())
			}
		})
	}
}

func TestKeyNeverAppearsInErrors(t *testing.T) {
	// A chave começa perto do corte, para um pedaço dela sobrar se o corte
	// viesse antes da troca.
	straddling := strings.Repeat("x", maxErrorRunes-8) + testKey
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"401 em JSON", 401, `{"error":{"message":"chave inválida: ` + testKey + `"}}`},
		{"500 em texto", 500, "falhou com Authorization: Bearer " + testKey},
		{"erro como texto", 403, `{"error":"` + testKey + `"}`},
		{"message no topo", 422, `{"message":"` + testKey + `"}`},
		{"200 sem choices", 200, `{"detail":"` + testKey + `"}`},
		{"200 ilegível", 200, testKey},
		{"chave no corte", 400, straddling},
	}
	check := func(t *testing.T, client *HTTPClient) {
		t.Helper()
		_, err := client.Chat(context.Background(), Request{Messages: userMessages})
		if err == nil {
			t.Fatal("esperado um erro")
		}
		if strings.Contains(err.Error(), "sk-") {
			t.Errorf("a chave aparece no erro: %v", err)
		}
		if len([]rune(err.Error())) > maxErrorRunes+100 {
			t.Errorf("erro não truncado: %d caracteres", len([]rune(err.Error())))
		}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			check(t, newClient(t, Options{APIKey: testKey}, reply(&calls, tt.status, tt.body)))
		})
	}
	t.Run("erro de rede", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		server.Close()
		client, err := New(Options{BaseURL: server.URL, APIKey: testKey, Model: "m"})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		client.retryDelay = time.Millisecond
		check(t, client)
	})
	t.Run("chave com quebra de linha no meio", func(t *testing.T) {
		var calls atomic.Int32
		check(t, newClient(t, Options{APIKey: "sk-ab\ncd"}, reply(&calls, http.StatusOK, textResponse)))
	})
}
