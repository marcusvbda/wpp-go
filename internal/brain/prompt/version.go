package prompt

import (
	"regexp"
	"slices"
	"strings"

	"wpp-go/internal/domain"
)

// Version é o conteúdo de um brain.md num momento. Não muda depois de criada.
type Version struct {
	text   string // sem os comentários
	phones []string
	events map[string]bool
}

// Separadores aceitos dentro de um número: espaços (inclusive o que não quebra
// linha), tabulação e hífens ou traços. Quebra de linha encerra o número.
const phoneSep = `[\p{Zs}\t\p{Pd}]*`

// phonePattern acha números escritos com "+" e o código do país. Parênteses só
// valem em volta do código do país e do DDD, para um "(24h)" depois do número
// não entrar nele.
var phonePattern = regexp.MustCompile(`\+` + phoneSep + `\(?\d{1,3}\)?` +
	`(?:` + phoneSep + `(?:\(\d{1,4}\)|\d{1,4}\)))?` +
	`(?:` + phoneSep + `\d+)*`)

var (
	digitGroup = regexp.MustCompile(`\d+`)
	// phoneBreak é o que, entre dois grupos de dígitos, se lê como o começo de
	// outro assunto: travessão, ou traço com espaço dos dois lados.
	phoneBreak = regexp.MustCompile(`[–—―]|[\p{Zs}\t]\p{Pd}+[\p{Zs}\t]`)
)

// eventPattern acha um nome de evento marcado como tal: sozinho entre crases.
// Uma palavra solta no texto, como as da lista do que não pode, não autoriza
// nada.
var eventPattern = regexp.MustCompile("`([a-z0-9._-]+)`")

// Limites de dígitos de um número internacional. O mínimo evita que um pedaço
// de número, ou uma soma como "+10", vire destino.
const (
	minPhoneDigits = 8
	maxPhoneDigits = 15
)

// Dígitos de um número brasileiro: 55, DDD e 8 dígitos, mais o 9 na frente dos
// celulares.
const (
	brazilDigits       = 12
	brazilMobileDigits = 13
)

// writtenPhone devolve os dígitos do número que começa em match, sem os que vêm
// depois dele na mesma linha, como o horário em "+55 11 99999-0000 - 9h".
func writtenPhone(match string) string {
	phone, end := "", 0
	last, previous := 0, 0 // tamanhos dos dois últimos grupos lidos
	for _, group := range digitGroup.FindAllStringIndex(match, -1) {
		// Assinante de 8 dígitos escrito inteiro, como 9999-0000 ou junto.
		whole := last >= 8 || previous == 4 && last == 4
		if phoneEnds(phone, match[end:group[0]], whole) {
			break
		}
		phone += match[group[0]:group[1]]
		previous, last = last, group[1]-group[0]
		end = group[1]
	}
	return phone
}

// phoneEnds diz se o número já terminou, dados os dígitos lidos, o que os
// separa do grupo seguinte e se o fim deles é um assinante de 8 dígitos
// escrito inteiro.
func phoneEnds(phone, separator string, whole bool) bool {
	enough := minPhoneDigits
	if strings.HasPrefix(phone, "55") {
		// No Brasil o tamanho é conhecido. Com 12 dígitos, só falta um se o
		// quinto é o 9 do celular e a escrita não fechou um assinante de 8.
		enough = brazilDigits
		if len(phone) >= brazilMobileDigits || len(phone) >= brazilDigits && (phone[4] != '9' || whole) {
			return true
		}
	}
	return len(phone) >= enough && phoneBreak.MatchString(separator)
}

func newVersion(text string) *Version {
	v := &Version{text: text, events: map[string]bool{}}
	for _, match := range phonePattern.FindAllString(text, -1) {
		phone := writtenPhone(match)
		if len(phone) >= minPhoneDigits && len(phone) <= maxPhoneDigits {
			v.phones = append(v.phones, phone)
		}
	}
	for _, match := range eventPattern.FindAllStringSubmatch(text, -1) {
		v.events[match[1]] = true
	}
	return v
}

// AllowsPhone diz se o número está escrito no texto, com "+" e o código do
// país.
func (v *Version) AllowsPhone(phone string) bool {
	return slices.ContainsFunc(v.phones, func(written string) bool {
		return domain.SamePhone(written, phone)
	})
}

// AllowsEvent diz se o nome do evento está escrito no texto, entre crases.
func (v *Version) AllowsEvent(name string) bool {
	return v.events[name]
}
