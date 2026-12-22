package brain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"wpp-go/internal/brain/prompt"
	"wpp-go/internal/config"
	"wpp-go/internal/domain"
	"wpp-go/internal/llm"
	"wpp-go/internal/tools"
)

const (
	teamPhone  = "551133334444"
	mockNotice = "(dados de exemplo)"
	brainText  = "Atenda bem. Avise a equipe em +55 11 3333-4444 e dispare `pedido.novo`."
)

// step é uma volta do modelo falso.
type step func(ctx context.Context, req llm.Request) (llm.Response, error)

// fakeLLM segue um roteiro e guarda o que recebeu.
type fakeLLM struct {
	t        *testing.T
	steps    []step
	requests []llm.Request
}

func (f *fakeLLM) Chat(ctx context.Context, req llm.Request) (llm.Response, error) {
	f.requests = append(f.requests, req)
	if len(f.steps) == 0 {
		f.t.Error("chamada ao modelo além do roteiro")
		return llm.Response{}, errors.New("roteiro acabou")
	}
	next := f.steps[0]
	f.steps = f.steps[1:]
	return next(ctx, req)
}

func respond(message llm.Message) step {
	return func(context.Context, llm.Request) (llm.Response, error) {
		message.Role = llm.RoleAssistant
		cost := 0.5
		return llm.Response{
			Message: message,
			Usage:   domain.Usage{Model: "falso", InputTokens: 10, CachedInputTokens: 4, OutputTokens: 2, CostUSD: &cost},
		}, nil
	}
}

func say(text string) step { return respond(llm.Message{Content: text}) }

// request é um pedido de ferramenta.
type request struct{ name, args string }

func use(requests ...request) step {
	message := llm.Message{ReasoningContent: "pensando"}
	for i, r := range requests {
		message.ToolCalls = append(message.ToolCalls, llm.ToolCall{
			ID: fmt.Sprintf("c%d-%s", i, r.name), Type: "function",
			Function: llm.FunctionCall{Name: r.name, Arguments: r.args},
		})
	}
	return respond(message)
}

var (
	send      = request{"enviar_mensagem", `{"numero":"+55 11 3333-4444","texto":"URGENTE"}`}
	event     = request{"disparar_evento", `{"nome":"pedido.novo"}`}
	human     = request{"chamar_humano", `{"motivo":"pediu","resumo":"quer falar","mensagem_cliente":"um momento"}`}
	noReply   = request{"encerrar_sem_resposta", `{"motivo":"só agradeceu"}`}
	stock     = request{"consultar_estoque", `{"consulta":"cadeira"}`}
	mockStock = request{"consultar_exemplo", `{}`}
)

type harness struct {
	agent     *LLMAgent
	llm       *fakeLLM
	brainPath string
	tenant    *config.Tenant
}

