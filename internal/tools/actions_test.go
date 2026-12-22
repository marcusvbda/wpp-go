package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"wpp-go/internal/config"
	"wpp-go/internal/domain"
)

const testMaxText = 100

// allowCall autoriza só o número e os eventos dados, como as orientações fariam.
func allowCall(phone string, events ...string) Call {
	return Call{
		AllowedPhone: func(p string) bool { return domain.SamePhone(p, phone) },
		AllowedEvent: func(e string) bool { return slices.Contains(events, e) },
	}
}

func actionRegistry(t *testing.T) *Registry {
	t.Helper()
	return newRegistry(t, actionTools(testMaxText)...)
}

// refused confere que a chamada não produziu efeito nenhum.
func refused(t *testing.T, r *Registry, call Call, name, args, want string) {
	t.Helper()
	res, record := r.Execute(context.Background(), call, name, args)
	if res.OK || res.Action != nil || res.End != nil || record.OK {
		t.Errorf("%s %.80s: aceito: %+v", name, args, res)
	}
	if !strings.Contains(res.Text, want) || record.Error == "" {
		t.Errorf("%s %.80s: texto = %q, quero %q", name, args, res.Text, want)
	}
}

func jsonArgs(t *testing.T, v map[string]any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUnauthorizedDestinations(t *testing.T) {
	r := actionRegistry(t)
	call := allowCall("+55 11 3333-4444", "pedido.novo")
	message := `{"numero":"+55 11 3333-4445","texto":"oi"}`
	refused(t, r, call, "enviar_mensagem", message, "não autorizado")
	refused(t, r, call, "enviar_mensagem", `{"numero":"equipe","texto":"oi"}`, "não autorizado")
	refused(t, r, call, "disparar_evento", `{"nome":"outro.evento"}`, "não autorizado")
	for _, name := range []string{"Pedido.Novo", "pedido novo", "pedido/novo"} {
		refused(t, r, call, "disparar_evento", `{"nome":"`+name+`"}`, "inválido")
	}

	// Sem as funções de autorização, tudo é recusado.
	refused(t, r, Call{}, "enviar_mensagem", `{"numero":"+55 11 3333-4444","texto":"oi"}`, "não autorizado")
	refused(t, r, Call{}, "disparar_evento", `{"nome":"pedido.novo"}`, "não autorizado")
}

// Os eventos do serviço são recusados mesmo escritos nas orientações.
func TestReservedEvents(t *testing.T) {
	r := actionRegistry(t)
	for _, name := range []string{"handoff.created", "lead.created", "session.disconnected"} {
		refused(t, r, allowCall("", name), "disparar_evento", `{"nome":"`+name+`"}`, "reservado")
	}
}

func TestAcceptedActions(t *testing.T) {
	r := actionRegistry(t)
	call := allowCall("+55 (11) 3333-4444", "pedido.novo")
	for _, tc := range []struct {
		tool, args string
		want       domain.Action
	}{
		{"enviar_mensagem", `{"numero":"+55 11 3333-4444","texto":" aviso "}`,
			domain.Action{Type: domain.ActionSendMessage, To: "551133334444", Text: "aviso"}},
		{"disparar_evento", `{"nome":"pedido.novo","dados":{"itens":[1,"dois"]}}`,
			domain.Action{Type: domain.ActionEvent, Name: "pedido.novo", Data: map[string]any{"itens": []any{1.0, "dois"}}}},
		{"disparar_evento", `{"nome":"pedido.novo"}`,
			domain.Action{Type: domain.ActionEvent, Name: "pedido.novo"}},
		{"registrar_interesse", `{"tipo":"visita","nome":"Ana","dados":{"quando":"maio"}}`,
			domain.Action{Type: domain.ActionLead, Name: "visita", Text: "Ana", Data: map[string]any{"quando": "maio"}}},
		{"registrar_interesse", `{"tipo":"visita"}`,
			domain.Action{Type: domain.ActionLead, Name: "visita"}},
	} {
		res, record := r.Execute(context.Background(), call, tc.tool, tc.args)
		tc.want.Status = domain.ActionPending
		if !res.OK || !record.OK || res.End != nil || res.Action == nil || !reflect.DeepEqual(*res.Action, tc.want) {
			t.Errorf("%s: res = %+v, action = %+v", tc.tool, res, res.Action)
		}
		if !strings.Contains(res.Text, "ao final da rodada") {
			t.Errorf("%s: texto = %q", tc.tool, res.Text)
		}
	}
}

func TestEndOfRound(t *testing.T) {
	r := actionRegistry(t)
	for _, tc := range []struct {
		tool, args string
		want       End
	}{
		{"chamar_humano", `{"motivo":"pediu","resumo":"quer falar","mensagem_cliente":"um momento"}`,
			End{Kind: domain.DecisionHandoff, Reason: "pediu", Summary: "quer falar", Reply: "um momento"}},
		{"chamar_humano", `{"motivo":"pediu","resumo":"quer falar"}`,
			End{Kind: domain.DecisionHandoff, Reason: "pediu", Summary: "quer falar"}},
		{"encerrar_sem_resposta", `{"motivo":"só agradeceu"}`,
			End{Kind: domain.DecisionIgnore, Reason: "só agradeceu"}},
	} {
		res, _ := r.Execute(context.Background(), Call{}, tc.tool, tc.args)
		if !res.OK || res.Action != nil || res.End == nil || *res.End != tc.want {
			t.Errorf("%s: res = %+v, end = %+v", tc.tool, res, res.End)
		}
	}

	refused(t, r, Call{}, "chamar_humano", `{"motivo":"pediu"}`, "resumo")
	refused(t, r, Call{}, "chamar_humano", `{"motivo":" ","resumo":"x"}`, "motivo")
	refused(t, r, Call{}, "encerrar_sem_resposta", `{}`, "motivo")
}

func TestTextLimits(t *testing.T) {
	r := actionRegistry(t)
	call := allowCall("+55 11 3333-4444", "pedido.novo")
	valid := map[string]map[string]any{
		"enviar_mensagem":       {"numero": "+55 11 3333-4444", "texto": "oi"},
		"disparar_evento":       {"nome": "pedido.novo"},
		"registrar_interesse":   {"tipo": "visita", "nome": "Ana"},
		"chamar_humano":         {"motivo": "m", "resumo": "r", "mensagem_cliente": "c"},
		"encerrar_sem_resposta": {"motivo": "m"},
	}
	limits := map[string]map[string]int{
		"enviar_mensagem":       {"numero": maxPhoneChars, "texto": testMaxText},
		"disparar_evento":       {"nome": maxEventNameChars},
		"registrar_interesse":   {"tipo": maxKindChars, "nome": maxPersonNameChars},
		"chamar_humano":         {"motivo": maxReasonChars, "resumo": maxSummaryChars, "mensagem_cliente": testMaxText},
		"encerrar_sem_resposta": {"motivo": maxReasonChars},
	}
	for tool, fields := range limits {
		for field, maxChars := range fields {
			args := map[string]any{}
			for k, v := range valid[tool] {
				args[k] = v
			}
			args[field] = strings.Repeat("ã", maxChars+1)
			refused(t, r, call, tool, jsonArgs(t, args), "máximo")
		}
	}

	// O limite conta caracteres, não bytes.
	res, _ := r.Execute(context.Background(), call, "enviar_mensagem",
		jsonArgs(t, map[string]any{"numero": "+55 11 3333-4444", "texto": strings.Repeat("ã", testMaxText)}))
	if !res.OK {
		t.Errorf("texto no limite recusado: %s", res.Text)
	}
}

func TestDataLimit(t *testing.T) {
	r := actionRegistry(t)
	call := allowCall("", "pedido.novo")
	overhead := len(`{"a":""}`)
	for tool, field := range map[string][2]string{
		"disparar_evento":     {"nome", "pedido.novo"},
		"registrar_interesse": {"tipo", "visita"},
	} {
		args := func(size int) string {
			return jsonArgs(t, map[string]any{field[0]: field[1], "dados": map[string]any{"a": strings.Repeat("x", size-overhead)}})
		}
		if res, _ := r.Execute(context.Background(), call, tool, args(maxDataBytes)); !res.OK {
			t.Errorf("%s: dados no limite recusados: %s", tool, res.Text)
		}
		refused(t, r, call, tool, args(maxDataBytes+1), "8 KB")
		refused(t, r, call, tool, `{"`+field[0]+`":"`+field[1]+`","dados":"texto"}`, "um objeto")
	}
}

func TestDefaultRegistry(t *testing.T) {
	tenant, err := config.LoadTenant(filepath.Join("..", "..", "configs", "divercity.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewDefaultRegistry(tenant)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range r.Tools() {
		names = append(names, tool.Name)
		if tool.Description == "" {
			t.Errorf("%s sem descrição", tool.Name)
		}
		data, err := json.Marshal(tool.Parameters)
		if err != nil {
			t.Fatalf("%s: %v", tool.Name, err)
		}
		var schema struct {
			Type                 string                    `json:"type"`
			Properties           map[string]map[string]any `json:"properties"`
			Required             []string                  `json:"required"`
			AdditionalProperties *bool                     `json:"additionalProperties"`
		}
		if err := json.Unmarshal(data, &schema); err != nil || schema.Type != "object" || schema.Properties == nil ||
			schema.AdditionalProperties == nil || *schema.AdditionalProperties {
			t.Errorf("%s: schema = %s", tool.Name, data)
		}
		for _, name := range schema.Required {
			if schema.Properties[name] == nil {
				t.Errorf("%s: obrigatório sem definição: %s", tool.Name, name)
			}
		}
	}
	want := []string{
		"consultar_precos", "consultar_horarios", "consultar_info",
		"enviar_mensagem", "disparar_evento", "registrar_interesse", "chamar_humano", "encerrar_sem_resposta",
	}
	if !slices.Equal(names, want) {
		t.Errorf("ferramentas = %v", names)
	}

	for _, action := range want[3:] {
		clash := *tenant
		clash.Sources = append(slices.Clone(tenant.Sources), config.Source{
			Name: action, Type: config.SourceMock, Response: "x",
		})
		if _, err := NewDefaultRegistry(&clash); err == nil || !strings.Contains(err.Error(), "repetido") {
			t.Errorf("fonte chamada %s: %v", action, err)
		}
	}
	clash := *tenant
	clash.Sources = append(slices.Clone(tenant.Sources), tenant.Sources[0])
	if _, err := NewDefaultRegistry(&clash); err == nil || !strings.Contains(err.Error(), "repetido") {
		t.Errorf("fonte repetida: %v", err)
	}
}
