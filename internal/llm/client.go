package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"wpp-go/internal/domain"
)

const (
	maxResponseBytes  = 2 << 20
	maxErrorRunes     = 300
	defaultRetryDelay = 500 * time.Millisecond
	// maxRetryAfter é o maior Retry-After que vale a pena esperar.
	maxRetryAfter = 10 * time.Second
)

// HTTPClient é o Client que fala com a API pela rede.
type HTTPClient struct {
	endpoint   string
	apiKey     string
	model      string
	extraBody  map[string]any
	prices     Prices
	retryDelay time.Duration // espera da nova tentativa sem Retry-After
}

var _ Client = (*HTTPClient)(nil)

// New valida as opções e cria o cliente.
func New(opts Options) (*HTTPClient, error) {
	endpoint, err := chatEndpoint(opts.BaseURL)
	if err != nil {
		return nil, err
	}
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		return nil, errors.New("llm: modelo não informado")
	}
	return &HTTPClient{
		endpoint:   endpoint,
		apiKey:     strings.TrimSpace(opts.APIKey),
		model:      model,
		extraBody:  maps.Clone(opts.ExtraBody),
		prices:     opts.Prices,
		retryDelay: defaultRetryDelay,
	}, nil
}

// chatEndpoint monta a URL de chat/completions. Uma base sem caminho ganha /v1;
// uma base com caminho (/v1 ou o prefixo próprio do provedor) é mantida.
func chatEndpoint(base string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	// A URL não entra no erro porque pode conter credenciais.
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("llm: URL base inválida (use http:// ou https://)")
	}
	if strings.Trim(u.Path, "/") == "" {
		u.Path, u.RawPath = "/v1", ""
	}
	return u.JoinPath("chat", "completions").String(), nil
}

// attemptError é a falha de uma tentativa, já sem a chave no texto.
type attemptError struct {
	msg       string
	retryable bool
	// retryAfter é a espera pedida pelo provedor; negativo se não pediu.
	retryAfter time.Duration
}

func (e *attemptError) Error() string { return e.msg }

// Chat envia a conversa ao modelo. Erro de rede, 429 e 5xx ganham uma única
// nova tentativa.
func (c *HTTPClient) Chat(ctx context.Context, req Request) (Response, error) {
	body, err := c.encode(req)
	if err != nil {
		return Response{}, err
	}

	res, err := c.send(ctx, body)
	if wait, ok := c.retryWait(ctx, err); ok {
		select {
		case <-ctx.Done():
		case <-time.After(wait):
			res, err = c.send(ctx, body)
		}
	}
	if err != nil && ctx.Err() != nil {
		return Response{}, fmt.Errorf("llm: %w", ctx.Err())
	}
	return res, err
}

// retryWait diz se vale tentar de novo e quanto esperar antes.
func (c *HTTPClient) retryWait(ctx context.Context, err error) (time.Duration, bool) {
	var failure *attemptError
	if !errors.As(err, &failure) || !failure.retryable || ctx.Err() != nil {
		return 0, false
	}
	wait := failure.retryAfter
	if wait < 0 {
		wait = c.retryDelay
	}
	if wait > maxRetryAfter {
		return 0, false
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= wait {
		return 0, false
	}
	return wait, true
}

func (c *HTTPClient) encode(req Request) ([]byte, error) {
	body := maps.Clone(c.extraBody)
	if body == nil {
		body = map[string]any{}
	}
	body["model"] = c.model
	body["messages"] = req.Messages
	delete(body, "tools")
	if len(req.Tools) > 0 {
		body["tools"] = req.Tools
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, c.errorf("llm: montar a requisição: %s", err)
	}
	return encoded, nil
}

// send faz uma tentativa.
func (c *HTTPClient) send(ctx context.Context, body []byte) (Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return Response{}, c.errorf("llm: criar a requisição: %s", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return Response{}, c.networkError(err)
	}
	defer res.Body.Close()

	data, readErr := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if res.StatusCode != http.StatusOK {
		failure := c.errorf("llm: o provedor respondeu %d: %s", res.StatusCode, c.providerMessage(data))
		failure.retryable = res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500
		failure.retryAfter = parseRetryAfter(res.Header.Get("Retry-After"))
		return Response{}, failure
	}
	if readErr != nil {
		return Response{}, c.networkError(readErr)
	}
	if len(data) > maxResponseBytes {
		return Response{}, c.errorf("llm: resposta maior que %d bytes", maxResponseBytes)
	}
	return c.decode(data)
}

type wireResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message      Message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Usage *wireUsage `json:"usage"`
}

type wireUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
}

func (c *HTTPClient) decode(data []byte) (Response, error) {
	var wire wireResponse
	if err := json.Unmarshal(data, &wire); err != nil {
		return Response{}, c.errorf("llm: resposta inválida: %s", err)
	}
	if len(wire.Choices) == 0 {
		return Response{}, c.errorf("llm: resposta sem choices: %s", c.providerMessage(data))
	}

	message := wire.Choices[0].Message
	if message.Role == "" {
		message.Role = RoleAssistant
	}
	for i := range message.ToolCalls {
		if message.ToolCalls[i].Type == "" {
			message.ToolCalls[i].Type = "function"
		}
	}
	return Response{
		Message:      message,
		FinishReason: wire.Choices[0].FinishReason,
		Usage:        c.usage(wire.Model, wire.Usage),
	}, nil
}

func (c *HTTPClient) usage(model string, wire *wireUsage) domain.Usage {
	if model == "" {
		model = c.model
	}
	usage := domain.Usage{Model: model}
	if wire == nil {
		return usage
	}
	cached := max(wire.PromptTokensDetails.CachedTokens, wire.PromptCacheHitTokens)
	usage.InputTokens = wire.PromptTokens
	usage.CachedInputTokens = min(cached, wire.PromptTokens)
	usage.OutputTokens = wire.CompletionTokens
	usage.CostUSD = c.prices.cost(usage)
	return usage
}

// cost devolve nil se os preços não bastam para calcular.
func (p Prices) cost(u domain.Usage) *float64 {
	if p.InputPer1M == nil || p.OutputPer1M == nil {
		return nil
	}
	cachedPrice := *p.InputPer1M
	if p.CachedInputPer1M != nil {
		cachedPrice = *p.CachedInputPer1M
	}
	total := (float64(u.InputTokens-u.CachedInputTokens)**p.InputPer1M +
		float64(u.CachedInputTokens)*cachedPrice +
		float64(u.OutputTokens)**p.OutputPer1M) / 1e6
	return &total
}

// errorf monta um erro definitivo, sem a chave no texto.
func (c *HTTPClient) errorf(format string, args ...any) *attemptError {
	return &attemptError{msg: c.redact(fmt.Sprintf(format, args...)), retryAfter: -1}
}

func (c *HTTPClient) networkError(err error) *attemptError {
	// url.Error repete a URL, que não interessa no erro.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	failure := c.errorf("llm: erro de rede: %s", truncate(c.redact(err.Error())))
	failure.retryable = true
	return failure
}

// providerMessage extrai a mensagem de erro do provedor, truncada.
func (c *HTTPClient) providerMessage(data []byte) string {
	text := string(data)
	var wire struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(data, &wire) == nil {
		var detail struct {
			Message string `json:"message"`
		}
		var plain string
		switch {
		case json.Unmarshal(wire.Error, &detail) == nil && detail.Message != "":
			text = detail.Message
		case json.Unmarshal(wire.Error, &plain) == nil && plain != "":
			text = plain
		case wire.Message != "":
			text = wire.Message
		}
	}
	// A chave sai antes do corte, para não sobrar um pedaço dela.
	return truncate(c.redact(text))
}

func (c *HTTPClient) redact(text string) string {
	if c.apiKey == "" {
		return text
	}
	return strings.ReplaceAll(text, c.apiKey, "[chave]")
}

// truncate deixa o texto em uma linha e limita o tamanho.
func truncate(text string) string {
	runes := []rune(strings.Join(strings.Fields(text), " "))
	if len(runes) > maxErrorRunes {
		return string(runes[:maxErrorRunes]) + "…"
	}
	return string(runes)
}

// parseRetryAfter lê o cabeçalho em segundos ou em data. Devolve um valor
// negativo se não houver um valor válido.
func parseRetryAfter(value string) time.Duration {
	if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 {
		// O teto evita que um número enorme estoure a duração.
		return time.Duration(min(seconds, 3600)) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(time.Until(date), 0)
	}
	return -1
}