func newHarness(t *testing.T, steps ...step) *harness {
	t.Helper()
	dir := t.TempDir()
	brainPath := filepath.Join(dir, "brain.md")
	base := filepath.Join(dir, "base.md")
	for path, text := range map[string]string{
		brainPath: brainText,
		base:      "## Cadeira\n\nHá 17 cadeiras no estoque.",
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tenant := &config.Tenant{
		ID: "loja", Name: "Loja Exemplo", Location: time.UTC,
		MaxReplyChars: 60, HistoryLimit: 10,
		Messages: config.Messages{Handoff: handoffMessage, MockNotice: mockNotice},
		Sources: []config.Source{
			{Name: "consultar_estoque", Description: "estoque", Type: config.SourceFile, File: base,
				Params: []config.Param{{Name: config.QueryParam, Description: "busca", Required: true}}},
			{Name: "consultar_exemplo", Description: "exemplo", Type: config.SourceMock, Response: "valor 9"},
		},
	}
	registry, err := tools.NewDefaultRegistry(tenant)
	if err != nil {
		t.Fatal(err)
	}
	loader, err := prompt.New(brainPath)
	if err != nil {
		t.Fatal(err)
	}
	model := &fakeLLM{t: t, steps: steps}
	agent, err := NewAgent(AgentOptions{Tenant: tenant, LLM: model, Registry: registry, Prompt: loader, Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return &harness{agent: agent, llm: model, brainPath: brainPath, tenant: tenant}
}

func (h *harness) decide(history ...domain.Message) domain.Decision {
	return h.agent.Decide(context.Background(), message("m1", "oi"), domain.Conversation{ID: 7}, history)
}

// toolResults são as mensagens tool do último pedido ao modelo.
func (h *harness) toolResults(t *testing.T) (results []struct {
	ID, Content string
	OK, Mock    bool
}) {
	t.Helper()
	for _, m := range h.llm.requests[len(h.llm.requests)-1].Messages {
		if m.Role != llm.RoleTool {
			continue
		}
		var body struct {
			OK      bool   `json:"ok"`
			Mock    bool   `json:"mock"`
			Content string `json:"conteudo"`
		}
		if err := json.Unmarshal([]byte(m.Content), &body); err != nil {
			t.Fatalf("resultado não é JSON: %q", m.Content)
		}
		results = append(results, struct {
			ID, Content string
			OK, Mock    bool
		}{m.ToolCallID, body.Content, body.OK, body.Mock})
	}
	return results
}

func actionTypes(d domain.Decision) (types []domain.ActionType) {
	for _, a := range d.Actions {
		types = append(types, a.Type)
	}
	return types
}

func TestNewAgentRequiresDependencies(t *testing.T) {
	if _, err := NewAgent(AgentOptions{Timeout: time.Second}); err == nil {
		t.Error("sem dependências: esperava erro")
	}
	h := newHarness(t)
	if _, err := NewAgent(AgentOptions{Tenant: h.tenant, LLM: h.llm, Registry: h.agent.registry, Prompt: h.agent.prompt}); err == nil {
		t.Error("sem tempo limite: esperava erro")
	}
}

func TestOpenQuestionUsesSource(t *testing.T) {
	h := newHarness(t, use(stock))
	h.llm.steps = append(h.llm.steps, func(ctx context.Context, req llm.Request) (llm.Response, error) {
		// A resposta é montada com o que a fonte devolveu.
		result := req.Messages[len(req.Messages)-1].Content
		_, found, _ := strings.Cut(result, "Há ")
		amount, _, _ := strings.Cut(found, " ")
		return say("Temos "+amount+" cadeiras.")(ctx, req)
	})
	d := h.decide()

	if d.Kind != domain.DecisionReply || d.Source != domain.SourceAgent || d.ReasonCode != domain.ReasonAgentReply ||
		d.Reply != "Temos 17 cadeiras." || d.Mock || d.ConversationID != 7 {
		t.Errorf("decisão = %+v", d)
	}
	if len(d.ToolCalls) != 1 || !d.ToolCalls[0].OK || d.ToolCalls[0].Name != stock.name {
		t.Errorf("ferramentas = %+v", d.ToolCalls)
	}
	u := d.Usage
	if u.Model != "falso" || u.InputTokens != 20 || u.CachedInputTokens != 8 || u.OutputTokens != 4 || u.CostUSD == nil || *u.CostUSD != 1 {
		t.Errorf("consumo = %+v", u)
	}
	messages := h.llm.requests[1].Messages
	assistant := messages[len(messages)-2]
	if assistant.Role != llm.RoleAssistant || assistant.ReasoningContent != "pensando" || len(assistant.ToolCalls) != 1 {
		t.Errorf("mensagem do assistente = %+v", assistant)
	}
	if r := h.toolResults(t); len(r) != 1 || r[0].ID != assistant.ToolCalls[0].ID || !r[0].OK || r[0].Mock {
		t.Errorf("resultados = %+v", r)
	}
	if len(h.llm.requests[0].Tools) != len(h.agent.registry.Tools()) {
		t.Error("as ferramentas não foram oferecidas ao modelo")
	}
}

func TestUnknownCost(t *testing.T) {
	h := newHarness(t,
		use(stock),
		func(context.Context, llm.Request) (llm.Response, error) {
			return llm.Response{Message: llm.Message{Content: "ok"}, Usage: domain.Usage{InputTokens: 1}}, nil
		})
	if u := h.decide().Usage; u.CostUSD != nil || u.InputTokens != 11 || u.Model != "falso" {
		t.Errorf("consumo = %+v", u)
	}
}

func TestReplySendAndEventInSameRound(t *testing.T) {
	h := newHarness(t, use(send, event), say("Já avisei."))
	d := h.decide()

	want := []domain.Action{
		{Type: domain.ActionSendMessage, To: teamPhone, Text: "URGENTE", Status: domain.ActionPending},
		{Type: domain.ActionEvent, Name: "pedido.novo", Status: domain.ActionPending},
	}
	if d.Kind != domain.DecisionReply || d.Reply != "Já avisei." || !reflect.DeepEqual(d.Actions, want) {
		t.Errorf("decisão = %+v", d)
	}
}

func TestBrainTextReachesModelAndReloads(t *testing.T) {
	h := newHarness(t)
	system := func(i int) string { return h.llm.requests[i].Messages[0].Content }

	// A edição no meio da rodada não muda o prompt nem as autorizações dela.
	h.llm.steps = []step{
		func(ctx context.Context, req llm.Request) (llm.Response, error) {
			if err := os.WriteFile(h.brainPath, []byte("Agora responda em versos."), 0o600); err != nil {
				t.Fatal(err)
			}
			return use(send, event)(ctx, req)
		},
		say("um"),
		use(send, event),
		say("dois"),
	}
	first := h.decide()
	if !strings.Contains(system(0), brainText) || !strings.Contains(system(0), "Loja Exemplo") ||
		system(1) != system(0) || len(first.Actions) != 2 {
		t.Errorf("primeira rodada: ações = %+v, prompt =\n%s", first.Actions, system(1))
	}

	second := h.decide()
	if !strings.Contains(system(2), "em versos") || strings.Contains(system(2), brainText) || len(second.Actions) != 0 {
		t.Errorf("segunda rodada: ações = %+v, prompt =\n%s", second.Actions, system(2))
	}
}

func TestPhoneAbsentFromBrain(t *testing.T) {
	h := newHarness(t,
		use(request{"enviar_mensagem", `{"numero":"+55 21 98888-7777","texto":"oi"}`}),
		say("Não posso escrever para esse número."))
	d := h.decide()
	if len(d.Actions) != 0 || d.Kind != domain.DecisionReply {
		t.Errorf("decisão = %+v", d)
	}
	if r := h.toolResults(t); len(r) != 1 || r[0].OK {
		t.Errorf("resultados = %+v", r)
	}
}

func TestMessagesFromHistory(t *testing.T) {
	h := newHarness(t, say("certo"))
	h.agent.Decide(context.Background(),
		domain.IncomingMessage{MediaType: domain.MediaAudio}, domain.Conversation{},
		[]domain.Message{
			{Author: domain.AuthorCustomer, Text: "bom dia"},
			{Author: domain.AuthorBot, Text: "olá"},
			{Author: domain.AuthorBot, Text: "não chegou", Status: domain.MessageFailed},
			{Author: domain.AuthorCustomer, MediaType: domain.MediaImage},
			{Author: domain.AuthorHuman, Text: "sou da equipe"},
		})

	var got []string
	for _, m := range h.llm.requests[0].Messages[1:] {
		got = append(got, string(m.Role)+": "+m.Content)
	}
	want := []string{
		"user: bom dia",
		"assistant: olá",
		"user: [mensagem sem texto: image]",
		"assistant: sou da equipe",
		"user: [mensagem sem texto: audio]",
	}
	if !slices.Equal(got, want) || h.llm.requests[0].Messages[0].Role != llm.RoleSystem {
		t.Errorf("mensagens = %q", got)
	}
}

// A mensagem atual, já gravada, chega ao modelo uma vez só.
func TestCurrentMessageNotDuplicated(t *testing.T) {
	h := newHarness(t, say("um"), say("dois"))
	b := newBrain(t, newStore(), h.agent)
	handle(t, b, message("m1", "primeira"))
	handle(t, b, message("m2", "segunda"))

	var got []string
	for _, m := range h.llm.requests[1].Messages[1:] {
		got = append(got, m.Content)
	}
	if !slices.Equal(got, []string{"primeira", "segunda"}) {
		t.Errorf("mensagens = %q", got)
	}
}

func TestToolLimit(t *testing.T) {
	five := use(send, stock, stock, stock, stock)

	h := newHarness(t, five, say("pronto"))
	if d := h.decide(); d.Kind != domain.DecisionReply || len(d.ToolCalls) != maxToolCalls {
		t.Errorf("cinco chamadas: %+v", d)
	}

	for name, steps := range map[string][]step{
		"em outra volta": {five, use(event)},
		"na mesma volta": {use(send, stock, stock, stock, stock, event)},
	} {
		d := newHarness(t, steps...).decide()
		if d.Kind != domain.DecisionHandoff || d.Source != domain.SourceSystem || d.ReasonCode != domain.ReasonToolLimit ||
			d.Reply != handoffMessage || len(d.ToolCalls) != maxToolCalls ||
			!slices.Equal(actionTypes(d), []domain.ActionType{domain.ActionSendMessage}) {
			t.Errorf("%s: decisão = %+v", name, d)
		}
	}

	// O humano pedido antes do limite mantém o motivo e a mensagem dele.
	d := newHarness(t, use(human, stock, stock, stock, stock, stock)).decide()
	if d.ReasonCode != domain.ReasonAgentHandoff || d.Reply != "um momento" || len(d.ToolCalls) != maxToolCalls {
		t.Errorf("humano e limite: %+v", d)
	}
}

func TestFailures(t *testing.T) {
	timeout := func(ctx context.Context, _ llm.Request) (llm.Response, error) {
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}
	broken := func(context.Context, llm.Request) (llm.Response, error) {
		return llm.Response{}, errors.New("provedor fora")
	}
	for name, tt := range map[string]struct {
		last step
		code domain.ReasonCode
	}{
		"tempo esgotado": {timeout, domain.ReasonTimeout},
		"erro do modelo": {broken, domain.ReasonLLMError},
		"resposta vazia": {say(" \n"), domain.ReasonEmptyResponse},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, use(event, mockStock), tt.last)
			if tt.code == domain.ReasonTimeout { // só este caso corre contra o relógio
				h.agent.timeout = 50 * time.Millisecond
			}
			d := h.decide()
			if d.Kind != domain.DecisionHandoff || d.ReasonCode != tt.code || d.Reply != handoffMessage {
				t.Errorf("decisão = %+v", d)
			}
			if len(d.Actions) != 1 || len(d.ToolCalls) != 2 || !d.Mock || d.Latency <= 0 || d.Usage.InputTokens == 0 {
				t.Errorf("o que foi apurado se perdeu: %+v", d)
			}
		})
	}
}

