package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	"wpp-go/internal/config"
	"wpp-go/internal/textnorm"
)

// maxSections é quantos trechos uma consulta à fonte arquivo devolve.
const maxSections = 3

var (
	// Um comentário sem fechamento vai até o fim: nota interna não pode vazar.
	commentPattern = regexp.MustCompile(`(?s)<!--.*?(-->|$)`)
	headingPattern = regexp.MustCompile(`^#{1,6}[ \t]`)
)

// stopWords são palavras de ligação do português. Estão em quase todo trecho, e
// contá-las faria qualquer consulta "achar" alguma coisa.
var stopWords = func() map[string]bool {
	words := map[string]bool{}
	for _, w := range textnorm.Words(`a o as os um uma uns umas de do da dos das em no na nos nas
		e ou que qual quais com sem por pelo pela para pra ao aos se é são como onde quando
		quanto tem há ser está meu minha seu sua me vocês você`) {
		words[w] = true
	}
	return words
}()

// fileSource lê o markdown a cada consulta, então uma edição vale na hora.
func fileSource(path string) Func {
	return func(_ context.Context, _ Call, args json.RawMessage) (Result, error) {
		var values map[string]string
		if err := json.Unmarshal(args, &values); err != nil {
			return unconfirmed("consulta inválida."), errors.New("os parâmetros precisam ser textos")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return unconfirmed("não foi possível ler a base de informações."), fmt.Errorf("ler a base: %w", err)
		}
		found := search(string(data), values[config.QueryParam])
		if len(found) == 0 {
			return unconfirmed("nenhum trecho da base trata dessa consulta."), nil
		}
		return Result{Text: limitContent(strings.Join(found, "\n\n")), OK: true}, nil
	}
}

type section struct {
	text  string
	score int // quantas palavras da consulta o trecho tem
	title int // quantas delas estão no título
}

// search devolve os trechos com mais palavras em comum com a consulta. No
// empate, vale o título e depois a ordem no arquivo.
func search(markdown, query string) []string {
	wanted := terms(query)
	var found []section
	for _, s := range splitSections(commentPattern.ReplaceAllString(markdown, "")) {
		heading, body := "", s
		if headingPattern.MatchString(s) {
			heading, body, _ = strings.Cut(s, "\n")
		}
		if strings.TrimSpace(body) == "" {
			continue // título sem texto não informa nada
		}
		inTitle, inAll := terms(heading), terms(s)
		match := section{text: s}
		for w := range wanted {
			if inAll[w] {
				match.score++
			}
			if inTitle[w] {
				match.title++
			}
		}
		if match.score > 0 {
			found = append(found, match)
		}
	}
	slices.SortStableFunc(found, func(a, b section) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(b.title, a.title))
	})

	var texts []string
	for _, s := range found[:min(len(found), maxSections)] {
		texts = append(texts, s.text)
	}
	return texts
}

// splitSections corta o markdown antes de cada título. O que vem antes do
// primeiro título também é um trecho.
func splitSections(markdown string) []string {
	var sections []string
	var current []string
	flush := func() {
		if s := strings.TrimSpace(strings.Join(current, "\n")); s != "" {
			sections = append(sections, s)
		}
		current = nil
	}
	for line := range strings.Lines(markdown) {
		line = strings.TrimRight(line, "\r\n")
		if headingPattern.MatchString(line) {
			flush()
		}
		current = append(current, line)
	}
	flush()
	return sections
}

// terms são as palavras do texto que contam na busca, sem acento e sem o "s" do
// plural.
func terms(s string) map[string]bool {
	words := map[string]bool{}
	for _, w := range textnorm.Words(s) {
		if stopWords[w] {
			continue
		}
		if len(w) > 3 {
			w = strings.TrimSuffix(w, "s")
		}
		words[w] = true
	}
	return words
}
