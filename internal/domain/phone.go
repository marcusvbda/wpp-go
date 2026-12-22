package domain

import "strings"

// NormalizePhone devolve só os dígitos de um telefone.
func NormalizePhone(phone string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, phone)
}

// MaskPhone esconde o telefone para os logs, deixando só os 4 últimos dígitos.
// Números com 4 dígitos ou menos são escondidos por inteiro.
func MaskPhone(phone string) string {
	digits := NormalizePhone(phone)
	switch {
	case digits == "":
		return ""
	case len(digits) <= 4:
		return "****"
	default:
		return "****" + digits[len(digits)-4:]
	}
}

// SamePhone diz se dois telefones, em qualquer formatação, são o mesmo número.
// Celulares brasileiros (com o código 55) são iguais com ou sem o nono dígito.
// Telefone sem nenhum dígito não é igual a nada.
func SamePhone(a, b string) bool {
	x := withoutNinthDigit(NormalizePhone(a))
	return x != "" && x == withoutNinthDigit(NormalizePhone(b))
}

// withoutNinthDigit leva um celular brasileiro (55, DDD, 9 e mais 8 dígitos)
// para a forma antiga, sem o 9. Só vale quando os 8 dígitos começam de 6 a 9,
// como os celulares antigos, para não confundir um celular com um fixo.
func withoutNinthDigit(digits string) string {
	if len(digits) == 13 && strings.HasPrefix(digits, "55") && digits[4] == '9' && digits[5] >= '6' {
		return digits[:4] + digits[5:]
	}
	return digits
}
