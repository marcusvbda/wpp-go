package textnorm

import (
	"slices"
	"testing"
)

func TestFold(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"acentos e cedilha", "Ação é ÓTIMA às três", "acao e otima as tres"},
		{"todas as marcas", "àáâãä èéêë ìíîï òóôõö ùúûü ç ñ", "aaaaa eeee iiii ooooo uuuu c n"},
		{"acento já decomposto", "Sa\u0301bado", "sabado"},
		{"pontuação preservada", "Olá, tudo bem?", "ola, tudo bem?"},
		{"vazio", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Fold(tt.in); got != tt.want {
				t.Errorf("Fold(%q) = %q, esperado %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestWords(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{"pontuação", "Olá, tudo bem?", []string{"ola", "tudo", "bem"}},
		{"números", "Às 10h30 do dia 5/12", []string{"as", "10h30", "do", "dia", "5", "12"}},
		{"hífen, quebras e emoji", "segunda-feira\n\tnão 🎉 é", []string{"segunda", "feira", "nao", "e"}},
		{"marcas de markdown", "## **Título** _um_", []string{"titulo", "um"}},
		{"só separadores", " ... !? ", nil},
		{"vazio", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Words(tt.in); !slices.Equal(got, tt.want) {
				t.Errorf("Words(%q) = %q, esperado %q", tt.in, got, tt.want)
			}
		})
	}
}
