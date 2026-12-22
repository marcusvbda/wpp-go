package brain

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"wpp-go/internal/brain/prompt"
	"wpp-go/internal/config"
	"wpp-go/internal/domain"
	"wpp-go/internal/llm"
	"wpp-go/internal/tools"
)

// maxToolCalls é o máximo de chamadas de ferramenta por mensagem. Pedir mais
// uma passa a conversa para um humano.
const maxToolCalls = 5

// AgentOptions são as dependências do agente. Todas são obrigatórias, menos Now.
type AgentOptions struct {
	Tenant   *config.Tenant
	LLM      llm.Client
	Registry *tools.Registry
	Prompt   *prompt.Loader
	// Timeout é o tempo total de uma rodada (AGENT_TIMEOUT).
	Timeout time.Duration
	// Now é o relógio do prompt e da latência; o padrão é time.Now.
	Now func() time.Time
	// Thinking, se definido, é chamado quando o modelo começa a pensar numa
	// mensagem real; a função devolvida é chamada quando ele termina.
	Thinking func(ctx context.Context, chatID string) (stop func())
}

// LLMAgent é o Agent que segue o brain.md com um modelo que chama ferramentas.
// É seguro para uso concorrente se o cliente do modelo for.
//
// Ele só confere o que é técnico: limites de ferramentas, de tempo e de tamanho
// dos textos. O que responder, prometer ou fazer está no brain.md.
type LLMAgent struct {
	tenant   *config.Tenant
	llm      llm.Client
	registry *tools.Registry
	offered  []llm.Tool
	prompt   *prompt.Loader
	timeout  time.Duration
	now      func() time.Time
	thinking func(ctx context.Context, chatID string) (stop func())
}

var _ Agent = (*LLMAgent)(nil)

