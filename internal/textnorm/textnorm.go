// Package textnorm normaliza texto para comparação e busca.
package textnorm

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Fold devolve o texto em minúsculas e sem acentos.
func Fold(s string) string {
	// NFD separa cada letra do seu acento, que então é descartado.
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, norm.NFD.String(strings.ToLower(s)))
}

// Words separa o texto em palavras normalizadas com Fold. Tudo o que não é
// letra nem número separa palavras.
func Words(s string) []string {
	return strings.FieldsFunc(Fold(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
}