func TestCallHumanWithOtherAction(t *testing.T) {
	for name, tt := range map[string]struct {
		requests []request
		reply    string
	}{
		"com mensagem": {[]request{human, event}, "um momento"},
		"sem mensagem": {[]request{{human.name, `{"motivo":"pediu","resumo":"quer falar"}`}, event}, handoffMessage},
		// Chamar um humano vence não responder.
		"com encerrar": {[]request{noReply, human, event}, "um momento"},
	} {
		h := newHarness(t, use(tt.requests...))
		d := h.decide()
		if d.Kind != domain.DecisionHandoff || d.Source != domain.SourceAgent || d.ReasonCode != domain.ReasonAgentHandoff ||
			d.Reason != "pediu" || d.Summary != "quer falar" || d.Reply != tt.reply ||
			!slices.Equal(actionTypes(d), []domain.ActionType{domain.ActionEvent}) || len(h.llm.requests) != 1 {
			t.Errorf("%s: decisão = %+v", name, d)
		}
	}
}

func TestEndWithoutReply(t *testing.T) {
	h := newHarness(t, use(noReply, event))
	d := h.decide()
	if d.Kind != domain.DecisionIgnore || d.Source != domain.SourceAgent || d.ReasonCode != domain.ReasonAgentNoReply ||
		d.Reason != "só agradeceu" || d.Reply != "" || len(d.Actions) != 1 || len(h.llm.requests) != 1 {
		t.Errorf("decisão = %+v", d)
	}
}