// NewAgent monta o agente de um cliente.
func NewAgent(opts AgentOptions) (*LLMAgent, error) {
	if opts.Tenant == nil || opts.LLM == nil || opts.Registry == nil || opts.Prompt == nil {
		return nil, errors.New("agente sem tenant, modelo, ferramentas ou brain.md")
	}
	if opts.Timeout <= 0 {
		return nil, errors.New("agente sem tempo limite")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	registered := opts.Registry.Tools()
	offered := make([]llm.Tool, len(registered))
	for i, t := range registered {
		offered[i] = llm.Tool{Name: t.Name, Description: t.Description, Parameters: t.Parameters}
	}
	return &LLMAgent{
		tenant:   opts.Tenant,
		llm:      opts.LLM,
		registry: opts.Registry,
		offered:  offered,
		prompt:   opts.Prompt,
		timeout:  opts.Timeout,
		now:      opts.Now,
		thinking: opts.Thinking,
	}, nil
}

// round é o que uma rodada apurou até agora. Vai na decisão mesmo quando ela
// termina em falha.
type round struct {
	calls   []domain.ToolCall
	actions []domain.Action
	mock    bool
	usage   domain.Usage
	// unpriced indica que alguma volta não informou o custo.
	unpriced bool
	// end é o fim pedido por uma ferramenta.
	end *tools.End
}

// addUsage soma o consumo de uma volta. Uma volta sem custo deixa o total
// desconhecido.
func (r *round) addUsage(u domain.Usage) {
	r.usage.Model = cmp.Or(u.Model, r.usage.Model)
	r.usage.InputTokens += u.InputTokens
	r.usage.CachedInputTokens += u.CachedInputTokens
	r.usage.OutputTokens += u.OutputTokens

	r.unpriced = r.unpriced || u.CostUSD == nil
	if r.unpriced {
		r.usage.CostUSD = nil
		return
	}
	total := *u.CostUSD
	if r.usage.CostUSD != nil {
		total += *r.usage.CostUSD
	}
	r.usage.CostUSD = &total
}

// Decide roda o laço de ferramentas até o modelo responder, uma ferramenta
// encerrar a rodada ou um limite ser atingido.
func (a *LLMAgent) Decide(ctx context.Context, msg domain.IncomingMessage, conversation domain.Conversation, history []domain.Message) domain.Decision {
	start := a.now()
	// Só chega aqui o que passou pelos filtros. O simulador não mostra nada.
	if a.thinking != nil && msg.Channel != domain.ChannelSimulator {
		defer a.thinking(ctx, msg.ChatID)()
	}
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	var r round
	d := a.run(ctx, &r, msg, conversation, history)
	d.ConversationID = conversation.ID
	d.ToolCalls, d.Actions, d.Usage, d.Mock = r.calls, r.actions, r.usage, r.mock
	d.Latency = a.now().Sub(start)
	return d
}

func (a *LLMAgent) run(ctx context.Context, r *round, msg domain.IncomingMessage, conversation domain.Conversation, history []domain.Message) domain.Decision {
	// A mesma versão do brain.md vale a rodada inteira, no prompt e nas
	// autorizações.
	version := a.prompt.Current()
	phone := cmp.Or(msg.From, conversation.Phone)
	call := tools.Call{
		TenantID:       msg.TenantID,
		ConversationID: conversation.ID,
		Phone:          phone,
		Channel:        msg.Channel,
		Now:            a.now(),
		AllowedPhone:   version.AllowsPhone,
		AllowedEvent:   version.AllowsEvent,
	}
	messages := conversationMessages(version.Build(prompt.Context{
		Company:   a.tenant.Name,
		Now:       call.Now,
		Location:  a.tenant.Location,
		Name:      msg.Name,
		Phone:     phone,
		Channel:   msg.Channel,
		MediaType: msg.MediaType,
	}), history, msg)

	for {
		if err := ctx.Err(); err != nil {
			return a.fail(ctx, conversation.ID, err)
		}
		res, err := a.llm.Chat(ctx, llm.Request{Messages: messages, Tools: a.offered})
		if err != nil {
			return a.fail(ctx, conversation.ID, err)
		}
		r.addUsage(res.Usage)
		if len(res.Message.ToolCalls) == 0 {
			return a.reply(res.Message.Content, r.mock)
		}

		// A mensagem volta inteira, com o raciocínio e os pedidos.
		messages = append(messages, res.Message)
		// Todos os pedidos são executados antes de encerrar, para uma ação
		// pedida junto com o fim da rodada não se perder.
		for _, requested := range res.Message.ToolCalls {
			if len(r.calls) == maxToolCalls {
				// Um humano já pedido vale mais que o limite: a mensagem dele à
				// pessoa não se perde.
				if r.end != nil && r.end.Kind == domain.DecisionHandoff {
					return a.finish(r)
				}
				return FailureHandoff(domain.ReasonToolLimit, a.tenant.Messages.Handoff)
			}
			messages = append(messages, a.execute(ctx, r, call, requested))
		}
		if r.end != nil {
			return a.finish(r)
		}
	}
}

// execute roda uma ferramenta, anota o resultado na rodada e devolve a mensagem
// que o leva de volta ao modelo.
func (a *LLMAgent) execute(ctx context.Context, r *round, call tools.Call, requested llm.ToolCall) llm.Message {
	res, record := a.registry.Execute(ctx, call, requested.Function.Name, requested.Function.Arguments)
	r.calls = append(r.calls, record)
	r.mock = r.mock || res.Mock
	if res.Action != nil {
		r.actions = append(r.actions, *res.Action)
	}
	// Vale o primeiro fim pedido, mas chamar um humano vence não responder.
	if res.End != nil && (r.end == nil || res.End.Kind == domain.DecisionHandoff && r.end.Kind != domain.DecisionHandoff) {
		r.end = res.End
	}
	return llm.Message{Role: llm.RoleTool, ToolCallID: requested.ID, Content: toolContent(res)}
}

// toolContent é o resultado de uma ferramenta como o modelo o lê.
func toolContent(res tools.Result) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	// Só há um texto e dois booleanos: a conversão não falha.
	_ = enc.Encode(struct {
		OK      bool   `json:"ok"`
		Mock    bool   `json:"mock"`
		Content string `json:"conteudo"`
	}{res.OK, res.Mock, res.Text})
	return strings.TrimSpace(buf.String())
}

