// Package config carrega a configuração do serviço: as variáveis de ambiente
// (LoadEnv) e o YAML técnico de cada cliente (LoadTenant).
//
// Nada aqui diz como atender. O comportamento fica no texto livre apontado pela
// chave "cerebro" do YAML.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"wpp-go/internal/domain"
)

// DefaultHTTPAddr é onde a API escuta sem HTTP_ADDR.
const DefaultHTTPAddr = "127.0.0.1:8080"

// Env é a configuração vinda das variáveis de ambiente. Os campos APIToken,
// LLMAPIKey, NotifyWebhookURL e NotifyWebhookSecret são segredos: não os ponha
// em logs nem em erros.
type Env struct {
	APIToken     string
	HTTPAddr     string
	DataDir      string
	TenantConfig string
	LogLevel     slog.Level
	// TestAllowlist são os números atendidos em teste, só dígitos. Vazia
	// significa sem restrição.
	TestAllowlist []string

	WhatsAppEnabled bool
	// WAPairPhone é o telefone para parear por código, só dígitos; vazio usa QR.
	WAPairPhone            string
	WADisconnectAlertAfter time.Duration

	// LLMAPIKey vazia significa modo sem agente.
	LLMAPIKey  string
	LLMBaseURL string
	LLMModel   string
	// LLMExtraBody é mesclado no corpo de cada requisição ao modelo.
	LLMExtraBody map[string]any
	// Preços do modelo em dólar por 1 milhão de tokens. Nil significa
	// desconhecido, o que é diferente de zero.
	LLMPriceInputPer1M       *float64
	LLMPriceCachedInputPer1M *float64
	LLMPriceOutputPer1M      *float64
	AgentTimeout             time.Duration

	NotifyWebhookURL    string
	NotifyWebhookSecret string
}

// LoadEnv lê e valida as variáveis de ambiente. Todos os problemas vêm juntos
// num erro só, que cita os nomes das variáveis e nunca os valores.
//
// O arquivo .env não é lido aqui: quem exporta as variáveis é o Makefile ou o
// Docker Compose.
func LoadEnv() (Env, error) {
	return loadEnv(os.Getenv)
}

func loadEnv(getenv func(string) string) (Env, error) {
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}
	get := func(name, fallback string) string {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			return v
		}
		return fallback
	}
	duration := func(name, fallback string) time.Duration {
		d, err := time.ParseDuration(get(name, fallback))
		if err != nil || d <= 0 {
			fail("%s: use uma duração positiva, como %s", name, fallback)
		}
		return d
	}
	price := func(name string) *float64 {
		v := get(name, "")
		if v == "" {
			return nil
		}
		p, err := strconv.ParseFloat(v, 64)
		if err != nil || p < 0 || math.IsNaN(p) || math.IsInf(p, 0) {
			fail("%s: use um número maior ou igual a zero, com ponto decimal", name)
			return nil
		}
		return &p
	}

	env := Env{
		APIToken:            get("API_TOKEN", ""),
		HTTPAddr:            get("HTTP_ADDR", DefaultHTTPAddr),
		DataDir:             get("DATA_DIR", "./data"),
		TenantConfig:        get("TENANT_CONFIG", "configs/divercity.yaml"),
		LLMAPIKey:           get("LLM_API_KEY", ""),
		LLMBaseURL:          get("LLM_BASE_URL", "https://api.deepseek.com"),
		LLMModel:            get("LLM_MODEL", "deepseek-flash"),
		NotifyWebhookURL:    get("NOTIFY_WEBHOOK_URL", ""),
		NotifyWebhookSecret: get("NOTIFY_WEBHOOK_SECRET", ""),
	}

	if env.APIToken == "" {
		fail("API_TOKEN: obrigatória")
	}
	if !validAddr(env.HTTPAddr) {
		fail("HTTP_ADDR: use host:porta, como 127.0.0.1:8080")
	}
	if err := env.LogLevel.UnmarshalText([]byte(get("LOG_LEVEL", "info"))); err != nil {
		fail("LOG_LEVEL: use debug, info, warn ou error")
	}

	if list := get("TEST_ALLOWLIST", ""); list != "" {
		for i, item := range strings.Split(list, ",") {
			if strings.TrimSpace(item) == "" {
				continue
			}
			phone, ok := parsePhone(item)
			if !ok {
				fail("TEST_ALLOWLIST: o item %d não é um telefone com código do país", i+1)
				continue
			}
			env.TestAllowlist = append(env.TestAllowlist, phone)
		}
		// Uma lista só com separadores não pode virar "sem restrição".
		if len(env.TestAllowlist) == 0 {
			fail("TEST_ALLOWLIST: definida sem nenhum telefone válido")
		}
	}

	enabled, err := strconv.ParseBool(get("WHATSAPP_ENABLED", "false"))
	if err != nil {
		fail("WHATSAPP_ENABLED: use true ou false")
	}
	env.WhatsAppEnabled = enabled
	if v := get("WA_PAIR_PHONE", ""); v != "" {
		phone, ok := parsePhone(v)
		if !ok {
			fail("WA_PAIR_PHONE: use o telefone com código do país")
		}
		env.WAPairPhone = phone
	}
	env.WADisconnectAlertAfter = duration("WA_DISCONNECT_ALERT_AFTER", "5m")

	if !validHTTPURL(env.LLMBaseURL) {
		fail("LLM_BASE_URL: use uma URL http ou https")
	}
	if v := get("LLM_EXTRA_BODY", ""); v != "" {
		// "null" decodifica sem erro e deixa o mapa nil.
		if err := json.Unmarshal([]byte(v), &env.LLMExtraBody); err != nil || env.LLMExtraBody == nil {
			fail("LLM_EXTRA_BODY: precisa ser um objeto JSON")
		}
	}
	env.LLMPriceInputPer1M = price("LLM_PRICE_INPUT_PER_1M")
	env.LLMPriceCachedInputPer1M = price("LLM_PRICE_CACHED_INPUT_PER_1M")
	env.LLMPriceOutputPer1M = price("LLM_PRICE_OUTPUT_PER_1M")
	env.AgentTimeout = duration("AGENT_TIMEOUT", "45s")

	if env.NotifyWebhookURL != "" {
		if !validHTTPURL(env.NotifyWebhookURL) {
			fail("NOTIFY_WEBHOOK_URL: use uma URL http ou https")
		}
		if env.NotifyWebhookSecret == "" {
			fail("NOTIFY_WEBHOOK_SECRET: obrigatória quando NOTIFY_WEBHOOK_URL está definida")
		}
	}

	if len(errs) > 0 {
		return Env{}, fmt.Errorf("variáveis de ambiente inválidas:\n%w", errors.Join(errs...))
	}
	return env, nil
}

// parsePhone aceita dígitos e a pontuação usual de telefone e devolve só os
// dígitos, no tamanho previsto para um número internacional.
func parsePhone(s string) (string, bool) {
	if strings.Trim(s, "0123456789+-() \t") != "" {
		return "", false
	}
	digits := domain.NormalizePhone(s)
	return digits, len(digits) >= 8 && len(digits) <= 15
}

func validAddr(addr string) bool {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	_, err = strconv.ParseUint(port, 10, 16)
	return err == nil
}

func validHTTPURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}
