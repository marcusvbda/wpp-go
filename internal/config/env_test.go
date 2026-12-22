package config

import (
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

const secretMarker = "SEGREDO-NAO-IMPRIMIR"

func getter(vars map[string]string) func(string) string {
	return func(name string) string { return vars[name] }
}

func TestLoadEnvDefaults(t *testing.T) {
	env, err := loadEnv(getter(map[string]string{"API_TOKEN": "t"}))
	if err != nil {
		t.Fatal(err)
	}
	checks := map[string]bool{
		"HTTPAddr":     env.HTTPAddr == "127.0.0.1:8080",
		"DataDir":      env.DataDir == "./data",
		"TenantConfig": env.TenantConfig == "configs/divercity.yaml",
		"LogLevel":     env.LogLevel == slog.LevelInfo,
		"Allowlist":    len(env.TestAllowlist) == 0,
		"WhatsApp":     !env.WhatsAppEnabled && env.WAPairPhone == "",
		"AlertAfter":   env.WADisconnectAlertAfter == 5*time.Minute,
		"LLMAPIKey":    env.LLMAPIKey == "",
		"LLMBaseURL":   env.LLMBaseURL == "https://api.deepseek.com",
		"LLMModel":     env.LLMModel == "deepseek-flash",
		"ExtraBody":    env.LLMExtraBody == nil,
		"Prices": env.LLMPriceInputPer1M == nil && env.LLMPriceCachedInputPer1M == nil &&
			env.LLMPriceOutputPer1M == nil,
		"AgentTimeout": env.AgentTimeout == 45*time.Second,
		"Webhook":      env.NotifyWebhookURL == "" && env.NotifyWebhookSecret == "",
	}
	for name, ok := range checks {
		if !ok {
			t.Errorf("padrão errado em %s: %+v", name, env)
		}
	}
}

func TestLoadEnvValues(t *testing.T) {
	env, err := loadEnv(getter(map[string]string{
		"API_TOKEN":                     " token ",
		"HTTP_ADDR":                     "0.0.0.0:9000",
		"LOG_LEVEL":                     "DEBUG",
		"TEST_ALLOWLIST":                "+55 (11) 99999-9999, 5521988888888,",
		"WHATSAPP_ENABLED":              "true",
		"WA_PAIR_PHONE":                 "+55 11 98888-7777",
		"WA_DISCONNECT_ALERT_AFTER":     "90s",
		"LLM_EXTRA_BODY":                `{"thinking":{"type":"disabled"}}`,
		"LLM_PRICE_INPUT_PER_1M":        "0.30",
		"LLM_PRICE_CACHED_INPUT_PER_1M": "0",
		"LLM_PRICE_OUTPUT_PER_1M":       "1.20",
		"AGENT_TIMEOUT":                 "10s",
		"NOTIFY_WEBHOOK_URL":            "https://exemplo.invalid/hook",
		"NOTIFY_WEBHOOK_SECRET":         "s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if env.APIToken != "token" || env.HTTPAddr != "0.0.0.0:9000" || env.LogLevel != slog.LevelDebug {
		t.Errorf("gerais: %+v", env)
	}
	if want := []string{"5511999999999", "5521988888888"}; !slices.Equal(env.TestAllowlist, want) {
		t.Errorf("allowlist = %v, quero %v", env.TestAllowlist, want)
	}
	if !env.WhatsAppEnabled || env.WAPairPhone != "5511988887777" || env.WADisconnectAlertAfter != 90*time.Second {
		t.Errorf("whatsapp: %+v", env)
	}
	if _, ok := env.LLMExtraBody["thinking"].(map[string]any); !ok {
		t.Errorf("corpo extra = %v", env.LLMExtraBody)
	}
	// Preço zero é conhecido, diferente de ausente.
	if env.LLMPriceCachedInputPer1M == nil || *env.LLMPriceCachedInputPer1M != 0 ||
		env.LLMPriceOutputPer1M == nil || *env.LLMPriceOutputPer1M != 1.2 {
		t.Errorf("preços do modelo: %+v", env)
	}
	if env.AgentTimeout != 10*time.Second || env.NotifyWebhookSecret != "s" {
		t.Errorf("agente e webhook: %+v", env)
	}
}

func TestLoadEnvErrors(t *testing.T) {
	cases := []struct {
		name string
		vars map[string]string
		want string
	}{
		{"sem token", map[string]string{"API_TOKEN": "  "}, "API_TOKEN"},
		{"webhook sem segredo", map[string]string{"NOTIFY_WEBHOOK_URL": "https://exemplo.invalid/" + secretMarker}, "NOTIFY_WEBHOOK_SECRET"},
		{"webhook inválido", map[string]string{"NOTIFY_WEBHOOK_URL": secretMarker, "NOTIFY_WEBHOOK_SECRET": "s"}, "NOTIFY_WEBHOOK_URL"},
		{"endereço", map[string]string{"HTTP_ADDR": "8080"}, "HTTP_ADDR"},
		{"nível de log", map[string]string{"LOG_LEVEL": secretMarker}, "LOG_LEVEL"},
		{"allowlist com letra", map[string]string{"TEST_ALLOWLIST": secretMarker}, "TEST_ALLOWLIST"},
		{"allowlist só com vírgulas", map[string]string{"TEST_ALLOWLIST": " , ,"}, "TEST_ALLOWLIST"},
		{"allowlist curta", map[string]string{"TEST_ALLOWLIST": "1234"}, "TEST_ALLOWLIST"},
		{"booleano", map[string]string{"WHATSAPP_ENABLED": "sim"}, "WHATSAPP_ENABLED"},
		{"telefone de pareamento", map[string]string{"WA_PAIR_PHONE": "abc"}, "WA_PAIR_PHONE"},
		{"duração do alerta", map[string]string{"WA_DISCONNECT_ALERT_AFTER": "5"}, "WA_DISCONNECT_ALERT_AFTER"},
		{"URL do modelo", map[string]string{"LLM_BASE_URL": "api.deepseek.com"}, "LLM_BASE_URL"},
		{"corpo extra inválido", map[string]string{"LLM_EXTRA_BODY": "{" + secretMarker}, "LLM_EXTRA_BODY"},
		{"corpo extra não objeto", map[string]string{"LLM_EXTRA_BODY": "[1]"}, "LLM_EXTRA_BODY"},
		{"corpo extra null", map[string]string{"LLM_EXTRA_BODY": "null"}, "LLM_EXTRA_BODY"},
		{"preço negativo", map[string]string{"LLM_PRICE_INPUT_PER_1M": "-1"}, "LLM_PRICE_INPUT_PER_1M"},
		{"preço NaN", map[string]string{"LLM_PRICE_OUTPUT_PER_1M": "NaN"}, "LLM_PRICE_OUTPUT_PER_1M"},
		{"preço com vírgula", map[string]string{"LLM_PRICE_CACHED_INPUT_PER_1M": "0,3"}, "LLM_PRICE_CACHED_INPUT_PER_1M"},
		{"tempo do agente", map[string]string{"AGENT_TIMEOUT": "0s"}, "AGENT_TIMEOUT"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			vars := map[string]string{"API_TOKEN": "t", "LLM_API_KEY": secretMarker}
			for k, v := range c.vars {
				vars[k] = v
			}
			_, err := loadEnv(getter(vars))
			if err == nil {
				t.Fatal("esperava erro")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("erro sem %s: %v", c.want, err)
			}
			if strings.Contains(err.Error(), secretMarker) {
				t.Errorf("erro mostra um valor: %v", err)
			}
		})
	}
}

func TestLoadEnvJoinsAllErrors(t *testing.T) {
	_, err := loadEnv(getter(map[string]string{
		"LOG_LEVEL":          "alto",
		"AGENT_TIMEOUT":      "x",
		"NOTIFY_WEBHOOK_URL": "https://exemplo.invalid/hook",
	}))
	if err == nil {
		t.Fatal("esperava erro")
	}
	for _, name := range []string{"API_TOKEN", "LOG_LEVEL", "AGENT_TIMEOUT", "NOTIFY_WEBHOOK_SECRET"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("erro sem %s: %v", name, err)
		}
	}
}

func TestLoadEnvReadsProcessEnvironment(t *testing.T) {
	t.Setenv("API_TOKEN", "do-ambiente")
	t.Setenv("TEST_ALLOWLIST", "")
	env, err := LoadEnv()
	if err != nil {
		t.Fatal(err)
	}
	if env.APIToken != "do-ambiente" {
		t.Errorf("APIToken não veio do ambiente")
	}
}

// O .env.example precisa listar tudo o que o código lê e carregar sem erro.
func TestEnvExample(t *testing.T) {
	data, err := os.ReadFile("../../.env.example")
	if err != nil {
		t.Fatal(err)
	}
	example := map[string]string{}
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("linha sem \"=\": %s", line)
		}
		example[name] = strings.Trim(value, "'")
	}
	if example["API_TOKEN"] != "" || example["LLM_API_KEY"] != "" || example["NOTIFY_WEBHOOK_SECRET"] != "" {
		t.Error("o exemplo não pode trazer segredo preenchido")
	}
	example["API_TOKEN"] = "t"

	read := map[string]bool{}
	if _, err := loadEnv(func(name string) string {
		read[name] = true
		return example[name]
	}); err != nil {
		t.Fatal(err)
	}
	for name := range read {
		if _, ok := example[name]; !ok {
			t.Errorf("%s é lida pelo código e não está no .env.example", name)
		}
	}
	for name := range example {
		if !read[name] {
			t.Errorf("%s está no .env.example e o código não lê", name)
		}
	}
}
