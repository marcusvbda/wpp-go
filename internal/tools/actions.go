package tools

// Ferramentas de ação: como o agente age. Nenhuma executa nada; cada uma devolve
// uma domain.Action pendente ou o fim da rodada, para quem aplica a decisão. O
// quando e o como usar ficam nas orientações de cada cliente.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"wpp-go/internal/config"
	"wpp-go/internal/domain"
)

// Tamanhos máximos, em caracteres. O texto enviado a alguém segue o limite do
// tenant (max_caracteres_resposta).
const (
	maxPhoneChars      = 32
	maxEventNameChars  = 64
	maxKindChars       = 64
	maxPersonNameChars = 120
	maxReasonChars     = 500
	maxSummaryChars    = 2000
	// maxDataBytes é o máximo do objeto "dados", em JSON sem espaços.
	maxDataBytes = 8 << 10
)

var eventNamePattern = regexp.MustCompile(`^[a-z0-9._-]+$`)

// reservedEvents são emitidos só pelo próprio serviço.
var reservedEvents = []string{
	domain.EventHandoffCreated,
	domain.EventLeadCreated,
	domain.EventSessionDisconnected,
}

// NewDefaultRegistry junta as fontes do YAML do tenant e as ferramentas de ação.
// Uma fonte com o nome de uma ferramenta de ação é erro.
func NewDefaultRegistry(tenant *config.Tenant) (*Registry, error) {
	sources, err := SourceTools(tenant.Sources)
	if err != nil {
		return nil, err
	}
	return NewRegistry(append(sources, actionTools(tenant.MaxReplyChars)...)...)
}

// actionTools monta as ferramentas de ação. maxText é o tamanho máximo de um
// texto enviado a alguém.
func actionTools(maxText int) []Tool {
	text := func(description string) Schema { return Schema{Type: typeString, Description: description} }
	object := func(description string) Schema { return Schema{Type: typeObject, Description: description} }

	return []Tool{
		{
			Name: "enviar_mensagem",
			Description: "Pede o envio de uma mensagem a outro número, além da pessoa atendida. " +
				"O envio acontece ao final da rodada. Só são aceitos números escritos nas orientações. " +
				"Use como as orientações do prompt mandarem.",
			Parameters: ObjectSchema(map[string]Schema{
				"numero": text("Telefone de destino com o código do país, como está nas orientações."),
				"texto":  text(fmt.Sprintf("Texto da mensagem, com até %d caracteres.", maxText)),
			}, "numero", "texto"),
			Run: sendMessage(maxText),
		},
		{
			Name: "disparar_evento",
			Description: "Pede o disparo de um evento para um sistema externo, ao final da rodada. " +
				"Só são aceitos nomes escritos entre crases nas orientações. Use como as orientações do prompt mandarem.",
			Parameters: ObjectSchema(map[string]Schema{
				"nome":  text("Nome do evento, exatamente como está entre crases nas orientações, sem as crases."),
				"dados": object("Dados do evento, com até 8 KB."),
			}, "nome"),
			Run: fireEvent,
		},
		{
			Name: "registrar_interesse",
			Description: "Pede o registro de um interesse da pessoa atendida para retorno da equipe, " +
				"ao final da rodada. O telefone e a conversa são preenchidos pelo serviço. " +
				"Use como as orientações do prompt mandarem.",
			Parameters: ObjectSchema(map[string]Schema{
				"tipo":  text("Tipo de interesse, em poucas palavras."),
				"nome":  text("Nome da pessoa, se informado."),
				"dados": object("Detalhes do interesse, com até 8 KB."),
			}, "tipo"),
			Run: registerLead,
		},
		{
			Name: "chamar_humano",
			Description: "Encerra a rodada e passa a conversa para uma pessoa da equipe. " +
				"Use como as orientações do prompt mandarem.",
			Parameters: ObjectSchema(map[string]Schema{
				"motivo":           text("Por que a conversa precisa de uma pessoa."),
				"resumo":           text("Resumo para a equipe entender o caso sem reler a conversa."),
				"mensagem_cliente": text(fmt.Sprintf("Mensagem para a pessoa atendida, com até %d caracteres.", maxText)),
			}, "motivo", "resumo"),
			Run: callHuman(maxText),
		},
		{
			Name: "encerrar_sem_resposta",
			Description: "Encerra a rodada sem responder à pessoa atendida. " +
				"Use como as orientações do prompt mandarem.",
			Parameters: ObjectSchema(map[string]Schema{
				"motivo": text("Por que não há o que responder."),
			}, "motivo"),
			Run: endWithoutReply,
		},
	}
}

func sendMessage(maxText int) Func {
	return func(_ context.Context, call Call, args json.RawMessage) (Result, error) {
		var in struct {
			Numero string `json:"numero"`
			Texto  string `json:"texto"`
		}
		if err := decodeArgs(args, &in); err != nil {
			return Result{}, err
		}
		if err := errors.Join(limit("numero", &in.Numero, maxPhoneChars), limit("texto", &in.Texto, maxText)); err != nil {
			return Result{}, err
		}
		// O que é autorizado é o mesmo que segue na ação.
		phone := domain.NormalizePhone(in.Numero)
		if phone == "" || call.AllowedPhone == nil || !call.AllowedPhone(phone) {
			return Result{}, errors.New("destino não autorizado: só é possível escrever a um número escrito nas orientações")
		}
		return accepted("a mensagem será enviada",
			domain.Action{Type: domain.ActionSendMessage, To: phone, Text: in.Texto}), nil
	}
}

