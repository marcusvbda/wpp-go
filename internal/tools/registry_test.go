package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"wpp-go/internal/domain"
)

func echoTool(name string) Tool {
	return Tool{
		Name: name,
		Parameters: ObjectSchema(map[string]Schema{
			"texto": {Type: typeString},
			"cor":   {Type: typeString, Enum: []string{"azul", "verde"}},
			"dados": {Type: typeObject},
		}, "texto"),
		Run: func(_ context.Context, call Call, args json.RawMessage) (Result, error) {
			return Result{Text: call.TenantID + " " + string(args), OK: true}, nil
		},
	}
}

func newRegistry(t *testing.T, tools ...Tool) *Registry {
	t.Helper()
	r, err := NewRegistry(tools...)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestExecute(t *testing.T) {
	r := newRegistry(t, echoTool("eco"))
	args := `{"texto":"oi","cor":"azul","dados":{"qualquer":[1,2]}}`
	res, record := r.Execute(context.Background(), Call{TenantID: "loja"}, "eco", args)
	if !res.OK || res.Text != "loja "+args {
		t.Fatalf("res = %+v", res)
	}
	if record.Name != "eco" || record.Args != args || record.Text != res.Text || !record.OK || record.Error != "" || record.Latency <= 0 {
		t.Fatalf("record = %+v", record)
	}
}

func TestExecuteRejects(t *testing.T) {
	r := newRegistry(t, echoTool("eco"))
	for _, tc := range []struct{ name, tool, args, want string }{
		{"ferramenta inexistente", "nada", `{}`, "desconhecida"},
		{"não é JSON", "eco", `{"texto":`, "objeto JSON"},
		{"lista", "eco", `[]`, "objeto JSON"},
		{"null", "eco", `null`, "objeto JSON"},
		{"sobra depois do objeto", "eco", `{"texto":"a"} x`, "objeto JSON"},
		{"parâmetro desconhecido", "eco", `{"texto":"a","url":"http://outro"}`, "desconhecido"},
		{"tipo errado", "eco", `{"texto":1}`, "um texto"},
		{"texto nulo", "eco", `{"texto":null}`, "um texto"},
		{"objeto errado", "eco", `{"texto":"a","dados":"x"}`, "um objeto"},
		{"fora do enum", "eco", `{"texto":"a","cor":"roxo"}`, "azul, verde"},
		{"falta obrigatório", "eco", `{}`, "obrigatório"},
		{"obrigatório em branco", "eco", `{"texto":"  "}`, "obrigatório"},
		{"sem argumentos", "eco", ``, "obrigatório"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, record := r.Execute(context.Background(), Call{}, tc.tool, tc.args)
			if res.OK || !strings.Contains(res.Text, tc.want) {
				t.Fatalf("res = %+v", res)
			}
			if record.OK || record.Error == "" || record.Args != tc.args || record.Name != tc.tool {
				t.Fatalf("record = %+v", record)
			}
		})
	}
}

func TestExecuteFailures(t *testing.T) {
	fails := echoTool("falha")
	fails.Run = func(context.Context, Call, json.RawMessage) (Result, error) {
		return Result{OK: true, Action: &domain.Action{}, End: &End{}}, errors.New("quebrou")
	}
	panics := echoTool("panico")
	panics.Run = func(context.Context, Call, json.RawMessage) (Result, error) { panic("ops") }
	r := newRegistry(t, fails, panics)

	for name, want := range map[string]string{"falha": "quebrou", "panico": "ops"} {
		res, record := r.Execute(context.Background(), Call{}, name, `{"texto":"a"}`)
		if res.OK || res.Action != nil || res.End != nil || res.Text == "" || !strings.Contains(record.Error, want) {
			t.Errorf("%s: res = %+v, record = %+v", name, res, record)
		}
	}
}

func TestNewRegistry(t *testing.T) {
	if _, err := NewRegistry(echoTool("eco"), echoTool("eco")); err == nil || !strings.Contains(err.Error(), "repetido") {
		t.Errorf("nome repetido: %v", err)
	}
	bad := echoTool("x")
	bad.Parameters = ObjectSchema(map[string]Schema{"n": {Type: "number"}})
	if _, err := NewRegistry(bad); err == nil {
		t.Error("tipo não suportado foi aceito")
	}
	if got := newRegistry(t, echoTool("b"), echoTool("a")).Tools(); got[0].Name != "b" || got[1].Name != "a" {
		t.Errorf("ordem = %s, %s", got[0].Name, got[1].Name)
	}
}

func TestObjectSchemaJSON(t *testing.T) {
	got, err := json.Marshal(ObjectSchema(nil))
	if want := `{"type":"object","properties":{},"additionalProperties":false}`; err != nil || string(got) != want {
		t.Fatalf("schema = %s (%v)", got, err)
	}
}
