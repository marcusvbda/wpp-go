package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"unicode/utf8"

	"wpp-go/internal/config"
)

const (
	// maxContentChars é o máximo de caracteres que uma fonte entrega ao modelo.
	maxContentChars = 8000
	truncatedNotice = "\n[conteúdo cortado: a fonte devolveu mais do que cabe aqui]"
	// notConfirmed começa a resposta de toda fonte que não trouxe o dado.
	notConfirmed = "não confirmado"
)

// SourceTools transforma cada fonte do YAML do tenant numa ferramenta. Espera
// fontes já validadas por config.LoadTenant.
func SourceTools(sources []config.Source) ([]Tool, error) {
	tools := make([]Tool, 0, len(sources))
	for _, source := range sources {
		var run Func
		switch source.Type {
		case config.SourceMock:
			content, err := marshalContent(source.Response)
			if err != nil {
				return nil, fmt.Errorf("fonte %q: resposta: %w", source.Name, err)
			}
			slog.Warn("fonte em modo mock: os dados são de exemplo", "fonte", source.Name)
			run = mockSource(content)
		case config.SourceHTTP:
			run = httpSource(source)
		case config.SourceFile:
			run = fileSource(source.File)
		default:
			return nil, fmt.Errorf("fonte %q: tipo desconhecido %q", source.Name, source.Type)
		}
		tools = append(tools, Tool{
			Name:        source.Name,
			Description: source.Description,
			Parameters:  sourceSchema(source.Params),
			Run:         run,
		})
	}
	return tools, nil
}

func sourceSchema(params []config.Param) Schema {
	properties := make(map[string]Schema, len(params))
	var required []string
	for _, p := range params {
		properties[p.Name] = Schema{Type: typeString, Description: p.Description, Enum: p.Options}
		if p.Required {
			required = append(required, p.Name)
		}
	}
	return ObjectSchema(properties, required...)
}

func mockSource(content string) Func {
	return func(context.Context, Call, json.RawMessage) (Result, error) {
		return Result{Text: limitContent(content), OK: true, Mock: true}, nil
	}
}

// marshalContent gera o JSON sem trocar <, > e & por sequências \u, que só
// atrapalham a leitura pelo modelo.
func marshalContent(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return string(bytes.TrimSpace(buf.Bytes())), nil
}

// limitContent corta o texto que passa de maxContentChars e avisa no próprio
// texto, já contando o aviso no limite.
func limitContent(s string) string {
	if utf8.RuneCountInString(s) <= maxContentChars {
		return s
	}
	keep := maxContentChars - utf8.RuneCountInString(truncatedNotice)
	return string([]rune(s)[:keep]) + truncatedNotice
}

// unconfirmed é o resultado de uma fonte que falhou.
func unconfirmed(why string) Result {
	return Result{Text: notConfirmed + ": " + why}
}