func TestInvalidArguments(t *testing.T) {
	bad := request{"disparar_evento", `{"nome":`}
	h := newHarness(t, use(bad, request{"nao_existe", `{}`}), say("desculpe"))
	d := h.decide()
	if d.Kind != domain.DecisionReply || len(d.Actions) != 0 || len(d.ToolCalls) != 2 || d.ToolCalls[0].Error == "" {
		t.Errorf("decisão = %+v", d)
	}
	for _, r := range h.toolResults(t) {
		if r.OK || r.Content == "" {
			t.Errorf("resultado = %+v", r)
		}
	}

	// Chamada inválida também conta no limite.
	d = newHarness(t, use(bad, bad, bad), use(bad, bad, bad)).decide()
	if d.ReasonCode != domain.ReasonToolLimit {
		t.Errorf("limite: %+v", d)
	}
}

func TestLongText(t *testing.T) {
	exact := strings.Repeat("á", 60) // 120 bytes
	if d := newHarness(t, say(exact)).decide(); d.Kind != domain.DecisionReply || d.Reply != exact {
		t.Errorf("no limite: %+v", d)
	}

	long := exact + "á"
	d := newHarness(t, use(event), say(long)).decide()
	if d.Kind != domain.DecisionHandoff || d.ReasonCode != domain.ReasonReplyTooLong ||
		d.Reply != handoffMessage || d.BlockedReply != long || len(d.Actions) != 1 {
		t.Errorf("resposta longa: %+v", d)
	}

	h := newHarness(t,
		use(
			request{send.name, `{"numero":"+55 11 3333-4444","texto":"` + long + `"}`},
			request{human.name, `{"motivo":"m","resumo":"r","mensagem_cliente":"` + long + `"}`},
		),
		say("ok"))
	d = h.decide()
	if d.Kind != domain.DecisionReply || len(d.Actions) != 0 {
		t.Errorf("textos longos nas ferramentas: %+v", d)
	}
}