func fireEvent(_ context.Context, call Call, args json.RawMessage) (Result, error) {
	var in struct {
		Nome  string          `json:"nome"`
		Dados json.RawMessage `json:"dados"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return Result{}, err
	}
	if err := limit("nome", &in.Nome, maxEventNameChars); err != nil {
		return Result{}, err
	}
	switch {
	case !eventNamePattern.MatchString(in.Nome):
		return Result{}, errors.New(`nome de evento inválido: use letras minúsculas, números, ".", "_" e "-"`)
	case slices.Contains(reservedEvents, in.Nome):
		return Result{}, errors.New("evento não autorizado: o nome é reservado ao serviço")
	case call.AllowedEvent == nil || !call.AllowedEvent(in.Nome):
		return Result{}, errors.New("evento não autorizado: só é possível disparar um evento escrito entre crases nas orientações")
	}
	data, err := freeData(in.Dados)
	if err != nil {
		return Result{}, err
	}
	return accepted("o evento será disparado",
		domain.Action{Type: domain.ActionEvent, Name: in.Nome, Data: data}), nil
}

func registerLead(_ context.Context, _ Call, args json.RawMessage) (Result, error) {
	var in struct {
		Tipo  string          `json:"tipo"`
		Nome  string          `json:"nome"`
		Dados json.RawMessage `json:"dados"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return Result{}, err
	}
	if err := errors.Join(limit("tipo", &in.Tipo, maxKindChars), limit("nome", &in.Nome, maxPersonNameChars)); err != nil {
		return Result{}, err
	}
	data, err := freeData(in.Dados)
	if err != nil {
		return Result{}, err
	}
	return accepted("o interesse será registrado",
		domain.Action{Type: domain.ActionLead, Name: in.Tipo, Text: in.Nome, Data: data}), nil
}

func callHuman(maxText int) Func {
	return func(_ context.Context, _ Call, args json.RawMessage) (Result, error) {
		var in struct {
			Motivo          string `json:"motivo"`
			Resumo          string `json:"resumo"`
			MensagemCliente string `json:"mensagem_cliente"`
		}
		if err := decodeArgs(args, &in); err != nil {
			return Result{}, err
		}
		if err := errors.Join(
			limit("motivo", &in.Motivo, maxReasonChars),
			limit("resumo", &in.Resumo, maxSummaryChars),
			limit("mensagem_cliente", &in.MensagemCliente, maxText),
		); err != nil {
			return Result{}, err
		}
		return Result{
			Text: "Aceito: a conversa será passada a uma pessoa da equipe ao final da rodada.",
			OK:   true,
			End: &End{
				Kind:    domain.DecisionHandoff,
				Reason:  in.Motivo,
				Summary: in.Resumo,
				Reply:   in.MensagemCliente,
			},
		}, nil
	}
}

func endWithoutReply(_ context.Context, _ Call, args json.RawMessage) (Result, error) {
	var in struct {
		Motivo string `json:"motivo"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return Result{}, err
	}
	if err := limit("motivo", &in.Motivo, maxReasonChars); err != nil {
		return Result{}, err
	}
	return Result{
		Text: "Aceito: a rodada termina sem resposta à pessoa.",
		OK:   true,
		End:  &End{Kind: domain.DecisionIgnore, Reason: in.Motivo},
	}, nil
}

// accepted é o resultado de uma ação aceita. O texto não afirma que ela já
// aconteceu: quem executa é outra parte do serviço, depois da decisão.
func accepted(what string, action domain.Action) Result {
	action.Status = domain.ActionPending
	return Result{Text: "Ação aceita: " + what + " ao final da rodada.", OK: true, Action: &action}
}

func decodeArgs(args json.RawMessage, into any) error {
	if err := json.Unmarshal(args, into); err != nil {
		return errors.New("argumentos inválidos")
	}
	return nil
}

// limit tira os espaços das pontas e recusa o texto que passa de maxChars caracteres.
// Cortar mudaria o que o modelo quis dizer, então ele é que encurta.
func limit(name string, value *string, maxChars int) error {
	*value = strings.TrimSpace(*value)
	if utf8.RuneCountInString(*value) > maxChars {
		return fmt.Errorf("o parâmetro %q passa do máximo de %d caracteres", name, maxChars)
	}
	return nil
}

// freeData lê o objeto "dados", que o registry já conferiu ser um objeto.
func freeData(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return nil, errors.New(`o parâmetro "dados" precisa ser um objeto`)
	}
	if compact.Len() > maxDataBytes {
		return nil, errors.New(`o parâmetro "dados" passa do máximo de 8 KB`)
	}
	var data map[string]any
	if err := json.Unmarshal(compact.Bytes(), &data); err != nil {
		return nil, errors.New(`o parâmetro "dados" precisa ser um objeto`)
	}
	return data, nil
}