// conversationMessages monta o prompt, o histórico e a mensagem atual.
func conversationMessages(system string, history []domain.Message, msg domain.IncomingMessage) []llm.Message {
	messages := []llm.Message{{Role: llm.RoleSystem, Content: system}}
	for _, m := range history {
		// O que não chegou à pessoa não faz parte da conversa.
		if m.Status == domain.MessageFailed {
			continue
		}
		role := llm.RoleAssistant
		if m.Author == domain.AuthorCustomer {
			role = llm.RoleUser
		}
		messages = append(messages, llm.Message{Role: role, Content: messageContent(m.Text, m.MediaType)})
	}
	return append(messages, llm.Message{Role: llm.RoleUser, Content: messageContent(msg.Text, msg.MediaType)})
}

// messageContent é o texto da mensagem ou, numa mídia sem texto, uma marca com o
// tipo.
func messageContent(text string, media domain.MediaType) string {
	if strings.TrimSpace(text) == "" && media != domain.MediaNone {
		return "[mensagem sem texto: " + string(media) + "]"
	}
	return text
}

// reply é a decisão para o texto final do modelo.
func (a *LLMAgent) reply(content string, mock bool) domain.Decision {
	text := strings.TrimSpace(content)
	if text == "" {
		return FailureHandoff(domain.ReasonEmptyResponse, a.tenant.Messages.Handoff)
	}
	if utf8.RuneCountInString(text) > a.tenant.MaxReplyChars {
		return domain.Decision{
			Kind:         domain.DecisionHandoff,
			Source:       domain.SourceAgent,
			ReasonCode:   domain.ReasonReplyTooLong,
			Reason:       "a resposta do agente passou do tamanho máximo",
			Reply:        a.tenant.Messages.Handoff,
			BlockedReply: text,
		}
	}
	if mock {
		text = a.withMockNotice(text)
	}
	return domain.Decision{
		Kind:       domain.DecisionReply,
		Source:     domain.SourceAgent,
		ReasonCode: domain.ReasonAgentReply,
		Reason:     "o agente respondeu",
		Reply:      text,
	}
}

// finish é a decisão para o fim pedido por uma ferramenta, que já conferiu o
// tamanho dos textos.
func (a *LLMAgent) finish(r *round) domain.Decision {
	d := domain.Decision{
		Kind:       r.end.Kind,
		Source:     domain.SourceAgent,
		ReasonCode: domain.ReasonAgentNoReply,
		Reason:     r.end.Reason,
	}
	if d.Kind != domain.DecisionHandoff {
		return d
	}
	d.ReasonCode = domain.ReasonAgentHandoff
	d.Summary = r.end.Summary
	switch {
	case r.end.Reply == "":
		d.Reply = a.tenant.Messages.Handoff // texto fixo, sem dado de fonte
	case r.mock:
		d.Reply = a.withMockNotice(r.end.Reply)
	default:
		d.Reply = r.end.Reply
	}
	return d
}

// withMockNotice avisa que a resposta usou dados de exemplo. O modelo pode já
// ter copiado o aviso de uma resposta anterior.
func (a *LLMAgent) withMockNotice(text string) string {
	notice := a.tenant.Messages.MockNotice
	if strings.HasSuffix(text, notice) {
		return text
	}
	return text + "\n\n" + notice
}

// fail é o handoff para uma rodada que o modelo não terminou.
func (a *LLMAgent) fail(ctx context.Context, conversationID int64, err error) domain.Decision {
	code := domain.ReasonLLMError
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		code = domain.ReasonTimeout
	}
	slog.Error("o agente não terminou a rodada", "conversa", conversationID, "motivo", code, "erro", err)
	return FailureHandoff(code, a.tenant.Messages.Handoff)
}