func TestMockNotice(t *testing.T) {
	for name, tt := range map[string]struct {
		last step
		want string
	}{
		"resposta":             {say("São 9."), "São 9.\n\n" + mockNotice},
		"aviso já copiado":     {say("São 9. " + mockNotice), "São 9. " + mockNotice},
		"mensagem ao cliente":  {use(human), "um momento\n\n" + mockNotice},
		"texto fixo sem aviso": {say(""), handoffMessage},
	} {
		d := newHarness(t, use(mockStock), tt.last).decide()
		if !d.Mock || d.Reply != tt.want {
			t.Errorf("%s: mock = %t, resposta = %q", name, d.Mock, d.Reply)
		}
	}
}

func TestTakenOverDuringAgent(t *testing.T) {
	long := strings.Repeat("a", 61)
	for name, tt := range map[string]struct {
		steps   []step
		blocked string
	}{
		"resposta":       {[]step{use(send, event), say("tarde demais")}, "tarde demais"},
		"sem resposta":   {[]step{use(send, event, noReply)}, ""},
		"resposta longa": {[]step{use(send, event), say(long)}, long},
	} {
		store := newStore()
		h := newHarness(t, tt.steps...)
		first := h.llm.steps[0]
		h.llm.steps[0] = func(ctx context.Context, req llm.Request) (llm.Response, error) {
			store.state = domain.StateHuman
			return first(ctx, req)
		}
		d := handle(t, newBrain(t, store, h.agent), message("m1", "oi"))
		if d.Kind != domain.DecisionIgnore || d.ReasonCode != domain.ReasonTakenOverAsync ||
			d.Reply != "" || d.BlockedReply != tt.blocked || len(d.Actions) != 2 {
			t.Errorf("%s: decisão = %+v", name, d)
		}
		for _, a := range d.Actions {
			if a.Status != domain.ActionSuppressed {
				t.Errorf("%s: ação %s ficou %s", name, a.Type, a.Status)
			}
		}
	}
}
